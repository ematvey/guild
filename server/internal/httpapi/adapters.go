package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/internal/analytics"
	"guild.dev/server/internal/apps"
	"guild.dev/server/internal/auth"
	"guild.dev/server/internal/config"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/hub"
	"guild.dev/server/internal/kagent"
	"guild.dev/server/internal/machines"
	"guild.dev/server/internal/mcptools"
	"guild.dev/server/internal/org"
	"guild.dev/server/internal/projects"
	"guild.dev/server/internal/routines"
	"guild.dev/server/internal/skills"
	"guild.dev/server/internal/threads"
)

// hubMachineAdapter bridges hub.LiveHub into machines.MachineSocketSender and machines.MachineHub.
type hubMachineAdapter struct {
	liveHub *hub.LiveHub

	mu         sync.RWMutex
	dispatcher *machines.Dispatcher
}

func (a *hubMachineAdapter) setDispatcher(d *machines.Dispatcher) {
	a.mu.Lock()
	a.dispatcher = d
	a.mu.Unlock()
}

func (a *hubMachineAdapter) getDispatcher() *machines.Dispatcher {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.dispatcher
}

func (a *hubMachineAdapter) IsMachineOnline(machineID string) bool {
	return a.liveHub != nil && a.liveHub.MachineOnline(machineID)
}

func (a *hubMachineAdapter) DisplaceMachine(machineID string) {
	if a.liveHub != nil {
		_ = a.liveHub.DisplaceMachine(machineID)
	}
}

func (a *hubMachineAdapter) SendToMachine(ctx context.Context, machineID string, frame machines.MachineOutboundFrame) error {
	if a.liveHub == nil {
		return machines.ErrMachineOffline
	}
	switch frame.Type {
	case "tool_dispatch":
		argsJSON := "{}"
		if frame.Args != nil {
			b, err := json.Marshal(frame.Args)
			if err != nil {
				return fmt.Errorf("marshal tool args: %w", err)
			}
			argsJSON = string(b)
		}
		chatID := frame.ChatID
		if !crypto.IsUUID(chatID) {
			chatID = crypto.UUIDv7()
		}
		if _, ok := a.liveHub.SendToolDispatch(machineID, frame.OrgID, chatID, frame.RequestID, frame.Tool, argsJSON, frame.Workdir); !ok {
			return machines.ErrMachineOffline
		}
		return nil
	case "machine_request":
		if !a.liveHub.MachineOnline(machineID) {
			return machines.ErrMachineOffline
		}
		timeout := time.Duration(frame.TimeoutMs) * time.Millisecond
		if timeout <= 0 {
			timeout = 10 * time.Second
		}
		go func() {
			raw, err := a.liveHub.MachineRequest(ctx, machineID, frame.OrgID, frame.Op, frame.Payload, timeout)
			disp := a.getDispatcher()
			if disp == nil {
				return
			}
			if err != nil {
				errStr := err.Error()
				if errors.Is(err, hub.ErrMachineOffline) {
					errStr = machines.ErrMachineOffline.Error()
				}
				disp.Resolve(machines.MachineInboundResult{
					RequestID: frame.RequestID,
					OK:        false,
					IsError:   true,
					Error:     errStr,
				})
				return
			}
			disp.Resolve(machines.MachineInboundResult{
				RequestID: frame.RequestID,
				OK:        true,
				Value:     raw,
			})
		}()
		return nil
	default:
		return fmt.Errorf("unsupported machine outbound frame type: %s", frame.Type)
	}
}

// sessionRevokerAdapter revokes a Member's login session hash when a paired Machine is deauthorized.
type sessionRevokerAdapter struct {
	pool *pgxpool.Pool
}

func (r *sessionRevokerAdapter) RevokeSessionHash(ctx context.Context, sessionHash string) error {
	if r.pool == nil || strings.TrimSpace(sessionHash) == "" {
		return nil
	}
	_, err := r.pool.Exec(ctx, "UPDATE sessions SET revoked_at = now() WHERE token_hash = $1", sessionHash)
	return err
}

