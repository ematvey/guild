package hub

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/org"
	"guild.dev/server/pkg/threads"
)

// SyncRequest carries every view subscription requested by a client sync frame.
type SyncRequest struct {
	ChatID         string
	ChannelID      string
	ActivityList   *ActivityListQuery
	ActivityChatID string
	RunID          string
}

// SpaceEventSnapshotPayload carries optional authoritative JSON payloads for a space_event frame.
type SpaceEventSnapshotPayload struct {
	Space     json.RawMessage
	Document  json.RawMessage
	Version   json.RawMessage
	Folders   json.RawMessage
	Documents json.RawMessage
	Settings  json.RawMessage
	Markdown  *string
}

// SnapshotProviders supplies optional domain snapshots pushed by FeedForwarder.
// Each field is nil-safe so packages can be wired incrementally in cmd/guild-server.
type SnapshotProviders struct {
	NativeDirectory      func(context.Context, string, string) json.RawMessage
	OrgIdentity          func(ctx context.Context, orgID string) (*org.Identity, error)
	OrgEventByID         func(ctx context.Context, orgID, eventID string) (json.RawMessage, error)
	MemberProfile        func(ctx context.Context, userID string) (json.RawMessage, error)
	Projects             func(ctx context.Context, orgID, userID string) (active json.RawMessage, archived json.RawMessage, err error)
	Machines             func(ctx context.Context, orgID, userID string) (json.RawMessage, error)
	Apps                 func(ctx context.Context, orgID, userID string) (json.RawMessage, error)
	Spaces               func(ctx context.Context, orgID, userID string) (json.RawMessage, error)
	DeletedSpaces        func(ctx context.Context, orgID, userID string) (json.RawMessage, error)
	CanCreateSpace       func(ctx context.Context, orgID, userID string) (bool, error)
	CanViewSpace         func(ctx context.Context, orgID, userID, spaceID string) (bool, error)
	SpaceEventSnapshot   func(ctx context.Context, orgID, userID, spaceID, documentID, kind string) (SpaceEventSnapshotPayload, error)
	Channels             func(ctx context.Context, orgID, userID string) (json.RawMessage, error)
	ChannelState         func(ctx context.Context, orgID, userID, channelID string) (channel json.RawMessage, messages json.RawMessage, hasMore bool, err error)
	ChannelMessages      func(ctx context.Context, orgID, userID, channelID string, afterSeq int64) (json.RawMessage, error)
	ChannelTasks         func(ctx context.Context, orgID, userID, channelID string) (json.RawMessage, error)
	ChannelMentions      func(ctx context.Context, orgID, userID string) (json.RawMessage, error)
	Boards               func(ctx context.Context, orgID string) (json.RawMessage, error)
	Swarms               func(ctx context.Context, orgID, userID string) (json.RawMessage, error)
	SwarmInstances       func(ctx context.Context, orgID, userID string) (json.RawMessage, error)
	TeamExecutors        func(ctx context.Context, orgID string) (json.RawMessage, error)
	ProfileMemory        func(ctx context.Context, orgID, userID, userRole, profileID string) (json.RawMessage, bool, error)
	TaskDetail           func(ctx context.Context, orgID, userID string, isAdmin bool, taskID string) (json.RawMessage, bool, error)
	BoardStatuses        func(ctx context.Context, orgID, userID string, isAdmin bool, scopeKey string) (json.RawMessage, bool, error)
	MemberConnections    func(ctx context.Context, orgID, userID string) (int, json.RawMessage, error)
	MCPServerClients     func(ctx context.Context, orgID, userID string) (json.RawMessage, error)
	WorkProfiles         func(ctx context.Context, orgID, userID string) (json.RawMessage, error)
	AdminProfiles        func(ctx context.Context, orgID, userID string) (json.RawMessage, error)
	Harnesses            func(ctx context.Context, orgID, userID string) (json.RawMessage, error)
	AdminIntegrations    func(ctx context.Context, orgID, userID string) (integrations json.RawMessage, err error)
	AdminCompliance      func(ctx context.Context, orgID, userID string) (compliance json.RawMessage, err error)
	AdminLLMConfig       func(ctx context.Context, orgID, userID string) (providers json.RawMessage, routes json.RawMessage, err error)
	AdminIdentity        func(ctx context.Context, orgID, userID string) (providers json.RawMessage, scimTokens json.RawMessage, scimBaseURL string, err error)
	Agents               func(ctx context.Context, orgID, userID string) (json.RawMessage, error)
	Routines             func(ctx context.Context, orgID, userID, agentID string) (json.RawMessage, error)
	MemberRoutines       func(ctx context.Context, orgID, userID string) (json.RawMessage, error)
	Skills               func(ctx context.Context, orgID, userID string) (items json.RawMessage, installs json.RawMessage, err error)
	SubagentTree         func(ctx context.Context, orgID, chatID string) (json.RawMessage, error)
	ChatTree             func(ctx context.Context, orgID, chatID, viewerUserID string) (json.RawMessage, error)
	TreeAffectedChats    func(ctx context.Context, orgID, chatID string) ([]string, error)
	AgentRunByID         func(ctx context.Context, orgID, runID string) (json.RawMessage, error)
	ActivityList         func(ctx context.Context, user *auth.User, query ActivityListQuery) (conversations json.RawMessage, total int, err error)
	ActivityConversation func(ctx context.Context, user *auth.User, chatID string) (detail json.RawMessage, err error)
	ActivityRun          func(ctx context.Context, user *auth.User, runID string) (run json.RawMessage, steps json.RawMessage, counts json.RawMessage, chatID string, found bool, err error)
	LiveBuffers          func(chatID string) threads.LiveBuffers
	LiveBuffersCtx       func(ctx context.Context, chatID string) threads.LiveBuffers
	CompactionOpen       func(ctx context.Context, chatID string) bool
	Compacting           func(ctx context.Context, chatID string) bool
	ServerVersion        string
}

var defaultWorkspaceParts = []string{"chats", "archived", "projects", "machines"}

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

	// Catalog refreshes that call external providers run off the notification
	// loop. Member/App refreshes serialize on one worker so app_list updates
	// never reorder across guild_apps and guild_member_connections; admin
	// catalog refreshes run independently with per-key coalescing so an
	// org-wide member fanout cannot stall admin pushes.
	catalogMu           sync.Mutex
	catalogPending      map[string]func(context.Context)
	catalogWake         chan struct{}
	adminCatalogPending map[string]func(context.Context)
	adminCatalogActive  map[string]bool
	catalogStopped      bool
	catalogCtx          context.Context
	catalogCancel       context.CancelFunc
	catalogWG           sync.WaitGroup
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
	catalogCtx, catalogCancel := context.WithCancel(context.Background())
	f := &FeedForwarder{
		hub:                 hub,
		store:               store,
		notifyHub:           notifyHub,
		providers:           providers,
		logger:              logger,
		catalogPending:      make(map[string]func(context.Context)),
		catalogWake:         make(chan struct{}, 1),
		adminCatalogPending: make(map[string]func(context.Context)),
		adminCatalogActive:  make(map[string]bool),
		catalogCtx:          catalogCtx,
		catalogCancel:       catalogCancel,
	}
	f.catalogWG.Add(1)
	go f.runCatalogRefreshes()
	if store != nil && hub.ChatOwnerLookup == nil {
		hub.ChatOwnerLookup = func(ctx context.Context, chatID string) (string, string, bool) {
			sess, err := store.GetSessionByChatID(ctx, chatID)
			if err != nil || sess == nil {
				return "", "", false
			}
			return sess.OrgID, sess.UserID, true
		}
	}
	hub.OnMachineStatus = func(machineID, userID, orgID string, online bool) {
		if userID != "" {
			f.pushMachineStatus(userID, machineID, online)
			if orgID != "" {
				f.pushWorkspaceParts(context.Background(), orgID, userID, []string{"machines"})
			}
		}
		if orgID != "" {
			f.broadcastWorkspaceSync(context.Background(), orgID, "team_executors", machineID)
		}
	}
	hub.OnLiveResetCallback = func(ctx context.Context, chatID string) {
		if f.store != nil && crypto.IsUUID(chatID) {
			if err := f.store.AdvanceStateSeq(ctx, chatID); err != nil {
				f.logger.Warn("advance state_seq on live reset failed", "chat_id", chatID, "err", err)
			}
		}
		f.PushThreadState(ctx, chatID)
	}
	return f
}

// SetChannelListProvider configures the provider for channel_list snapshots.
func (f *FeedForwarder) SetChannelListProvider(fn func(ctx context.Context, orgID, userID string) (json.RawMessage, error)) {
	f.providers.Channels = fn
}

// SetChannelStateProvider configures the provider for channel_state snapshots on sync.
func (f *FeedForwarder) SetChannelStateProvider(fn func(ctx context.Context, orgID, userID, channelID string) (channel json.RawMessage, messages json.RawMessage, hasMore bool, err error)) {
	f.providers.ChannelState = fn
}

// SetChannelMessageProvider configures the provider for incremental channel_messages pushes.
func (f *FeedForwarder) SetChannelMessageProvider(fn func(ctx context.Context, orgID, userID, channelID string, afterSeq int64) (json.RawMessage, error)) {
	f.providers.ChannelMessages = fn
}

// SetChannelTasksProvider configures the provider for channel_tasks snapshots on sync and live notify.
func (f *FeedForwarder) SetChannelTasksProvider(fn func(ctx context.Context, orgID, userID, channelID string) (json.RawMessage, error)) {
	f.providers.ChannelTasks = fn
}

// SetChannelMentionsProvider configures the provider for channel_mentions snapshots on connect, reconnect, and live notify.
func (f *FeedForwarder) SetChannelMentionsProvider(fn func(ctx context.Context, orgID, userID string) (json.RawMessage, error)) {
	f.providers.ChannelMentions = fn
}

func (f *FeedForwarder) syncChannelToMember(ctx context.Context, member *LiveMember, channelID string) error {
	member.Sink.StartSync()
	member.Sink.SetChannelView(channelID)
	member.Sink.SendSync(ServerFrame{Type: "sync_begin", ChatID: channelID})
	defer member.Sink.SendSync(ServerFrame{Type: "sync_done", ChatID: channelID})

	ch, msgs, hasMore, err := f.providers.ChannelState(ctx, member.OrgID, member.UserID, channelID)
	if err != nil {
		member.Sink.SetChannelView("")
		member.Sink.SendSync(ServerFrame{Type: "error", Message: "channel unavailable"})
		return err
	}
	if len(msgs) == 0 {
		msgs = json.RawMessage("[]")
	}
	member.Sink.SendSync(ServerFrame{
		Type:     "channel_state",
		Channel:  ch,
		Messages: msgs,
		HasMore:  BoolPtr(hasMore),
	})
	if f.providers.ChannelTasks != nil && sinkAllows(member.Sink, "channel_tasks") {
		if raw, err := f.providers.ChannelTasks(ctx, member.OrgID, member.UserID, channelID); err == nil {
			if len(raw) == 0 || string(raw) == "null" {
				raw = json.RawMessage("[]")
			}
			member.Sink.SendSync(ServerFrame{
				Type:      "channel_tasks",
				ChannelID: channelID,
				Tasks:     raw,
			})
		}
	}
	return nil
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
		f.notifyHub.OnReconnect(f.handleReconnect),
	)
}

// Close unsubscribes all notification handlers and stops catalog refreshes.
func (f *FeedForwarder) Close() {
	f.mu.Lock()
	f.stopped = true
	for _, fn := range f.unsubs {
		fn()
	}
	f.unsubs = nil
	f.mu.Unlock()

	f.catalogMu.Lock()
	f.catalogStopped = true
	f.catalogCancel()
	f.catalogMu.Unlock()
	f.catalogWG.Wait()
}

func (f *FeedForwarder) enqueueCatalogRefresh(key string, fn func(context.Context)) {
	f.catalogMu.Lock()
	if f.catalogStopped {
		f.catalogMu.Unlock()
		return
	}
	f.catalogPending[key] = fn
	f.catalogMu.Unlock()
	select {
	case f.catalogWake <- struct{}{}:
	default:
	}
}

func (f *FeedForwarder) runCatalogRefreshes() {
	defer f.catalogWG.Done()
	for {
		select {
		case <-f.catalogCtx.Done():
			return
		case <-f.catalogWake:
		}
		for {
			f.catalogMu.Lock()
			if len(f.catalogPending) == 0 {
				f.catalogMu.Unlock()
				break
			}
			batch := f.catalogPending
			f.catalogPending = make(map[string]func(context.Context))
			f.catalogMu.Unlock()
			for _, fn := range batch {
				if f.catalogCtx.Err() != nil {
					return
				}
				fn(f.catalogCtx)
			}
		}
	}
}

func (f *FeedForwarder) enqueueAdminCatalogRefresh(key string, fn func(context.Context)) {
	f.catalogMu.Lock()
	if f.catalogStopped {
		f.catalogMu.Unlock()
		return
	}
	f.adminCatalogPending[key] = fn
	if f.adminCatalogActive[key] {
		f.catalogMu.Unlock()
		return
	}
	f.adminCatalogActive[key] = true
	f.catalogWG.Add(1)
	f.catalogMu.Unlock()

	go f.runAdminCatalogKey(key)
}

func (f *FeedForwarder) runAdminCatalogKey(key string) {
	defer f.catalogWG.Done()
	for {
		f.catalogMu.Lock()
		fn := f.adminCatalogPending[key]
		delete(f.adminCatalogPending, key)
		if fn == nil || f.catalogStopped || f.catalogCtx.Err() != nil {
			delete(f.adminCatalogActive, key)
			f.catalogMu.Unlock()
			return
		}
		f.catalogMu.Unlock()
		fn(f.catalogCtx)
	}
}

