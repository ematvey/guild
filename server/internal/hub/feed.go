package hub

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"

	"guild.dev/server/internal/auth"
	"guild.dev/server/internal/db"
	"guild.dev/server/internal/org"
	"guild.dev/server/internal/threads"
)

// SnapshotProviders supplies optional domain snapshots pushed by FeedForwarder.
// Each field is nil-safe so packages can be wired incrementally in cmd/guild-server.
type SnapshotProviders struct {
	OrgIdentity    func(ctx context.Context, orgID string) (*org.Identity, error)
	OrgEventByID   func(ctx context.Context, orgID, eventID string) (json.RawMessage, error)
	MemberProfile  func(ctx context.Context, userID string) (json.RawMessage, error)
	Projects       func(ctx context.Context, orgID, userID string) (active json.RawMessage, archived json.RawMessage, err error)
	Machines       func(ctx context.Context, orgID, userID string) (json.RawMessage, error)
	Apps           func(ctx context.Context, orgID, userID string) (json.RawMessage, error)
	Agents         func(ctx context.Context, orgID, userID string) (json.RawMessage, error)
	Routines       func(ctx context.Context, orgID, userID, agentID string) (json.RawMessage, error)
	Skills         func(ctx context.Context, orgID, userID string) (items json.RawMessage, installs json.RawMessage, err error)
	SubagentTree   func(ctx context.Context, orgID, chatID string) (json.RawMessage, error)
	AgentRunByID   func(ctx context.Context, orgID, runID string) (json.RawMessage, error)
	LiveBuffers    func(chatID string) threads.LiveBuffers
	CompactionOpen func(ctx context.Context, chatID string) bool
	ServerVersion  string
}

// FeedForwarder subscribes to PostgreSQL LISTEN/NOTIFY channels via db.NotifyHub
// and pushes live ServerFrames to connected WebSocket clients in LiveHub.
type FeedForwarder struct {
	hub       *LiveHub
	store     *threads.Store
	notifyHub *db.NotifyHub
	providers SnapshotProviders
	logger    *slog.Logger

	mu      sync.Mutex
	unsubs  []func()
	stopped bool
}

// NewFeedForwarder constructs a FeedForwarder connecting db.NotifyHub to LiveHub.
func NewFeedForwarder(
	hub *LiveHub,
	store *threads.Store,
	notifyHub *db.NotifyHub,
	providers SnapshotProviders,
	logger *slog.Logger,
) *FeedForwarder {
	if logger == nil {
		logger = slog.Default()
	}
	f := &FeedForwarder{
		hub:       hub,
		store:     store,
		notifyHub: notifyHub,
		providers: providers,
		logger:    logger,
	}
	hub.OnMachineStatus = func(machineID, userID, _ string, online bool) {
		f.pushMachineStatus(userID, machineID, online)
	}
	return f
}

// Start subscribes to all PostgreSQL NOTIFY channels on notifyHub.
func (f *FeedForwarder) Start() {
	if f.notifyHub == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stopped {
		return
	}
	f.unsubs = append(f.unsubs,
		f.notifyHub.SubscribeAll(f.handleNotify),
		f.notifyHub.OnReconnect(f.resyncAll),
	)
}

// Close unsubscribes all LISTEN handlers.
func (f *FeedForwarder) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = true
	for _, fn := range f.unsubs {
		fn()
	}
	f.unsubs = nil
}