// machineActorResolver adapts threads.ActorAuthenticator to machines.ActorResolver.
type machineActorResolver struct {
	auth threads.ActorAuthenticator
}

func (r *machineActorResolver) ResolveActor(ctx context.Context, audience, authHeader string) (*machines.ActorIdentity, error) {
	if r.auth == nil {
		return nil, errors.New("actor authenticator not configured")
	}
	id, err := r.auth.ResolveAgentIdentity(ctx, audience, authHeader)
	if err != nil {
		return nil, err
	}
	return &machines.ActorIdentity{
		SessionID:      id.SessionID,
		AgentNamespace: id.Namespace,
		AgentName:      id.Name,
	}, nil
}

// resolvedActorScope holds the verified Member and Thread owning a live kagent Actor Session.
type resolvedActorScope struct {
	OrgID  string
	UserID string
	ChatID string
	Role   string
	Email  string
	Label  string
}

func resolveActorSessionScope(
	ctx context.Context,
	pool *pgxpool.Pool,
	actorAuth threads.ActorAuthenticator,
	audience string,
	authHeader string,
) (*resolvedActorScope, error) {
	if pool == nil || actorAuth == nil {
		return nil, errors.New("actor resolver not configured")
	}
	id, err := actorAuth.ResolveAgentIdentity(ctx, audience, authHeader)
	if err != nil {
		return nil, err
	}
	kagentAgent := id.Namespace + "/" + id.Name
	var scope resolvedActorScope
	err = pool.QueryRow(ctx,
		`SELECT c.org_id::text, c.user_id::text, c.id::text, u.role, u.email, COALESCE(NULLIF(u.display_name, ''), u.email)
		 FROM chats c
		 JOIN users u ON u.id = c.user_id
		 WHERE c.kagent_session_id = $1
		   AND (c.kagent_agent = $2 OR c.kagent_agent IS NULL)
		   AND c.deleted_at IS NULL
		 ORDER BY c.created_at DESC
		 LIMIT 1`,
		id.SessionID, kagentAgent,
	).Scan(&scope.OrgID, &scope.UserID, &scope.ChatID, &scope.Role, &scope.Email, &scope.Label)
	if err != nil {
		return nil, fmt.Errorf("resolve actor chat scope: %w", err)
	}
	return &scope, nil
}

// threadHistoryAdapter implements mcptools.HistoryReader on top of threads.Store.
type threadHistoryAdapter struct {
	store *threads.Store
}

func (a *threadHistoryAdapter) ReadHistory(ctx context.Context, orgID, userID, chatID string, beforeSeq *int64, limit int) (*mcptools.HistoryPage, error) {
	res, err := a.store.ThreadHistory(ctx, orgID, userID, chatID, threads.HistoryOptions{
		BeforeSeq: beforeSeq,
		Limit:     limit,
	})
	if err != nil {
		return nil, err
	}
	events := make([]mcptools.HistoryEvent, 0, len(res.Events))
	for _, ev := range res.Events {
		role := ""
		switch ev.Type {
		case "user_message":
			role = "user"
		case "assistant_message":
			role = "assistant"
		}
		events = append(events, mcptools.HistoryEvent{
			Seq:       ev.Seq,
			Kind:      ev.Type,
			Role:      role,
			Text:      ev.Text,
			CreatedAt: ev.TS,
		})
	}
	return &mcptools.HistoryPage{
		Events:  events,
		HasMore: res.NextBeforeSeq != nil,
	}, nil
}