func (f *FeedForwarder) refreshMemberConnections(ctx context.Context, orgID, userID string) {
	users := []string{userID}
	if userID == "" {
		users = f.hub.MemberUsersOfOrg(orgID)
	}
	const maxConcurrentUsers = 8
	sem := make(chan struct{}, maxConcurrentUsers)
	var wg sync.WaitGroup
	for _, uid := range users {
		if uid == "" {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(uid string) {
			defer wg.Done()
			defer func() { <-sem }()
			if f.providers.MemberConnections != nil {
				pctx, cancel := context.WithTimeout(ctx, catalogProviderTimeout)
				if missing, conns, err := f.providers.MemberConnections(pctx, orgID, uid); err == nil {
					m := missing
					f.sendToUser(uid, ServerFrame{
						Type:                 "member_connections",
						RequiredMissingCount: &m,
						Connections:          conns,
					})
				}
				cancel()
			}
			// Integration or personal OAuth connection changes also affect Member App readiness badges.
			if f.providers.Apps != nil {
				pctx, cancel := context.WithTimeout(ctx, catalogProviderTimeout)
				if raw, err := f.providers.Apps(pctx, orgID, uid); err == nil {
					f.sendToUser(uid, ServerFrame{Type: "app_list", Apps: raw})
				}
				cancel()
			}
		}(uid)
	}
	wg.Wait()
}

func (f *FeedForwarder) refreshApps(ctx context.Context, orgID string) {
	for _, uid := range f.hub.MemberUsersOfOrg(orgID) {
		if uid == "" {
			continue
		}
		pctx, cancel := context.WithTimeout(ctx, catalogProviderTimeout)
		if raw, err := f.providers.Apps(pctx, orgID, uid); err == nil {
			f.sendToUser(uid, ServerFrame{Type: "app_list", Apps: raw})
		}
		cancel()
	}
}

func (f *FeedForwarder) adminTargetsForFrame(orgID, frameType string) []*LiveMember {
	var targets []*LiveMember
	for _, m := range f.hub.MembersOfOrg(orgID) {
		if m == nil || m.Sink == nil || !sinkAllows(m.Sink, frameType) {
			continue
		}
		if u := m.CurrentUser(); u != nil && u.Role != "admin" {
			continue
		}
		targets = append(targets, m)
	}
	return targets
}

func (f *FeedForwarder) refreshAdminIntegrations(ctx context.Context, orgID string) {
	targets := f.adminTargetsForFrame(orgID, "admin_integrations")
	if len(targets) == 0 {
		return
	}
	callerUserID := targets[0].UserID
	var (
		raw json.RawMessage
		err error
	)
	for attempt := 0; ; attempt++ {
		pctx, cancel := context.WithTimeout(ctx, catalogProviderTimeout)
		raw, err = f.providers.AdminIntegrations(pctx, orgID, callerUserID)
		cancel()
		if err == nil {
			break
		}
		if ctx.Err() != nil || attempt >= len(catalogProviderRetryDelays) {
			if ctx.Err() == nil {
				f.logger.Warn("ws admin_integrations refresh failed",
					"org_id", sanitizeLogField(orgID),
					"attempts", attempt+1,
					"err", err,
				)
			}
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(catalogProviderRetryDelays[attempt]):
		}
	}
	if len(raw) == 0 {
		raw = json.RawMessage("[]")
	}
	frame := ServerFrame{Type: "admin_integrations", Integrations: raw}
	for _, m := range f.adminTargetsForFrame(orgID, "admin_integrations") {
		m.Sink.Send(frame)
	}
}

func (f *FeedForwarder) refreshAdminCompliance(ctx context.Context, orgID string) {
	targets := f.adminTargetsForFrame(orgID, "admin_compliance")
	if len(targets) == 0 {
		return
	}
	callerUserID := targets[0].UserID
	var (
		raw json.RawMessage
		err error
	)
	for attempt := 0; ; attempt++ {
		pctx, cancel := context.WithTimeout(ctx, catalogProviderTimeout)
		raw, err = f.providers.AdminCompliance(pctx, orgID, callerUserID)
		cancel()
		if err == nil {
			break
		}
		if ctx.Err() != nil || attempt >= len(catalogProviderRetryDelays) {
			if ctx.Err() == nil {
				f.logger.Warn("ws admin_compliance refresh failed",
					"org_id", sanitizeLogField(orgID),
					"attempts", attempt+1,
					"err", err,
				)
			}
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(catalogProviderRetryDelays[attempt]):
		}
	}
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	frame := ServerFrame{Type: "admin_compliance", Compliance: raw}
	for _, m := range f.adminTargetsForFrame(orgID, "admin_compliance") {
		m.Sink.Send(frame)
	}
}

func (f *FeedForwarder) refreshAdminLLMConfig(ctx context.Context, orgID string) {
	targets := f.adminTargetsForFrame(orgID, "admin_llm_config")
	if len(targets) == 0 {
		return
	}
	callerUserID := targets[0].UserID
	var (
		providers json.RawMessage
		routes    json.RawMessage
		err       error
	)
	for attempt := 0; ; attempt++ {
		pctx, cancel := context.WithTimeout(ctx, catalogProviderTimeout)
		providers, routes, err = f.providers.AdminLLMConfig(pctx, orgID, callerUserID)
		cancel()
		if err == nil {
			break
		}
		if ctx.Err() != nil || attempt >= len(catalogProviderRetryDelays) {
			if ctx.Err() == nil {
				f.logger.Warn("ws admin_llm_config refresh failed",
					"org_id", sanitizeLogField(orgID),
					"attempts", attempt+1,
					"err", err,
				)
			}
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(catalogProviderRetryDelays[attempt]):
		}
	}
	if len(providers) == 0 {
		providers = json.RawMessage("[]")
	}
	if len(routes) == 0 {
		routes = json.RawMessage("[]")
	}
	frame := ServerFrame{Type: "admin_llm_config", Providers: providers, Routes: routes}
	for _, m := range f.adminTargetsForFrame(orgID, "admin_llm_config") {
		m.Sink.Send(frame)
	}
}

func (f *FeedForwarder) liveBuffers(ctx context.Context, chatID string) threads.LiveBuffers {
	if f.providers.LiveBuffersCtx != nil {
		return f.providers.LiveBuffersCtx(ctx, chatID)
	}
	if f.providers.LiveBuffers != nil {
		return f.providers.LiveBuffers(chatID)
	}
	return threads.LiveBuffers{}
}

// catalogProviderTimeout bounds any single workspace catalog provider during
// initial WebSocket hydration or role-change refresh so a slow external gateway
// or MCP probe cannot stall the connection indefinitely.
const catalogProviderTimeout = 5 * time.Second

// catalogProviderRetryDelays defines the bounded automatic retry schedule for
// catalog providers that fail or time out during WebSocket hydration.
var catalogProviderRetryDelays = []time.Duration{
	250 * time.Millisecond,
	500 * time.Millisecond,
	time.Second,
}

// PushWorkspaceSnapshot pushes workspace identity and all member-scoped catalogs
// to member's socket. Called asynchronously on the first WebSocket sync so slow
// catalog providers never block thread_state delivery. Failed providers are
// retried with bounded backoff while the socket context is active.
func (f *FeedForwarder) PushWorkspaceSnapshot(ctx context.Context, member *LiveMember, user *auth.User) {
	if member == nil || member.Sink == nil {
		return
	}
	if user != nil {
		member.SetUser(user)
	}
	for attempt := 0; ; attempt++ {
		f.pushWorkspaceAndCatalogsToMember(ctx, member, true)
		if ctx.Err() != nil || !member.hasPendingHydration() {
			return
		}
		if attempt >= len(catalogProviderRetryDelays) {
			return
		}
		timer := time.NewTimer(catalogProviderRetryDelays[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// SyncMember pushes the initial workspace snapshot (when not already pushed),
// updates any Activity subscriptions, and (when req.ChatID != "") authorizes the
// Thread, opens the `sync_begin`..`sync_done` bracket, and installs the chat view
// on member.Sink before capturing the snapshot so concurrent commits and live
// frames cannot fall into the gap between capture and SetView.
func (f *FeedForwarder) SyncMember(ctx context.Context, member *LiveMember, user *auth.User, req SyncRequest) error {
	return f.syncMember(ctx, member, user, req, true)
}

// syncMember implements SyncMember. hydrateWorkspace is false when the caller
// already scheduled workspace hydration asynchronously (the WebSocket sync loop).
func (f *FeedForwarder) syncMember(ctx context.Context, member *LiveMember, user *auth.User, req SyncRequest, hydrateWorkspace bool) error {
	if user == nil {
		user = member.CurrentUser()
	} else {
		member.SetUser(user)
	}

	// Hydrate workspace identity and member-scoped catalogs. Retry only
	// providers that failed or timed out on an earlier pass; successful
	// providers are not resent. Subsequent navigation receives live NATS pushes.
	if hydrateWorkspace && member.beginWorkspaceHydration() {
		defer member.endWorkspaceHydration()
		f.pushWorkspaceAndCatalogsToMember(ctx, member, true)
	}

	// Update Activity subscriptions and emit initial snapshots.
	member.Sink.SetActivityList(req.ActivityList)
	member.Sink.SetActivityChat(req.ActivityChatID)
	member.Sink.SetActivityRun(req.RunID)
	if req.ActivityList != nil && sinkAllows(member.Sink, "activity_list") {
		f.pushActivityListToSink(ctx, member, user, *req.ActivityList)
	}
	if req.ActivityChatID != "" && sinkAllows(member.Sink, "activity_conversation") {
		f.pushActivityConversationToSink(ctx, member, user, req.ActivityChatID)
	}
	if req.RunID != "" && sinkAllows(member.Sink, "activity_run") {
		f.pushActivityRunToSink(ctx, member, user, req.RunID)
	}

	// Update Channel view subscription and emit channel_state inside sync_begin..sync_done.
	if req.ChannelID == "" {
		member.Sink.SetChannelView("")
	} else if f.providers.ChannelState != nil && sinkAllows(member.Sink, "channel_state") && sinkAllows(member.Sink, "sync_begin") {
		if err := f.syncChannelToMember(ctx, member, req.ChannelID); err != nil && req.ChatID == "" {
			member.Sink.SetView("")
			return err
		}
	}

	if req.ChatID == "" || f.store == nil || !sinkAllows(member.Sink, "sync_begin") {
		member.Sink.SetView("")
		return nil
	}

	// Authorize access to the requested Thread FIRST so an unauthorized or missing
	// chat_id never installs a view or opens a sync bracket.
	chatRow, err := f.store.GetChat(ctx, member.OrgID, req.ChatID, user)
	if err != nil {
		member.Sink.SetView("")
		return err
	}

	// Open the sync bracket and install the authorized view BEFORE capturing the
	// snapshot so concurrent commits and live frames (chat_status, live_frame,
	// context_usage, chat_tree, subagent_tree, thread_state) reach this socket
	// and deferred frames flush in order immediately after sync_done.
	member.Sink.StartSync()
	member.Sink.SetView(req.ChatID)
	member.Sink.SendSync(ServerFrame{Type: "sync_begin", ChatID: req.ChatID})
	defer member.Sink.SendSync(ServerFrame{Type: "sync_done", ChatID: req.ChatID})

	// Push the addressed chat's own metadata row so deep-linked or reloaded chats
	// outside the bounded sidebar head still resolve authoritatively on the client.
	if chatRow != nil && chatRow.UserID == member.UserID && sinkAllows(member.Sink, "chat_row") {
		member.Sink.SendSync(ServerFrame{Type: "chat_row", Chat: chatRow})
	}

	bufs := f.liveBuffers(ctx, req.ChatID)
	compAvail := f.providers.CompactionOpen != nil && f.providers.CompactionOpen(ctx, req.ChatID)
	capture, err := f.store.CaptureThreadState(ctx, member.OrgID, req.ChatID, user, bufs, compAvail)
	if err != nil {
		member.Sink.SetView("")
		msg := "internal server error"
		var apiErr *threads.APIError
		if errors.As(err, &apiErr) && apiErr.Message != "" {
			msg = apiErr.Message
		}
		member.Sink.SendSync(ServerFrame{Type: "error", Message: msg})
		return err
	}
	if f.providers.Compacting != nil && f.providers.Compacting(ctx, req.ChatID) {
		capture.Compacting = true
	}

	if f.providers.SubagentTree != nil && sinkAllows(member.Sink, "subagent_tree") {
		if nodes, err := f.providers.SubagentTree(ctx, member.OrgID, req.ChatID); err == nil {
			if len(nodes) == 0 {
				nodes = json.RawMessage("[]")
			}
			member.Sink.SendSync(ServerFrame{Type: "subagent_tree", ChatID: req.ChatID, Nodes: nodes})
		}
	}
	if f.providers.ChatTree != nil && sinkAllows(member.Sink, "chat_tree") {
		viewerID := member.UserID
		if user != nil && user.ID != "" {
			viewerID = user.ID
		}
		if tree, err := f.providers.ChatTree(ctx, member.OrgID, req.ChatID, viewerID); err == nil && len(tree) > 0 && string(tree) != "null" {
			member.Sink.SendSync(ServerFrame{Type: "chat_tree", ChatID: req.ChatID, Tree: tree})
		}
	}
	if occ, err := f.store.GetContextOccupancy(ctx, member.OrgID, req.ChatID); err == nil && occ != nil {
		member.Sink.SendSync(ContextUsageFrame(req.ChatID, occ.Tokens, occ.ContextLimit, occ.SessionID, occ.Model))
	}
	member.Sink.SendSync(ThreadStateFrame(capture))
	return nil
}

// HandleRoleChange enforces immediate access revocation when a live WebSocket's
// role changes (for example, admin demotion) during session revalidation.
func (f *FeedForwarder) HandleRoleChange(ctx context.Context, member *LiveMember, prevUser, newUser *auth.User) {
	if member == nil || newUser == nil {
		return
	}
	// Refresh member's authorized Work execution profiles on any role / OIDC-role change.
	if f.providers.WorkProfiles != nil && sinkAllows(member.Sink, "profiles") {
		if raw, err := f.providers.WorkProfiles(ctx, member.OrgID, member.UserID); err == nil {
			if len(raw) == 0 {
				raw = json.RawMessage("[]")
			}
			member.Sink.Send(ServerFrame{Type: "profiles", Profiles: raw})
		}
	}
	// Refresh member's visible Spaces on any role change (admin promotion/demotion changes visibility & permissions).
	if f.providers.Spaces != nil && sinkAllows(member.Sink, "space_list") {
		if raw, err := f.providers.Spaces(ctx, member.OrgID, member.UserID); err == nil {
			member.Sink.Send(f.buildSpaceListFrame(ctx, member.OrgID, member.UserID, raw))
		}
	}
	// Refresh member's visible Channels on any role change.
	if f.providers.Channels != nil && sinkAllows(member.Sink, "channel_list") {
		if raw, err := f.providers.Channels(ctx, member.OrgID, member.UserID); err == nil {
			if len(raw) == 0 {
				raw = json.RawMessage("[]")
			}
			member.Sink.Send(ServerFrame{Type: "channel_list", Channels: raw})
		}
	}
	// Refresh Control Center admin execution profiles on admin promotion or demotion.
	if f.providers.AdminProfiles != nil && sinkAllows(member.Sink, "admin_profiles") {
		if newUser.Role == "admin" {
			if raw, err := f.providers.AdminProfiles(ctx, member.OrgID, member.UserID); err == nil {
				if len(raw) == 0 {
					raw = json.RawMessage("[]")
				}
				member.Sink.Send(ServerFrame{Type: "admin_profiles", Profiles: raw})
			}
		} else {
			member.Sink.Send(ServerFrame{Type: "admin_profiles", Profiles: json.RawMessage("[]")})
		}
	}
	// Refresh Control Center harness registry on admin promotion or demotion.
	if f.providers.Harnesses != nil && sinkAllows(member.Sink, "harnesses") {
		if newUser.Role == "admin" {
			if raw, err := f.providers.Harnesses(ctx, member.OrgID, member.UserID); err == nil {
				if len(raw) == 0 {
					raw = json.RawMessage("[]")
				}
				member.Sink.Send(ServerFrame{Type: "harnesses", Harnesses: raw})
			}
		} else {
			member.Sink.Send(ServerFrame{Type: "harnesses", Harnesses: json.RawMessage("[]")})
		}
	}
	// Refresh Control Center admin integrations registry on admin promotion or demotion.
	if f.providers.AdminIntegrations != nil && sinkAllows(member.Sink, "admin_integrations") {
		if newUser.Role == "admin" {
			pctx, cancel := context.WithTimeout(ctx, catalogProviderTimeout)
			raw, err := f.providers.AdminIntegrations(pctx, member.OrgID, member.UserID)
			cancel()
			if err == nil {
				if len(raw) == 0 {
					raw = json.RawMessage("[]")
				}
				member.Sink.Send(ServerFrame{Type: "admin_integrations", Integrations: raw})
			}
		} else {
			member.Sink.Send(ServerFrame{Type: "admin_integrations", Integrations: json.RawMessage("[]")})
		}
	}
	if f.providers.AdminCompliance != nil && sinkAllows(member.Sink, "admin_compliance") {
		if newUser.Role == "admin" {
			pctx, cancel := context.WithTimeout(ctx, catalogProviderTimeout)
			raw, err := f.providers.AdminCompliance(pctx, member.OrgID, member.UserID)
			cancel()
			if err == nil {
				if len(raw) == 0 {
					raw = json.RawMessage("{}")
				}
				member.Sink.Send(ServerFrame{Type: "admin_compliance", Compliance: raw})
			}
		} else {
			member.Sink.Send(ServerFrame{Type: "admin_compliance", Compliance: json.RawMessage("{}")})
		}
	}
	// Refresh Control Center admin LLM Gateway configuration on admin promotion or demotion.
	if f.providers.AdminLLMConfig != nil && sinkAllows(member.Sink, "admin_llm_config") {
		if newUser.Role == "admin" {
			pctx, cancel := context.WithTimeout(ctx, catalogProviderTimeout)
			providers, routes, err := f.providers.AdminLLMConfig(pctx, member.OrgID, member.UserID)
			cancel()
			if err == nil {
				if len(providers) == 0 {
					providers = json.RawMessage("[]")
				}
				if len(routes) == 0 {
					routes = json.RawMessage("[]")
				}
				member.Sink.Send(ServerFrame{Type: "admin_llm_config", Providers: providers, Routes: routes})
			}
		} else {
			member.Sink.Send(ServerFrame{Type: "admin_llm_config", Providers: json.RawMessage("[]"), Routes: json.RawMessage("[]")})
		}
	}
	// Refresh Control Center admin identity providers & SCIM tokens on admin promotion or demotion.
	if f.providers.AdminIdentity != nil && sinkAllows(member.Sink, "admin_identity") {
		if newUser.Role == "admin" {
			if providers, scimTokens, scimBaseURL, err := f.providers.AdminIdentity(ctx, member.OrgID, member.UserID); err == nil {
				if len(providers) == 0 {
					providers = json.RawMessage("[]")
				}
				if len(scimTokens) == 0 {
					scimTokens = json.RawMessage("[]")
				}
				member.Sink.Send(ServerFrame{Type: "admin_identity", Directory: f.directory(ctx, member.OrgID, member.UserID), Providers: providers, SCIMTokens: scimTokens, SCIMBaseURL: scimBaseURL})
			}
		} else {
			member.Sink.Send(ServerFrame{Type: "admin_identity", Providers: json.RawMessage("[]"), SCIMTokens: json.RawMessage("[]"), SCIMBaseURL: ""})
		}
	}
	wasAdmin := prevUser != nil && prevUser.Role == "admin"
	nowAdmin := newUser.Role == "admin"
	if !wasAdmin || nowAdmin {
		return
	}

	// Demoted admin can no longer watch an org-wide Activity list subscription.
	if q := member.Sink.ActivityListQuery(); q != nil {
		rawQuery, _ := json.Marshal(q)
		member.Sink.SetActivityList(nil)
		member.Sink.Send(ServerFrame{
			Type:  "activity_list_unavailable",
			Query: rawQuery,
		})
	}

	// Re-check watched Activity run; clear and notify if no longer permitted.
	if runID := member.Sink.ActivityRunID(); runID != "" {
		allowed := false
		if f.providers.ActivityRun != nil {
			if _, _, _, _, found, err := f.providers.ActivityRun(ctx, newUser, runID); err == nil && found {
				allowed = true
			}
		}
		if !allowed {
			member.Sink.SetActivityRun("")
			member.Sink.Send(ServerFrame{
				Type:  "activity_run_unavailable",
				RunID: runID,
			})
		}
	}

	// Re-check watched Activity conversation; clear and send null detail if no longer permitted.
	if actChatID := member.Sink.ActivityChatID(); actChatID != "" {
		allowed := false
		if f.providers.ActivityConversation != nil {
			if detail, err := f.providers.ActivityConversation(ctx, newUser, actChatID); err == nil && len(detail) > 0 && string(detail) != "null" {
				allowed = true
			}
		}
		if !allowed {
			member.Sink.SetActivityChat("")
			member.Sink.Send(ServerFrame{
				Type:          "activity_conversation",
				ChatID:        actChatID,
				hasNullDetail: true,
			})
		}
	}

	// Re-check open thread view; clear if demoted user no longer owns the thread.
	if viewChatID, ok := member.Sink.CurrentView(); ok && viewChatID != "" && f.store != nil {
		if _, err := f.store.GetChat(ctx, member.OrgID, viewChatID, newUser); err != nil {
			member.Sink.SetView("")
		}
	}
}

func (f *FeedForwarder) handleNotify(channel, payload string) {
	ctx := context.Background()
	switch channel {
	case "guild_thread_committed":
		chatID, turnID, step, eventType := parseThreadCommittedPayload(payload)
		if chatID != "" {
			if turnID != "" && step > 0 && (eventType == "assistant_message" || eventType == "tool_result") {
				f.hub.clearLiveBuffersForStep(chatID, turnID, step, eventType == "tool_result")
			} else {
				f.hub.clearLiveBuffers(chatID)
			}
			f.pushThreadStateUpdate(ctx, chatID)
			f.refreshActivityForChat(ctx, chatID, "")
		}
	case "guild_thread_events":
		chatID, orgID := parseChatNotifyPayload(payload)
		f.refreshActivityForChat(ctx, chatID, orgID)
	case "guild_turn_queue":
		chatID := strings.TrimSpace(payload)
		f.hub.notifyLiveCommit(chatID)
		f.pushThreadStateUpdate(ctx, chatID)
	case "guild_compaction":
		chatID := strings.TrimSpace(payload)
		f.pushThreadStateUpdate(ctx, chatID)
		f.pushContextUsageFromDB(ctx, chatID)
	case "guild_chat_approval":
		chatID := strings.TrimSpace(payload)
		f.pushThreadStateUpdate(ctx, chatID)
	case "guild_chat_status":
		var msg struct {
			OrgID         string `json:"org_id"`
			UserID        string `json:"user_id"`
			ChatID        string `json:"chat_id"`
			Generating    bool   `json:"generating"`
			SettledTurnID string `json:"settled_turn_id"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil && msg.ChatID != "" {
			if msg.SettledTurnID != "" {
				f.hub.clearLiveBuffersForTurn(msg.ChatID, msg.SettledTurnID)
			} else if !msg.Generating {
				f.hub.clearLiveBuffersIdle(msg.ChatID)
			} else {
				f.hub.notifyLiveCommit(msg.ChatID)
			}
			gen := msg.Generating
			statusFrame := ServerFrame{
				Type:       "chat_status",
				ChatID:     msg.ChatID,
				Generating: &gen,
			}
			var sidebarRow *threads.ChatRow
			if f.store != nil {
				sidebarRow, _ = f.store.GetSidebarChatRow(ctx, msg.OrgID, msg.UserID, msg.ChatID)
			}
			if sidebarRow != nil {
				f.sendToUser(msg.UserID, statusFrame)
				f.sendToUser(msg.UserID, ServerFrame{Type: "chat_row", Chat: sidebarRow})
			} else {
				for _, sink := range f.hub.MemberSinksOfUser(msg.UserID) {
					if sink.MatchesChat(msg.ChatID) {
						sink.Send(statusFrame)
					}
				}
			}
			// Fan out chat_status to all other authorized sockets currently viewing chatID
			// (e.g., non-admin teammates or org admins watching a shared internal/swarm thread).
			orgID := msg.OrgID
			if orgID == "" {
				orgID, _, _ = f.chatOwner(ctx, msg.ChatID)
			}
			if orgID != "" {
				for _, m := range f.hub.MembersOfOrg(orgID) {
					if m == nil || m.Sink == nil || m.UserID == msg.UserID || !m.Sink.MatchesChat(msg.ChatID) {
						continue
					}
					if f.memberCanViewChat(ctx, m, msg.ChatID) {
						m.Sink.Send(statusFrame)
					}
				}
			}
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
			f.sendChatViewFrame(ctx, msg.OrgID, msg.UserID, msg.ChatID, frame)
		}
	case "guild_workspace":
		var msg struct {
			OrgID  string   `json:"org_id"`
			UserID string   `json:"user_id"`
			Parts  []string `json:"parts"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil && msg.UserID != "" {
			parts := msg.Parts
			if len(parts) == 0 {
				parts = defaultWorkspaceParts
			}
			f.pushWorkspaceParts(ctx, msg.OrgID, msg.UserID, parts)
			for _, p := range parts {
				if p == "chats" || p == "member" {
					f.refreshActivityListsForOrg(ctx, msg.OrgID)
					if p == "member" && msg.OrgID != "" {
						if f.providers.Apps != nil {
							orgID := msg.OrgID
							f.enqueueCatalogRefresh("apps:"+orgID, func(pctx context.Context) {
								f.refreshApps(pctx, orgID)
							})
						}
						if f.providers.AdminCompliance != nil {
							orgID := msg.OrgID
							f.enqueueAdminCatalogRefresh("admin_compliance:"+orgID, func(pctx context.Context) {
								f.refreshAdminCompliance(pctx, orgID)
							})
						}
						if f.providers.Spaces != nil {
							for _, uid := range f.hub.MemberUsersOfOrg(msg.OrgID) {
								if raw, err := f.providers.Spaces(ctx, msg.OrgID, uid); err == nil {
									f.sendToUser(uid, f.buildSpaceListFrame(ctx, msg.OrgID, uid, raw))
								}
							}
						}
						if f.providers.Channels != nil {
							for _, uid := range f.hub.MemberUsersOfOrg(msg.OrgID) {
								if raw, err := f.providers.Channels(ctx, msg.OrgID, uid); err == nil {
									if len(raw) == 0 {
										raw = json.RawMessage("[]")
									}
									f.sendToUser(uid, ServerFrame{Type: "channel_list", Channels: raw})
								}
							}
						}
					}
					break
				}
			}
		}
	case "guild_projects":
		var msg struct {
			OrgID  string `json:"org_id"`
			UserID string `json:"user_id"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil {
			if msg.UserID != "" {
				f.pushWorkspaceParts(ctx, msg.OrgID, msg.UserID, []string{"projects"})
			} else if msg.OrgID != "" {
				for _, uid := range f.hub.MemberUsersOfOrg(msg.OrgID) {
					f.pushWorkspaceParts(ctx, msg.OrgID, uid, []string{"projects"})
				}
			}
		}
	case "guild_machines":
		var msg struct {
			OrgID  string `json:"org_id"`
			UserID string `json:"user_id"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil {
			if msg.UserID != "" {
				f.pushWorkspaceParts(ctx, msg.OrgID, msg.UserID, []string{"machines"})
			} else if msg.OrgID != "" {
				for _, uid := range f.hub.MemberUsersOfOrg(msg.OrgID) {
					f.pushWorkspaceParts(ctx, msg.OrgID, uid, []string{"machines"})
				}
			}
		}
	case "guild_machine_status":
		var msg struct {
			OrgID     string `json:"org_id"`
			UserID    string `json:"user_id"`
			MachineID string `json:"machine_id"`
			Online    bool   `json:"online"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil && msg.MachineID != "" {
			if msg.UserID != "" {
				f.pushMachineStatus(msg.UserID, msg.MachineID, msg.Online)
				if msg.OrgID != "" {
					f.pushWorkspaceParts(ctx, msg.OrgID, msg.UserID, []string{"machines"})
				}
			}
			if msg.OrgID != "" {
				f.broadcastWorkspaceSync(ctx, msg.OrgID, "team_executors", msg.MachineID)
			}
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
	case "guild_activity_list":
		orgID := parseOrgNotifyPayload(payload)
		f.refreshActivityListsForOrg(ctx, orgID)
	case "guild_activity_conversation":
		chatID, orgID := parseChatNotifyPayload(payload)
		f.refreshActivityForChat(ctx, chatID, orgID)
	case "guild_subagent_tree":
		chatID, orgID := parseChatNotifyPayload(payload)
		if chatID != "" {
			f.pushTreeForChatAndAncestors(ctx, chatID, orgID)
		}
	case "guild_subagent_runs":
		trimmed := strings.TrimSpace(payload)
		if crypto.IsUUID(trimmed) {
			f.pushTreeForChatsAndAncestors(ctx, "", trimmed)
		} else {
			var msg struct {
				OrgID        string `json:"org_id"`
				ParentChatID string `json:"parent_chat_id"`
				ChildChatID  string `json:"child_chat_id"`
				ChatID       string `json:"chat_id"`
			}
			if json.Unmarshal([]byte(trimmed), &msg) == nil {
				f.pushTreeForChatsAndAncestors(ctx, msg.OrgID, msg.ChildChatID, msg.ParentChatID, msg.ChatID)
			}
		}
	case "guild_agent_threads":
		trimmed := strings.TrimSpace(payload)
		if crypto.IsUUID(trimmed) {
			f.pushTreeForChatAndAncestors(ctx, trimmed, "")
		} else {
			var msg struct {
				OrgID   string `json:"org_id"`
				UserID  string `json:"user_id"`
				AgentID string `json:"agent_id"`
				ChatID  string `json:"chat_id"`
			}
			if json.Unmarshal([]byte(trimmed), &msg) == nil {
				if msg.ChatID != "" {
					f.pushTreeForChatAndAncestors(ctx, msg.ChatID, msg.OrgID)
				} else if msg.UserID != "" || msg.OrgID != "" {
					f.pushTreesForUserOpenChats(ctx, msg.OrgID, msg.UserID)
				}
			}
		}
	case "guild_chats":
		trimmed := strings.TrimSpace(payload)
		if crypto.IsUUID(trimmed) {
			f.pushTreeForChatAndAncestors(ctx, trimmed, "")
		} else {
			var msg struct {
				OrgID  string `json:"org_id"`
				UserID string `json:"user_id"`
				ChatID string `json:"chat_id"`
				Action string `json:"action"`
			}
			if json.Unmarshal([]byte(trimmed), &msg) == nil {
				if msg.Action == "deleted" && msg.UserID != "" && msg.ChatID != "" {
					f.sendToUser(msg.UserID, ServerFrame{Type: "chat_deleted", ChatID: msg.ChatID})
				} else if msg.Action == "updated" && msg.UserID != "" && msg.ChatID != "" && f.store != nil {
					if row, err := f.store.GetSidebarChatRow(ctx, msg.OrgID, msg.UserID, msg.ChatID); err == nil && row != nil {
						f.sendToUser(msg.UserID, ServerFrame{Type: "chat_row", Chat: row})
					}
				}
				if msg.ChatID != "" {
					f.pushTreeForChatAndAncestors(ctx, msg.ChatID, msg.OrgID)
				} else if msg.UserID != "" || msg.OrgID != "" {
					f.pushTreesForUserOpenChats(ctx, msg.OrgID, msg.UserID)
				}
			}
		}
	case "guild_apps":
		var msg struct {
			OrgID string `json:"org_id"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil && msg.OrgID != "" && f.providers.Apps != nil {
			orgID := msg.OrgID
			f.enqueueCatalogRefresh("apps:"+orgID, func(pctx context.Context) {
				f.refreshApps(pctx, orgID)
			})
		}
	case "guild_spaces":
		var msg struct {
			OrgID      string `json:"org_id"`
			SpaceID    string `json:"space_id"`
			DocumentID string `json:"document_id"`
			Kind       string `json:"kind"`
			Action     string `json:"action"`
			Status     string `json:"status"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil && msg.OrgID != "" &&
			(f.providers.Spaces != nil || f.providers.CanViewSpace != nil || f.providers.SpaceEventSnapshot != nil || f.providers.Projects != nil) {
			eventKind := normalizeSpaceEventKind(msg.Kind, msg.Action)
			for _, uid := range f.hub.MemberUsersOfOrg(msg.OrgID) {
				var spacesRaw json.RawMessage
				if f.providers.Spaces != nil {
					raw, err := f.providers.Spaces(ctx, msg.OrgID, uid)
					if err != nil {
						continue
					}
					frame := f.buildSpaceListFrame(ctx, msg.OrgID, uid, raw)
					spacesRaw = frame.Spaces
					f.sendToUser(uid, frame)
				}
				if f.providers.Projects != nil && eventKind != "settings_updated" {
					f.pushWorkspaceParts(ctx, msg.OrgID, uid, []string{"projects"})
				}
				if eventKind == "" {
					continue
				}
				shouldSendEvent := eventKind == "settings_updated" ||
					eventKind == "space_deleted" ||
					(msg.SpaceID != "" && spaceListContainsID(spacesRaw, msg.SpaceID))
				if !shouldSendEvent && msg.SpaceID != "" && f.providers.CanViewSpace != nil {
					if ok, err := f.providers.CanViewSpace(ctx, msg.OrgID, uid, msg.SpaceID); err == nil && ok {
						shouldSendEvent = true
					}
				}
				if shouldSendEvent {
					ev := ServerFrame{
						Type:       "space_event",
						SpaceID:    msg.SpaceID,
						Kind:       eventKind,
						DocumentID: msg.DocumentID,
						Status:     msg.Status,
					}
					if f.providers.SpaceEventSnapshot != nil {
						if snap, err := f.providers.SpaceEventSnapshot(ctx, msg.OrgID, uid, msg.SpaceID, msg.DocumentID, eventKind); err == nil {
							if len(snap.Space) > 0 && string(snap.Space) != "null" {
								ev.Space = snap.Space
							}
							if len(snap.Document) > 0 && string(snap.Document) != "null" {
								ev.Document = snap.Document
							}
							if len(snap.Version) > 0 && string(snap.Version) != "null" {
								ev.Version = snap.Version
							}
							if len(snap.Folders) > 0 && string(snap.Folders) != "null" {
								ev.Folders = snap.Folders
							}
							if len(snap.Documents) > 0 && string(snap.Documents) != "null" {
								ev.Documents = snap.Documents
							}
							if len(snap.Settings) > 0 && string(snap.Settings) != "null" {
								ev.Settings = snap.Settings
							}
							if snap.Markdown != nil {
								ev.Markdown = snap.Markdown
							}
						}
					}
					f.sendToUser(uid, ev)
				}
			}
		}
	case "guild_channels":
		var msg struct {
			OrgID     string `json:"org_id"`
			ChannelID string `json:"channel_id"`
			UserID    string `json:"user_id"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil && msg.OrgID != "" && f.providers.Channels != nil {
			users := f.hub.MemberUsersOfOrg(msg.OrgID)
			if msg.UserID != "" {
				users = []string{msg.UserID}
			}
			for _, uid := range users {
				if uid == "" {
					continue
				}
				if raw, err := f.providers.Channels(ctx, msg.OrgID, uid); err == nil {
					if len(raw) == 0 {
						raw = json.RawMessage("[]")
					}
					f.sendToUser(uid, ServerFrame{Type: "channel_list", Channels: raw})
				}
			}
		}
	case "guild_channel_messages":
		var msg struct {
			OrgID     string          `json:"org_id"`
			ChannelID string          `json:"channel_id"`
			Seq       int64           `json:"seq"`
			AfterSeq  int64           `json:"after_seq"`
			Messages  json.RawMessage `json:"messages"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil && msg.OrgID != "" && msg.ChannelID != "" {
			afterSeq := msg.AfterSeq
			if afterSeq <= 0 && msg.Seq > 0 {
				afterSeq = msg.Seq - 1
			}
			for _, m := range f.hub.MembersOfOrg(msg.OrgID) {
				if m == nil || m.Sink == nil || !m.Sink.MatchesChannel(msg.ChannelID) || !sinkAllows(m.Sink, "channel_messages") {
					continue
				}
				if f.providers.ChannelMessages != nil {
					if raw, err := f.providers.ChannelMessages(ctx, m.OrgID, m.UserID, msg.ChannelID, afterSeq); err == nil && len(raw) > 0 && string(raw) != "[]" && string(raw) != "null" {
						m.Sink.Send(ServerFrame{
							Type:      "channel_messages",
							ChannelID: msg.ChannelID,
							Messages:  raw,
						})
					}
				} else if len(msg.Messages) > 0 && string(msg.Messages) != "null" {
					m.Sink.Send(ServerFrame{
						Type:      "channel_messages",
						ChannelID: msg.ChannelID,
						Messages:  msg.Messages,
					})
				}
			}
			if f.providers.Channels != nil {
				for _, uid := range f.hub.MemberUsersOfOrg(msg.OrgID) {
					if uid == "" {
						continue
					}
					if raw, err := f.providers.Channels(ctx, msg.OrgID, uid); err == nil {
						if len(raw) == 0 {
							raw = json.RawMessage("[]")
						}
						f.sendToUser(uid, ServerFrame{Type: "channel_list", Channels: raw})
					}
				}
			}
		}
	case "guild_channel_tasks":
		var msg struct {
			OrgID     string `json:"org_id"`
			ChannelID string `json:"channel_id"`
			ProjectID string `json:"project_id"`
			TaskID    string `json:"task_id"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil && msg.OrgID != "" && f.providers.ChannelTasks != nil {
			members := f.hub.MembersOfOrg(msg.OrgID)
			if msg.ChannelID != "" {
				chTasksByUser := make(map[string]json.RawMessage)
				for _, m := range members {
					if m == nil || m.Sink == nil || !m.Sink.MatchesChannel(msg.ChannelID) || !sinkAllows(m.Sink, "channel_tasks") {
						continue
					}
					raw, cached := chTasksByUser[m.UserID]
					if !cached {
						var err error
						raw, err = f.providers.ChannelTasks(ctx, m.OrgID, m.UserID, msg.ChannelID)
						if err != nil {
							chTasksByUser[m.UserID] = nil
							continue
						}
						if len(raw) == 0 || string(raw) == "null" {
							raw = json.RawMessage("[]")
						}
						chTasksByUser[m.UserID] = raw
					}
					if raw == nil {
						continue
					}
					m.Sink.Send(ServerFrame{
						Type:      "channel_tasks",
						ChannelID: msg.ChannelID,
						Tasks:     raw,
					})
				}
			}
			allTasksByUser := make(map[string]json.RawMessage)
			for _, m := range members {
				if m == nil || m.Sink == nil || !sinkAllows(m.Sink, "channel_tasks") {
					continue
				}
				raw, cached := allTasksByUser[m.UserID]
				if !cached {
					var err error
					raw, err = f.providers.ChannelTasks(ctx, m.OrgID, m.UserID, "")
					if err != nil {
						allTasksByUser[m.UserID] = nil
						continue
					}
					if len(raw) == 0 || string(raw) == "null" {
						raw = json.RawMessage("[]")
					}
					allTasksByUser[m.UserID] = raw
				}
				if raw == nil {
					continue
				}
				m.Sink.Send(ServerFrame{
					Type:  "channel_tasks",
					Tasks: raw,
				})
			}
			if msg.TaskID != "" && f.providers.TaskDetail != nil {
				detailByUser := make(map[string]json.RawMessage)
				for _, m := range members {
					if m == nil || m.Sink == nil || !sinkAllows(m.Sink, "workspace_sync") {
						continue
					}
					raw, cached := detailByUser[m.UserID]
					if !cached {
						isAdmin := false
						if u := m.CurrentUser(); u != nil && u.Role == "admin" {
							isAdmin = true
						}
						snap, allowed, err := f.providers.TaskDetail(ctx, m.OrgID, m.UserID, isAdmin, msg.TaskID)
						if err != nil {
							f.logger.Warn("task detail snapshot failed", "task_id", msg.TaskID, "err", err)
						}
						if err != nil || !allowed || len(snap) == 0 {
							detailByUser[m.UserID] = nil
							continue
						}
						raw = snap
						detailByUser[m.UserID] = raw
					}
					if raw == nil {
						continue
					}
					m.Sink.Send(ServerFrame{
						Type:     "workspace_sync",
						Resource: "task_detail",
						EntityID: msg.TaskID,
						Data:     raw,
					})
				}
			}
		}
	case "guild_channel_mentions":
		var msg struct {
			OrgID   string   `json:"org_id"`
			UserID  string   `json:"user_id"`
			UserIDs []string `json:"user_ids"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil && msg.OrgID != "" && f.providers.ChannelMentions != nil {
			seen := make(map[string]struct{})
			var targets []string
			addTarget := func(uid string) {
				uid = strings.TrimSpace(uid)
				if uid == "" {
					return
				}
				if _, dup := seen[uid]; dup {
					return
				}
				seen[uid] = struct{}{}
				targets = append(targets, uid)
			}
			addTarget(msg.UserID)
			for _, uid := range msg.UserIDs {
				addTarget(uid)
			}
			if len(targets) == 0 {
				targets = f.hub.MemberUsersOfOrg(msg.OrgID)
			}
			for _, uid := range targets {
				if len(f.hub.MemberSinksOfUser(uid)) == 0 {
					continue
				}
				if raw, err := f.providers.ChannelMentions(ctx, msg.OrgID, uid); err == nil {
					if len(raw) == 0 || string(raw) == "null" {
						raw = json.RawMessage("[]")
					}
					f.sendToUser(uid, ServerFrame{Type: "channel_mentions", Mentions: raw})
				}
			}
		}
	case "guild_workspace_sync":
		var msg struct {
			OrgID    string `json:"org_id"`
			Resource string `json:"resource"`
			EntityID string `json:"entity_id"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil && msg.OrgID != "" {
			switch msg.Resource {
			case "boards", "swarms", "swarm_instances", "team_executors", "profile_memory", "board_statuses":
				f.broadcastWorkspaceSync(ctx, msg.OrgID, msg.Resource, msg.EntityID)
			}
		}
	case "guild_member_connections":
		var msg struct {
			OrgID  string `json:"org_id"`
			UserID string `json:"user_id"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil && msg.OrgID != "" {
			key := "member_connections:" + msg.OrgID
			if msg.UserID != "" {
				key += ":" + msg.UserID
			}
			orgID, userID := msg.OrgID, msg.UserID
			f.enqueueCatalogRefresh(key, func(pctx context.Context) {
				f.refreshMemberConnections(pctx, orgID, userID)
			})
			if f.providers.AdminCompliance != nil {
				f.enqueueAdminCatalogRefresh("admin_compliance:"+orgID, func(pctx context.Context) {
					f.refreshAdminCompliance(pctx, orgID)
				})
			}
		}
	case "guild_mcp_server_clients":
		var msg struct {
			OrgID  string `json:"org_id"`
			UserID string `json:"user_id"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil && msg.OrgID != "" && msg.UserID != "" && f.providers.MCPServerClients != nil {
			raw, err := f.providers.MCPServerClients(ctx, msg.OrgID, msg.UserID)
			if err != nil {
				f.logger.Warn("push mcp server clients failed", "org_id", msg.OrgID, "user_id", sanitizeLogField(msg.UserID), "err", err)
			} else {
				if len(raw) == 0 {
					raw = json.RawMessage("[]")
				}
				f.sendToUser(msg.UserID, ServerFrame{Type: "mcp_server_clients", MCPClients: raw})
			}
		}
	case "guild_execution_profiles":
		orgID := parseOrgNotifyPayload(payload)
		if orgID != "" && f.providers.WorkProfiles != nil {
			for _, uid := range f.hub.MemberUsersOfOrg(orgID) {
				if raw, err := f.providers.WorkProfiles(ctx, orgID, uid); err == nil {
					if len(raw) == 0 {
						raw = json.RawMessage("[]")
					}
					f.sendToUser(uid, ServerFrame{Type: "profiles", Profiles: raw})
				}
			}
		}
		if orgID != "" && f.providers.AdminProfiles != nil {
			for _, m := range f.hub.MembersOfOrg(orgID) {
				if m == nil || m.Sink == nil || !sinkAllows(m.Sink, "admin_profiles") {
					continue
				}
				if raw, err := f.providers.AdminProfiles(ctx, m.OrgID, m.UserID); err == nil {
					if len(raw) == 0 {
						raw = json.RawMessage("[]")
					}
					m.Sink.Send(ServerFrame{Type: "admin_profiles", Profiles: raw})
				}
			}
		}
	case "guild_harnesses":
		orgID := parseOrgNotifyPayload(payload)
		if orgID == "" {
			break
		}
		if f.providers.Harnesses != nil {
			for _, m := range f.hub.MembersOfOrg(orgID) {
				if m == nil || m.Sink == nil || !sinkAllows(m.Sink, "harnesses") {
					continue
				}
				if raw, err := f.providers.Harnesses(ctx, m.OrgID, m.UserID); err == nil {
					if len(raw) == 0 {
						raw = json.RawMessage("[]")
					}
					m.Sink.Send(ServerFrame{Type: "harnesses", Harnesses: raw})
				}
			}
		}
	case "guild_admin_integrations":
		orgID := parseOrgNotifyPayload(payload)
		if orgID != "" && f.providers.AdminIntegrations != nil {
			f.enqueueAdminCatalogRefresh("admin_integrations:"+orgID, func(pctx context.Context) {
				f.refreshAdminIntegrations(pctx, orgID)
			})
		}
		if orgID != "" && f.providers.AdminCompliance != nil {
			f.enqueueAdminCatalogRefresh("admin_compliance:"+orgID, func(pctx context.Context) {
				f.refreshAdminCompliance(pctx, orgID)
			})
		}
	case "guild_admin_compliance":
		orgID := parseOrgNotifyPayload(payload)
		if orgID != "" && f.providers.AdminCompliance != nil {
			f.enqueueAdminCatalogRefresh("admin_compliance:"+orgID, func(pctx context.Context) {
				f.refreshAdminCompliance(pctx, orgID)
			})
		}
	case "guild_admin_llm_config":
		orgID := parseOrgNotifyPayload(payload)
		if orgID != "" && f.providers.AdminLLMConfig != nil {
			f.enqueueAdminCatalogRefresh("admin_llm_config:"+orgID, func(pctx context.Context) {
				f.refreshAdminLLMConfig(pctx, orgID)
			})
		}
	case "guild_admin_identity":
		orgID := parseOrgNotifyPayload(payload)
		if orgID != "" {
			f.PushAdminIdentity(ctx, orgID)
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
		if json.Unmarshal([]byte(payload), &msg) == nil && msg.RunID != "" {
			f.handleAgentRunNotify(ctx, msg.OrgID, msg.UserID, msg.RunID)
		}
	case "guild_routines", "guild_agent_routines":
		var msg struct {
			OrgID   string `json:"org_id"`
			UserID  string `json:"user_id"`
			AgentID string `json:"agent_id"`
		}
		if json.Unmarshal([]byte(payload), &msg) == nil {
			users := []string{msg.UserID}
			if msg.UserID == "" && msg.OrgID != "" {
				users = f.hub.MemberUsersOfOrg(msg.OrgID)
			}
			for _, uid := range users {
				if uid == "" {
					continue
				}
				if f.providers.MemberRoutines != nil {
					if raw, err := f.providers.MemberRoutines(ctx, msg.OrgID, uid); err == nil {
						f.sendToUser(uid, ServerFrame{Type: "routine_list", Routines: raw})
					}
				}
				if msg.AgentID != "" && f.providers.Routines != nil {
					if raw, err := f.providers.Routines(ctx, msg.OrgID, uid, msg.AgentID); err == nil {
						f.sendToUser(uid, ServerFrame{Type: "agent_routines", AgentID: msg.AgentID, Routines: raw})
					}
				}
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

func (f *FeedForwarder) handleAgentRunNotify(ctx context.Context, orgID, userID, runID string) {
	var convChatIDs map[string]struct{}

	if f.providers.ActivityRun != nil {
		for _, m := range f.hub.MembersOfOrg(orgID) {
			u := m.CurrentUser()
			runRaw, steps, counts, chatID, found, err := f.providers.ActivityRun(ctx, u, runID)
			if err != nil {
				continue
			}
			watchingRun := m.Sink.ActivityRunID() == runID
			if !found {
				if watchingRun {
					m.Sink.Send(ServerFrame{Type: "activity_run_unavailable", RunID: runID})
				}
				continue
			}
			if chatID != "" {
				if convChatIDs == nil {
					convChatIDs = make(map[string]struct{})
				}
				convChatIDs[chatID] = struct{}{}
			}
			if userID == "" || m.UserID == userID || u.Role == "admin" {
				m.Sink.Send(ServerFrame{Type: "agent_run", Run: runRaw})
			}
			if watchingRun {
				m.Sink.SetActivityRunChat(chatID)
				m.Sink.Send(ServerFrame{
					Type:   "activity_run",
					Run:    runRaw,
					Steps:  steps,
					Counts: counts,
				})
			} else if m.Sink.ActivityListQuery() != nil || m.Sink.Surface() == "control" {
				m.Sink.Send(ServerFrame{
					Type:   "activity_run",
					Run:    runRaw,
					Counts: counts,
				})
			}
		}
	} else if f.providers.AgentRunByID != nil {
		if raw, err := f.providers.AgentRunByID(ctx, orgID, runID); err == nil && len(raw) > 0 {
			frame := ServerFrame{Type: "agent_run", Run: raw}
			if userID != "" {
				f.sendToUser(userID, frame)
			} else {
				for _, uid := range f.hub.MemberUsersOfOrg(orgID) {
					f.sendToUser(uid, frame)
				}
			}
		}
	}

	for cid := range convChatIDs {
		f.refreshActivityConversationWatchers(ctx, cid)
		f.pushTreeForChatAndAncestors(ctx, cid, orgID)
	}
	f.refreshActivityListsForOrg(ctx, orgID)
}

func (f *FeedForwarder) pushActivityListToSink(ctx context.Context, member *LiveMember, user *auth.User, query ActivityListQuery) {
	rawQuery, _ := json.Marshal(query)
	if f.providers.ActivityList == nil {
		member.Sink.Send(ServerFrame{Type: "activity_list_unavailable", Query: rawQuery})
		return
	}
	convs, total, err := f.providers.ActivityList(ctx, user, query)
	if err != nil {
		member.Sink.Send(ServerFrame{Type: "activity_list_unavailable", Query: rawQuery})
		return
	}
	if len(convs) == 0 {
		convs = json.RawMessage("[]")
	}
	t := total
	member.Sink.Send(ServerFrame{
		Type:          "activity_list",
		Query:         rawQuery,
		Conversations: convs,
		Total:         &t,
	})
}

func (f *FeedForwarder) pushActivityConversationToSink(ctx context.Context, member *LiveMember, user *auth.User, chatID string) {
	if f.providers.ActivityConversation == nil {
		member.Sink.Send(ServerFrame{
			Type:          "activity_conversation",
			ChatID:        chatID,
			hasNullDetail: true,
		})
		return
	}
	detail, err := f.providers.ActivityConversation(ctx, user, chatID)
	if err != nil || len(detail) == 0 || string(detail) == "null" {
		member.Sink.Send(ServerFrame{
			Type:          "activity_conversation",
			ChatID:        chatID,
			hasNullDetail: true,
		})
		return
	}
	member.Sink.Send(ServerFrame{
		Type:   "activity_conversation",
		ChatID: chatID,
		Detail: detail,
	})
}

func (f *FeedForwarder) pushActivityRunToSink(ctx context.Context, member *LiveMember, user *auth.User, runID string) {
	if f.providers.ActivityRun == nil {
		member.Sink.Send(ServerFrame{Type: "activity_run_unavailable", RunID: runID})
		return
	}
	runRaw, steps, counts, chatID, found, err := f.providers.ActivityRun(ctx, user, runID)
	if err != nil || !found || len(runRaw) == 0 {
		member.Sink.SetActivityRunChat("")
		member.Sink.Send(ServerFrame{Type: "activity_run_unavailable", RunID: runID})
		return
	}
	member.Sink.SetActivityRunChat(chatID)
	member.Sink.Send(ServerFrame{
		Type:   "activity_run",
		Run:    runRaw,
		Steps:  steps,
		Counts: counts,
	})
}

func (f *FeedForwarder) refreshActivityListsForOrg(ctx context.Context, orgID string) {
	for _, m := range f.hub.MembersOfOrg(orgID) {
		if q := m.Sink.ActivityListQuery(); q != nil {
			f.pushActivityListToSink(ctx, m, m.CurrentUser(), *q)
		}
	}
}

func (f *FeedForwarder) refreshActivityConversationWatchers(ctx context.Context, chatID string) {
	if chatID == "" {
		return
	}
	for _, m := range f.hub.MembersOfOrg("") {
		if m.Sink.ActivityChatID() == chatID {
			f.pushActivityConversationToSink(ctx, m, m.CurrentUser(), chatID)
		}
		if m.Sink.ActivityRunChatID() == chatID {
			if runID := m.Sink.ActivityRunID(); runID != "" {
				f.pushActivityRunToSink(ctx, m, m.CurrentUser(), runID)
			}
		}
	}
}

func (f *FeedForwarder) refreshActivityForChat(ctx context.Context, chatID, orgID string) {
	if chatID != "" {
		f.refreshActivityConversationWatchers(ctx, chatID)
		if orgID == "" && f.store != nil {
			if sess, err := f.store.GetSessionByChatID(ctx, chatID); err == nil && sess != nil {
				orgID = sess.OrgID
			}
		}
	}
	f.refreshActivityListsForOrg(ctx, orgID)
}

func parseThreadCommittedPayload(payload string) (chatID, turnID string, step int, eventType string) {
	trimmed := strings.TrimSpace(payload)
	if trimmed == "" {
		return "", "", 0, ""
	}
	if strings.HasPrefix(trimmed, "{") {
		var msg struct {
			ChatID    string `json:"chat_id"`
			TurnID    string `json:"turn_id"`
			Step      int    `json:"step"`
			EventType string `json:"event_type"`
		}
		if json.Unmarshal([]byte(trimmed), &msg) == nil {
			return strings.TrimSpace(msg.ChatID), strings.TrimSpace(msg.TurnID), msg.Step, strings.TrimSpace(msg.EventType)
		}
		return "", "", 0, ""
	}
	return trimmed, "", 0, ""
}

func parseChatNotifyPayload(payload string) (chatID, orgID string) {
	trimmed := strings.TrimSpace(payload)
	if trimmed == "" {
		return "", ""
	}
	if crypto.IsUUID(trimmed) {
		return trimmed, ""
	}
	var msg struct {
		ChatID string `json:"chat_id"`
		OrgID  string `json:"org_id"`
	}
	if json.Unmarshal([]byte(trimmed), &msg) == nil {
		return strings.TrimSpace(msg.ChatID), strings.TrimSpace(msg.OrgID)
	}
	return "", ""
}

func parseOrgNotifyPayload(payload string) string {
	trimmed := strings.TrimSpace(payload)
	if trimmed == "" {
		return ""
	}
	if crypto.IsUUID(trimmed) {
		return trimmed
	}
	var msg struct {
		OrgID string `json:"org_id"`
	}
	if json.Unmarshal([]byte(trimmed), &msg) == nil {
		return strings.TrimSpace(msg.OrgID)
	}
	return ""
}

// PushThreadState captures and broadcasts an authoritative thread_state snapshot
// to all authorized sockets currently viewing chatID.
func (f *FeedForwarder) PushThreadState(ctx context.Context, chatID string) {
	if f.store == nil || chatID == "" {
		return
	}
	sess, err := f.store.GetSessionByChatID(ctx, chatID)
	if err != nil || sess == nil {
		return
	}
	if !f.hasChatViewers(ctx, sess.OrgID, sess.UserID, chatID) {
		return
	}
	bufs := f.liveBuffers(ctx, chatID)
	compAvail := f.providers.CompactionOpen != nil && f.providers.CompactionOpen(ctx, chatID)
	capture, err := f.store.CaptureThreadState(ctx, sess.OrgID, chatID, nil, bufs, compAvail)
	if err != nil {
		return
	}
	if f.providers.Compacting != nil && f.providers.Compacting(ctx, chatID) {
		capture.Compacting = true
	}
	f.hub.BroadcastLiveFrame(sess.OrgID, sess.UserID, chatID, ThreadStateFrame(capture))
}

func (f *FeedForwarder) hasChatViewers(ctx context.Context, orgID, ownerUserID, chatID string) bool {
	for _, m := range f.hub.MembersOfOrg(orgID) {
		if m == nil || m.Sink == nil || !m.Sink.MatchesChat(chatID) {
			continue
		}
		if f.hub != nil && f.hub.CanViewChat != nil {
			if f.hub.CanViewChat(ctx, m.OrgID, m.UserID, m.CurrentRole(), chatID) {
				return true
			}
			continue
		}
		if m.UserID == ownerUserID || m.CurrentRole() == "admin" {
			return true
		}
		if f.memberCanViewChat(ctx, m, chatID) {
			return true
		}
	}
	return false
}

func (f *FeedForwarder) pushThreadStateUpdate(ctx context.Context, chatID string) {
	if f.store == nil || chatID == "" {
		return
	}
	sess, err := f.store.GetSessionByChatID(ctx, chatID)
	if err != nil || sess == nil {
		return
	}
	if f.hasChatViewers(ctx, sess.OrgID, sess.UserID, chatID) {
		bufs := f.liveBuffers(ctx, chatID)
		compAvail := f.providers.CompactionOpen != nil && f.providers.CompactionOpen(ctx, chatID)
		if capture, err := f.store.CaptureThreadState(ctx, sess.OrgID, chatID, nil, bufs, compAvail); err == nil {
			if f.providers.Compacting != nil && f.providers.Compacting(ctx, chatID) {
				capture.Compacting = true
			}
			f.hub.BroadcastLiveFrame(sess.OrgID, sess.UserID, chatID, ThreadStateFrame(capture))
		}
	}
	if len(f.hub.MemberSinksOfUser(sess.UserID)) > 0 {
		f.pushChatRow(ctx, sess.OrgID, sess.UserID, chatID)
	}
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
	f.sendChatViewFrame(ctx, sess.OrgID, sess.UserID, chatID, frame)
}

func (f *FeedForwarder) sendChatViewFrame(ctx context.Context, orgID, ownerUserID, chatID string, frame ServerFrame) {
	sent := make(map[*SocketSink]struct{})
	if ownerUserID != "" {
		for _, sink := range f.hub.MemberSinksOfUser(ownerUserID) {
			if sink.MatchesChat(chatID) {
				sink.Send(frame)
				sent[sink] = struct{}{}
			}
		}
	}
	if orgID == "" {
		orgID, _, _ = f.chatOwner(ctx, chatID)
	}
	if orgID == "" {
		return
	}
	for _, m := range f.hub.MembersOfOrg(orgID) {
		if m == nil || m.Sink == nil || !m.Sink.MatchesChat(chatID) {
			continue
		}
		if _, already := sent[m.Sink]; already {
			continue
		}
		if f.memberCanViewChat(ctx, m, chatID) {
			m.Sink.Send(frame)
			sent[m.Sink] = struct{}{}
		}
	}
}

func (f *FeedForwarder) broadcastWorkspaceSync(ctx context.Context, orgID, resource, entityID string) {
	if orgID == "" || resource == "" {
		return
	}
	members := f.hub.MembersOfOrg(orgID)
	if len(members) == 0 {
		return
	}
	pctx, cancel := context.WithTimeout(ctx, catalogProviderTimeout)
	defer cancel()

	switch resource {
	case "boards":
		if f.providers.Boards == nil {
			return
		}
		raw, err := f.providers.Boards(pctx, orgID)
		if err != nil {
			f.logger.Warn("workspace_sync boards snapshot failed", "org_id", orgID, "err", err)
			return
		}
		if len(raw) == 0 {
			raw = json.RawMessage("[]")
		}
		frame := ServerFrame{Type: "workspace_sync", Resource: "boards", EntityID: entityID, Data: raw}
		for _, m := range members {
			if m == nil || m.Sink == nil || !sinkAllows(m.Sink, "workspace_sync") {
				continue
			}
			m.Sink.Send(frame)
		}

	case "swarms":
		for _, m := range members {
			if m == nil || m.Sink == nil || !sinkAllows(m.Sink, "workspace_sync") {
				continue
			}
			if f.providers.Swarms != nil {
				raw, err := f.providers.Swarms(pctx, orgID, m.UserID)
				if err != nil {
					f.logger.Warn("swarm snapshot failed", "err", err)
				} else {
					if len(raw) == 0 {
						raw = json.RawMessage("[]")
					}
					m.Sink.Send(ServerFrame{Type: "workspace_sync", Resource: "swarms", Data: raw})
				}
			}
			if f.providers.SwarmInstances != nil {
				raw, err := f.providers.SwarmInstances(pctx, orgID, m.UserID)
				if err != nil {
					f.logger.Warn("swarm instances snapshot failed", "err", err)
				} else {
					if len(raw) == 0 {
						raw = json.RawMessage("[]")
					}
					m.Sink.Send(ServerFrame{Type: "workspace_sync", Resource: "swarm_instances", Data: raw})
				}
			}
		}
	case "swarm_instances":
		if f.providers.SwarmInstances == nil {
			return
		}
		for _, m := range members {
			if m == nil || m.Sink == nil || !sinkAllows(m.Sink, "workspace_sync") {
				continue
			}
			raw, err := f.providers.SwarmInstances(pctx, orgID, m.UserID)
			if err != nil {
				f.logger.Warn("swarm instances snapshot failed", "err", err)
				continue
			}
			if len(raw) == 0 {
				raw = json.RawMessage("[]")
			}
			m.Sink.Send(ServerFrame{Type: "workspace_sync", Resource: "swarm_instances", Data: raw})
		}
	case "team_executors":
		if f.providers.TeamExecutors == nil {
			return
		}
		var adminTargets []*LiveMember
		for _, m := range members {
			if m == nil || m.Sink == nil || !sinkAllows(m.Sink, "workspace_sync") {
				continue
			}
			if u := m.CurrentUser(); u != nil && u.Role == "admin" {
				adminTargets = append(adminTargets, m)
			}
		}
		if len(adminTargets) == 0 {
			return
		}
		raw, err := f.providers.TeamExecutors(pctx, orgID)
		if err != nil {
			f.logger.Warn("workspace_sync team_executors snapshot failed", "org_id", orgID, "err", err)
			return
		}
		if len(raw) == 0 {
			raw = json.RawMessage("[]")
		}
		frame := ServerFrame{Type: "workspace_sync", Resource: "team_executors", EntityID: entityID, Data: raw}
		for _, m := range adminTargets {
			m.Sink.Send(frame)
		}

	case "profile_memory":
		if f.providers.ProfileMemory == nil || entityID == "" {
			return
		}
		for _, m := range members {
			if m == nil || m.Sink == nil || !sinkAllows(m.Sink, "workspace_sync") {
				continue
			}
			role := "member"
			if u := m.CurrentUser(); u != nil && u.Role != "" {
				role = u.Role
			}
			raw, allowed, err := f.providers.ProfileMemory(pctx, orgID, m.UserID, role, entityID)
			if err != nil || !allowed || len(raw) == 0 {
				continue
			}
			m.Sink.Send(ServerFrame{
				Type:     "workspace_sync",
				Resource: "profile_memory",
				EntityID: entityID,
				Data:     raw,
			})
		}

	case "board_statuses":
		if f.providers.BoardStatuses == nil || entityID == "" {
			return
		}
		byUser := make(map[string]json.RawMessage)
		for _, m := range members {
			if m == nil || m.Sink == nil || !sinkAllows(m.Sink, "workspace_sync") {
				continue
			}
			raw, cached := byUser[m.UserID]
			if !cached {
				isAdmin := false
				if u := m.CurrentUser(); u != nil && u.Role == "admin" {
					isAdmin = true
				}
				snap, allowed, err := f.providers.BoardStatuses(pctx, orgID, m.UserID, isAdmin, entityID)
				if err != nil || !allowed {
					byUser[m.UserID] = nil
					continue
				}
				if len(snap) == 0 || string(snap) == "null" {
					snap = json.RawMessage("[]")
				}
				raw = snap
				byUser[m.UserID] = raw
			}
			if raw == nil {
				continue
			}
			m.Sink.Send(ServerFrame{
				Type:     "workspace_sync",
				Resource: "board_statuses",
				EntityID: entityID,
				Data:     raw,
			})
		}
	}
}

func (f *FeedForwarder) pushChatRow(ctx context.Context, orgID, userID, chatID string) {
	if f.store == nil {
		return
	}
	row, err := f.store.GetSidebarChatRow(ctx, orgID, userID, chatID)
	if err != nil || row == nil {
		return
	}
	f.sendToUser(userID, ServerFrame{Type: "chat_row", Chat: row})
}

func boolPtrIfTrue(v bool) *bool {
	if !v {
		return nil
	}
	t := true
	return &t
}

func (f *FeedForwarder) pushWorkspaceParts(ctx context.Context, orgID, userID string, parts []string) {
	hasProjectsPart := false
	chatsChanged := false
	for _, p := range parts {
		if p == "projects" {
			hasProjectsPart = true
		}
		if p == "chats" || p == "archived" {
			chatsChanged = true
		}
	}
	if chatsChanged && !hasProjectsPart && f.providers.Projects != nil {
		parts = append(append([]string(nil), parts...), "projects")
	}
	for _, p := range parts {
		switch p {
		case "chats":
			if f.store != nil {
				if snap, err := f.store.ListSidebarChats(ctx, orgID, userID, threads.SidebarUngroupedInitialLimit, threads.SidebarProjectInitialLimit); err == nil {
					f.sendToUser(userID, ServerFrame{
						Type:           "thread_list",
						Chats:          snap.Chats,
						HasMore:        boolPtrIfTrue(snap.HasMore),
						ProjectHasMore: snap.ProjectHasMore,
					})
				} else {
					f.logger.Warn("push workspace chats failed", "org_id", orgID, "user_id", sanitizeLogField(userID), "err", err)
				}
			}
		case "archived":
			if f.store != nil {
				if page, err := f.store.ListChatsPage(ctx, orgID, userID, threads.ListChatsOptions{Archived: true, Limit: threads.SidebarArchivedInitialLimit}); err == nil {
					f.sendToUser(userID, ServerFrame{
						Type:    "archived_thread_list",
						Chats:   page.Chats,
						HasMore: boolPtrIfTrue(page.HasMore),
					})
				} else {
					f.logger.Warn("push workspace archived chats failed", "org_id", orgID, "user_id", sanitizeLogField(userID), "err", err)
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
			if f.providers.WorkProfiles != nil && orgID != "" {
				if raw, err := f.providers.WorkProfiles(ctx, orgID, userID); err == nil {
					if len(raw) == 0 {
						raw = json.RawMessage("[]")
					}
					f.sendToUser(userID, ServerFrame{Type: "profiles", Profiles: raw})
				}
			}
		case "identity":
			for _, sink := range f.hub.MemberSinksOfUser(userID) {
				f.pushWorkspaceIdentityToSink(ctx, orgID, sink)
			}
		}
	}
}

func (f *FeedForwarder) pushWorkspaceIdentityToSink(ctx context.Context, orgID string, sink *SocketSink) error {
	if f.providers.OrgIdentity == nil {
		return nil
	}
	id, err := f.providers.OrgIdentity(ctx, orgID)
	if err != nil {
		return err
	}
	if id == nil {
		return nil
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
	return nil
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

func sinkAllows(sink *SocketSink, frameType string) bool {
	if sink == nil {
		return false
	}
	s := sink.Surface()
	if s == "" {
		return true
	}
	allowed := surfaceFrames[s]
	return allowed == nil || allowed[frameType]
}

func (f *FeedForwarder) pushWorkspaceAndCatalogsToMember(ctx context.Context, member *LiveMember, skipHydrated bool) {
	if member == nil || member.Sink == nil {
		return
	}
	sink := member.Sink
	orgID := member.OrgID
	userID := member.UserID

	var wg sync.WaitGroup
	run := func(name string, fn func(pctx context.Context) error) {
		if skipHydrated && member.providerHydrated(name) {
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			pctx, cancel := context.WithTimeout(ctx, catalogProviderTimeout)
			defer cancel()
			err := fn(pctx)
			member.markProviderHydrated(name, err == nil)
			if err != nil && ctx.Err() == nil {
				f.logger.Warn("ws catalog snapshot provider failed",
					"provider", name,
					"conn_id", member.ConnID,
					"user_id", sanitizeLogField(userID),
					"err", err,
				)
			}
		}()
	}

	if sinkAllows(sink, "workspace_identity") {
		run("workspace_identity", func(pctx context.Context) error {
			return f.pushWorkspaceIdentityToSink(pctx, orgID, sink)
		})
	}
	if f.store != nil {
		if sinkAllows(sink, "thread_list") {
			run("thread_list", func(pctx context.Context) error {
				snap, err := f.store.ListSidebarChats(pctx, orgID, userID, threads.SidebarUngroupedInitialLimit, threads.SidebarProjectInitialLimit)
				if err != nil {
					return err
				}
				sink.Send(ServerFrame{
					Type:           "thread_list",
					Chats:          snap.Chats,
					HasMore:        boolPtrIfTrue(snap.HasMore),
					ProjectHasMore: snap.ProjectHasMore,
				})
				return nil
			})
		}
		if sinkAllows(sink, "archived_thread_list") {
			run("archived_thread_list", func(pctx context.Context) error {
				page, err := f.store.ListChatsPage(pctx, orgID, userID, threads.ListChatsOptions{Archived: true, Limit: threads.SidebarArchivedInitialLimit})
				if err != nil {
					return err
				}
				sink.Send(ServerFrame{
					Type:    "archived_thread_list",
					Chats:   page.Chats,
					HasMore: boolPtrIfTrue(page.HasMore),
				})
				return nil
			})
		}
	}
	if f.providers.MemberProfile != nil && sinkAllows(sink, "member_profile") {
		run("member_profile", func(pctx context.Context) error {
			raw, err := f.providers.MemberProfile(pctx, userID)
			if err != nil {
				return err
			}
			if len(raw) > 0 {
				sink.Send(ServerFrame{Type: "member_profile", User: raw})
			}
			return nil
		})
	}
	if f.providers.Projects != nil && sinkAllows(sink, "project_list") {
		run("project_list", func(pctx context.Context) error {
			active, arch, err := f.providers.Projects(pctx, orgID, userID)
			if err != nil {
				return err
			}
			sink.Send(ServerFrame{Type: "project_list", Projects: active, ArchivedProjects: arch})
			return nil
		})
	}
	if f.providers.Machines != nil && sinkAllows(sink, "machine_list") {
		run("machine_list", func(pctx context.Context) error {
			raw, err := f.providers.Machines(pctx, orgID, userID)
			if err != nil {
				return err
			}
			sink.Send(ServerFrame{Type: "machine_list", Machines: raw})
			return nil
		})
	}
	if f.providers.Apps != nil && sinkAllows(sink, "app_list") {
		run("app_list", func(pctx context.Context) error {
			raw, err := f.providers.Apps(pctx, orgID, userID)
			if err != nil {
				return err
			}
			sink.Send(ServerFrame{Type: "app_list", Apps: raw})
			return nil
		})
	}
	if f.providers.Spaces != nil && sinkAllows(sink, "space_list") {
		run("space_list", func(pctx context.Context) error {
			raw, err := f.providers.Spaces(pctx, orgID, userID)
			if err != nil {
				return err
			}
			sink.Send(f.buildSpaceListFrame(pctx, orgID, userID, raw))
			return nil
		})
	}
	if f.providers.Channels != nil && sinkAllows(sink, "channel_list") {
		run("channel_list", func(pctx context.Context) error {
			raw, err := f.providers.Channels(pctx, orgID, userID)
			if err != nil {
				return err
			}
			if len(raw) == 0 {
				raw = json.RawMessage("[]")
			}
			sink.Send(ServerFrame{Type: "channel_list", Channels: raw})
			return nil
		})
	}
	if f.providers.ChannelTasks != nil && sinkAllows(sink, "channel_tasks") {
		run("channel_tasks", func(pctx context.Context) error {
			raw, err := f.providers.ChannelTasks(pctx, orgID, userID, "")
			if err != nil {
				return err
			}
			if len(raw) == 0 || string(raw) == "null" {
				raw = json.RawMessage("[]")
			}
			sink.Send(ServerFrame{Type: "channel_tasks", ChannelID: "", Tasks: raw})
			return nil
		})
	}
	if f.providers.ChannelMentions != nil && sinkAllows(sink, "channel_mentions") {
		run("channel_mentions", func(pctx context.Context) error {
			raw, err := f.providers.ChannelMentions(pctx, orgID, userID)
			if err != nil {
				return err
			}
			if len(raw) == 0 || string(raw) == "null" {
				raw = json.RawMessage("[]")
			}
			sink.Send(ServerFrame{Type: "channel_mentions", Mentions: raw})
			return nil
		})
	}
	if f.providers.MemberConnections != nil && sinkAllows(sink, "member_connections") {
		run("member_connections", func(pctx context.Context) error {
			missing, conns, err := f.providers.MemberConnections(pctx, orgID, userID)
			if err != nil {
				return err
			}
			m := missing
			sink.Send(ServerFrame{
				Type:                 "member_connections",
				RequiredMissingCount: &m,
				Connections:          conns,
			})
			return nil
		})
	}
	if f.providers.MCPServerClients != nil && sinkAllows(sink, "mcp_server_clients") {
		run("mcp_server_clients", func(pctx context.Context) error {
			raw, err := f.providers.MCPServerClients(pctx, orgID, userID)
			if err != nil {
				return err
			}
			if len(raw) == 0 {
				raw = json.RawMessage("[]")
			}
			sink.Send(ServerFrame{Type: "mcp_server_clients", MCPClients: raw})
			return nil
		})
	}
	if f.providers.WorkProfiles != nil && sinkAllows(sink, "profiles") {
		run("profiles", func(pctx context.Context) error {
			raw, err := f.providers.WorkProfiles(pctx, orgID, userID)
			if err != nil {
				return err
			}
			if len(raw) == 0 {
				raw = json.RawMessage("[]")
			}
			sink.Send(ServerFrame{Type: "profiles", Profiles: raw})
			return nil
		})
	}
	if sinkAllows(sink, "workspace_sync") {
		if f.providers.Boards != nil {
			run("workspace_sync_boards", func(pctx context.Context) error {
				raw, err := f.providers.Boards(pctx, orgID)
				if err != nil {
					return err
				}
				if len(raw) == 0 {
					raw = json.RawMessage("[]")
				}
				sink.Send(ServerFrame{Type: "workspace_sync", Resource: "boards", Data: raw})
				return nil
			})
		}
		if f.providers.Swarms != nil {
			run("workspace_sync_swarms", func(pctx context.Context) error {
				raw, err := f.providers.Swarms(pctx, orgID, userID)
				if err != nil {
					return err
				}
				if len(raw) == 0 {
					raw = json.RawMessage("[]")
				}
				sink.Send(ServerFrame{Type: "workspace_sync", Resource: "swarms", Data: raw})
				return nil
			})
		}
		if f.providers.SwarmInstances != nil {
			run("workspace_sync_swarm_instances", func(pctx context.Context) error {
				raw, err := f.providers.SwarmInstances(pctx, orgID, userID)
				if err != nil {
					return err
				}
				if len(raw) == 0 {
					raw = json.RawMessage("[]")
				}
				sink.Send(ServerFrame{Type: "workspace_sync", Resource: "swarm_instances", Data: raw})
				return nil
			})
		}
		if f.providers.TeamExecutors != nil {
			if u := member.CurrentUser(); u != nil && u.Role == "admin" {
				run("workspace_sync_team_executors", func(pctx context.Context) error {
					raw, err := f.providers.TeamExecutors(pctx, orgID)
					if err != nil {
						return err
					}
					if len(raw) == 0 {
						raw = json.RawMessage("[]")
					}
					sink.Send(ServerFrame{Type: "workspace_sync", Resource: "team_executors", Data: raw})
					return nil
				})
			}
		}
	}
	if f.providers.AdminProfiles != nil && sinkAllows(sink, "admin_profiles") {
		run("admin_profiles", func(pctx context.Context) error {
			raw, err := f.providers.AdminProfiles(pctx, orgID, userID)
			if err != nil {
				return err
			}
			if len(raw) == 0 {
				raw = json.RawMessage("[]")
			}
			sink.Send(ServerFrame{Type: "admin_profiles", Profiles: raw})
			return nil
		})
	}
	if f.providers.Harnesses != nil && sinkAllows(sink, "harnesses") {
		run("harnesses", func(pctx context.Context) error {
			raw, err := f.providers.Harnesses(pctx, orgID, userID)
			if err != nil {
				return err
			}
			if len(raw) == 0 {
				raw = json.RawMessage("[]")
			}
			sink.Send(ServerFrame{Type: "harnesses", Harnesses: raw})
			return nil
		})
	}
	if f.providers.AdminIntegrations != nil && sinkAllows(sink, "admin_integrations") {
		run("admin_integrations", func(pctx context.Context) error {
			raw, err := f.providers.AdminIntegrations(pctx, orgID, userID)
			if err != nil {
				return err
			}
			if len(raw) == 0 {
				raw = json.RawMessage("[]")
			}
			sink.Send(ServerFrame{Type: "admin_integrations", Integrations: raw})
			return nil
		})
	}
	if f.providers.AdminCompliance != nil && sinkAllows(sink, "admin_compliance") {
		run("admin_compliance", func(pctx context.Context) error {
			raw, err := f.providers.AdminCompliance(pctx, orgID, userID)
			if err != nil {
				return err
			}
			if len(raw) == 0 {
				raw = json.RawMessage("{}")
			}
			sink.Send(ServerFrame{Type: "admin_compliance", Compliance: raw})
			return nil
		})
	}
	if f.providers.AdminLLMConfig != nil && sinkAllows(sink, "admin_llm_config") {
		run("admin_llm_config", func(pctx context.Context) error {
			providers, routes, err := f.providers.AdminLLMConfig(pctx, orgID, userID)
			if err != nil {
				return err
			}
			if len(providers) == 0 {
				providers = json.RawMessage("[]")
			}
			if len(routes) == 0 {
				routes = json.RawMessage("[]")
			}
			sink.Send(ServerFrame{Type: "admin_llm_config", Providers: providers, Routes: routes})
			return nil
		})
	}
	if f.providers.AdminIdentity != nil && sinkAllows(sink, "admin_identity") {
		run("admin_identity", func(pctx context.Context) error {
			providers, scimTokens, scimBaseURL, err := f.providers.AdminIdentity(pctx, orgID, userID)
			if err != nil {
				return err
			}
			if len(providers) == 0 {
				providers = json.RawMessage("[]")
			}
			if len(scimTokens) == 0 {
				scimTokens = json.RawMessage("[]")
			}
			sink.Send(ServerFrame{Type: "admin_identity", Directory: f.directory(pctx, orgID, userID), Providers: providers, SCIMTokens: scimTokens, SCIMBaseURL: scimBaseURL})
			return nil
		})
	}
	if f.providers.Agents != nil && sinkAllows(sink, "agent_list") {
		run("agent_list", func(pctx context.Context) error {
			raw, err := f.providers.Agents(pctx, orgID, userID)
			if err != nil {
				return err
			}
			sink.Send(ServerFrame{Type: "agent_list", Agents: raw})
			return nil
		})
	}
	if f.providers.MemberRoutines != nil && sinkAllows(sink, "routine_list") {
		run("routine_list", func(pctx context.Context) error {
			raw, err := f.providers.MemberRoutines(pctx, orgID, userID)
			if err != nil {
				return err
			}
			sink.Send(ServerFrame{Type: "routine_list", Routines: raw})
			return nil
		})
	}
	if f.providers.Skills != nil && sinkAllows(sink, "skill_catalog") {
		run("skill_catalog", func(pctx context.Context) error {
			items, installs, err := f.providers.Skills(pctx, orgID, userID)
			if err != nil {
				return err
			}
			sink.Send(ServerFrame{Type: "skill_catalog", Items: items, Installs: installs})
			return nil
		})
	}

	wg.Wait()
}

func (f *FeedForwarder) chatOwner(ctx context.Context, chatID string) (orgID, userID string, ok bool) {
	if chatID == "" {
		return "", "", false
	}
	if f.store != nil {
		if sess, err := f.store.GetSessionByChatID(ctx, chatID); err == nil && sess != nil {
			return sess.OrgID, sess.UserID, true
		}
	}
	if f.hub != nil && f.hub.ChatOwnerLookup != nil {
		return f.hub.ChatOwnerLookup(ctx, chatID)
	}
	return "", "", false
}

func (f *FeedForwarder) memberCanViewChat(ctx context.Context, member *LiveMember, chatID string) bool {
	if member == nil || chatID == "" {
		return false
	}
	if f.hub != nil && f.hub.CanViewChat != nil {
		return f.hub.CanViewChat(ctx, member.OrgID, member.UserID, member.CurrentRole(), chatID)
	}
	if f.store != nil {
		if u := member.CurrentUser(); u != nil {
			_, err := f.store.GetChat(ctx, member.OrgID, chatID, u)
			return err == nil
		}
	}
	orgID, ownerUserID, ok := f.chatOwner(ctx, chatID)
	if !ok || orgID != member.OrgID {
		return false
	}
	return member.UserID == ownerUserID || member.CurrentRole() == "admin"
}

func (f *FeedForwarder) pushTreeForChat(ctx context.Context, chatID string) {
	if chatID == "" || (f.providers.SubagentTree == nil && f.providers.ChatTree == nil) {
		return
	}
	orgID, ownerUserID, ok := f.chatOwner(ctx, chatID)
	if !ok || orgID == "" {
		return
	}
	var targets []*LiveMember
	for _, m := range f.hub.MembersOfOrg(orgID) {
		if !sinkAllows(m.Sink, "subagent_tree") && !sinkAllows(m.Sink, "chat_tree") {
			continue
		}
		if m.UserID == ownerUserID {
			targets = append(targets, m)
			continue
		}
		if m.Sink.MatchesChat(chatID) && (m.CurrentRole() == "admin" || f.memberCanViewChat(ctx, m, chatID)) {
			targets = append(targets, m)
		}
	}
	if len(targets) == 0 {
		return
	}
	if f.providers.SubagentTree != nil {
		if nodes, err := f.providers.SubagentTree(ctx, orgID, chatID); err == nil {
			if len(nodes) == 0 {
				nodes = json.RawMessage("[]")
			}
			frame := ServerFrame{Type: "subagent_tree", ChatID: chatID, Nodes: nodes}
			for _, m := range targets {
				if sinkAllows(m.Sink, "subagent_tree") {
					m.Sink.Send(frame)
				}
			}
		}
	}
	if f.providers.ChatTree != nil {
		treeByViewer := make(map[string]json.RawMessage, 2)
		for _, m := range targets {
			if !sinkAllows(m.Sink, "chat_tree") {
				continue
			}
			viewerID := m.UserID
			if u := m.CurrentUser(); u != nil && u.ID != "" {
				viewerID = u.ID
			}
			tree, cached := treeByViewer[viewerID]
			if !cached {
				t, err := f.providers.ChatTree(ctx, orgID, chatID, viewerID)
				if err != nil {
					treeByViewer[viewerID] = nil
					continue
				}
				tree = t
				treeByViewer[viewerID] = tree
			}
			if len(tree) > 0 && string(tree) != "null" {
				m.Sink.Send(ServerFrame{Type: "chat_tree", ChatID: chatID, Tree: tree})
			}
		}
	}
}

func (f *FeedForwarder) pushTreeForChatAndAncestors(ctx context.Context, chatID, orgID string) {
	f.pushTreeForChatsAndAncestors(ctx, orgID, chatID)
}

func (f *FeedForwarder) pushTreeForChatsAndAncestors(ctx context.Context, orgID string, seedChatIDs ...string) {
	if f.providers.SubagentTree == nil && f.providers.ChatTree == nil {
		return
	}
	seen := make(map[string]struct{}, 4)
	chatIDs := make([]string, 0, 4)
	seeds := make([]string, 0, len(seedChatIDs))
	add := func(cid string) bool {
		cid = strings.TrimSpace(cid)
		if cid == "" {
			return false
		}
		if _, exists := seen[cid]; exists {
			return false
		}
		seen[cid] = struct{}{}
		chatIDs = append(chatIDs, cid)
		return true
	}
	for _, cid := range seedChatIDs {
		if add(cid) {
			seeds = append(seeds, strings.TrimSpace(cid))
		}
	}
	if len(seeds) == 0 {
		return
	}
	if orgID == "" {
		for _, cid := range seeds {
			if oid, _, ok := f.chatOwner(ctx, cid); ok && oid != "" {
				orgID = oid
				break
			}
		}
	}
	if f.providers.TreeAffectedChats != nil {
		for _, seed := range seeds {
			if affected, err := f.providers.TreeAffectedChats(ctx, orgID, seed); err == nil {
				for _, cid := range affected {
					add(cid)
				}
			}
		}
	}
	for _, cid := range chatIDs {
		f.pushTreeForChat(ctx, cid)
	}
}

func (f *FeedForwarder) pushTreesForUserOpenChats(ctx context.Context, orgID, userID string) {
	if f.providers.SubagentTree == nil && f.providers.ChatTree == nil {
		return
	}
	var members []*LiveMember
	if userID != "" {
		members = f.hub.MembersOfUser(userID)
	} else {
		members = f.hub.MembersOfOrg(orgID)
	}
	seen := make(map[string]struct{})
	for _, m := range members {
		if orgID != "" && m.OrgID != orgID {
			continue
		}
		if cid, ok := m.Sink.CurrentView(); ok && cid != "" {
			if _, dup := seen[cid]; !dup {
				seen[cid] = struct{}{}
				f.pushTreeForChatAndAncestors(ctx, cid, m.OrgID)
			}
		}
	}
}

// HandleReconnect republishes workspace state, catalogs, Activity subscriptions,
// and open Thread views (including tree projections and context usage) to every
// connected Member socket after PostgreSQL LISTEN reconnects.
func (f *FeedForwarder) HandleReconnect() {
	f.handleReconnect()
}

func (f *FeedForwarder) handleReconnect() {
	f.hub.notifyLiveReconnect()
	ctx := context.Background()
	members := f.hub.MembersOfOrg("")
	for _, m := range members {
		u := m.CurrentUser()

		// Republish workspace identity, member profile, sidebar lists, and domain catalogs,
		// respecting per-member scoping and Work vs Control surface allowlists.
		f.pushWorkspaceAndCatalogsToMember(ctx, m, false)

		// Refresh active Activity subscriptions with per-member authorization.
		if q := m.Sink.ActivityListQuery(); q != nil && sinkAllows(m.Sink, "activity_list") {
			f.pushActivityListToSink(ctx, m, u, *q)
		}
		if actChatID := m.Sink.ActivityChatID(); actChatID != "" && sinkAllows(m.Sink, "activity_conversation") {
			f.pushActivityConversationToSink(ctx, m, u, actChatID)
		}
		if runID := m.Sink.ActivityRunID(); runID != "" && sinkAllows(m.Sink, "activity_run") {
			f.pushActivityRunToSink(ctx, m, u, runID)
		}

		// Refresh open Channel view on reconnect.
		if chID := m.Sink.CurrentChannelView(); chID != "" && f.providers.ChannelState != nil && sinkAllows(m.Sink, "channel_state") {
			ch, msgs, hasMore, err := f.providers.ChannelState(ctx, m.OrgID, m.UserID, chID)
			if err != nil {
				m.Sink.SetChannelView("")
			} else {
				if len(msgs) == 0 {
					msgs = json.RawMessage("[]")
				}
				m.Sink.Send(ServerFrame{
					Type:     "channel_state",
					Channel:  ch,
					Messages: msgs,
					HasMore:  BoolPtr(hasMore),
				})
				if f.providers.ChannelTasks != nil && sinkAllows(m.Sink, "channel_tasks") {
					if raw, err := f.providers.ChannelTasks(ctx, m.OrgID, m.UserID, chID); err == nil {
						if len(raw) == 0 || string(raw) == "null" {
							raw = json.RawMessage("[]")
						}
						m.Sink.Send(ServerFrame{
							Type:      "channel_tasks",
							ChannelID: chID,
							Tasks:     raw,
						})
					}
				}
			}
		}

		// Refresh open Thread view (thread_state, context_usage, subagent_tree, chat_tree)
		// only after verifying the member is still authorized to read the Thread.
		cid, ok := m.Sink.CurrentView()
		if !ok || cid == "" {
			continue
		}
		if !sinkAllows(m.Sink, "thread_state") && !sinkAllows(m.Sink, "chat_tree") && !sinkAllows(m.Sink, "subagent_tree") && !sinkAllows(m.Sink, "context_usage") {
			continue
		}
		if f.store != nil {
			bufs := f.liveBuffers(ctx, cid)
			compAvail := f.providers.CompactionOpen != nil && f.providers.CompactionOpen(ctx, cid)
			capture, err := f.store.CaptureThreadState(ctx, m.OrgID, cid, u, bufs, compAvail)
			if err != nil {
				m.Sink.SetView("")
				continue
			}
			if f.providers.Compacting != nil && f.providers.Compacting(ctx, cid) {
				capture.Compacting = true
			}
			if sinkAllows(m.Sink, "thread_state") {
				m.Sink.Send(ThreadStateFrame(capture))
			}
			if sinkAllows(m.Sink, "context_usage") {
				if occ, err := f.store.GetContextOccupancy(ctx, m.OrgID, cid); err == nil && occ != nil {
					m.Sink.Send(ContextUsageFrame(cid, occ.Tokens, occ.ContextLimit, occ.SessionID, occ.Model))
				}
			}
		} else if !f.memberCanViewChat(ctx, m, cid) {
			m.Sink.SetView("")
			continue
		}
		if f.providers.SubagentTree != nil && sinkAllows(m.Sink, "subagent_tree") {
			if nodes, err := f.providers.SubagentTree(ctx, m.OrgID, cid); err == nil {
				if len(nodes) == 0 {
					nodes = json.RawMessage("[]")
				}
				m.Sink.Send(ServerFrame{Type: "subagent_tree", ChatID: cid, Nodes: nodes})
			}
		}
		if f.providers.ChatTree != nil && sinkAllows(m.Sink, "chat_tree") {
			viewerID := m.UserID
			if u != nil && u.ID != "" {
				viewerID = u.ID
			}
			if tree, err := f.providers.ChatTree(ctx, m.OrgID, cid, viewerID); err == nil && len(tree) > 0 && string(tree) != "null" {
				m.Sink.Send(ServerFrame{Type: "chat_tree", ChatID: cid, Tree: tree})
			}
		}
	}
}

func (f *FeedForwarder) directory(ctx context.Context, org, user string) json.RawMessage {
	if f.providers.NativeDirectory == nil {
		return nil
	}
	return f.providers.NativeDirectory(ctx, org, user)
}

// PushAdminIdentity broadcasts the authoritative admin_identity snapshot to all
// eligible Control Center sockets in orgID.
func (f *FeedForwarder) PushAdminIdentity(ctx context.Context, orgID string) {
	if f == nil || orgID == "" || f.hub == nil || f.providers.AdminIdentity == nil {
		return
	}
	for _, m := range f.hub.MembersOfOrg(orgID) {
		if m == nil || m.Sink == nil || !sinkAllows(m.Sink, "admin_identity") {
			continue
		}
		if providers, scimTokens, scimBaseURL, err := f.providers.AdminIdentity(ctx, m.OrgID, m.UserID); err == nil {
			if len(providers) == 0 {
				providers = json.RawMessage("[]")
			}
			if len(scimTokens) == 0 {
				scimTokens = json.RawMessage("[]")
			}
			m.Sink.Send(ServerFrame{
				Type: "admin_identity", Directory: f.directory(ctx, m.OrgID, m.UserID),
				Providers:   providers,
				SCIMTokens:  scimTokens,
				SCIMBaseURL: scimBaseURL,
			})
		}
	}
}

func (f *FeedForwarder) buildSpaceListFrame(ctx context.Context, orgID, userID string, raw json.RawMessage) ServerFrame {
	if len(raw) == 0 {
		raw = json.RawMessage("[]")
	}
	frame := ServerFrame{Type: "space_list", Spaces: raw}
	if f.providers.DeletedSpaces != nil {
		if deletedRaw, err := f.providers.DeletedSpaces(ctx, orgID, userID); err == nil {
			if len(deletedRaw) == 0 {
				deletedRaw = json.RawMessage("[]")
			}
			frame.DeletedSpaces = deletedRaw
		}
	}
	if f.providers.CanCreateSpace != nil {
		if canCreate, err := f.providers.CanCreateSpace(ctx, orgID, userID); err == nil {
			frame.CanCreate = BoolPtr(canCreate)
		}
	}
	return frame
}

func normalizeSpaceEventKind(kind, action string) string {
	switch strings.TrimSpace(kind) {
	case "document_updated", "document_deleted", "folder_updated", "settings_updated", "space_deleted", "space_updated":
		return strings.TrimSpace(kind)
	}
	switch strings.TrimSpace(action) {
	case "document_created", "document_version_created", "document_updated", "document_status", "document_ready", "document_restored":
		return "document_updated"
	case "document_deleted":
		return "document_deleted"
	case "folder_created", "folder_updated", "folder_deleted", "tree_reordered":
		return "folder_updated"
	case "space_deleted":
		return "space_deleted"
	case "space_updated", "space_created", "space_restored", "access_updated":
		return "space_updated"
	case "settings_updated", "reindex_progress":
		return "settings_updated"
	default:
		return ""
	}
}

func spaceListContainsID(raw json.RawMessage, spaceID string) bool {
	if spaceID == "" || len(raw) == 0 {
		return false
	}
	var rows []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		return false
	}
	for _, r := range rows {
		if r.ID == spaceID {
			return true
		}
	}
	return false
}