// SyncMember pushes the initial workspace snapshot and (when chatID != "") runs the
// `sync_begin` -> `thread_state` -> `sync_done` bracket on member.Sink so concurrent
// live frames are held by SocketGate until sync_done completes.
func (f *FeedForwarder) SyncMember(ctx context.Context, member *LiveMember, user *auth.User, chatID string) error {
	member.Sink.SetView(chatID)

	// Push workspace identity & thread list outside the per-chat sync bracket.
	f.pushWorkspaceIdentityToSink(ctx, member.OrgID, member.Sink)
	if f.store != nil {
		if chats, err := f.store.ListChats(ctx, member.OrgID, member.UserID, false); err == nil {
			member.Sink.Send(ServerFrame{Type: "thread_list", Chats: chats})
		}
	}
	if f.providers.MemberProfile != nil {
		if raw, err := f.providers.MemberProfile(ctx, member.UserID); err == nil && len(raw) > 0 {
			member.Sink.Send(ServerFrame{Type: "member_profile", User: raw})
		}
	}
	if f.providers.Projects != nil {
		if active, arch, err := f.providers.Projects(ctx, member.OrgID, member.UserID); err == nil {
			member.Sink.Send(ServerFrame{Type: "project_list", Projects: active, ArchivedProjects: arch})
		}
	}
	if f.providers.Machines != nil {
		if raw, err := f.providers.Machines(ctx, member.OrgID, member.UserID); err == nil {
			member.Sink.Send(ServerFrame{Type: "machine_list", Machines: raw})
		}
	}
	if f.providers.Apps != nil {
		if raw, err := f.providers.Apps(ctx, member.OrgID, member.UserID); err == nil {
			member.Sink.Send(ServerFrame{Type: "app_list", Apps: raw})
		}
	}
	if f.providers.Skills != nil {
		if items, installs, err := f.providers.Skills(ctx, member.OrgID, member.UserID); err == nil {
			member.Sink.Send(ServerFrame{Type: "skill_catalog", Items: items, Installs: installs})
		}
	}

	if chatID == "" || f.store == nil {
		return nil
	}

	// Open the sync bracket before reading the atomic thread snapshot so any
	// concurrent live frames (chat_status, live_frame, context_usage, etc.)
	// are held by SocketGate and flushed in order immediately after sync_done.
	member.Sink.StartSync()
	member.Sink.SendSync(ServerFrame{Type: "sync_begin", ChatID: chatID})

	var bufs threads.LiveBuffers
	if f.providers.LiveBuffers != nil {
		bufs = f.providers.LiveBuffers(chatID)
	}
	compAvail := f.providers.CompactionOpen != nil && f.providers.CompactionOpen(ctx, chatID)
	capture, err := f.store.CaptureThreadState(ctx, member.OrgID, chatID, user, bufs, compAvail)
	if err != nil {
		member.Sink.SendSync(ServerFrame{Type: "sync_done", ChatID: chatID})
		return err
	}
	member.Sink.SendSync(ThreadStateFrame(capture))

	if occ, err := f.store.GetContextOccupancy(ctx, member.OrgID, chatID); err == nil && occ != nil {
		member.Sink.SendSync(ContextUsageFrame(chatID, occ.Tokens, occ.ContextLimit, occ.SessionID, occ.Model))
	}
	if f.providers.SubagentTree != nil {
		if nodes, err := f.providers.SubagentTree(ctx, member.OrgID, chatID); err == nil && len(nodes) > 0 {
			member.Sink.SendSync(ServerFrame{Type: "subagent_tree", ChatID: chatID, Nodes: nodes})
		}
	}
	member.Sink.SendSync(ServerFrame{Type: "sync_done", ChatID: chatID})
	return nil
}