func (a *threadHistoryAdapter) SearchHistory(ctx context.Context, orgID, userID, chatID, query string, limit int) ([]mcptools.HistoryEvent, error) {
	res, err := a.store.ThreadSearch(ctx, orgID, userID, chatID, query, threads.SearchOptions{
		Limit: limit,
	})
	if err != nil {
		return nil, err
	}
	events := make([]mcptools.HistoryEvent, 0, len(res.Hits))
	for _, hit := range res.Hits {
		role := ""
		switch hit.Type {
		case "user_message":
			role = "user"
		case "assistant_message":
			role = "assistant"
		}
		events = append(events, mcptools.HistoryEvent{
			Seq:       hit.Seq,
			Kind:      hit.Type,
			Role:      role,
			Text:      hit.Snippet,
			CreatedAt: hit.TS,
		})
	}
	return events, nil
}

// turnInstructionAssembler builds per-Turn dynamic instructions combining OpenUI, Skills, and Project AGENTS.md.
type turnInstructionAssembler struct {
	skillsSvc     *skills.Service
	projectsStore *projects.Store
	machineReader projects.MachineFileReader
	logger        *slog.Logger
}

func (a *turnInstructionAssembler) AssembleTurnInstructions(ctx context.Context, in kagent.TurnInstructionInput) (string, error) {
	var sections []string

	// Generated UI (OpenUI Lang) instructions (G03).
	if openUI := strings.TrimSpace(apps.OpenUIPrompt()); openUI != "" {
		sections = append(sections, openUI)
	}

	// Automatic Skills discovery and matched SKILL.md injection (G13).
	if a.skillsSvc != nil && in.OrgID != "" && in.UserID != "" {
		if ts, err := a.skillsSvc.AssembleTurnSkills(ctx, in.OrgID, in.UserID, in.UserText); err != nil {
			if a.logger != nil {
				a.logger.Warn("assemble turn skills failed", "org_id", in.OrgID, "user_id", in.UserID, "err", err)
			}
		} else if ts != nil && strings.TrimSpace(ts.Instructions) != "" {
			sections = append(sections, strings.TrimSpace(ts.Instructions))
		}
	}

	// Project AGENTS.md read from bound paired Machine (G13).
	if a.projectsStore != nil && a.machineReader != nil && in.ProjectContext != nil && in.ProjectContext.ID != "" {
		if agentsMD := projects.ReadProjectAgentsMD(ctx, a.projectsStore, in.ProjectContext.ID, a.machineReader); agentsMD != "" {
			header := "## Project Instructions (AGENTS.md)"
			if name := strings.TrimSpace(in.ProjectContext.Name); name != "" {
				header = fmt.Sprintf("## Project Instructions (AGENTS.md — %s)", name)
			}
			sections = append(sections, header+"\n\n"+agentsMD)
		}
	}

	return strings.Join(sections, "\n\n"), nil
}

// routineTaskRunner executes unattended Routine occurrences via kagent.Runtime.
type routineTaskRunner struct {
	pool    *pgxpool.Pool
	threads *threads.Store
	runtime *kagent.Runtime
}

