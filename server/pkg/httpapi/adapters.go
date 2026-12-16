package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/analytics"
	"guild.dev/server/pkg/apps"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/harnesspb"
	"guild.dev/server/pkg/hub"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/mcptools"
	"guild.dev/server/pkg/org"
	"guild.dev/server/pkg/projects"
	"guild.dev/server/pkg/routines"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/scim"
	"guild.dev/server/pkg/skills"
	"guild.dev/server/pkg/threads"
)

// hubMachineAdapter bridges hub.LiveHub into machines.MachineSocketSender and machines.MachineHub.
type hubMachineAdapter struct {
	liveHub       *hub.LiveHub
	machinesStore *machines.Store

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

func (a *hubMachineAdapter) SendToMachine(ctx context.Context, machineID string, frame machines.MachineOutboundFrame) (string, error) {
	if a.liveHub == nil {
		return "", machines.ErrMachineOffline
	}
	expectedUserID := ""
	if caller := auth.UserFromContext(ctx); caller != nil {
		expectedUserID = caller.ID
	} else if a.machinesStore != nil {
		if ownerUserID, ownerOrgID, ok, err := a.machinesStore.OwnerOf(ctx, machineID); err == nil && ok {
			if ownerOrgID != frame.OrgID {
				return "", hub.ErrForeignOwner
			}
			expectedUserID = ownerUserID
		}
	}
	switch frame.Type {
	case "tool_dispatch":
		argsJSON := "{}"
		if frame.Args != nil {
			b, err := json.Marshal(frame.Args)
			if err != nil {
				return "", fmt.Errorf("marshal tool args: %w", err)
			}
			argsJSON = string(b)
		}
		chatID := frame.ChatID
		if !crypto.IsUUID(chatID) {
			chatID = crypto.UUIDv7()
		}
		connID, ok := a.liveHub.SendToolDispatchForUser(machineID, frame.OrgID, expectedUserID, chatID, frame.RequestID, frame.Tool, argsJSON, frame.Workdir)
		if !ok {
			return "", machines.ErrMachineOffline
		}
		return connID, nil
	case "machine_request":
		if !a.liveHub.MachineOnline(machineID) {
			return "", machines.ErrMachineOffline
		}
		timeout := time.Duration(frame.TimeoutMs) * time.Millisecond
		if timeout <= 0 {
			timeout = 10 * time.Second
		}
		go func() {
			raw, err := a.liveHub.MachineRequestForUser(ctx, machineID, frame.OrgID, expectedUserID, frame.Op, frame.Payload, timeout)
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
		return "", nil
	default:
		return "", fmt.Errorf("unsupported machine outbound frame type: %s", frame.Type)
	}
}

func (a *hubMachineAdapter) CancelTool(machineID, orgID, connID, callID string) {
	if a.liveHub != nil && connID != "" {
		a.liveHub.SendToolCancel(machineID, orgID, connID, callID)
	}
}

// hubMachineRegistryAdapter adapts machines.Store into hub.MachineRegistry.
type hubMachineRegistryAdapter struct {
	store   *machines.Store
	liveHub *hub.LiveHub
}

func (a *hubMachineRegistryAdapter) OwnerOf(ctx context.Context, orgID, machineID string) (string, bool, error) {
	if a.store == nil {
		return "", false, nil
	}
	ownerUserID, ownerOrgID, ok, err := a.store.OwnerOf(ctx, machineID)
	if err != nil || !ok {
		return "", false, err
	}
	if ownerOrgID != orgID {
		return "", true, nil
	}
	return ownerUserID, true, nil
}

func (a *hubMachineRegistryAdapter) UpsertConnected(ctx context.Context, orgID, userID, machineID string, meta hub.MachineConnectMeta, sessionHash string) error {
	if a.store == nil {
		return nil
	}
	optStr := func(s string) *string {
		v := strings.TrimSpace(s)
		if v == "" {
			return nil
		}
		return &v
	}
	out, err := a.store.UpsertConnected(ctx, machines.UpsertInput{
		OrgID:               orgID,
		UserID:              userID,
		MachineID:           machineID,
		Label:               optStr(meta.Label),
		HardwareFingerprint: optStr(meta.HardwareFingerprint),
		OS:                  optStr(meta.OS),
		OSVersion:           optStr(meta.OSVersion),
		AppVersion:          optStr(meta.AppVersion),
		LastIP:              optStr(meta.LastIP),
		SessionHash:         optStr(sessionHash),
	})
	if err != nil {
		var apiErr *machines.APIError
		if errors.As(err, &apiErr) && apiErr.HTTPStatus() == http.StatusForbidden {
			return hub.ErrForeignOwner
		}
		return err
	}
	if out != nil && out.AdoptedFrom != nil && a.liveHub != nil {
		a.liveHub.DisplaceMachine(*out.AdoptedFrom)
	}
	return nil
}

// hubSessionValidatorAdapter adapts auth.Store into hub.SessionValidator.
type hubSessionValidatorAdapter struct {
	authStore *auth.Store
	recheck   *auth.IDPRecheck
}

func (a *hubSessionValidatorAdapter) ValidateSession(ctx context.Context, sessionHash string) (*auth.User, time.Time, error) {
	if a.authStore == nil || a.authStore.Pool() == nil || strings.TrimSpace(sessionHash) == "" {
		return nil, time.Time{}, errors.New("invalid or expired session")
	}
	var u auth.User
	var sessGen int64
	var expiresAt time.Time
	err := a.authStore.Pool().QueryRow(ctx,
		`SELECT u.id::text, u.org_id::text, u.email, u.role, u.identity_type, u.display_name, u.avatar_url,
		        u.onboarded_at, u.auth_generation, u.oidc_issuer, u.oidc_subject, COALESCE(u.oidc_roles, '{}'),
		        u.active, s.auth_generation, s.expires_at
		 FROM sessions s
		 JOIN users u ON u.id = s.user_id
		 WHERE s.token_hash = $1 AND s.revoked_at IS NULL AND s.expires_at > now()
		   AND u.active = true
		   AND s.auth_generation = u.auth_generation`,
		sessionHash,
	).Scan(
		&u.ID, &u.OrgID, &u.Email, &u.Role, &u.IdentityType, &u.DisplayName, &u.AvatarURL,
		&u.OnboardedAt, &u.AuthGeneration, &u.OIDCIssuer, &u.OIDCSubject, &u.OIDCRoles, &u.Active, &sessGen, &expiresAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, time.Time{}, errors.New("invalid or expired session")
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	u.SessionGeneration = &sessGen
	if a.recheck != nil {
		userCopy := u
		a.recheck.NoteActivity(&userCopy)
	}
	return &u, expiresAt.UTC(), nil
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
	auth            threads.ActorAuthenticator
	controlAudience string
}

func (r *machineActorResolver) ResolveActor(ctx context.Context, audience, authHeader string) (*machines.ActorIdentity, error) {
	if r.auth == nil {
		return nil, errors.New("actor authenticator not configured")
	}
	aud := r.controlAudience
	if aud == "" {
		aud = audience
	}
	if rtAuth, ok := r.auth.(*runtime.ActorAuthenticator); ok {
		binding, _, err := rtAuth.ResolveActorBinding(ctx, aud, authHeader)
		if err != nil {
			return nil, err
		}
		sessID := binding.ActorUID
		if binding.ChatID != nil && strings.TrimSpace(*binding.ChatID) != "" {
			sessID = strings.TrimSpace(*binding.ChatID)
		}
		return &machines.ActorIdentity{
			SessionID:      sessID,
			AgentNamespace: binding.Atespace,
			AgentName:      binding.ActorName,
			ToolAllowlist:  append([]string(nil), binding.ToolAllowlist...),
			ToolDenylist:   append([]string(nil), binding.ToolDenylist...),
		}, nil
	}
	id, err := r.auth.ResolveAgentIdentity(ctx, aud, authHeader)
	if err != nil {
		return nil, err
	}
	return &machines.ActorIdentity{
		SessionID:      id.SessionID,
		AgentNamespace: id.Namespace,
		AgentName:      id.Name,
	}, nil
}

// resolvedActorScope holds the verified Member and Thread owning a live Actor binding.
type resolvedActorScope struct {
	OrgID         string
	UserID        string
	ChatID        string
	ProfileID     string
	Role          string
	Email         string
	Label         string
	ToolAllowlist []string
	ToolDenylist  []string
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
	// Fast path: Direct-Substrate runtime.ActorAuthenticator resolves directly from actor_bindings.
	if rtAuth, ok := actorAuth.(*runtime.ActorAuthenticator); ok {
		binding, _, err := rtAuth.ResolveActorBinding(ctx, audience, authHeader)
		if err != nil {
			return nil, err
		}
		chatID := ""
		if binding.ChatID != nil {
			chatID = strings.TrimSpace(*binding.ChatID)
		}
		userID := ""
		if binding.UserID != nil {
			userID = strings.TrimSpace(*binding.UserID)
		}
		role := strings.TrimSpace(binding.Role)
		email := strings.TrimSpace(binding.Email)
		label := email
		isHuman := strings.ToLower(strings.TrimSpace(binding.PrincipalKind)) == "human"
		if userID != "" {
			var uRole, uEmail, uLabel string
			var uActive bool
			qerr := pool.QueryRow(ctx,
				`SELECT role, email, COALESCE(NULLIF(display_name, ''), email), active FROM users WHERE id = $1::uuid`,
				userID,
			).Scan(&uRole, &uEmail, &uLabel, &uActive)
			if qerr == nil {
				if isHuman && !uActive {
					return nil, errors.New("actor user account is deactivated")
				}
				if isHuman || role == "" {
					// Always prefer the live role from users for human actor bindings so
					// admin demotions take effect immediately on long-lived Actors.
					if r := strings.TrimSpace(uRole); r != "" {
						role = r
					} else if isHuman {
						role = "member"
					}
				}
				if e := strings.TrimSpace(uEmail); e != "" {
					email = e
				}
				if l := strings.TrimSpace(uLabel); l != "" {
					label = l
				}
			} else if isHuman {
				return nil, fmt.Errorf("resolve actor user: %w", qerr)
			}
		}
		profileID := ""
		if binding.ProfileID != nil {
			profileID = strings.TrimSpace(*binding.ProfileID)
		}
		return &resolvedActorScope{
			OrgID:         binding.OrgID,
			UserID:        userID,
			ChatID:        chatID,
			ProfileID:     profileID,
			Role:          role,
			Email:         email,
			Label:         label,
			ToolAllowlist: append([]string(nil), binding.ToolAllowlist...),
			ToolDenylist:  append([]string(nil), binding.ToolDenylist...),
		}, nil
	}

	id, err := actorAuth.ResolveAgentIdentity(ctx, audience, authHeader)
	if err != nil {
		return nil, err
	}
	actorTarget := id.Namespace + "/" + id.Name
	var scope resolvedActorScope
	err = pool.QueryRow(ctx,
		`SELECT c.org_id::text, c.user_id::text, c.id::text, u.role, u.email, COALESCE(NULLIF(u.display_name, ''), u.email)
		 FROM chats c
		 JOIN users u ON u.id = c.user_id
		 WHERE c.deleted_at IS NULL
		   AND u.active = true
		   AND (
		     (c.id::text = $1 AND (
		       c.active_actor_name = $3
		       OR EXISTS (
		         SELECT 1 FROM actor_bindings ab
		         WHERE ab.chat_id = c.id AND ab.atespace = $4 AND ab.actor_name = $3 AND ab.revoked_at IS NULL
		       )
		     ))
		     OR (c.active_actor_uid = $1 AND c.active_actor_name = $3)
		     OR (c.kagent_session_id = $1 AND (c.kagent_agent = $2 OR c.kagent_agent = $3 OR c.kagent_agent IS NULL))
		   )
		 ORDER BY c.created_at DESC
		 LIMIT 1`,
		id.SessionID, actorTarget, id.Name, id.Namespace,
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
			ChatID:    chatID,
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
		chatTitle := ""
		if hit.ChatTitle != nil {
			chatTitle = *hit.ChatTitle
		}
		events = append(events, mcptools.HistoryEvent{
			ChatID:    hit.ChatID,
			ChatTitle: chatTitle,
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

func (a *turnInstructionAssembler) AssembleTurnInstructions(ctx context.Context, in runtime.TurnInstructionInput) (string, error) {
	var sections []string

	// Generated UI (OpenUI Lang) instructions.
	if openUI := strings.TrimSpace(apps.OpenUIPrompt()); openUI != "" {
		sections = append(sections, openUI)
	}

	// Automatic Skills discovery and matched SKILL.md injection.
	if a.skillsSvc != nil && in.OrgID != "" && in.UserID != "" {
		if ts, err := a.skillsSvc.AssembleTurnSkills(ctx, in.OrgID, in.UserID, in.UserText); err != nil {
			if a.logger != nil {
				a.logger.Warn("assemble turn skills failed", "org_id", in.OrgID, "user_id", in.UserID, "err", err)
			}
		} else if ts != nil && strings.TrimSpace(ts.Instructions) != "" {
			sections = append(sections, strings.TrimSpace(ts.Instructions))
		}
	}

	// Project AGENTS.md read from bound paired Machine.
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

const (
	routineStopGrace       = 15 * time.Second
	routinePollInterval    = 40 * time.Millisecond
	routineMaxErrorBackoff = 2 * time.Second
)

// routineTaskRunner executes unattended Routine occurrences via runtime.Runtime.
type routineTaskRunner struct {
	pool    *pgxpool.Pool
	threads *threads.Store
	runtime *runtime.Runtime
	logger  *slog.Logger

	// Optional overrides for unit tests; zero values use defaults and concrete stores.
	pollInterval    time.Duration
	maxErrorBackoff time.Duration
	stopGrace       time.Duration
	submitFn        func(ctx context.Context, orgID, userID, chatID string, req threads.SubmitTurnRequest) (*threads.TurnCommand, error)
	getCommandFn    func(ctx context.Context, commandID, chatID string) (*threads.TurnCommand, error)
	withdrawFn      func(ctx context.Context, chatID, commandID string) error
	stopFn          func(ctx context.Context, orgID, userID, chatID string) error
}

func (r *routineTaskRunner) log() *slog.Logger {
	if r.logger != nil {
		return r.logger
	}
	return slog.Default()
}

func (r *routineTaskRunner) submitTurn(ctx context.Context, orgID, userID, chatID string, req threads.SubmitTurnRequest) (*threads.TurnCommand, error) {
	if r.submitFn != nil {
		return r.submitFn(ctx, orgID, userID, chatID, req)
	}
	return r.runtime.Submit(ctx, orgID, userID, chatID, req)
}

func (r *routineTaskRunner) getTurnCommand(ctx context.Context, commandID, chatID string) (*threads.TurnCommand, error) {
	if r.getCommandFn != nil {
		return r.getCommandFn(ctx, commandID, chatID)
	}
	return r.threads.GetTurnCommand(ctx, commandID, chatID)
}

func (r *routineTaskRunner) withdrawPending(ctx context.Context, chatID, commandID string) error {
	if r.withdrawFn != nil {
		return r.withdrawFn(ctx, chatID, commandID)
	}
	return r.threads.WithdrawPending(ctx, chatID, commandID)
}

func (r *routineTaskRunner) stopTurn(ctx context.Context, orgID, userID, chatID string) error {
	if r.stopFn != nil {
		return r.stopFn(ctx, orgID, userID, chatID)
	}
	return r.runtime.Stop(ctx, orgID, userID, chatID)
}

func isRoutineNotFoundErr(err error) bool {
	if errors.Is(err, pgx.ErrNoRows) {
		return true
	}
	var apiErr *threads.APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound
}

func nextRoutineBackoff(current, base, max time.Duration) time.Duration {
	if base <= 0 {
		base = routinePollInterval
	}
	if max < base {
		max = base
	}
	if current <= 0 {
		return base
	}
	next := current * 2
	if next > max || next < current {
		return max
	}
	return next
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}

func (r *routineTaskRunner) RunRoutineTask(ctx context.Context, req routines.TaskRequest) (routines.TaskResult, error) {
	if (r.runtime == nil && (r.submitFn == nil || r.stopFn == nil)) ||
		(r.threads == nil && (r.getCommandFn == nil || r.withdrawFn == nil)) {
		return routines.TaskResult{}, errors.New("turn runtime is not configured")
	}
	if req.DeliveryChatID == "" {
		return routines.TaskResult{}, errors.New("routine delivery thread is missing")
	}
	if err := ctx.Err(); err != nil {
		return routines.TaskResult{}, err
	}

	runChatID := req.RunChatID
	if runChatID == "" {
		runChatID = req.DeliveryChatID
	}
	messageID := req.OccurrenceID
	if !crypto.IsUUID(messageID) {
		messageID = crypto.UUIDv7()
	}

	cmd, err := r.submitTurn(ctx, req.OrgID, req.UserID, runChatID, threads.SubmitTurnRequest{
		MessageID:   messageID,
		Content:     req.Prompt,
		Unattended:  true,
		KagentAgent: req.KagentAgent,
	})
	if err != nil {
		return routines.TaskResult{}, err
	}

	var lastTaskID string
	if cmd.KagentTaskID != nil && *cmd.KagentTaskID != "" {
		lastTaskID = *cmd.KagentTaskID
	}
	return r.watchSubmittedTurn(ctx, req, cmd.ID, lastTaskID)
}

// WatchRoutineTask reattaches execution-deadline supervision to an already-submitted
// Turn command after crash recovery without submitting a duplicate Turn.
func (r *routineTaskRunner) WatchRoutineTask(ctx context.Context, req routines.TaskRequest, commandID string) (routines.TaskResult, error) {
	if (r.runtime == nil && r.stopFn == nil) ||
		(r.threads == nil && (r.getCommandFn == nil || r.withdrawFn == nil)) {
		return routines.TaskResult{}, errors.New("turn runtime is not configured")
	}
	if req.DeliveryChatID == "" {
		return routines.TaskResult{}, errors.New("routine delivery thread is missing")
	}
	if strings.TrimSpace(commandID) == "" {
		return routines.TaskResult{}, errors.New("routine command id is missing")
	}
	return r.watchSubmittedTurn(ctx, req, commandID, "")
}

func (r *routineTaskRunner) watchSubmittedTurn(ctx context.Context, req routines.TaskRequest, commandID, lastTaskID string) (routines.TaskResult, error) {
	cmd := &threads.TurnCommand{ID: commandID}
	runChatID := req.RunChatID
	if runChatID == "" {
		runChatID = req.DeliveryChatID
	}

	resultFor := func(qCtx context.Context, cur *threads.TurnCommand) routines.TaskResult {
		taskID := lastTaskID
		if cur != nil && cur.KagentTaskID != nil && *cur.KagentTaskID != "" {
			taskID = *cur.KagentTaskID
		}
		if taskID == "" && r.pool != nil {
			_ = r.pool.QueryRow(qCtx,
				`SELECT COALESCE(runtime_run_id, kagent_task_id, '') FROM turn_commands WHERE id = $1::uuid`,
				cmd.ID,
			).Scan(&taskID)
		}
		return routines.TaskResult{
			TaskID: taskID,
			RunID:  cmd.ID,
		}
	}

	pollInterval := r.pollInterval
	if pollInterval <= 0 {
		pollInterval = routinePollInterval
	}
	maxBackoff := r.maxErrorBackoff
	if maxBackoff <= 0 {
		maxBackoff = routineMaxErrorBackoff
	}
	if maxBackoff < pollInterval {
		maxBackoff = pollInterval
	}
	stopGrace := r.stopGrace
	if stopGrace <= 0 {
		stopGrace = routineStopGrace
	}

	terminalResult := func(qCtx context.Context, cur *threads.TurnCommand, cancelled bool) (routines.TaskResult, error, bool) {
		switch cur.Status {
		case "completed":
			return resultFor(qCtx, cur), nil, true
		case "failed":
			return resultFor(qCtx, cur), fmt.Errorf("routine turn ended with status %s", cur.Status), true
		case "cancelled", "removed":
			if cancelled {
				return resultFor(qCtx, cur), fmt.Errorf("routine turn cancelled after %w", ctx.Err()), true
			}
			return resultFor(qCtx, cur), fmt.Errorf("routine turn ended with status %s", cur.Status), true
		default:
			return routines.TaskResult{}, nil, false
		}
	}

	var errBackoff time.Duration
	var consecutiveReadErrs int

	for {
		if ctx.Err() != nil {
			break
		}
		cur, err := r.getTurnCommand(ctx, cmd.ID, runChatID)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			if isRoutineNotFoundErr(err) {
				return routines.TaskResult{TaskID: lastTaskID, RunID: cmd.ID}, err
			}
			consecutiveReadErrs++
			errBackoff = nextRoutineBackoff(errBackoff, pollInterval, maxBackoff)
			r.log().Warn("routine turn status read failed; retrying",
				"routine_id", req.RoutineID,
				"occurrence_id", req.OccurrenceID,
				"command_id", cmd.ID,
				"chat_id", runChatID,
				"attempt", consecutiveReadErrs,
				"retry_in", errBackoff,
				"err", err,
			)
			if !sleepContext(ctx, errBackoff) {
				break
			}
			continue
		}
		consecutiveReadErrs = 0
		errBackoff = 0
		if cur == nil {
			return routines.TaskResult{TaskID: lastTaskID, RunID: cmd.ID}, errors.New("routine turn command disappeared")
		}
		if cur.KagentTaskID != nil && *cur.KagentTaskID != "" {
			lastTaskID = *cur.KagentTaskID
		}
		if res, err, done := terminalResult(ctx, cur, false); done {
			return res, err
		}

		if !sleepContext(ctx, pollInterval) {
			break
		}
	}

	// Scheduler shutdown is a handoff, not a failed Routine run. Stop watching
	// without stopping the Turn; the next server resumes it from the journal.
	if errors.Is(context.Cause(ctx), routines.ErrSchedulerShutdown) {
		return routines.TaskResult{TaskID: lastTaskID, RunID: cmd.ID}, routines.ErrSchedulerShutdown
	}

	// Execution context expired or was cancelled: stop the submitted Turn and await
	// terminal settlement before returning so it never continues running unattended.
	stopCtx, stopCancel := context.WithTimeout(context.WithoutCancel(ctx), stopGrace)
	defer stopCancel()

	var stopErrBackoff time.Duration
	for {
		cur, err := r.getTurnCommand(stopCtx, cmd.ID, runChatID)
		if err != nil {
			if stopCtx.Err() == nil {
				if isRoutineNotFoundErr(err) {
					return routines.TaskResult{TaskID: lastTaskID, RunID: cmd.ID}, fmt.Errorf("routine turn disappeared after %w", ctx.Err())
				}
				stopErrBackoff = nextRoutineBackoff(stopErrBackoff, pollInterval, maxBackoff)
				r.log().Warn("routine turn status read failed during stop settlement; retrying",
					"routine_id", req.RoutineID,
					"occurrence_id", req.OccurrenceID,
					"command_id", cmd.ID,
					"chat_id", req.DeliveryChatID,
					"retry_in", stopErrBackoff,
					"err", err,
				)
			}
		} else {
			stopErrBackoff = 0
			if cur == nil {
				return routines.TaskResult{TaskID: lastTaskID, RunID: cmd.ID}, fmt.Errorf("routine turn disappeared after %w", ctx.Err())
			}
			if cur.KagentTaskID != nil && *cur.KagentTaskID != "" {
				lastTaskID = *cur.KagentTaskID
			}
			if res, err, done := terminalResult(stopCtx, cur, true); done {
				return res, err
			}
			switch cur.Status {
			case "pending":
				_ = r.withdrawPending(stopCtx, runChatID, cmd.ID)
				if after, aerr := r.getTurnCommand(stopCtx, cmd.ID, runChatID); aerr == nil && after != nil {
					if after.KagentTaskID != nil && *after.KagentTaskID != "" {
						lastTaskID = *after.KagentTaskID
					}
					if res, err, done := terminalResult(stopCtx, after, true); done {
						return res, err
					}
					if after.Status == "running" || after.Status == "submitted" {
						_ = r.stopTurn(stopCtx, req.OrgID, req.UserID, runChatID)
						if stopped, serr := r.getTurnCommand(stopCtx, cmd.ID, runChatID); serr == nil && stopped != nil {
							if res, err, done := terminalResult(stopCtx, stopped, true); done {
								return res, err
							}
						}
					}
				}
			case "running", "submitted":
				_ = r.stopTurn(stopCtx, req.OrgID, req.UserID, runChatID)
				if after, aerr := r.getTurnCommand(stopCtx, cmd.ID, runChatID); aerr == nil && after != nil {
					if after.KagentTaskID != nil && *after.KagentTaskID != "" {
						lastTaskID = *after.KagentTaskID
					}
					if res, err, done := terminalResult(stopCtx, after, true); done {
						return res, err
					}
				}
			}
		}

		wait := pollInterval
		if stopErrBackoff > 0 {
			wait = stopErrBackoff
		}
		if !sleepContext(stopCtx, wait) {
			resCtx, resCancel := context.WithTimeout(context.Background(), 2*time.Second)
			res := resultFor(resCtx, nil)
			resCancel()
			return res, fmt.Errorf("routine turn did not settle after %w", ctx.Err())
		}
	}
}

// agentThreadsAdapter bridges threads.Store and runtime.Runtime into analytics Agent Thread routes.
type agentThreadsAdapter struct {
	threads *threads.Store
	runtime threads.TurnRuntime
}

func (a *agentThreadsAdapter) CreateAgentChat(ctx context.Context, orgID, userID string, title *string) (string, error) {
	if a.threads == nil {
		return "", errors.New("threads store is not configured")
	}
	row, err := a.threads.CreateChat(ctx, orgID, userID, title, nil)
	if err != nil {
		return "", err
	}
	return row.ID, nil
}

func (a *agentThreadsAdapter) SubmitAgentTurn(ctx context.Context, req analytics.AgentTurnRequest) (*analytics.AgentTurnReceipt, error) {
	if a.runtime == nil || a.threads == nil {
		return nil, errors.New("turn runtime is not configured")
	}
	if _, err := a.threads.GetOwnChat(ctx, req.OrgID, req.ChatID, &auth.User{ID: req.UserID, OrgID: req.OrgID}); err != nil {
		return nil, err
	}
	cmd, err := a.runtime.Submit(ctx, req.OrgID, req.UserID, req.ChatID, threads.SubmitTurnRequest{
		MessageID:     req.MessageID,
		Content:       req.Content,
		AttachmentIDs: req.AttachmentIDs,
		SendMode:      req.SendMode,
	})
	if err != nil {
		return nil, err
	}
	return &analytics.AgentTurnReceipt{
		CommandID: cmd.ID,
		ChatID:    cmd.ChatID,
		Status:    cmd.Status,
	}, nil
}

// appApprovalAdapter verifies and atomically consumes one unused Thread approval
// decision bound to the Thread's active Task for an Actor-initiated write/admin
// App function call (#31).
type appApprovalAdapter struct {
	pool *pgxpool.Pool
}

func (a *appApprovalAdapter) ClaimAppCallApproval(ctx context.Context, orgID, userID, chatID, appID, fnName string, rawArgs map[string]any) error {
	if a == nil || a.pool == nil || orgID == "" || userID == "" || chatID == "" || appID == "" || fnName == "" {
		return errors.New("approval required")
	}
	canonicalArgs, argsHash, err := machines.ArgsHash(rawArgs)
	if err != nil {
		return fmt.Errorf("canonicalize app_call_function args: %w", err)
	}
	tag, err := a.pool.Exec(ctx,
		`INSERT INTO dispatch_approvals (
		   request_event_id, org_id, chat_id, runtime_run_id, tool_name, arguments_hash, approved, consumed_at
		 )
		 SELECT req.id, c.org_id, c.id,
		        (SELECT COALESCE(tc.runtime_run_id, tc.kagent_task_id)
		         FROM turn_commands tc
		         WHERE tc.chat_id = c.id
		           AND tc.org_id = c.org_id
		           AND tc.user_id = c.user_id
		           AND tc.status IN ('running', 'submitted')
		         ORDER BY tc.position DESC
		         LIMIT 1),
		        'app_call_function', $5::text, true, now()
		 FROM thread_events req
		 JOIN thread_events decision
		   ON decision.chat_id = req.chat_id
		  AND decision.type = 'approval_decision'
		  AND decision.payload->>'call_id' = req.payload->>'call_id'
		  AND decision.seq > req.seq
		 JOIN chats c ON c.id = req.chat_id
		 LEFT JOIN dispatch_approvals existing_da
		   ON existing_da.request_event_id = req.id
		 WHERE req.chat_id = $3::uuid
		   AND c.org_id = $1::uuid
		   AND c.user_id = $2::uuid
		   AND c.archived_at IS NULL
		   AND c.deleted_at IS NULL
		   AND req.type = 'approval_request'
		   AND req.payload->>'name' = 'app_call_function'
		   AND (
		     ($4::text <> '' AND req.payload->>'arguments' = $4::text)
		     OR ($5::text <> '' AND req.payload->>'args_hash' = $5::text)
		   )
		   AND decision.payload->>'approved' = 'true'
		   AND COALESCE(decision.payload->>'expired', 'false') = 'false'
		   AND EXISTS (
		     SELECT 1 FROM turn_commands tc
		     WHERE tc.chat_id = c.id
		       AND tc.org_id = c.org_id
		       AND tc.user_id = c.user_id
		       AND tc.status IN ('running', 'submitted')
		       AND COALESCE(tc.runtime_run_id, tc.kagent_task_id, '') <> ''
		       AND (
		         (COALESCE(existing_da.runtime_run_id, '') <> '' AND existing_da.runtime_run_id = COALESCE(tc.runtime_run_id, tc.kagent_task_id))
		         OR (
		           COALESCE(tc.kagent_task_id, '') <> ''
		           AND starts_with(COALESCE(req.payload->>'call_id', ''), 'kagent:' || tc.kagent_task_id || ':')
		           AND length(COALESCE(req.payload->>'call_id', '')) > length('kagent:' || tc.kagent_task_id || ':')
		         )
		         OR (
		           COALESCE(tc.runtime_run_id, '') <> ''
		           AND starts_with(COALESCE(req.payload->>'call_id', ''), 'runtime:' || tc.runtime_run_id || ':')
		           AND length(COALESCE(req.payload->>'call_id', '')) > length('runtime:' || tc.runtime_run_id || ':')
		         )
		       )
		   )
		   AND (existing_da.request_event_id IS NULL OR existing_da.consumed_at IS NULL)
		 ORDER BY decision.seq DESC
		 LIMIT 1
		 ON CONFLICT (request_event_id) DO UPDATE
		   SET approved = true,
		       consumed_at = now()
		   WHERE dispatch_approvals.consumed_at IS NULL`,
		orgID, userID, chatID, canonicalArgs, argsHash,
	)
	if err != nil {
		return fmt.Errorf("claim app_call_function approval: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return errors.New("no unused approved thread decision for this app_call_function invocation")
	}
	return nil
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

type wireMachineInfo struct {
	MachineID        string  `json:"machine_id"`
	Name             string  `json:"name"`
	OS               *string `json:"os,omitempty"`
	OSVersion        *string `json:"os_version,omitempty"`
	AppVersion       *string `json:"app_version,omitempty"`
	LastIP           *string `json:"last_ip,omitempty"`
	FirstConnectedAt string  `json:"first_connected_at"`
	LastConnectedAt  string  `json:"last_connected_at"`
	LastSeenAt       string  `json:"last_seen_at"`
	Connected        bool    `json:"connected"`
}

type wireRoutine struct {
	ID                  string            `json:"id"`
	AgentID             string            `json:"agent_id"`
	OwnerUserID         *string           `json:"owner_user_id,omitempty"`
	DeliveryChatID      *string           `json:"delivery_chat_id,omitempty"`
	CreatedByUserID     *string           `json:"created_by_user_id"`
	Name                string            `json:"name"`
	Kind                string            `json:"kind"`
	Schedule            *string           `json:"schedule"`
	Timezone            string            `json:"timezone"`
	RunAt               *string           `json:"run_at"`
	Prompt              string            `json:"prompt"`
	Context             string            `json:"context"`
	Delivery            string            `json:"delivery"`
	Enabled             bool              `json:"enabled"`
	ConsecutiveFailures int               `json:"consecutive_failures"`
	LastFailureAt       *string           `json:"last_failure_at"`
	AutoPausedAt        *string           `json:"auto_paused_at"`
	NextRunAt           *string           `json:"next_run_at"`
	CreatedAt           string            `json:"created_at"`
	UpdatedAt           string            `json:"updated_at"`
	LastRun             *analytics.RunRow `json:"last_run"`
}

func toWireRoutine(r routines.Routine) wireRoutine {
	agentID := ""
	if r.AgentID != nil {
		agentID = *r.AgentID
	}
	var ownerPtr *string
	if r.OwnerUserID != "" {
		o := r.OwnerUserID
		ownerPtr = &o
	}
	kind := r.Kind
	if kind != "once" {
		kind = "cron"
	}
	var schedPtr *string
	var runAtPtr *string
	if kind == "cron" && r.Schedule != "" {
		s := r.Schedule
		schedPtr = &s
	} else if kind == "once" {
		runAtPtr = r.NextRunAt
	}
	delivery := r.Delivery
	if delivery != "new_chat" {
		delivery = "thread"
	}
	return wireRoutine{
		ID:                  r.ID,
		AgentID:             agentID,
		OwnerUserID:         ownerPtr,
		DeliveryChatID:      r.DeliveryChatID,
		CreatedByUserID:     ownerPtr,
		Name:                r.Name,
		Kind:                kind,
		Schedule:            schedPtr,
		Timezone:            r.Timezone,
		RunAt:               runAtPtr,
		Prompt:              r.Prompt,
		Context:             "isolated",
		Delivery:            delivery,
		Enabled:             r.Enabled && !r.Paused,
		ConsecutiveFailures: r.ConsecutiveFailures,
		LastFailureAt:       r.LastFailureAt,
		AutoPausedAt:        r.AutoPausedAt,
		NextRunAt:           r.NextRunAt,
		CreatedAt:           r.CreatedAt,
		UpdatedAt:           r.UpdatedAt,
		LastRun:             nil,
	}
}

type wireActivityConversationRow struct {
	Internal       bool                          `json:"internal,omitempty"`
	ID             string                        `json:"id"`
	Title          *string                       `json:"title"`
	Owner          analytics.ConversationOwner   `json:"owner"`
	Agent          *analytics.ConversationAgent  `json:"agent"`
	Thread         *analytics.ConversationThread `json:"thread"`
	CreatedAt      string                        `json:"created_at"`
	LastActivityAt string                        `json:"last_activity_at"`
	Messages       int                           `json:"messages"`
	Runs           int                           `json:"runs"`
	OpenRuns       int                           `json:"open_runs"`
	FailedRuns     int                           `json:"failed_runs"`
	Archived       bool                          `json:"archived"`
	Deleted        bool                          `json:"deleted"`
	TokensIn       int64                         `json:"tokens_in"`
	TokensOut      int64                         `json:"tokens_out"`
	CostUSD        float64                       `json:"cost_usd"`
	Errors         int64                         `json:"errors"`
	Calls          int64                         `json:"calls"`
	ToolCalls      int64                         `json:"tool_calls"`
}

type wireConversationSnapshot struct {
	Conversation   analytics.ConversationRow           `json:"conversation"`
	RelatedThreads []analytics.RelatedThread           `json:"related_threads"`
	Items          []analytics.ConversationMessageItem `json:"items"`
	Events         []analytics.ThreadEventRow          `json:"events"`
	HasMore        bool                                `json:"has_more"`
}

type wireAgentRun struct {
	Internal        bool    `json:"internal,omitempty"`
	ID              string  `json:"id"`
	AgentID         *string `json:"agent_id"`
	ChatID          *string `json:"chat_id,omitempty"`
	KagentAgent     *string `json:"kagent_agent,omitempty"`
	UserID          *string `json:"user_id"`
	ThreadID        *string `json:"thread_id"`
	RoutineID       *string `json:"routine_id"`
	ParentRunID     *string `json:"parent_run_id"`
	DelegateAgentID *string `json:"delegate_agent_id"`
	Depth           int     `json:"depth"`
	Trigger         string  `json:"trigger"`
	Status          string  `json:"status"`
	Summary         *string `json:"summary"`
	ErrorCode       *string `json:"error_code"`
	ErrorMessage    *string `json:"error_message"`
	ErrorStep       *string `json:"error_step"`
	Tokens          int64   `json:"tokens"`
	StartedAt       *string `json:"started_at"`
	FinishedAt      *string `json:"finished_at"`
	CreatedAt       string  `json:"created_at"`
	AgentName       *string `json:"agent_name"`
	RoutineName     *string `json:"routine_name"`
}

type wireRunCounts struct {
	Runs       int `json:"runs"`
	OpenRuns   int `json:"open_runs"`
	FailedRuns int `json:"failed_runs"`
}

type wireSubagentNode struct {
	ThreadID       string  `json:"thread_id"`
	ChatID         string  `json:"chat_id"`
	ParentThreadID *string `json:"parent_thread_id"`
	AgentName      string  `json:"agent_name"`
	Title          string  `json:"title"`
	Depth          int     `json:"depth"`
	Status         *string `json:"status"`
	RunID          *string `json:"run_id,omitempty"`
	Role           *string `json:"role,omitempty"`
	Mode           *string `json:"mode,omitempty"`
	RunStatus      *string `json:"run_status,omitempty"`
	ChildChatID    *string `json:"child_chat_id,omitempty"`
	Prompt         *string `json:"prompt,omitempty"`
	ResultSummary  *string `json:"result_summary,omitempty"`
	ErrorMessage   *string `json:"error_message,omitempty"`
	StartedAt      *string `json:"started_at,omitempty"`
	FinishedAt     *string `json:"finished_at,omitempty"`
	CreatedAt      *string `json:"created_at,omitempty"`
}

type wireChatTreeLink struct {
	ChatID string `json:"chat_id"`
	Title  string `json:"title"`
}

type wireChatTree struct {
	ChatID    string            `json:"chat_id"`
	Type      string            `json:"type"`
	Title     string            `json:"title"`
	AgentID   *string           `json:"agent_id"`
	AgentName *string           `json:"agent_name"`
	Status    *string           `json:"status"`
	Depth     int               `json:"depth"`
	Parent    *wireChatTreeLink `json:"parent"`
	Origin    *wireChatTreeLink `json:"origin"`
	Archived  bool              `json:"archived"`
	Deleted   bool              `json:"deleted"`
	Own       bool              `json:"own"`
}

func toWireActivityConversationRow(r analytics.ActivityConversationRow) wireActivityConversationRow {
	return wireActivityConversationRow{
		Internal:       r.Internal,
		ID:             r.ID,
		Title:          r.Title,
		Owner:          r.Owner,
		Agent:          r.Agent,
		Thread:         r.Thread,
		CreatedAt:      r.CreatedAt,
		LastActivityAt: r.LastActivityAt,
		Messages:       r.Messages,
		Runs:           r.Runs,
		OpenRuns:       r.OpenRuns,
		FailedRuns:     r.FailedRuns,
		Archived:       r.Archived,
		Deleted:        r.Deleted,
		TokensIn:       r.InputTokens,
		TokensOut:      r.OutputTokens,
		CostUSD:        r.CostUSD,
		Errors:         r.Errors,
		Calls:          r.Calls,
		ToolCalls:      r.ToolCalls,
	}
}

func nonEmptyOptPtr(p *string) *string {
	if p == nil {
		return nil
	}
	s := strings.TrimSpace(*p)
	if s == "" {
		return nil
	}
	return &s
}

func firstNonEmptyOptPtr(candidates ...*string) *string {
	for _, c := range candidates {
		if out := nonEmptyOptPtr(c); out != nil {
			return out
		}
	}
	return nil
}

func mapV09SubagentStatus(raw *string) *string {
	if raw == nil {
		return nil
	}
	s := strings.TrimSpace(*raw)
	if s == "" {
		return nil
	}
	switch s {
	case "spawning":
		s = "queued"
	case "waiting_approval":
		s = "running"
	}
	return &s
}

func buildModelRouteLookup(pool *pgxpool.Pool) runtime.ModelRouteLookup {
	return func(ctx context.Context, orgID, modelRoute string) (*runtime.ModelRouteInfo, error) {
		if pool == nil || !crypto.IsUUID(orgID) || strings.TrimSpace(modelRoute) == "" {
			return nil, nil
		}
		var provider string
		var ctxWindow int32
		err := pool.QueryRow(ctx, `
			SELECT provider, COALESCE(context_window, 0)::int
			FROM model_routes
			WHERE org_id = $1::uuid
			  AND enabled = true
			  AND (model = $2 OR alias = $2)
			LIMIT 1
		`, orgID, strings.TrimSpace(modelRoute)).Scan(&provider, &ctxWindow)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		proto := harnesspb.ModelProtocol_MODEL_PROTOCOL_OPENAI_CHAT
		lp := strings.ToLower(strings.TrimSpace(provider))
		switch {
		case strings.Contains(lp, "anthropic"):
			proto = harnesspb.ModelProtocol_MODEL_PROTOCOL_ANTHROPIC_MESSAGES
		case strings.Contains(lp, "responses"):
			proto = harnesspb.ModelProtocol_MODEL_PROTOCOL_OPENAI_RESPONSES
		}
		return &runtime.ModelRouteInfo{
			Protocol:      proto,
			ContextWindow: ctxWindow,
		}, nil
	}
}

func buildSnapshotProviders(
	pool *pgxpool.Pool,
	cfg *config.Config,
	build BuildInfo,
	authStore *auth.Store,
	scimStore *scim.Store,
	orgStore *org.Store,
	projectsStore *projects.Store,
	machinesStore *machines.Store,
	appsSvc *apps.Service,
	skillsStore *skills.Store,
	routinesStore *routines.Store,
	analyticsStore *analytics.Store,
	liveHub *hub.LiveHub,
	rt *runtime.Runtime,
	runtimeStore *runtime.Store,
	gwClient *gateway.Client,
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
			return json.Marshal(u.Info())
		},
		MemberConnections: func(ctx context.Context, orgID, userID string) (int, json.RawMessage, error) {
			if gwClient == nil || authStore == nil {
				return 0, json.RawMessage("[]"), nil
			}
			u, err := authStore.GetUser(ctx, userID)
			if err != nil || u == nil {
				return 0, json.RawMessage("[]"), nil
			}
			sum, err := gwClient.MemberConnections(ctx, gateway.CallerIdentity{
				OrgID:  orgID,
				UserID: userID,
				Email:  u.Email,
				Role:   u.Role,
				Teams:  memberTeamsFromDB(ctx, pool, orgID, userID),
				Roles:  u.OIDCRoles,
			})
			if err != nil || sum == nil {
				return 0, json.RawMessage("[]"), nil
			}
			conns := sum.Connections
			if conns == nil {
				conns = []gateway.MemberConnectionView{}
			}
			raw, err := json.Marshal(conns)
			if err != nil {
				return 0, nil, err
			}
			return sum.RequiredMissingCount, raw, nil
		},
		WorkProfiles: func(ctx context.Context, orgID, userID string) (json.RawMessage, error) {
			if runtimeStore == nil || authStore == nil {
				return json.RawMessage("[]"), nil
			}
			u, err := authStore.GetUser(ctx, userID)
			if err != nil || u == nil {
				return json.RawMessage("[]"), nil
			}
			rows, err := runtimeStore.ListProfiles(ctx, orgID, true)
			if err != nil {
				return nil, err
			}
			out := make([]runtime.MemberProfileView, 0, len(rows))
			for _, p := range rows {
				allowed := len(p.AllowedRoles) == 0 || u.Role == "admin"
				if !allowed {
					for _, reqRole := range p.AllowedRoles {
						if slices.Contains(u.OIDCRoles, reqRole) {
							allowed = true
							break
						}
					}
				}
				if allowed {
					out = append(out, p.MemberView())
				}
			}
			return json.Marshal(out)
		},
		AdminProfiles: func(ctx context.Context, orgID, userID string) (json.RawMessage, error) {
			if runtimeStore == nil || authStore == nil {
				return json.RawMessage("[]"), nil
			}
			u, err := authStore.GetUser(ctx, userID)
			if err != nil || u == nil || u.Role != "admin" {
				return json.RawMessage("[]"), nil
			}
			rows, err := runtimeStore.ListProfiles(ctx, orgID, false)
			if err != nil {
				return nil, err
			}
			if rows == nil {
				rows = []runtime.ProfileRow{}
			}
			return json.Marshal(rows)
		},
		Harnesses: func(ctx context.Context, orgID, userID string) (json.RawMessage, error) {
			if runtimeStore == nil || authStore == nil {
				return json.RawMessage("[]"), nil
			}
			u, err := authStore.GetUser(ctx, userID)
			if err != nil || u == nil || u.Role != "admin" {
				return json.RawMessage("[]"), nil
			}
			rows, err := runtimeStore.ListHarnesses(ctx, orgID, true)
			if err != nil {
				return nil, err
			}
			if rows == nil {
				rows = []runtime.HarnessRow{}
			}
			return json.Marshal(rows)
		},
		AdminIntegrations: func(ctx context.Context, orgID, userID string) (string, json.RawMessage, error) {
			if gwClient == nil || authStore == nil {
				return "", json.RawMessage("[]"), nil
			}
			u, err := authStore.GetUser(ctx, userID)
			if err != nil || u == nil || u.Role != "admin" {
				return "", json.RawMessage("[]"), nil
			}
			rolePrefix, raw, err := gwClient.AdminIntegrations(ctx, gateway.CallerIdentity{
				OrgID:  orgID,
				UserID: userID,
				Email:  u.Email,
				Role:   u.Role,
				Teams:  memberTeamsFromDB(ctx, pool, orgID, userID),
				Roles:  u.OIDCRoles,
			})
			if err != nil {
				return "", nil, err
			}
			return rolePrefix, raw, nil
		},
		AdminLLMConfig: func(ctx context.Context, orgID, userID string) (json.RawMessage, json.RawMessage, error) {
			if gwClient == nil || authStore == nil {
				return json.RawMessage("[]"), json.RawMessage("[]"), nil
			}
			u, err := authStore.GetUser(ctx, userID)
			if err != nil || u == nil || u.Role != "admin" {
				return json.RawMessage("[]"), json.RawMessage("[]"), nil
			}
			providers, routes, err := gwClient.AdminLLMConfig(ctx, gateway.CallerIdentity{
				OrgID:  orgID,
				UserID: userID,
				Email:  u.Email,
				Role:   u.Role,
				Teams:  memberTeamsFromDB(ctx, pool, orgID, userID),
				Roles:  u.OIDCRoles,
			})
			if err != nil {
				return nil, nil, err
			}
			return providers, routes, nil
		},
		AdminIdentity: func(ctx context.Context, orgID, userID string) (json.RawMessage, json.RawMessage, string, error) {
			if authStore == nil {
				return json.RawMessage("[]"), json.RawMessage("[]"), "", nil
			}
			u, err := authStore.GetUser(ctx, userID)
			if err != nil || u == nil || u.Role != "admin" {
				return json.RawMessage("[]"), json.RawMessage("[]"), "", nil
			}
			providers, err := effectiveAdminAuthProviders(ctx, authStore, cfg, orgID)
			if err != nil {
				return nil, nil, "", err
			}
			providersJSON, err := json.Marshal(providers)
			if err != nil {
				return nil, nil, "", err
			}
			var tokens []scim.SCIMToken
			if scimStore != nil {
				tokens, err = scimStore.ListTokens(ctx, orgID)
				if err != nil {
					return nil, nil, "", err
				}
			}
			if tokens == nil {
				tokens = []scim.SCIMToken{}
			}
			tokensJSON, err := json.Marshal(tokens)
			if err != nil {
				return nil, nil, "", err
			}
			baseURL := ""
			if cfg != nil {
				if origin := strings.TrimRight(strings.TrimSpace(cfg.APIURL), "/"); origin != "" {
					baseURL = origin + "/scim/v2"
				}
			}
			return providersJSON, tokensJSON, baseURL, nil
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
			infos := make([]wireMachineInfo, 0, len(rows))
			for _, r := range rows {
				connected := liveHub != nil && liveHub.MachineOnline(r.MachineID)
				name := ""
				if r.Label != nil && strings.TrimSpace(*r.Label) != "" {
					name = strings.TrimSpace(*r.Label)
				} else if liveHub != nil {
					name = strings.TrimSpace(liveHub.MachineLabel(r.MachineID))
				}
				if name == "" {
					name = r.MachineID
				}
				infos = append(infos, wireMachineInfo{
					MachineID:        r.MachineID,
					Name:             name,
					OS:               nonEmptyOptPtr(r.OS),
					OSVersion:        nonEmptyOptPtr(r.OSVersion),
					AppVersion:       nonEmptyOptPtr(r.AppVersion),
					LastIP:           nonEmptyOptPtr(r.LastIP),
					FirstConnectedAt: r.FirstConnectedAt,
					LastConnectedAt:  r.LastConnectedAt,
					LastSeenAt:       r.LastSeenAt,
					Connected:        connected,
				})
			}
			sort.SliceStable(infos, func(i, j int) bool {
				if infos[i].Connected != infos[j].Connected {
					return infos[i].Connected
				}
				return infos[i].LastSeenAt > infos[j].LastSeenAt
			})
			return json.Marshal(infos)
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
			rows, err := analyticsStore.ListAgents(ctx, orgID, userID, isAdmin, true, "")
			if err != nil {
				return nil, err
			}
			return json.Marshal(rows)
		},
		Routines: func(ctx context.Context, orgID, userID, agentID string) (json.RawMessage, error) {
			if routinesStore == nil {
				return json.RawMessage("[]"), nil
			}
			var rows []routines.Routine
			var err error
			if agentID != "" {
				rows, err = routinesStore.ListForAgent(ctx, orgID, userID, agentID)
			} else {
				rows, err = routinesStore.List(ctx, orgID, userID)
			}
			if err != nil {
				return nil, err
			}
			out := make([]wireRoutine, 0, len(rows))
			for _, r := range rows {
				out = append(out, toWireRoutine(r))
			}
			return json.Marshal(out)
		},
		MemberRoutines: func(ctx context.Context, orgID, userID string) (json.RawMessage, error) {
			if routinesStore == nil {
				return json.RawMessage("[]"), nil
			}
			rows, err := routinesStore.List(ctx, orgID, userID)
			if err != nil {
				return nil, err
			}
			out := make([]wireRoutine, 0, len(rows))
			for _, r := range rows {
				out = append(out, toWireRoutine(r))
			}
			return json.Marshal(out)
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
		SubagentTree: func(ctx context.Context, orgID, chatID string) (json.RawMessage, error) {
			if pool == nil || !crypto.IsUUID(chatID) {
				return json.RawMessage("[]"), nil
			}
			v09Rows, err := pool.Query(ctx,
				`WITH RECURSIVE start_chat AS (
				   SELECT c.id, c.org_id, c.title, c.generating, c.profile_id, c.parent_chat_id, c.subagent_run_id
				   FROM chats c
				   WHERE c.id = $1::uuid AND ($2::text = '' OR c.org_id = $2::uuid)
				 ),
				 start_sr AS (
				   SELECT sr.id, sr.parent_chat_id, sr.child_chat_id, sr.parent_subagent_id, sr.profile_id,
				          sr.role, sr.mode, sr.prompt, sr.result_text, sr.error_text,
				          sr.depth, sr.status, sr.started_at, sr.completed_at, sr.created_at
				   FROM subagent_runs sr
				   JOIN start_chat sc ON sr.id = sc.subagent_run_id OR sr.child_chat_id = sc.id
				   ORDER BY (sr.id = sc.subagent_run_id) DESC, sr.created_at DESC
				   LIMIT 1
				 ),
				 sr_desc AS (
				   SELECT sr.id, sr.parent_chat_id, sr.child_chat_id, sr.parent_subagent_id,
				          sr.profile_id, sr.role, sr.mode, sr.prompt, sr.result_text, sr.error_text,
				          sr.depth, sr.status, sr.started_at, sr.completed_at, sr.created_at, 1 AS hop
				   FROM subagent_runs sr
				   JOIN start_chat sc ON true
				   LEFT JOIN start_sr ssr ON true
				   WHERE (
				     ssr.id IS NOT NULL AND sr.parent_subagent_id = ssr.id
				   ) OR (
				     ssr.id IS NULL AND sr.parent_chat_id = sc.id AND sr.parent_subagent_id IS NULL
				   )
				   UNION ALL
				   SELECT child.id, child.parent_chat_id, child.child_chat_id, child.parent_subagent_id,
				          child.profile_id, child.role, child.mode, child.prompt, child.result_text, child.error_text,
				          child.depth, child.status, child.started_at, child.completed_at, child.created_at, p.hop + 1
				   FROM subagent_runs child
				   JOIN sr_desc p ON child.parent_subagent_id = p.id
				   WHERE p.hop < 8
				 ),
				 chat_desc AS (
				   SELECT c.id, c.parent_chat_id, c.title, c.generating, c.profile_id, 1 AS depth
				   FROM chats c
				   JOIN start_chat sc ON c.parent_chat_id = sc.id
				   LEFT JOIN start_sr ssr ON true
				   WHERE ssr.id IS NULL
				     AND c.subagent_run_id IS NULL
				     AND c.deleted_at IS NULL
				     AND NOT EXISTS (SELECT 1 FROM subagent_runs srx WHERE srx.child_chat_id = c.id)
				   UNION ALL
				   SELECT c.id, c.parent_chat_id, c.title, c.generating, c.profile_id, cd.depth + 1
				   FROM chats c
				   JOIN chat_desc cd ON c.parent_chat_id = cd.id
				   WHERE c.subagent_run_id IS NULL
				     AND c.deleted_at IS NULL
				     AND cd.depth < 8
				     AND NOT EXISTS (SELECT 1 FROM subagent_runs srx WHERE srx.child_chat_id = c.id)
				 )
				 SELECT node_thread_id, node_chat_id, node_parent_thread_id, node_agent_name, node_title, node_depth, node_status,
				        node_run_id, node_role, node_mode, node_run_status, node_child_chat_id,
				        node_prompt, node_result_summary, node_error_message,
				        node_started_at, node_finished_at, node_created_at
				 FROM (
				   SELECT sc.id::text AS node_thread_id,
				          sc.id::text AS node_chat_id,
				          COALESCE(psr.child_chat_id, ssr.parent_chat_id, sc.parent_chat_id)::text AS node_parent_thread_id,
				          CASE
				            WHEN ssr.id IS NOT NULL THEN COALESCE(NULLIF(sp_sr.label, ''), NULLIF(sp_chat.label, ''), NULLIF(sp_sr.slug, ''), NULLIF(sp_chat.slug, ''), NULLIF(ssr.role, ''), 'Subagent')
				            ELSE COALESCE(NULLIF(sp_chat.label, ''), NULLIF(sp_chat.slug, ''), 'Assistant')
				          END AS node_agent_name,
				          CASE
				            WHEN ssr.id IS NOT NULL THEN COALESCE(NULLIF(sc.title, ''), NULLIF(ssr.role, ''), '')
				            ELSE COALESCE(sc.title, '')
				          END AS node_title,
				          COALESCE(ssr.depth, CASE WHEN sc.parent_chat_id IS NOT NULL OR sc.subagent_run_id IS NOT NULL THEN 1 ELSE 0 END) AS node_depth,
				          CASE
				            WHEN ssr.id IS NOT NULL THEN ssr.status
				            ELSE CASE WHEN sc.generating THEN 'running' ELSE NULL END
				          END AS node_status,
				          ssr.id::text AS node_run_id,
				          NULLIF(ssr.role, '') AS node_role,
				          NULLIF(ssr.mode, '') AS node_mode,
				          ssr.status AS node_run_status,
				          COALESCE(ssr.child_chat_id, CASE WHEN ssr.id IS NOT NULL THEN sc.id ELSE NULL END)::text AS node_child_chat_id,
				          NULLIF(LEFT(COALESCE(ssr.prompt, ''), 500), '') AS node_prompt,
				          NULLIF(LEFT(COALESCE(ssr.result_text, ''), 500), '') AS node_result_summary,
				          NULLIF(LEFT(COALESCE(ssr.error_text, ''), 500), '') AS node_error_message,
				          ssr.started_at AS node_started_at,
				          ssr.completed_at AS node_finished_at,
				          ssr.created_at AS node_created_at,
				          sc.id::text AS sort_id
				   FROM start_chat sc
				   LEFT JOIN start_sr ssr ON true
				   LEFT JOIN subagent_runs psr ON psr.id = ssr.parent_subagent_id
				   LEFT JOIN profiles sp_chat ON sp_chat.id = sc.profile_id
				   LEFT JOIN profiles sp_sr ON sp_sr.id = ssr.profile_id
				   WHERE ssr.id IS NOT NULL
				      OR sc.parent_chat_id IS NOT NULL
				      OR sc.subagent_run_id IS NOT NULL
				      OR EXISTS (SELECT 1 FROM sr_desc)
				      OR EXISTS (SELECT 1 FROM chat_desc)
				   UNION ALL
				   SELECT COALESCE(sd.child_chat_id, cc.id, sd.id)::text AS node_thread_id,
				          COALESCE(sd.child_chat_id, cc.id, sd.parent_chat_id)::text AS node_chat_id,
				          COALESCE(psr.child_chat_id, sd.parent_chat_id)::text AS node_parent_thread_id,
				          COALESCE(NULLIF(dp.label, ''), NULLIF(cp.label, ''), NULLIF(dp.slug, ''), NULLIF(cp.slug, ''), NULLIF(sd.role, ''), 'Subagent') AS node_agent_name,
				          COALESCE(NULLIF(cc.title, ''), NULLIF(sd.role, ''), '') AS node_title,
				          sd.depth AS node_depth,
				          CASE WHEN cc.deleted_at IS NOT NULL THEN 'cancelled' ELSE sd.status END AS node_status,
				          sd.id::text AS node_run_id,
				          NULLIF(sd.role, '') AS node_role,
				          NULLIF(sd.mode, '') AS node_mode,
				          CASE WHEN cc.deleted_at IS NOT NULL THEN 'cancelled' ELSE sd.status END AS node_run_status,
				          COALESCE(sd.child_chat_id, cc.id)::text AS node_child_chat_id,
				          NULLIF(LEFT(COALESCE(sd.prompt, ''), 500), '') AS node_prompt,
				          NULLIF(LEFT(COALESCE(sd.result_text, ''), 500), '') AS node_result_summary,
				          NULLIF(LEFT(COALESCE(sd.error_text, ''), 500), '') AS node_error_message,
				          sd.started_at AS node_started_at,
				          sd.completed_at AS node_finished_at,
				          sd.created_at AS node_created_at,
				          COALESCE(sd.child_chat_id, cc.id, sd.id)::text AS sort_id
				   FROM sr_desc sd
				   LEFT JOIN LATERAL (
				     SELECT cc2.id, cc2.title, cc2.profile_id, cc2.deleted_at
				     FROM chats cc2
				     WHERE cc2.id = sd.child_chat_id OR cc2.subagent_run_id = sd.id
				     ORDER BY (cc2.id = sd.child_chat_id) DESC
				     LIMIT 1
				   ) cc ON true
				   LEFT JOIN subagent_runs psr ON psr.id = sd.parent_subagent_id
				   LEFT JOIN profiles dp ON dp.id = sd.profile_id
				   LEFT JOIN profiles cp ON cp.id = cc.profile_id
				   UNION ALL
				   SELECT cd.id::text AS node_thread_id,
				          cd.id::text AS node_chat_id,
				          cd.parent_chat_id::text AS node_parent_thread_id,
				          COALESCE(NULLIF(cp.label, ''), NULLIF(cp.slug, ''), 'Subagent') AS node_agent_name,
				          COALESCE(cd.title, '') AS node_title,
				          cd.depth AS node_depth,
				          CASE WHEN cd.generating THEN 'running' ELSE NULL END AS node_status,
				          NULL::text AS node_run_id,
				          NULL::text AS node_role,
				          NULL::text AS node_mode,
				          NULL::text AS node_run_status,
				          NULL::text AS node_child_chat_id,
				          NULL::text AS node_prompt,
				          NULL::text AS node_result_summary,
				          NULL::text AS node_error_message,
				          NULL::timestamptz AS node_started_at,
				          NULL::timestamptz AS node_finished_at,
				          NULL::timestamptz AS node_created_at,
				          cd.id::text AS sort_id
				   FROM chat_desc cd
				   LEFT JOIN profiles cp ON cp.id = cd.profile_id
				 ) tree_nodes
				 ORDER BY node_depth, sort_id`,
				chatID, orgID,
			)
			if err != nil {
				return nil, err
			}
			v09Nodes := make([]wireSubagentNode, 0)
			for v09Rows.Next() {
				var n wireSubagentNode
				var startedAt, finishedAt, createdAt *time.Time
				if err := v09Rows.Scan(
					&n.ThreadID, &n.ChatID, &n.ParentThreadID, &n.AgentName, &n.Title, &n.Depth, &n.Status,
					&n.RunID, &n.Role, &n.Mode, &n.RunStatus, &n.ChildChatID,
					&n.Prompt, &n.ResultSummary, &n.ErrorMessage,
					&startedAt, &finishedAt, &createdAt,
				); err != nil {
					v09Rows.Close()
					return nil, err
				}
				if startedAt != nil {
					s := startedAt.UTC().Format(time.RFC3339)
					n.StartedAt = &s
				}
				if finishedAt != nil {
					s := finishedAt.UTC().Format(time.RFC3339)
					n.FinishedAt = &s
				}
				if createdAt != nil {
					s := createdAt.UTC().Format(time.RFC3339)
					n.CreatedAt = &s
				}
				n.Status = mapV09SubagentStatus(n.Status)
				v09Nodes = append(v09Nodes, n)
			}
			v09Rows.Close()
			if err := v09Rows.Err(); err != nil {
				return nil, err
			}
			if len(v09Nodes) > 0 {
				return json.Marshal(v09Nodes)
			}

			rows, err := pool.Query(ctx,
				`WITH RECURSIVE subtree AS (
				   SELECT t.id, t.chat_id, t.parent_thread_id, t.agent_id, t.title, t.depth
				   FROM agent_threads t
				   JOIN chats root_c ON root_c.id = t.chat_id
				   WHERE t.chat_id = $1::uuid AND ($2::text = '' OR root_c.org_id = $2::uuid)
				   UNION ALL
				   SELECT c.id, c.chat_id, c.parent_thread_id, c.agent_id, c.title, c.depth
				   FROM agent_threads c
				   JOIN subtree p ON c.parent_thread_id = p.id
				 )
				 SELECT s.id::text AS thread_id,
				        s.chat_id::text AS chat_id,
				        s.parent_thread_id::text AS parent_thread_id,
				        a.name AS agent_name,
				        COALESCE(NULLIF(sc.title, ''), s.title, '') AS title,
				        s.depth,
				        (SELECT r.status FROM agent_runs r
				         WHERE r.thread_id = s.id
				         ORDER BY r.created_at DESC, r.id DESC
				         LIMIT 1) AS status
				 FROM subtree s
				 JOIN agents a ON a.id = s.agent_id
				 LEFT JOIN chats sc ON sc.id = s.chat_id
				 ORDER BY s.depth, s.id`,
				chatID, orgID,
			)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			nodes := make([]wireSubagentNode, 0)
			for rows.Next() {
				var n wireSubagentNode
				if err := rows.Scan(&n.ThreadID, &n.ChatID, &n.ParentThreadID, &n.AgentName, &n.Title, &n.Depth, &n.Status); err != nil {
					return nil, err
				}
				nodes = append(nodes, n)
			}
			if err := rows.Err(); err != nil {
				return nil, err
			}
			return json.Marshal(nodes)
		},
		ChatTree: func(ctx context.Context, orgID, chatID, viewerUserID string) (json.RawMessage, error) {
			if pool == nil || !crypto.IsUUID(chatID) {
				return nil, nil
			}
			var chatTitle, chatType string
			var archived, deleted, own, generating bool
			var profileID, profileLabel, profileSlug, chatParentID, chatParentTitle *string
			err := pool.QueryRow(ctx,
				`SELECT COALESCE(c.title, ''),
				        c.archived_at IS NOT NULL AS archived,
				        c.deleted_at IS NOT NULL AS deleted,
				        c.user_id::text = $2 AS own,
				        c.generating,
				        c.type,
				        c.profile_id::text,
				        pr.label,
				        pr.slug,
				        c.parent_chat_id::text,
				        pp.title
				 FROM chats c
				 LEFT JOIN profiles pr ON pr.id = c.profile_id
				 LEFT JOIN chats pp ON pp.id = c.parent_chat_id
				 WHERE c.id = $1::uuid AND ($3::text = '' OR c.org_id = $3::uuid)`,
				chatID, viewerUserID, orgID,
			).Scan(&chatTitle, &archived, &deleted, &own, &generating, &chatType, &profileID, &profileLabel, &profileSlug, &chatParentID, &chatParentTitle)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}

			var srID, srRole, srStatus, srProfID, srProfLabel, srProfSlug *string
			var srParentChatID, srParentTitle, srOriginChatID, srOriginTitle *string
			var srDepth *int
			srErr := pool.QueryRow(ctx,
				`SELECT sr.id::text, sr.role, sr.status, sr.depth,
				        sr.profile_id::text, srp.label, srp.slug,
				        COALESCE(psr.child_chat_id, sr.parent_chat_id, c.parent_chat_id)::text AS parent_chat_id,
				        COALESCE(pc.title, '') AS parent_title,
				        COALESCE(sr.parent_chat_id, c.parent_chat_id)::text AS origin_chat_id,
				        COALESCE(oc.title, '') AS origin_title
				 FROM chats c
				 LEFT JOIN LATERAL (
				   SELECT sr2.*
				   FROM subagent_runs sr2
				   WHERE sr2.id = c.subagent_run_id OR sr2.child_chat_id = c.id
				   ORDER BY (sr2.id = c.subagent_run_id) DESC, sr2.created_at DESC
				   LIMIT 1
				 ) sr ON true
				 LEFT JOIN subagent_runs psr ON psr.id = sr.parent_subagent_id
				 LEFT JOIN profiles srp ON srp.id = sr.profile_id
				 LEFT JOIN chats pc ON pc.id = COALESCE(psr.child_chat_id, sr.parent_chat_id, c.parent_chat_id)
				 LEFT JOIN chats oc ON oc.id = COALESCE(sr.parent_chat_id, c.parent_chat_id)
				 WHERE c.id = $1::uuid
				   AND (c.subagent_run_id IS NOT NULL OR sr.id IS NOT NULL
				        OR (c.type = 'user' AND c.parent_chat_id IS NOT NULL AND NOT c.internal))
				 LIMIT 1`,
				chatID,
			).Scan(
				&srID, &srRole, &srStatus, &srDepth,
				&srProfID, &srProfLabel, &srProfSlug,
				&srParentChatID, &srParentTitle,
				&srOriginChatID, &srOriginTitle,
			)
			if srErr == nil {
				treeTitle := chatTitle
				if strings.TrimSpace(treeTitle) == "" && srRole != nil {
					treeTitle = strings.TrimSpace(*srRole)
				}
				agentIDPtr := firstNonEmptyOptPtr(profileID, srProfID)
				agentNamePtr := firstNonEmptyOptPtr(profileLabel, srProfLabel, profileSlug, srProfSlug, srRole)
				statusPtr := mapV09SubagentStatus(srStatus)
				if statusPtr == nil && generating {
					s := "running"
					statusPtr = &s
				}
				depth := 1
				if srDepth != nil && *srDepth > 0 {
					depth = *srDepth
				}
				tree := wireChatTree{
					ChatID:    chatID,
					Type:      "subagent",
					Title:     treeTitle,
					AgentID:   agentIDPtr,
					AgentName: agentNamePtr,
					Status:    statusPtr,
					Depth:     depth,
					Archived:  archived,
					Deleted:   deleted,
					Own:       own,
				}
				if srParentChatID != nil && *srParentChatID != "" {
					pt := ""
					if srParentTitle != nil {
						pt = *srParentTitle
					}
					tree.Parent = &wireChatTreeLink{ChatID: *srParentChatID, Title: pt}
				}
				if srOriginChatID != nil && *srOriginChatID != "" {
					ot := ""
					if srOriginTitle != nil {
						ot = *srOriginTitle
					}
					tree.Origin = &wireChatTreeLink{ChatID: *srOriginChatID, Title: ot}
				}
				return json.Marshal(tree)
			}
			if !errors.Is(srErr, pgx.ErrNoRows) {
				return nil, srErr
			}

			var threadType, threadTitle, agentID, agentName string
			var depth int
			var runStatus, parentChatID, parentTitle, originChatID, originTitle *string
			err = pool.QueryRow(ctx,
				`SELECT t.type,
				        COALESCE(NULLIF(tc.title, ''), t.title, '') AS title,
				        t.depth,
				        t.agent_id::text AS agent_id,
				        a.name AS agent_name,
				        (SELECT r.status FROM agent_runs r
				         WHERE r.thread_id = t.id
				         ORDER BY r.created_at DESC, r.id DESC
				         LIMIT 1) AS run_status,
				        p.chat_id::text AS parent_chat_id,
				        COALESCE(NULLIF(pc.title, ''), p.title, '') AS parent_title,
				        o.chat_id::text AS origin_chat_id,
				        COALESCE(NULLIF(oc.title, ''), o.title, '') AS origin_title
				 FROM agent_threads t
				 JOIN agents a ON a.id = t.agent_id
				 LEFT JOIN chats tc ON tc.id = t.chat_id
				 LEFT JOIN agent_threads p ON p.id = t.parent_thread_id AND p.execution_role <> 'coordinator'
				 LEFT JOIN chats pc ON pc.id = p.chat_id
				 LEFT JOIN agent_threads o ON o.id = t.origin_thread_id AND o.execution_role <> 'coordinator'
				 LEFT JOIN chats oc ON oc.id = o.chat_id
				 WHERE t.chat_id = $1::uuid
				 LIMIT 1`,
				chatID,
			).Scan(
				&threadType, &threadTitle, &depth, &agentID, &agentName, &runStatus,
				&parentChatID, &parentTitle, &originChatID, &originTitle,
			)
			if errors.Is(err, pgx.ErrNoRows) {
				if chatType == "" {
					chatType = "user"
				}
				depth := 0
				tree := wireChatTree{
					ChatID:   chatID,
					Type:     chatType,
					Title:    chatTitle,
					Depth:    depth,
					Archived: archived,
					Deleted:  deleted,
					Own:      own,
				}
				if chatParentID != nil && *chatParentID != "" {
					if chatType == "routine" || chatType == "subagent" {
						tree.Depth = 1
					}
					pt := ""
					if chatParentTitle != nil {
						pt = *chatParentTitle
					}
					tree.Parent = &wireChatTreeLink{ChatID: *chatParentID, Title: pt}
				}
				if chatType == "user" {
					var originChatID, originChatTitle string
					err := pool.QueryRow(ctx,
						`SELECT c.id::text, COALESCE(c.title, '')
						 FROM chats c
						 WHERE c.parent_chat_id = $1::uuid AND c.type = 'routine'
						 ORDER BY c.created_at DESC, c.id DESC
						 LIMIT 1`,
						chatID,
					).Scan(&originChatID, &originChatTitle)
					if err == nil {
						tree.Origin = &wireChatTreeLink{ChatID: originChatID, Title: originChatTitle}
					} else if !errors.Is(err, pgx.ErrNoRows) {
						return nil, err
					}
				}
				return json.Marshal(tree)
			}
			if err != nil {
				return nil, err
			}
			if threadType == "" {
				threadType = "user"
			}
			tree := wireChatTree{
				ChatID:    chatID,
				Type:      threadType,
				Title:     threadTitle,
				AgentID:   &agentID,
				AgentName: &agentName,
				Status:    runStatus,
				Depth:     depth,
				Archived:  archived,
				Deleted:   deleted,
				Own:       own,
			}
			if parentChatID != nil && *parentChatID != "" {
				pt := ""
				if parentTitle != nil {
					pt = *parentTitle
				}
				tree.Parent = &wireChatTreeLink{ChatID: *parentChatID, Title: pt}
			}
			if originChatID != nil && *originChatID != "" {
				ot := ""
				if originTitle != nil {
					ot = *originTitle
				}
				tree.Origin = &wireChatTreeLink{ChatID: *originChatID, Title: ot}
			}
			return json.Marshal(tree)
		},
		TreeAffectedChats: func(ctx context.Context, orgID, chatID string) ([]string, error) {
			if pool == nil || !crypto.IsUUID(chatID) {
				return nil, nil
			}
			v09Rows, err := pool.Query(ctx,
				`WITH RECURSIVE start_chat AS (
				   SELECT c.id, c.parent_chat_id, c.subagent_run_id
				   FROM chats c
				   WHERE c.id = $1::uuid AND ($2::text = '' OR c.org_id = $2::uuid)
				 ),
				 v09_sr_up AS (
				   SELECT sr.id, sr.parent_chat_id, sr.child_chat_id, sr.parent_subagent_id, 0 AS depth
				   FROM subagent_runs sr
				   JOIN start_chat sc ON sr.id = sc.subagent_run_id OR sr.child_chat_id = sc.id
				   UNION ALL
				   SELECT p.id, p.parent_chat_id, p.child_chat_id, p.parent_subagent_id, u.depth + 1
				   FROM subagent_runs p
				   JOIN v09_sr_up u ON p.id = u.parent_subagent_id
				   WHERE u.depth < 16
				 ),
				 v09_sr_down AS (
				   SELECT sr.id, sr.parent_chat_id, sr.child_chat_id, sr.parent_subagent_id, 0 AS depth
				   FROM subagent_runs sr
				   JOIN start_chat sc ON sr.parent_chat_id = sc.id OR sr.child_chat_id = sc.id OR sr.id = sc.subagent_run_id
				   UNION ALL
				   SELECT c.id, c.parent_chat_id, c.child_chat_id, c.parent_subagent_id, d.depth + 1
				   FROM subagent_runs c
				   JOIN v09_sr_down d ON c.parent_subagent_id = d.id
				   WHERE d.depth < 16
				 ),
				 v09_chats_up AS (
				   SELECT sc.id, sc.parent_chat_id, 0 AS depth
				   FROM start_chat sc
				   UNION ALL
				   SELECT pc.id, pc.parent_chat_id, cu.depth + 1
				   FROM chats pc
				   JOIN v09_chats_up cu ON pc.id = cu.parent_chat_id
				   WHERE cu.depth < 16
				 ),
				 v09_chats_down AS (
				   SELECT sc.id, 0 AS depth
				   FROM start_chat sc
				   UNION ALL
				   SELECT cc.id, cd.depth + 1
				   FROM chats cc
				   JOIN v09_chats_down cd ON cc.parent_chat_id = cd.id
				   WHERE cd.depth < 16
				 )
				 SELECT DISTINCT chat_id::text
				 FROM (
				   SELECT u.parent_chat_id AS chat_id FROM v09_sr_up u
				   UNION ALL
				   SELECT u.child_chat_id AS chat_id FROM v09_sr_up u
				   UNION ALL
				   SELECT d.parent_chat_id AS chat_id FROM v09_sr_down d
				   UNION ALL
				   SELECT d.child_chat_id AS chat_id FROM v09_sr_down d
				   UNION ALL
				   SELECT cu.parent_chat_id AS chat_id FROM v09_chats_up cu
				   UNION ALL
				   SELECT cd.id AS chat_id FROM v09_chats_down cd
				 ) affected
				 WHERE chat_id IS NOT NULL AND chat_id <> $1::uuid`,
				chatID, orgID,
			)
			if err != nil {
				return nil, err
			}
			v09Out := make([]string, 0)
			for v09Rows.Next() {
				var cid string
				if err := v09Rows.Scan(&cid); err != nil {
					v09Rows.Close()
					return nil, err
				}
				v09Out = append(v09Out, cid)
			}
			v09Rows.Close()
			if err := v09Rows.Err(); err != nil {
				return nil, err
			}
			if len(v09Out) > 0 {
				return v09Out, nil
			}

			rows, err := pool.Query(ctx,
				`WITH RECURSIVE up AS (
				   SELECT t.id, t.parent_thread_id, t.chat_id
				   FROM agent_threads t
				   JOIN chats c ON c.id = t.chat_id
				   WHERE t.chat_id = $1::uuid AND ($2::text = '' OR c.org_id = $2::uuid)
				   UNION ALL
				   SELECT p.id, p.parent_thread_id, p.chat_id
				   FROM agent_threads p
				   JOIN up ON p.id = up.parent_thread_id
				 ),
				 self_thread AS (
				   SELECT t.id
				   FROM agent_threads t
				   JOIN chats c ON c.id = t.chat_id
				   WHERE t.chat_id = $1::uuid AND ($2::text = '' OR c.org_id = $2::uuid)
				 )
				 SELECT DISTINCT chat_id::text
				 FROM (
				   SELECT chat_id FROM up
				   UNION
				   SELECT child.chat_id
				   FROM agent_threads child
				   JOIN self_thread st ON child.parent_thread_id = st.id
				   UNION
				   SELECT orig.chat_id
				   FROM agent_threads orig
				   JOIN self_thread st ON orig.origin_thread_id = st.id
				 ) affected
				 WHERE chat_id IS NOT NULL`,
				chatID, orgID,
			)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			out := make([]string, 0)
			for rows.Next() {
				var cid string
				if err := rows.Scan(&cid); err != nil {
					return nil, err
				}
				out = append(out, cid)
			}
			return out, rows.Err()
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
		ActivityList: func(ctx context.Context, user *auth.User, query hub.ActivityListQuery) (json.RawMessage, int, error) {
			if analyticsStore == nil || user == nil {
				return json.RawMessage("[]"), 0, nil
			}
			isAdmin := user.Role == "admin"
			ownerFilter := user.ID
			if isAdmin {
				ownerFilter = ""
			}
			days := 7
			switch query.Period {
			case "24h":
				days = 1
			case "30d":
				days = 30
			}
			from := time.Now().UTC().Add(-time.Duration(days) * 24 * time.Hour)
			rows, total, _, err := analyticsStore.ListConversations(ctx, analytics.ConversationFilters{
				OrgID:             user.OrgID,
				UserID:            ownerFilter,
				IncludeBackground: isAdmin && query.Background,
				From:              &from,
				AgentID:           query.AgentID,
				Query:             query.Query,
				Limit:             query.Limit,
				Offset:            0,
			})
			if err != nil {
				return nil, 0, err
			}
			out := make([]wireActivityConversationRow, 0, len(rows))
			for _, r := range rows {
				out = append(out, toWireActivityConversationRow(r))
			}
			b, err := json.Marshal(out)
			if err != nil {
				return nil, 0, err
			}
			return b, total, nil
		},
		ActivityConversation: func(ctx context.Context, user *auth.User, chatID string) (json.RawMessage, error) {
			if analyticsStore == nil || user == nil || !crypto.IsUUID(chatID) {
				return nil, nil
			}
			isAdmin := user.Role == "admin"
			detail, err := analyticsStore.GetConversationDetail(ctx, user.OrgID, user.ID, isAdmin, chatID, nil, 100)
			if err != nil || detail == nil {
				return nil, nil
			}
			snap := wireConversationSnapshot{
				Conversation:   detail.Conversation,
				RelatedThreads: detail.RelatedThreads,
				Items:          detail.Items,
				Events:         detail.Events,
				HasMore:        detail.HasMore,
			}
			return json.Marshal(snap)
		},
		ActivityRun: func(ctx context.Context, user *auth.User, runID string) (json.RawMessage, json.RawMessage, json.RawMessage, string, bool, error) {
			if analyticsStore == nil || user == nil || !crypto.IsUUID(runID) {
				return nil, nil, nil, "", false, nil
			}
			isAdmin := user.Role == "admin"
			row, thread, err := analyticsStore.GetRun(ctx, user.OrgID, user.ID, isAdmin, runID)
			if err != nil || row == nil {
				return nil, nil, nil, "", false, nil
			}
			wireRun := wireAgentRun{
				Internal:        row.Internal,
				ID:              row.ID,
				AgentID:         row.AgentID,
				ChatID:          row.ChatID,
				KagentAgent:     row.KagentAgent,
				UserID:          row.UserID,
				ThreadID:        row.ThreadID,
				RoutineID:       row.RoutineID,
				ParentRunID:     row.ParentRunID,
				DelegateAgentID: row.DelegateAgentID,
				Depth:           row.Depth,
				Trigger:         row.Trigger,
				Status:          row.Status,
				Summary:         row.Summary,
				ErrorCode:       row.ErrorCode,
				ErrorMessage:    row.ErrorMessage,
				ErrorStep:       row.ErrorStep,
				Tokens:          row.Tokens,
				StartedAt:       row.StartedAt,
				FinishedAt:      row.FinishedAt,
				CreatedAt:       row.CreatedAt,
				AgentName:       row.AgentName,
				RoutineName:     row.RoutineName,
			}
			runBytes, err := json.Marshal(wireRun)
			if err != nil {
				return nil, nil, nil, "", false, err
			}
			chatID := ""
			if thread != nil {
				chatID = thread.ChatID
			} else if row.ChatID != nil {
				chatID = *row.ChatID
			}
			countsBytes := json.RawMessage("null")
			if pool != nil && (chatID != "" || (row.ThreadID != nil && *row.ThreadID != "")) {
				var c wireRunCounts
				var qerr error
				if chatID != "" {
					qerr = pool.QueryRow(ctx,
						`SELECT COUNT(*)::int,
						        COUNT(*) FILTER (WHERE status IN ('queued', 'running'))::int,
						        COUNT(*) FILTER (WHERE status = 'failed')::int
						 FROM agent_runs
						 WHERE chat_id = $1::uuid
						    OR (chat_id IS NULL AND $2::uuid IS NOT NULL AND thread_id = $2::uuid)`,
						chatID, row.ThreadID,
					).Scan(&c.Runs, &c.OpenRuns, &c.FailedRuns)
				} else {
					qerr = pool.QueryRow(ctx,
						`SELECT COUNT(*)::int,
						        COUNT(*) FILTER (WHERE status IN ('queued', 'running'))::int,
						        COUNT(*) FILTER (WHERE status = 'failed')::int
						 FROM agent_runs WHERE thread_id = $1::uuid`,
						*row.ThreadID,
					).Scan(&c.Runs, &c.OpenRuns, &c.FailedRuns)
				}
				if qerr == nil {
					if cb, err := json.Marshal(c); err == nil {
						countsBytes = cb
					}
				}
			}
			return runBytes, json.RawMessage("[]"), countsBytes, chatID, true, nil
		},
		LiveBuffers: func(chatID string) threads.LiveBuffers {
			if rt == nil {
				return threads.LiveBuffers{}
			}
			return rt.LiveBuffers(chatID)
		},
		CompactionOpen: func(ctx context.Context, chatID string) bool {
			if rt == nil {
				return false
			}
			return rt.CompactionAvailable(ctx, chatID)
		},
		Compacting: func(chatID string) bool {
			if rt == nil {
				return false
			}
			return rt.IsCompacting(chatID)
		},
		ServerVersion: build.Version,
	}
}

func effectiveAdminAuthProviders(ctx context.Context, authStore *auth.Store, cfg *config.Config, orgID string) ([]auth.AuthProvider, error) {
	dbProviders, err := authStore.ListAuthProviders(ctx, orgID)
	if err != nil {
		return nil, err
	}
	if dbProviders == nil {
		dbProviders = []auth.AuthProvider{}
	}
	if cfg == nil || cfg.OIDC == nil {
		return dbProviders, nil
	}

	envIssuer := strings.TrimRight(cfg.OIDC.Issuer, "/")
	hasDefault := false
	shadowed := false
	for _, p := range dbProviders {
		if p.IsDefault {
			hasDefault = true
		}
		if p.Slug == auth.EnvDefaultProviderSlug {
			shadowed = true
		}
		if p.Protocol == auth.ProtocolOIDC && p.Config.OIDC != nil && strings.TrimRight(p.Config.OIDC.Issuer, "/") == envIssuer {
			shadowed = true
		}
	}
	if shadowed {
		return dbProviders, nil
	}

	envProvider := auth.AuthProvider{
		ID:        auth.EnvDefaultProviderID,
		OrgID:     orgID,
		Slug:      auth.EnvDefaultProviderSlug,
		Name:      "OIDC SSO",
		Protocol:  auth.ProtocolOIDC,
		Enabled:   true,
		IsDefault: !hasDefault,
		Source:    auth.ProviderSourceEnv,
		HasSecret: cfg.OIDC.ClientSecret != "",
		Config: auth.AuthProviderConfig{
			OIDC: &auth.OIDCProviderConfig{
				Issuer:       envIssuer,
				ClientID:     cfg.OIDC.ClientID,
				Scopes:       auth.DefaultOIDCScopes,
				GroupsClaim:  cfg.OIDC.GroupsClaim,
				RolesClaim:   cfg.OIDC.RolesClaim,
				AdminRole:    cfg.OIDC.AdminRole,
				AutoRedirect: true,
			},
		},
	}
	return append(dbProviders, envProvider), nil
}