func (f *FeedForwarder) handleNotify(channel, payload string) {
	ctx := context.Background()
	switch channel {
	case "guild_thread_committed", "guild_turn_queue":
		chatID := payload
		f.pushThreadStateUpdate(ctx, chatID)
	case "guild_compaction":
		chatID := payload
		f.pushThreadStateUpdate(ctx, chatID)
		f.pushContextUsageFromDB(ctx, chatID)
	case "guild_chat_status":
		var msg struct {
			OrgID      string `json:"org_id"`
			UserID     string `json:"user_id"`
			ChatID     string `json:"chat_id"`
			Generating bool   `json:"generating"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil && msg.ChatID != "" {
			gen := msg.Generating
			f.sendToUser(msg.UserID, ServerFrame{
				Type:       "chat_status",
				ChatID:     msg.ChatID,
				Generating: &gen,
			})
			f.pushChatRow(ctx, msg.OrgID, msg.UserID, msg.ChatID)
			f.pushThreadStateUpdate(ctx, msg.ChatID)
		}
	case "guild_context_usage":
		var msg struct {
			OrgID        string  `json:"org_id"`
			UserID       string  `json:"user_id"`
			ChatID       string  `json:"chat_id"`
			Tokens       *int    `json:"tokens"`
			ContextLimit *int    `json:"context_limit"`
			SessionID    *string `json:"session_id"`
			Model        *string `json:"model"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil && msg.ChatID != "" {
			frame := ContextUsageFrame(msg.ChatID, msg.Tokens, msg.ContextLimit, msg.SessionID, msg.Model)
			for _, sink := range f.hub.MemberSinksOfUser(msg.UserID) {
				if sink.MatchesChat(msg.ChatID) {
					sink.Send(frame)
				}
			}
		}
	case "guild_workspace":
		var msg struct {
			OrgID  string   `json:"org_id"`
			UserID string   `json:"user_id"`
			Parts  []string `json:"parts"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil && msg.UserID != "" {
			f.pushWorkspaceParts(ctx, msg.OrgID, msg.UserID, msg.Parts)
		}
	case "guild_workspace_identity":
		var msg struct {
			OrgID string `json:"org_id"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil && msg.OrgID != "" {
			for _, sink := range f.hub.SinksOfOrg(msg.OrgID) {
				f.pushWorkspaceIdentityToSink(ctx, msg.OrgID, sink)
			}
		}
	case "guild_events":
		var msg struct {
			OrgID   string `json:"org_id"`
			EventID string `json:"event_id"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil && msg.OrgID != "" && f.providers.OrgEventByID != nil {
			if raw, err := f.providers.OrgEventByID(ctx, msg.OrgID, msg.EventID); err == nil && len(raw) > 0 {
				frame := ServerFrame{Type: "org_event", Event: raw}
				for _, sink := range f.hub.SinksOfOrg(msg.OrgID) {
					sink.Send(frame)
				}
			}
		}
	case "guild_subagent_tree":
		chatID := payload
		if f.store != nil && f.providers.SubagentTree != nil {
			if sess, err := f.store.GetSessionByChatID(ctx, chatID); err == nil && sess != nil {
				if nodes, err := f.providers.SubagentTree(ctx, sess.OrgID, chatID); err == nil {
					frame := ServerFrame{Type: "subagent_tree", ChatID: chatID, Nodes: nodes}
					for _, sink := range f.hub.MemberSinksOfUser(sess.UserID) {
						if sink.MatchesChat(chatID) {
							sink.Send(frame)
						}
					}
				}
			}
		}
	case "guild_apps":
		var msg struct {
			OrgID string `json:"org_id"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil && msg.OrgID != "" && f.providers.Apps != nil {
			for _, uid := range f.hub.MemberUsersOfOrg(msg.OrgID) {
				if raw, err := f.providers.Apps(ctx, msg.OrgID, uid); err == nil {
					f.sendToUser(uid, ServerFrame{Type: "app_list", Apps: raw})
				}
			}
		}
	case "guild_agents":
		var msg struct {
			OrgID string `json:"org_id"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil && msg.OrgID != "" && f.providers.Agents != nil {
			for _, uid := range f.hub.MemberUsersOfOrg(msg.OrgID) {
				if raw, err := f.providers.Agents(ctx, msg.OrgID, uid); err == nil {
					f.sendToUser(uid, ServerFrame{Type: "agent_list", Agents: raw})
				}
			}
		}
	case "guild_agent_runs":
		var msg struct {
			OrgID  string `json:"org_id"`
			UserID string `json:"user_id"`
			RunID  string `json:"run_id"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil && msg.RunID != "" && f.providers.AgentRunByID != nil {
			if raw, err := f.providers.AgentRunByID(ctx, msg.OrgID, msg.RunID); err == nil {
				frame := ServerFrame{Type: "agent_run", Run: raw}
				if msg.UserID != "" {
					f.sendToUser(msg.UserID, frame)
				} else {
					for _, uid := range f.hub.MemberUsersOfOrg(msg.OrgID) {
						f.sendToUser(uid, frame)
					}
				}
			}
		}
	case "guild_routines":
		var msg struct {
			OrgID   string `json:"org_id"`
			UserID  string `json:"user_id"`
			AgentID string `json:"agent_id"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil && msg.UserID != "" && f.providers.Routines != nil {
			if raw, err := f.providers.Routines(ctx, msg.OrgID, msg.UserID, msg.AgentID); err == nil {
				f.sendToUser(msg.UserID, ServerFrame{Type: "agent_routines", AgentID: msg.AgentID, Routines: raw})
			}
		}
	case "guild_skills":
		var msg struct {
			OrgID  string `json:"org_id"`
			UserID string `json:"user_id"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil && msg.OrgID != "" && f.providers.Skills != nil {
			users := []string{msg.UserID}
			if msg.UserID == "" {
				users = f.hub.MemberUsersOfOrg(msg.OrgID)
			}
			for _, uid := range users {
				if items, installs, err := f.providers.Skills(ctx, msg.OrgID, uid); err == nil {
					f.sendToUser(uid, ServerFrame{Type: "skill_catalog", Items: items, Installs: installs})
				}
			}
		}
	}
}

func (f *FeedForwarder) pushThreadStateUpdate(ctx context.Context, chatID string) {
	if f.store == nil || chatID == "" {
		return
	}
	sess, err := f.store.GetSessionByChatID(ctx, chatID)
	if err != nil || sess == nil {
		return
	}
	sinks := f.hub.MemberSinksOfUser(sess.UserID)
	if len(sinks) == 0 {
		return
	}
	var bufs threads.LiveBuffers
	if f.providers.LiveBuffers != nil {
		bufs = f.providers.LiveBuffers(chatID)
	}
	compAvail := f.providers.CompactionOpen != nil && f.providers.CompactionOpen(ctx, chatID)
	capture, err := f.store.CaptureThreadState(ctx, sess.OrgID, chatID, nil, bufs, compAvail)
	if err != nil {
		return
	}
	frame := ThreadStateFrame(capture)
	for _, sink := range sinks {
		if sink.MatchesChat(chatID) {
			sink.Send(frame)
		}
	}
	f.pushChatRow(ctx, sess.OrgID, sess.UserID, chatID)
}

func (f *FeedForwarder) pushContextUsageFromDB(ctx context.Context, chatID string) {
	if f.store == nil || chatID == "" {
		return
	}
	sess, err := f.store.GetSessionByChatID(ctx, chatID)
	if err != nil || sess == nil {
		return
	}
	occ, err := f.store.GetContextOccupancy(ctx, sess.OrgID, chatID)
	if err != nil || occ == nil {
		return
	}
	frame := ContextUsageFrame(chatID, occ.Tokens, occ.ContextLimit, occ.SessionID, occ.Model)
	for _, sink := range f.hub.MemberSinksOfUser(sess.UserID) {
		if sink.MatchesChat(chatID) {
			sink.Send(frame)
		}
	}
}

func (f *FeedForwarder) pushChatRow(ctx context.Context, orgID, userID, chatID string) {
	if f.store == nil {
		return
	}
	row, err := f.store.GetChatListRow(ctx, orgID, userID, chatID)
	if err != nil || row == nil {
		return
	}
	f.sendToUser(userID, ServerFrame{Type: "chat_row", Chat: row})
}

func (f *FeedForwarder) pushWorkspaceParts(ctx context.Context, orgID, userID string, parts []string) {
	for _, p := range parts {
		switch p {
		case "chats":
			if f.store != nil {
				if chats, err := f.store.ListChats(ctx, orgID, userID, false); err == nil {
					f.sendToUser(userID, ServerFrame{Type: "thread_list", Chats: chats})
				}
			}
		case "archived":
			if f.store != nil {
				if chats, err := f.store.ListChats(ctx, orgID, userID, true); err == nil {
					f.sendToUser(userID, ServerFrame{Type: "archived_thread_list", Chats: chats})
				}
			}
		case "projects":
			if f.providers.Projects != nil {
				if active, arch, err := f.providers.Projects(ctx, orgID, userID); err == nil {
					f.sendToUser(userID, ServerFrame{Type: "project_list", Projects: active, ArchivedProjects: arch})
				}
			}
		case "machines":
			if f.providers.Machines != nil {
				if raw, err := f.providers.Machines(ctx, orgID, userID); err == nil {
					f.sendToUser(userID, ServerFrame{Type: "machine_list", Machines: raw})
				}
			}
		case "member":
			if f.providers.MemberProfile != nil {
				if raw, err := f.providers.MemberProfile(ctx, userID); err == nil {
					f.sendToUser(userID, ServerFrame{Type: "member_profile", User: raw})
				}
			}
		case "identity":
			for _, sink := range f.hub.MemberSinksOfUser(userID) {
				f.pushWorkspaceIdentityToSink(ctx, orgID, sink)
			}
		}
	}
}

func (f *FeedForwarder) pushWorkspaceIdentityToSink(ctx context.Context, orgID string, sink *SocketSink) {
	if f.providers.OrgIdentity == nil {
		return
	}
	id, err := f.providers.OrgIdentity(ctx, orgID)
	if err != nil || id == nil {
		return
	}
	telemetryOn := true
	ri := id.RemoteImages
	frame := ServerFrame{
		Type:         "workspace_identity",
		Name:         id.Name,
		LogoURL:      id.LogoURL,
		Telemetry:    &telemetryOn,
		RemoteImages: &ri,
	}
	if f.providers.ServerVersion != "" {
		v := f.providers.ServerVersion
		frame.ServerVersion = &v
	}
	sink.Send(frame)
}

func (f *FeedForwarder) pushMachineStatus(userID, machineID string, online bool) {
	mid := machineID
	on := online
	f.sendToUser(userID, ServerFrame{
		Type:      "machine_status",
		MachineID: &mid,
		Online:    &on,
	})
}

func (f *FeedForwarder) sendToUser(userID string, frame ServerFrame) {
	for _, sink := range f.hub.MemberSinksOfUser(userID) {
		sink.Send(frame)
	}
}

func (f *FeedForwarder) resyncAll() {
	// Re-push active views after PostgreSQL LISTEN reconnects.
	ctx := context.Background()
	f.hub.mu.RLock()
	type viewTarget struct {
		chatID string
	}
	seen := make(map[string]struct{})
	for _, perUser := range f.hub.members {
		for _, m := range perUser {
			if cid, ok := m.Sink.CurrentView(); ok && cid != "" {
				seen[cid] = struct{}{}
			}
		}
	}
	f.hub.mu.RUnlock()
	for cid := range seen {
		f.pushThreadStateUpdate(ctx, cid)
	}
}