func (r *routineTaskRunner) RunRoutineTask(ctx context.Context, req routines.TaskRequest) (routines.TaskResult, error) {
	if r.runtime == nil || r.threads == nil {
		return routines.TaskResult{}, errors.New("kagent runtime is not configured")
	}
	if req.DeliveryChatID == "" {
		return routines.TaskResult{}, errors.New("routine delivery thread is missing")
	}
	// Bind the delivery Thread to the Routine target kagent Agent when unset so
	// kagent.Runtime.ResolveThreadTarget dispatches to routine_kagent_agent.
	if req.KagentAgent != "" && r.pool != nil {
		_, _ = r.pool.Exec(ctx,
			`UPDATE chats SET kagent_agent = $2 WHERE id = $1::uuid AND kagent_agent IS NULL`,
			req.DeliveryChatID, req.KagentAgent,
		)
	}

	cmd, err := r.runtime.Submit(ctx, req.OrgID, req.UserID, req.DeliveryChatID, threads.SubmitTurnRequest{
		MessageID:  crypto.UUIDv7(),
		Content:    req.Prompt,
		Unattended: true,
	})
	if err != nil {
		return routines.TaskResult{}, err
	}

	ticker := time.NewTicker(40 * time.Millisecond)
	defer ticker.Stop()

	for {
		cur, err := r.threads.GetTurnCommand(ctx, cmd.ID, req.DeliveryChatID)
		if err != nil {
			return routines.TaskResult{}, err
		}
		if cur == nil {
			return routines.TaskResult{}, errors.New("routine turn command disappeared")
		}
		switch cur.Status {
		case "completed":
			var taskID string
			if r.pool != nil {
				_ = r.pool.QueryRow(ctx,
					`SELECT COALESCE(kagent_task_id, '') FROM turn_commands WHERE id = $1::uuid`,
					cmd.ID,
				).Scan(&taskID)
			}
			return routines.TaskResult{TaskID: taskID}, nil
		case "failed", "cancelled", "removed":
			return routines.TaskResult{}, fmt.Errorf("routine turn ended with status %s", cur.Status)
		}

		select {
		case <-ctx.Done():
			return routines.TaskResult{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

func loadExecPolicy(cfg *config.Config, logger *slog.Logger) *machines.ExecPolicy {
	var candidates []string
	if cfg != nil && cfg.ExecPolicyRulesPath != "" {
		candidates = append(candidates, cfg.ExecPolicyRulesPath)
	} else {
		candidates = []string{
			"assets/exec_policy_base.rules",
			filepath.Join("..", "assets", "exec_policy_base.rules"),
			filepath.Join("..", "..", "assets", "exec_policy_base.rules"),
			"/app/assets/exec_policy_base.rules",
		}
	}
	for _, p := range candidates {
		if pol, err := machines.LoadExecPolicy(p, logger); err == nil {
			if logger != nil {
				logger.Info("loaded exec policy rules", "path", p)
			}
			return pol
		}
	}
	if logger != nil {
		logger.Warn("exec policy base rules not found; defaulting to prompt-all policy")
	}
	return machines.NewEmptyExecPolicy()
}

func buildSnapshotProviders(
	pool *pgxpool.Pool,
	build BuildInfo,
	authStore *auth.Store,
	orgStore *org.Store,
	projectsStore *projects.Store,
	machinesStore *machines.Store,
	appsSvc *apps.Service,
	skillsStore *skills.Store,
	routinesStore *routines.Store,
	analyticsStore *analytics.Store,
	liveHub *hub.LiveHub,
	kagentRuntime *kagent.Runtime,
) hub.SnapshotProviders {
	return hub.SnapshotProviders{
		OrgIdentity: func(ctx context.Context, orgID string) (*org.Identity, error) {
			if orgStore == nil {
				return nil, nil
			}
			return orgStore.GetIdentity(ctx, orgID)
		},
		OrgEventByID: func(ctx context.Context, orgID, eventID string) (json.RawMessage, error) {
			if pool == nil || !crypto.IsUUID(eventID) {
				return nil, nil
			}
			var row org.EventRow
			var createdAt time.Time
			err := pool.QueryRow(ctx,
				`SELECT id::text, org_id::text, kind, payload, created_at
				 FROM events WHERE org_id = $1 AND id = $2::uuid`,
				orgID, eventID,
			).Scan(&row.ID, &row.OrgID, &row.Kind, &row.Payload, &createdAt)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			row.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
			return json.Marshal(row)
		},
		MemberProfile: func(ctx context.Context, userID string) (json.RawMessage, error) {
			if authStore == nil {
				return nil, nil
			}
			u, err := authStore.GetUser(ctx, userID)
			if err != nil || u == nil {
				return nil, err
			}
			return json.Marshal(u)
		},
		Projects: func(ctx context.Context, orgID, userID string) (json.RawMessage, json.RawMessage, error) {
			if projectsStore == nil {
				return json.RawMessage("[]"), json.RawMessage("[]"), nil
			}
			active, err := projectsStore.List(ctx, orgID, userID, false)
			if err != nil {
				return nil, nil, err
			}
			archived, err := projectsStore.List(ctx, orgID, userID, true)
			if err != nil {
				return nil, nil, err
			}
			ab, err := json.Marshal(active)
			if err != nil {
				return nil, nil, err
			}
			arb, err := json.Marshal(archived)
			if err != nil {
				return nil, nil, err
			}
			return ab, arb, nil
		},
		Machines: func(ctx context.Context, orgID, userID string) (json.RawMessage, error) {
			if machinesStore == nil {
				return json.RawMessage("[]"), nil
			}
			rows, err := machinesStore.ListForUser(ctx, orgID, userID)
			if err != nil {
				return nil, err
			}
			for i := range rows {
				if liveHub != nil {
					rows[i].Online = liveHub.MachineOnline(rows[i].MachineID)
				}
			}
			return json.Marshal(rows)
		},
		Apps: func(ctx context.Context, orgID, userID string) (json.RawMessage, error) {
			if appsSvc == nil {
				return json.RawMessage("[]"), nil
			}
			role := "member"
			if authStore != nil {
				if u, err := authStore.GetUser(ctx, userID); err == nil && u != nil {
					role = u.Role
				}
			}
			rows, err := appsSvc.ListVisible(ctx, apps.Viewer{OrgID: orgID, UserID: userID, Role: role})
			if err != nil {
				return nil, err
			}
			return json.Marshal(rows)
		},
		Agents: func(ctx context.Context, orgID, userID string) (json.RawMessage, error) {
			if analyticsStore == nil {
				return json.RawMessage("[]"), nil
			}
			isAdmin := false
			if authStore != nil {
				if u, err := authStore.GetUser(ctx, userID); err == nil && u != nil {
					isAdmin = u.Role == "admin"
				}
			}
			rows, err := analyticsStore.ListAgents(ctx, orgID, userID, isAdmin, false, "")
			if err != nil {
				return nil, err
			}
			return json.Marshal(rows)
		},
		Routines: func(ctx context.Context, orgID, userID, agentID string) (json.RawMessage, error) {
			if routinesStore == nil {
				return json.RawMessage("[]"), nil
			}
			if agentID != "" {
				rows, err := routinesStore.ListForAgent(ctx, orgID, userID, agentID)
				if err != nil {
					return nil, err
				}
				return json.Marshal(rows)
			}
			rows, err := routinesStore.List(ctx, orgID, userID)
			if err != nil {
				return nil, err
			}
			return json.Marshal(rows)
		},
		Skills: func(ctx context.Context, orgID, userID string) (json.RawMessage, json.RawMessage, error) {
			if skillsStore == nil {
				return json.RawMessage("[]"), json.RawMessage("[]"), nil
			}
			items, err := skillsStore.Catalog(ctx, orgID, nil, 500)
			if err != nil {
				return nil, nil, err
			}
			installs, err := skillsStore.ListInstallsForUser(ctx, orgID, userID)
			if err != nil {
				return nil, nil, err
			}
			ib, err := json.Marshal(items)
			if err != nil {
				return nil, nil, err
			}
			inb, err := json.Marshal(installs)
			if err != nil {
				return nil, nil, err
			}
			return ib, inb, nil
		},
		AgentRunByID: func(ctx context.Context, orgID, runID string) (json.RawMessage, error) {
			if analyticsStore == nil || !crypto.IsUUID(runID) {
				return nil, nil
			}
			row, _, err := analyticsStore.GetRun(ctx, orgID, "", true, runID)
			if err != nil || row == nil {
				return nil, err
			}
			return json.Marshal(row)
		},
		LiveBuffers: func(chatID string) threads.LiveBuffers {
			if kagentRuntime == nil {
				return threads.LiveBuffers{}
			}
			return kagentRuntime.LiveBuffers(chatID)
		},
		CompactionOpen: func(ctx context.Context, chatID string) bool {
			if kagentRuntime == nil {
				return false
			}
			return kagentRuntime.CompactionAvailable(ctx, chatID)
		},
		ServerVersion: build.Version,
	}
}
