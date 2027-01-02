package restateexec

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/restatedev/sdk-go"

	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/org"
	"guild.dev/server/pkg/routines"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/threads"
)

type PGStore struct {
	Objects      s3.Store
	Pool         *pgxpool.Pool
	Runtime      *runtime.Store
	Threads      *threads.Store
	RoutineStore *routines.Store
}

func NewPGStore(pool *pgxpool.Pool) *PGStore {
	return &PGStore{Pool: pool, Runtime: runtime.NewStore(pool), Threads: threads.NewStore(pool, nil), RoutineStore: routines.NewStore(pool)}
}

func (s *PGStore) Hydrate(ctx context.Context, chatID string) ([]agentloop.ModelMessage, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id::text,seq,payload FROM thread_events
  WHERE chat_id=$1 AND seq>=COALESCE((SELECT max(seq) FROM thread_events WHERE chat_id=$1 AND type='compaction' AND length(trim(payload->>'summary'))>0),0)
  ORDER BY seq`, chatID)
	if err != nil {
		return nil, err
	}
	type hydratedRow struct {
		id    string
		event agentloop.ThreadEvent
	}
	collected, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (hydratedRow, error) {
		var r hydratedRow
		err := row.Scan(&r.id, &r.event.Seq, &r.event.Event)
		return r, err
	})
	if err != nil {
		return nil, err
	}
	events := make([]agentloop.ThreadEvent, len(collected))
	for i, r := range collected {
		events[i] = r.event
	}
	messages, err := agentloop.BuildColdHydrationMessages(events)
	if err != nil || len(events) == 0 {
		return messages, err
	}
	var anchor struct {
		Type   string
		TaskID string `json:"task_id"`
	}
	if err := json.Unmarshal(events[0].Event, &anchor); err != nil {
		return nil, err
	}
	if anchor.Type == "compaction" {
		var tail []agentloop.ModelMessage
		anchorEventID := collected[0].id
		var taskID string
		if crypto.IsUUID(anchor.TaskID) {
			taskID = anchor.TaskID
		}
		err := s.Pool.QueryRow(ctx, `SELECT payload->'restate_compaction_tail' FROM turn_commands
			WHERE chat_id=$1 AND (payload->>'restate_compaction_event_id'=$2 OR ($3<>'' AND id=$3::uuid))
			ORDER BY position DESC LIMIT 1`, chatID, anchorEventID, taskID).Scan(&tail)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		insertAt := min(agentloop.SummaryMessageCount, len(messages))
		messages = slices.Insert(messages, insertAt, tail...)
	}
	return messages, nil
}

func (s *PGStore) ColdState(ctx context.Context, chat string) (ColdState, error) {
	var out ColdState
	err := s.Pool.QueryRow(ctx, `SELECT COALESCE(context_occupied_tokens,0),COALESCE(context_limit_tokens,0),
  COALESCE(context_updated_at,'epoch'::timestamptz),
  COALESCE((SELECT payload->>'model' FROM thread_events WHERE chat_id=chats.id AND type='assistant_message'
    AND COALESCE(payload->>'model','')<>'' ORDER BY seq DESC LIMIT 1),''),
  COALESCE((SELECT payload->'restate_sandbox' FROM turn_commands
   WHERE chat_id=chats.id AND payload->'restate_sandbox'->>'actor_uid'=chats.active_actor_uid
     AND payload->'restate_sandbox'->>'actor_name'=chats.active_actor_name ORDER BY position DESC LIMIT 1),'{}'::jsonb)
  FROM chats WHERE id=$1`, chat).
		Scan(&out.Occupancy.Tokens, &out.Occupancy.ContextLimit, &out.Occupancy.UpdatedAt, &out.Occupancy.Model, &out.Sandbox)
	if err != nil {
		return out, err
	}
	if out.Sandbox.ActorUID != "" {
		out.Sandbox.ActivitySeq = uint64(time.Now().UnixNano())
	}
	out.Messages, err = s.Hydrate(ctx, chat)
	if err != nil {
		return out, err
	}
	var maxPersistedIdx int
	_ = s.Pool.QueryRow(ctx, `SELECT COALESCE(MAX(chunk_index), 0) FROM thread_apec_chunks WHERE chat_id = $1`, chat).Scan(&maxPersistedIdx)
	if maxPersistedIdx > 0 {
		out.APECNextChunkIndex = maxPersistedIdx + 1
		out.APECBaseChunkIndex = maxPersistedIdx + 1
	}
	var cpRaw []byte
	cpErr := s.Pool.QueryRow(ctx, `
		SELECT payload->'restate_apec_checkpoint'
		FROM turn_commands
		WHERE chat_id = $1
		  AND payload ? 'restate_apec_checkpoint'
		  AND (
		    COALESCE((payload->'restate_apec_checkpoint'->>'checkpoint_seq')::bigint, 0) >= COALESCE((
		      SELECT max(seq) FROM thread_events
		      WHERE chat_id = $1 AND type = 'compaction' AND length(trim(payload->>'summary')) > 0
		    ), 0)
		    OR (
		      COALESCE((payload->'restate_apec_checkpoint'->>'checkpoint_seq')::bigint, 0) = 0
		      AND created_at >= COALESCE((
		        SELECT max(created_at) FROM thread_events
		        WHERE chat_id = $1 AND type = 'compaction' AND length(trim(payload->>'summary')) > 0
		      ), 'epoch'::timestamptz)
		    )
		  )
		ORDER BY position DESC
		LIMIT 1`, chat).Scan(&cpRaw)
	if cpErr == nil && len(cpRaw) > 0 {
		var cp APECCheckpoint
		if json.Unmarshal(cpRaw, &cp) == nil && cp.EvictedMsgs > 0 && (len(cp.ActiveIndices) > 0 || cp.ArchivedCount > 0) {
			if activeChunks, _, apecErr := s.ListAPECChunks(ctx, chat); apecErr == nil {
				allowed := make(map[int]struct{}, len(cp.ActiveIndices))
				maxMountedIdx := cp.BaseChunkIndex - 1
				for _, idx := range cp.ActiveIndices {
					allowed[idx] = struct{}{}
					if idx > maxMountedIdx {
						maxMountedIdx = idx
					}
				}
				mounted := make([]agentloop.APECChunk, 0, len(cp.ActiveIndices))
				var ready []agentloop.APECChunk
				for _, c := range activeChunks {
					if _, ok := allowed[c.Index]; ok {
						mounted = append(mounted, c)
					} else if c.Index > maxMountedIdx {
						ready = append(ready, c)
					}
				}
				if len(mounted) > 0 || cp.ArchivedCount > 0 {
					out.APECActiveChunks = mounted
					out.APECReadyChunks = ready
					out.APECArchivedCount = cp.ArchivedCount
					out.APECEvictedMsgs = cp.EvictedMsgs
					out.APECBaseChunkIndex = cp.BaseChunkIndex
					var uncoveredTail []agentloop.ModelMessage
					if cp.CheckpointSeq > 0 {
						// Anchored checkpoint: restore the exact live remaining tail saved at
						// checkpoint time, then append any durable thread_events committed
						// after CheckpointSeq. This avoids dropping messages when live history
						// counts differ from reconstructed thread_events (e.g. output-truncation
						// continuations).
						uncoveredTail = slices.Clone(cp.RemainingTail)
						postRows, postErr := s.Pool.Query(ctx, `
							SELECT seq, payload
							FROM thread_events
							WHERE chat_id = $1 AND seq > $2
							ORDER BY seq`, chat, cp.CheckpointSeq)
						if postErr == nil {
							postEvents, collectErr := pgx.CollectRows(postRows, func(row pgx.CollectableRow) (agentloop.ThreadEvent, error) {
								var ev agentloop.ThreadEvent
								err := row.Scan(&ev.Seq, &ev.Event)
								return ev, err
							})
							if collectErr == nil && len(postEvents) > 0 {
								if postMsgs, buildErr := agentloop.BuildColdHydrationMessages(postEvents); buildErr == nil {
									uncoveredTail = append(uncoveredTail, postMsgs...)
								}
							}
						}
					} else {
						rawTail := agentloop.StripAPECPrefix(out.Messages)
						drop := min(cp.EvictedMsgs, len(rawTail))
						uncoveredTail = slices.Clone(rawTail[drop:])
					}
					out.Messages = agentloop.AssembleAPECMessages(mounted, cp.ArchivedCount, uncoveredTail)
				}
			}
		}
	}
	out.TurnNumber, err = s.Threads.LatestTurn(ctx, chat)
	return out, err
}

// SaveAPECChunk persists one immutable append-only APEC chunk.
func (s *PGStore) SaveAPECChunk(ctx context.Context, orgID, chatID string, chunk agentloop.APECChunk) (agentloop.APECChunk, error) {
	if s.Pool == nil {
		return chunk, nil
	}
	var id string
	err := s.Pool.QueryRow(ctx, `
		INSERT INTO thread_apec_chunks
			(chat_id, org_id, chunk_index, start_seq, end_seq, summary, raw_tokens, summary_tokens, model)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (chat_id, chunk_index) DO UPDATE
			SET summary = thread_apec_chunks.summary
		RETURNING id::text`,
		chatID, orgID, chunk.Index, chunk.StartSeq, chunk.EndSeq,
		chunk.Summary, chunk.RawTokens, chunk.SummaryTokens, chunk.Model,
	).Scan(&id)
	if err != nil {
		return chunk, err
	}
	chunk.ID = id
	return chunk, nil
}

// ListAPECChunks loads all active (non-archived) immutable APEC chunks for chatID
// along with the total count of archived chunks.
func (s *PGStore) ListAPECChunks(ctx context.Context, chatID string) ([]agentloop.APECChunk, int, error) {
	if s.Pool == nil {
		return nil, 0, nil
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT id::text, chunk_index, start_seq, end_seq, summary, raw_tokens, summary_tokens, model
		FROM thread_apec_chunks
		WHERE chat_id = $1 AND archived_at IS NULL
		ORDER BY chunk_index ASC`, chatID)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var active []agentloop.APECChunk
	for rows.Next() {
		var c agentloop.APECChunk
		if err := rows.Scan(&c.ID, &c.Index, &c.StartSeq, &c.EndSeq, &c.Summary, &c.RawTokens, &c.SummaryTokens, &c.Model); err != nil {
			return nil, 0, err
		}
		if c.EndSeq >= c.StartSeq && c.StartSeq > 0 {
			c.CoveredMsgs = int(c.EndSeq - c.StartSeq + 1)
		}
		active = append(active, c)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	var archivedCount int
	if err := s.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM thread_apec_chunks WHERE chat_id = $1 AND archived_at IS NOT NULL`, chatID).Scan(&archivedCount); err != nil {
		return active, 0, err
	}
	return active, archivedCount, nil
}

// ArchiveAPECChunks marks older APEC chunks as archived rather than merging them.
func (s *PGStore) ArchiveAPECChunks(ctx context.Context, chatID string, chunkIndices []int) error {
	if s.Pool == nil || len(chunkIndices) == 0 {
		return nil
	}
	_, err := s.Pool.Exec(ctx, `
		UPDATE thread_apec_chunks
		SET archived_at = now()
		WHERE chat_id = $1 AND chunk_index = ANY($2) AND archived_at IS NULL`,
		chatID, chunkIndices,
	)
	return err
}

// SaveAPECCheckpoint persists the mounted APEC chunk indices, anchored
// remaining model history, and durable thread_events sequence watermark on the
// active (or latest) turn_commands row for chatID.
func (s *PGStore) SaveAPECCheckpoint(ctx context.Context, chatID, turnID string, cp APECCheckpoint) error {
	if s.Pool == nil || !crypto.IsUUID(chatID) {
		return nil
	}
	if cp.CheckpointSeq == 0 {
		_ = s.Pool.QueryRow(ctx, `SELECT COALESCE(MAX(seq), 0) FROM thread_events WHERE chat_id = $1::uuid`, chatID).Scan(&cp.CheckpointSeq)
	}
	data, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	if crypto.IsUUID(turnID) {
		tag, err := s.Pool.Exec(ctx, `
			UPDATE turn_commands
			SET payload = jsonb_set(COALESCE(payload, '{}'::jsonb), '{restate_apec_checkpoint}', $3::jsonb)
			WHERE chat_id = $1::uuid AND id = $2::uuid`,
			chatID, turnID, data,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			return nil
		}
	}
	_, err = s.Pool.Exec(ctx, `
		UPDATE turn_commands
		SET payload = jsonb_set(COALESCE(payload, '{}'::jsonb), '{restate_apec_checkpoint}', $2::jsonb)
		WHERE id = (
			SELECT id FROM turn_commands WHERE chat_id = $1::uuid ORDER BY position DESC LIMIT 1
		)`,
		chatID, data,
	)
	return err
}

// ClearAPECCheckpoint removes any persisted APEC mount checkpoint for chatID
// when conventional compaction rewrites the thread history.
func (s *PGStore) ClearAPECCheckpoint(ctx context.Context, chatID string) error {
	if s.Pool == nil || !crypto.IsUUID(chatID) {
		return nil
	}
	_, err := s.Pool.Exec(ctx, `
		UPDATE turn_commands
		SET payload = payload - 'restate_apec_checkpoint'
		WHERE chat_id = $1::uuid AND payload ? 'restate_apec_checkpoint'`,
		chatID,
	)
	return err
}

func (s *PGStore) GatewayCaller(ctx context.Context, in SubmitRequest) (gateway.CallerIdentity, error) {
	var member bool
	err := s.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE id=$1 AND org_id=$2 AND active)`, in.UserID, in.OrgID).Scan(&member)
	if err != nil {
		return gateway.CallerIdentity{}, err
	}
	if !member {
		return gateway.CallerIdentity{}, badRequest("member is inactive or unavailable", 403)
	}
	principal := in.Principal
	if principal == nil {
		principal, err = s.Runtime.ResolvePrincipal(ctx, in.OrgID, in.UserID)
		if err != nil {
			return gateway.CallerIdentity{}, err
		}
	} else if principal.OrgID != in.OrgID || principal.UserID != in.UserID {
		return gateway.CallerIdentity{}, badRequest("principal does not own this turn", 403)
	}
	role := principal.Role
	isBot := principal.IsBot || role == "bot" || principal.PrincipalKind == "bot" || principal.PrincipalKind == "workload"
	if isBot {
		role = "bot"
	}
	return gateway.CallerIdentity{OrgID: in.OrgID, UserID: in.UserID, Email: principal.Email, Role: role,
		Teams: principal.Teams, Roles: principal.OIDCRoles, IsBot: isBot, ChatID: in.ChatID, SubagentRunID: in.SubagentID}, nil
}

func (s *PGStore) profile(ctx context.Context, in SubmitRequest) (*runtime.ProfileRow, error) {
	id := in.ProfileID
	if id == nil && in.MessageID != "" {
		err := s.Pool.QueryRow(ctx, `SELECT profile_id::text FROM turn_commands WHERE id=$1 AND chat_id=$2 AND org_id=$3`, in.MessageID, in.ChatID, in.OrgID).Scan(&id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	if id == nil {
		err := s.Pool.QueryRow(ctx, `SELECT profile_id::text FROM chats WHERE id=$1 AND org_id=$2`, in.ChatID, in.OrgID).Scan(&id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	if id != nil && *id != "" {
		return s.Runtime.GetProfile(ctx, in.OrgID, *id)
	}
	if in.Unattended {
		profile, err := s.Runtime.GetDefaultRoutineProfile(ctx, in.OrgID)
		if err != nil || profile != nil {
			return profile, err
		}
	}
	// Personal user chats are agentless by default unless an explicit profile
	// was selected on the turn or chat.
	return nil, nil
}

func (s *PGStore) Settings(ctx context.Context, in SubmitRequest) (TurnSettings, error) {
	profile, err := s.profile(ctx, in)
	if err != nil {
		return TurnSettings{}, err
	}
	resolvedPrincipal := in.Principal
	if resolvedPrincipal == nil {
		resolvedPrincipal, err = s.Runtime.ResolvePrincipal(ctx, in.OrgID, in.UserID)
		if err != nil {
			return TurnSettings{}, err
		}
	}
	principal, err := s.GatewayCaller(ctx, in)
	if err != nil {
		return TurnSettings{}, err
	}
	if profile != nil && !teamAllowed(profile.AllowedTeams, principal) {
		return TurnSettings{}, badRequest("profile access denied", 403)
	}
	subagentRole := in.SubagentRole
	if subagentRole == "" && crypto.IsUUID(in.SubagentID) {
		_ = s.Pool.QueryRow(ctx, `SELECT COALESCE(role,'') FROM subagent_runs WHERE id=$1`, in.SubagentID).Scan(&subagentRole)
	}
	var model string
	if profile != nil {
		model = profile.ModelRoute
	}
	if strings.TrimSpace(in.ModelOverride) != "" {
		model = strings.TrimSpace(in.ModelOverride)
	} else if in.Metadata != nil && strings.TrimSpace(in.Metadata["model"]) != "" {
		model = strings.TrimSpace(in.Metadata["model"])
	}
	if model == "" || model == "default" {
		model, err = s.Runtime.ResolveOrgDefaultModelRoute(ctx, in.OrgID)
		if err != nil {
			return TurnSettings{}, err
		}
	}
	var routeProvider string
	var contextWindow int
	var maxOutputTokens *int
	var pricePerMTokInUSD, pricePerMTokOutUSD float64
	if strings.TrimSpace(model) != "" {
		err = s.Pool.QueryRow(ctx, `SELECT provider, COALESCE(context_window,0)::int, max_output_tokens,
			COALESCE(price_per_mtok_in_usd,0)::double precision, COALESCE(price_per_mtok_out_usd,0)::double precision
			FROM model_routes WHERE org_id=$1::uuid AND enabled=true AND (model=$2 OR alias=$2) LIMIT 1`,
			in.OrgID, strings.TrimSpace(model)).Scan(&routeProvider, &contextWindow, &maxOutputTokens, &pricePerMTokInUSD, &pricePerMTokOutUSD)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return TurnSettings{}, err
		}
	}
	var out TurnSettings
	if profile != nil {
		sessionMode := profile.SessionMode
		if in.Metadata != nil && (strings.EqualFold(strings.TrimSpace(in.Metadata["force_new_session"]), "true") ||
			strings.EqualFold(strings.TrimSpace(in.Metadata["session_mode"]), "per_task")) {
			sessionMode = "per_task"
		}
		machinePool := profile.MachinePool
		if in.Metadata != nil && strings.TrimSpace(in.Metadata["machine_pool"]) != "" {
			machinePool = strings.TrimSpace(in.Metadata["machine_pool"])
		}
		out = TurnSettings{Model: model, Protocol: agentloop.OpenAIChat, SystemPrompt: profile.SystemPrompt, EgressProfile: profile.EgressProfile,
			Principal: resolvedPrincipal, ProfileID: profile.ID, ProfileSlug: profile.Slug, SubagentRole: subagentRole,
			RuntimeKind: profile.RuntimeKind, SessionMode: sessionMode,
			ExternalHarness: profile.ExternalHarness, MachinePool: machinePool,
			CanInvoke:         profile.CanInvoke,
			PricePerMTokInUSD: pricePerMTokInUSD, PricePerMTokOutUSD: pricePerMTokOutUSD,
			Policy: profileToolPolicy(profile.MCPPolicy, in)}
		out.ResolvedProfileID = profile.ID
		if memCtx, mErr := s.Runtime.BuildAgentMemoryPrompt(ctx, profile.ID); mErr == nil && memCtx != "" {
			out.AgentMemoryContext = memCtx
		}
	} else {
		out = TurnSettings{
			Model:              model,
			Protocol:           agentloop.OpenAIChat,
			Principal:          resolvedPrincipal,
			SubagentRole:       subagentRole,
			RuntimeKind:        "guild",
			SessionMode:        "per_task",
			PricePerMTokInUSD:  pricePerMTokInUSD,
			PricePerMTokOutUSD: pricePerMTokOutUSD,
			Policy:             profileToolPolicy(runtime.MCPPolicy{Mode: "all_allowed"}, in),
		}
	}
	if crypto.IsUUID(in.ChatID) {
		var chatTitle string
		if titleErr := s.Pool.QueryRow(ctx, `SELECT COALESCE(title, '') FROM chats WHERE id = $1::uuid`, in.ChatID).Scan(&chatTitle); titleErr == nil {
			out.ChatTitle = strings.TrimSpace(chatTitle)
		}
	}
	out.ApprovalPolicyPrompt, _, err = org.NewStore(s.Pool, nil).GetKV(ctx, in.OrgID, "assistant_approval_policy_prompt")
	if err != nil {
		return TurnSettings{}, err
	}
	if contextWindow > 0 {
		out.ContextLimit = int64(contextWindow)
	}
	if maxOutputTokens != nil {
		out.MaxOutputTokens = *maxOutputTokens
	}
	lp := strings.ToLower(strings.TrimSpace(routeProvider))
	switch {
	case strings.Contains(lp, "anthropic"):
		out.Protocol = agentloop.AnthropicMessages
	case strings.Contains(lp, "responses"):
		out.Protocol = agentloop.OpenAIResponses
	}
	if profile != nil && profile.SubagentPolicy.Enabled {
		out.Tools = append(out.Tools, subagentTools...)
	}
	if !in.Unattended {
		out.Tools = append(out.Tools, askUserTool)
	}
	approvalChat := in.ChatID
	if in.ApprovalChatID != "" {
		approvalChat = in.ApprovalChatID
	}
	if approval, err := s.Threads.ApprovalPolicyForUser(ctx, approvalChat, in.UserID); err != nil {
		return TurnSettings{}, err
	} else if approval != nil {
		if approval.ChatMode != nil {
			out.Approval.ChatMode = *approval.ChatMode
		}
		if approval.UserPolicy != nil {
			if approval.UserPolicy.Default != nil {
				out.Approval.UserDefault = *approval.UserPolicy.Default
			}
			out.Approval.UserOverrides = approval.UserPolicy.Overrides
		}
	}
	alwaysAsk, err := s.Runtime.ListAlwaysAskIntegrationTools(ctx, in.OrgID)
	if err != nil {
		return TurnSettings{}, err
	}
	out.Policy.ApprovalRequiredTools = append(out.Policy.ApprovalRequiredTools, alwaysAsk...)
	return out, nil
}

func (s *PGStore) NameThread(ctx context.Context, in SubmitRequest, generate func(context.Context, string) string) error {
	var eligible bool
	err := s.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM chats WHERE id=$1 AND org_id=$2
		AND type='user' AND NOT internal AND deleted_at IS NULL AND COALESCE(btrim(title),'')='')`, in.ChatID, in.OrgID).Scan(&eligible)
	if err != nil || !eligible {
		return err
	}
	first, err := s.Threads.FirstMessageForTitle(ctx, in.OrgID, in.ChatID)
	if err != nil || first == "" {
		return err
	}
	_, err = s.Threads.SetGeneratedTitle(ctx, in.OrgID, in.ChatID, generate(ctx, first))
	return err
}

func toolDefinition(name, description, schema string) agentloop.ToolDef {
	return agentloop.ToolDef{Name: name, Description: description, InputSchema: json.RawMessage(schema)}
}

func teamAllowed(allowedTeams []string, principal gateway.CallerIdentity) bool {
	if len(allowedTeams) == 0 || principal.Role == "admin" {
		return true
	}
	for _, team := range principal.Teams {
		teamClean := strings.TrimSpace(team)
		if teamClean == "" {
			continue
		}
		for _, allowed := range allowedTeams {
			if strings.EqualFold(teamClean, strings.TrimSpace(allowed)) {
				return true
			}
		}
	}
	return false
}

func isTrustedInternalDispatch(in SubmitRequest) bool {
	if in.SubagentID != "" || in.DeliveringSubagentID != "" || in.RoutineID != "" {
		return true
	}
	switch in.Kind {
	case "subagent_result", "async_subagent", "routine":
		return true
	}
	if in.Metadata != nil && strings.EqualFold(strings.TrimSpace(in.Metadata["internal"]), "true") {
		return true
	}
	return false
}

func (s *PGStore) prepareAdmit(ctx context.Context, in SubmitRequest) (runtime.RuntimeTurnInput, SubmitRequest, error) {
	var owns, internal bool
	var userRole string
	if err := s.Pool.QueryRow(ctx, `SELECT (c.user_id=u.id OR c.internal = TRUE), COALESCE(c.internal, FALSE), COALESCE(u.role, '')
  FROM chats c JOIN users u ON u.id=$2 AND u.org_id=c.org_id AND u.active
  WHERE c.id=$1 AND c.org_id=$3 AND c.deleted_at IS NULL`, in.ChatID, in.UserID, in.OrgID).Scan(&owns, &internal, &userRole); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return runtime.RuntimeTurnInput{}, in, badRequest("thread is unavailable", 404)
		}
		return runtime.RuntimeTurnInput{}, in, err
	}
	if !owns {
		return runtime.RuntimeTurnInput{}, in, badRequest("thread is unavailable", 404)
	}
	if internal && userRole != "admin" && !isTrustedInternalDispatch(in) && s.Threads != nil {
		if _, err := s.Threads.GetChat(ctx, in.OrgID, in.ChatID, &auth.User{ID: in.UserID, OrgID: in.OrgID, Role: userRole}); err != nil {
			return runtime.RuntimeTurnInput{}, in, badRequest("thread is unavailable", 404)
		}
	}
	profile, err := s.profile(ctx, in)
	if err != nil {
		return runtime.RuntimeTurnInput{}, in, pgTerminal(err)
	}
	if profile != nil {
		principal, err := s.GatewayCaller(ctx, in)
		if err != nil {
			return runtime.RuntimeTurnInput{}, in, err
		}
		if !teamAllowed(profile.AllowedTeams, principal) ||
			(!in.Unattended && in.Kind != "headless_run" && in.Kind != "compaction" && in.Kind != "subagent_result" && in.SubagentID == "" && !profile.AvailableInWork) {
			return runtime.RuntimeTurnInput{}, in, badRequest("profile access denied", 403)
		}
		in.ProfileID = &profile.ID
	} else {
		in.ProfileID = nil
	}
	if err := s.Threads.ValidateThreadAttachments(ctx, in.OrgID, in.ChatID, in.AttachmentIDs); err != nil {
		return runtime.RuntimeTurnInput{}, in, pgTerminal(err)
	}
	kind := in.Kind
	if kind == "async_subagent" || kind == "routine" {
		kind = "user_message"
	}
	var child *string
	if kind == "subagent_result" {
		// Deduplicate parent wakeups by the delivering child's ID rather than the
		// resumed parent's own SubagentID so multiple async children do not collide.
		if in.DeliveringSubagentID != "" {
			child = &in.DeliveringSubagentID
		}
	} else if in.SubagentID != "" {
		child = &in.SubagentID
	}
	return runtime.RuntimeTurnInput{
		CommandID: in.MessageID, OrgID: in.OrgID, UserID: in.UserID, ChatID: in.ChatID, Kind: kind, ProfileID: in.ProfileID,
		SubagentRunID: child, UserText: in.Text, AttachmentIDs: in.AttachmentIDs, ProjectID: in.ProjectID, Unattended: in.Unattended,
		StopAndSend: in.Mode == "stop_and_send", SendMode: in.Mode, Metadata: in.Metadata, Request: in, Principal: in.Principal,
	}, in, nil
}

func validateSwarmAdmissionTx(ctx context.Context, tx pgx.Tx, in SubmitRequest) error {
	if in.Metadata == nil {
		return nil
	}
	if in.Metadata["swarm_event"] == "swarm.idle" {
		var current string
		err := tx.QueryRow(ctx, `SELECT a.event_id::text FROM swarm_activity a JOIN channel_tasks t ON t.swarm_instance_id=a.instance_id
     JOIN users u ON u.id=t.created_by_user_id AND u.org_id=t.org_id AND u.active
     WHERE a.event_id=$1 AND t.id=$2 AND t.org_id=$3 AND t.coordinator_profile_id=$4 AND u.id=$5
     AND t.deleted_at IS NULL AND NOT t.swarm_paused AND a.idle_at IS NOT NULL
     AND NOT EXISTS (SELECT FROM swarm_busy b WHERE b.instance_id=a.instance_id)
     FOR UPDATE OF a`, in.MessageID, in.Metadata["task_id"], in.OrgID, in.ProfileID, in.UserID).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) {
			return badRequest("swarm idle event superseded", 409)
		}
		return err
	}
	memberID := strings.TrimSpace(in.Metadata["swarm_member_id"])
	taskID := strings.TrimSpace(in.Metadata["task_id"])
	if !crypto.IsUUID(memberID) || !crypto.IsUUID(taskID) {
		return nil
	}
	var status string
	var turnCount int
	var swarmPaused bool
	err := tx.QueryRow(ctx,
		`SELECT m.status, m.turn_count, COALESCE(ct.swarm_paused, FALSE)
		 FROM task_swarm_members m
		 JOIN channel_tasks ct ON ct.id = m.task_id
		 WHERE m.id = $1::uuid AND m.task_id = $2::uuid AND m.org_id = $3::uuid
		   AND ct.deleted_at IS NULL
		 FOR UPDATE OF m`,
		memberID, taskID, in.OrgID,
	).Scan(&status, &turnCount, &swarmPaused)
	if errors.Is(err, pgx.ErrNoRows) {
		return badRequest("swarm member or task is no longer active", 409)
	}
	if err != nil {
		return err
	}
	if swarmPaused || status != "working" {
		return badRequest("swarm member is paused or retired", 409)
	}
	if expectedStr := strings.TrimSpace(in.Metadata["swarm_turn_count"]); expectedStr != "" {
		if expected, pErr := strconv.Atoi(expectedStr); pErr == nil && expected != turnCount {
			return badRequest("swarm turn claim superseded", 409)
		}
	}
	return nil
}

func (s *PGStore) Admit(ctx context.Context, in SubmitRequest) (threads.TurnCommand, error) {
	rtIn, _, err := s.prepareAdmit(ctx, in)
	if err != nil {
		return threads.TurnCommand{}, err
	}
	var out threads.TurnCommand
	err = db.WithTx(ctx, s.Pool, func(tx pgx.Tx) error {
		if err := validateSwarmAdmissionTx(ctx, tx, in); err != nil {
			return err
		}
		cmd, _, _, err := runtime.AcceptRuntimeTurnCommandTx(ctx, tx, rtIn)
		if err != nil {
			var api interface{ HTTPStatus() int }
			if errors.As(err, &api) {
				return restate.ToTerminalError(err, restate.WithErrorCode(restate.Code(api.HTTPStatus())))
			}
			return err
		}
		out = *cmd
		return nil
	})
	if err != nil {
		return threads.TurnCommand{}, err
	}
	return out, nil
}

func (s *PGStore) AdmitAndStart(ctx context.Context, in SubmitRequest, invocation string) (threads.TurnCommand, bool, error) {
	rtIn, prepared, err := s.prepareAdmit(ctx, in)
	if err != nil {
		return threads.TurnCommand{}, false, err
	}
	rtIn.SuppressQueueNotify = true
	var out threads.TurnCommand
	var started bool
	err = db.WithTx(ctx, s.Pool, func(tx pgx.Tx) error {
		if err := validateSwarmAdmissionTx(ctx, tx, in); err != nil {
			return err
		}
		cmd, _, _, err := runtime.AcceptRuntimeTurnCommandTx(ctx, tx, rtIn)
		if err != nil {
			var api interface{ HTTPStatus() int }
			if errors.As(err, &api) {
				return restate.ToTerminalError(err, restate.WithErrorCode(restate.Code(api.HTTPStatus())))
			}
			return err
		}
		out = *cmd
		if out.Status == "running" && out.InvocationID != nil && *out.InvocationID == invocation {
			// Crash-recovery retry: PG committed AdmitAndStart before Restate journaled
			// the step; signal started=true so ChatSession.Submit still launches TurnWorkflow.
			started = true
			return nil
		}
		if out.Status != "pending" {
			return nil
		}
		if err := setRunningTx(ctx, tx, prepared, invocation, false); err != nil {
			return err
		}
		out.Status = "running"
		out.InvocationID = &invocation
		started = true
		return nil
	})
	return out, started, err
}

func (s *PGStore) Withdraw(ctx context.Context, chat, id string) error {
	return s.Threads.WithdrawPending(ctx, chat, id)
}

func (s *PGStore) SetRunning(ctx context.Context, in SubmitRequest, invocation string) error {
	return db.WithTx(ctx, s.Pool, func(tx pgx.Tx) error {
		return setRunningTx(ctx, tx, in, invocation, true)
	})
}

func setRunningTx(ctx context.Context, tx pgx.Tx, in SubmitRequest, invocation string, notifyQueue bool) error {
	tag, err := tx.Exec(ctx, `UPDATE turn_commands tc SET status='running',invocation_id=$3,runtime_run_id=tc.id::text,
   payload=(tc.payload-'machine_binding') || jsonb_build_object('restate_start_seq', COALESCE((SELECT max(seq) FROM thread_events WHERE chat_id=$1), 0))
   FROM chats c
   WHERE tc.chat_id=$1 AND tc.id=$2 AND tc.status='pending'
     AND c.id=tc.chat_id AND c.deleted_at IS NULL AND c.archived_at IS NULL`, in.ChatID, in.MessageID, invocation)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		var alreadyRunning bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(
			SELECT 1 FROM turn_commands tc JOIN chats c ON c.id=tc.chat_id
			WHERE tc.chat_id=$1 AND tc.id=$2 AND tc.status='running' AND tc.invocation_id=$3
			  AND c.deleted_at IS NULL AND c.archived_at IS NULL)`,
			in.ChatID, in.MessageID, invocation).Scan(&alreadyRunning); err != nil {
			return err
		}
		if alreadyRunning {
			return nil
		}
		return badRequest("turn command is no longer pending", 409)
	}
	if _, err := tx.Exec(ctx, `UPDATE chats SET generating=true,
  state_seq=GREATEST(state_seq, COALESCE((SELECT MAX(seq) FROM thread_events WHERE chat_id=chats.id), 0)) + 1,
  profile_id=COALESCE((SELECT profile_id FROM turn_commands WHERE id=$2),profile_id) WHERE id=$1`, in.ChatID, in.MessageID); err != nil {
		return err
	}
	if in.Kind != "compaction" && (in.Text != "" || len(in.AttachmentIDs) > 0) {
		var ev Event
		if in.Kind == "subagent_result" {
			ev = systemEvent(in.MessageID, in.Text)
		} else {
			ev = turnUserEvent(in)
		}
		if err := appendEvents(ctx, tx, in.ChatID, []Event{ev}); err != nil {
			return err
		}
	}
	trigger := "message"
	switch {
	case in.ManualTrigger || in.Kind == "headless_run" || in.Kind == "compaction":
		trigger = "manual"
	case in.Kind == "routine":
		trigger = "routine"
	case in.SubagentID != "":
		trigger = "delegation"
	}
	if _, err := tx.Exec(ctx, `INSERT INTO agent_runs(id,org_id,chat_id,user_id,profile_id,subagent_run_id,routine_id,trigger,status,started_at,agent_id,thread_id)
  SELECT $1,$2,$3,$4,COALESCE($5::uuid,(SELECT profile_id FROM turn_commands WHERE id=$1)),NULLIF($6,'')::uuid,NULLIF($7,'')::uuid,$8,'running',now(),at.agent_id,at.id
  FROM (SELECT $3::uuid AS chat_id) AS target
  LEFT JOIN agent_threads at ON at.chat_id=target.chat_id
  ON CONFLICT(id) DO NOTHING`,
		in.MessageID, in.OrgID, in.ChatID, in.UserID, in.ProfileID, in.SubagentID, in.RoutineID, trigger); err != nil {
		return err
	}
	if err := notifyAgentRun(ctx, tx, in.OrgID, in.UserID, in.MessageID); err != nil {
		return err
	}
	if in.SubagentID != "" {
		query := `UPDATE subagent_runs SET status='running',started_at=COALESCE(started_at,now()),updated_at=now() WHERE id=$1 AND status='spawning'`
		if in.Kind == "subagent_result" {
			query = `UPDATE subagent_runs SET status='running',started_at=COALESCE(started_at,now()),completed_at=NULL,updated_at=now() WHERE id=$1 AND status IN ('spawning','completed','failed')`
		}
		if _, err := tx.Exec(ctx, query, in.SubagentID); err != nil {
			return err
		}
		if err := notifySubagentChange(ctx, tx, in.OrgID, in.ParentChatID, in.ChatID); err != nil {
			return err
		}
	}
	if err := notifyJSON(ctx, tx, "guild_chat_status", map[string]any{"org_id": in.OrgID, "user_id": in.UserID, "chat_id": in.ChatID, "generating": true}); err != nil {
		return err
	}
	if in.Kind == "compaction" {
		if err := db.Notify(ctx, tx, "guild_compaction", in.ChatID); err != nil {
			return err
		}
	}
	if notifyQueue {
		return db.Notify(ctx, tx, "guild_turn_queue", in.ChatID)
	}
	return nil
}
func (s *PGStore) Prioritize(ctx context.Context, chat, id string) error {
	_, err := s.Runtime.MarkStopAndSendTurn(ctx, chat, id)
	return pgTerminal(err)
}

func (s *PGStore) SetStopping(ctx context.Context, chat, id string) error {
	_, err := s.Pool.Exec(ctx, `UPDATE turn_commands SET stop_requested=true WHERE chat_id=$1 AND id=$2 AND status='running'`, chat, id)
	return err
}

func appendEvents(ctx context.Context, tx pgx.Tx, chat string, events []Event) error {
	for _, event := range events {
		if event.Type == "approval_request" && event.ApprovalSubagentID != "" {
			if _, err := tx.Exec(ctx, `SELECT id FROM chats WHERE id=$1 FOR UPDATE`, chat); err != nil {
				return err
			}
			var running bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM subagent_runs WHERE id=$1 AND status IN ('running','waiting_approval'))`,
				event.ApprovalSubagentID).Scan(&running); err != nil {
				return err
			}
			if !running {
				return badRequest("subagent is no longer running", 409)
			}
		}
		var ids []string
		if refs, ok := event.Payload["attachments"].([]agentloop.AttachmentRef); ok {
			for _, ref := range refs {
				ids = append(ids, ref.ID)
			}
			if event.Type == "user_message" && len(ids) > 0 {
				rows, err := tx.Query(ctx, `SELECT id::text,filename,content_type,size_bytes FROM attachments WHERE chat_id=$1 AND id=ANY($2::uuid[]) ORDER BY array_position($2::uuid[],id)`, chat, ids)
				if err != nil {
					return err
				}
				fresh, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (agentloop.AttachmentRef, error) {
					var ref agentloop.AttachmentRef
					err := row.Scan(&ref.ID, &ref.Filename, &ref.ContentType, &ref.SizeBytes)
					ref.Modality = threads.ModalityOf(ref.ContentType)
					return ref, err
				})
				if err != nil {
					return err
				}
				if len(fresh) != len(ids) {
					return badRequest("attachment does not belong to this thread", 400)
				}
				event.Payload["attachments"] = fresh
			}
		}
		if event.Type == "assistant_message" && event.AttachStaged && crypto.IsUUID(event.RunID) {
			rows, err := tx.Query(ctx, `SELECT id::text,filename,content_type,size_bytes FROM attachments
				WHERE chat_id=$1 AND hosted_command_id=$2 AND event_id IS NULL ORDER BY created_at,id`, chat, event.RunID)
			if err != nil {
				return err
			}
			staged, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (agentloop.AttachmentRef, error) {
				var ref agentloop.AttachmentRef
				err := row.Scan(&ref.ID, &ref.Filename, &ref.ContentType, &ref.SizeBytes)
				ref.Modality = threads.ModalityOf(ref.ContentType)
				return ref, err
			})
			if err != nil {
				return err
			}
			if len(staged) > 0 {
				event.Payload["attachments"] = staged
				for _, ref := range staged {
					ids = append(ids, ref.ID)
				}
			}
		}
		raw, err := json.Marshal(event.Payload)
		if err != nil {
			return err
		}
		_, inserted, err := threads.AppendEventWithTurnTx(ctx, tx, chat, event.ID, event.Type, event.RunID, raw)
		if err != nil {
			return err
		}
		if len(ids) > 0 && (event.Type == "user_message" || event.Type == "assistant_message") {
			if _, err := tx.Exec(ctx, `UPDATE attachments SET event_id=$1 WHERE chat_id=$2 AND id=ANY($3::uuid[]) AND event_id IS NULL`, event.ID, chat, ids); err != nil {
				return err
			}
		}
		switch event.Type {
		case "approval_request":
			args, _ := event.Payload["arguments"].(string)
			var parsed any
			if err := json.Unmarshal([]byte(args), &parsed); err != nil {
				return err
			}
			_, hash, err := machines.ArgsHash(parsed)
			if err != nil {
				return err
			}
			targetChat := chat
			if childChat, _ := event.Payload["child_chat_id"].(string); childChat != "" {
				targetChat = childChat
			}
			if _, err := tx.Exec(ctx, `INSERT INTO dispatch_approvals(request_event_id,org_id,chat_id,runtime_run_id,tool_name,arguments_hash,subagent_run_id)
    SELECT $1,c.org_id,c.id,$3,$4,$5,NULLIF($6,'')::uuid FROM chats c WHERE c.id=$2 AND c.org_id=(SELECT org_id FROM chats WHERE id=$7) ON CONFLICT(request_event_id) DO NOTHING`,
				event.ID, targetChat, event.RunID, event.Payload["name"], hash, event.ApprovalSubagentID, chat); err != nil {
				return err
			}
			if inserted && event.ApprovalSubagentID != "" {
				var orgID, parentChatID, childChatID string
				err := tx.QueryRow(ctx, `UPDATE subagent_runs SET status='waiting_approval',updated_at=now()
					WHERE id=$1 AND status='running'
					RETURNING org_id::text, parent_chat_id::text, COALESCE(child_chat_id::text,'')`,
					event.ApprovalSubagentID).Scan(&orgID, &parentChatID, &childChatID)
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
				if err == nil {
					if err := notifySubagentChange(ctx, tx, orgID, parentChatID, childChatID); err != nil {
						return err
					}
				}
			}
		case "approval_decision":
			if _, err := tx.Exec(ctx, `UPDATE dispatch_approvals SET approved=(decision.payload->>'approved')::boolean
				FROM thread_events decision WHERE decision.id=$2 AND request_event_id=$1 AND consumed_at IS NULL`,
				event.RequestEventID, event.ID); err != nil {
				return err
			}
			if event.ApprovalSubagentID != "" {
				var orgID, parentChatID, childChatID string
				err := tx.QueryRow(ctx, `UPDATE subagent_runs SET status='running',updated_at=now()
					WHERE id=$1 AND status='waiting_approval'
					RETURNING org_id::text, parent_chat_id::text, COALESCE(child_chat_id::text,'')`,
					event.ApprovalSubagentID).Scan(&orgID, &parentChatID, &childChatID)
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
				if err == nil {
					if err := notifySubagentChange(ctx, tx, orgID, parentChatID, childChatID); err != nil {
						return err
					}
				}
			}
		case "compaction":
			if event.RunID != "" {
				raw, err := json.Marshal(event.CompactionTail)
				if err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE turn_commands SET payload=payload || jsonb_build_object('restate_compaction_tail',$3::jsonb,'restate_compaction_event_id',$4::text) WHERE id=$1 AND chat_id=$2`,
					event.RunID, chat, raw, event.ID); err != nil {
					return err
				}
			}
			if err := db.Notify(ctx, tx, "guild_compaction", chat); err != nil {
				return err
			}
		}
	}
	return nil
}
func (s *PGStore) Events(ctx context.Context, chat string, events []Event) error {
	return db.WithTx(ctx, s.Pool, func(tx pgx.Tx) error { return appendEvents(ctx, tx, chat, events) })
}

// approvalTurn finds the Turn that issued a request displayed on this Thread.
func (s *PGStore) approvalTurn(ctx context.Context, chat, call string) (string, error) {
	var turn string
	err := s.Pool.QueryRow(ctx, `SELECT COALESCE(da.runtime_run_id,'')
		FROM thread_events req JOIN dispatch_approvals da ON da.request_event_id=req.id
		WHERE req.chat_id=$1 AND req.type='approval_request' AND req.payload->>'call_id'=$2
		ORDER BY req.seq DESC LIMIT 1`, chat, call).Scan(&turn)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return turn, err
}

func (s *PGStore) questionRequestStatus(ctx context.Context, chat, requestID string) (exists bool, settled bool, err error) {
	err = s.Pool.QueryRow(ctx, `SELECT
		EXISTS(SELECT 1 FROM thread_events WHERE chat_id=$1 AND type='question_request' AND payload->>'request_id'=$2),
		EXISTS(SELECT 1 FROM thread_events WHERE chat_id=$1 AND type='question_answer' AND payload->>'request_id'=$2)`,
		chat, requestID).Scan(&exists, &settled)
	return exists, settled, err
}

func notifyJSON(ctx context.Context, tx pgx.Tx, channel string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return db.Notify(ctx, tx, channel, string(raw))
}

func notifyAgentRun(ctx context.Context, tx pgx.Tx, orgID, userID, runID string) error {
	return notifyJSON(ctx, tx, "guild_agent_runs", map[string]string{
		"org_id":  orgID,
		"user_id": userID,
		"run_id":  runID,
	})
}

func notifySubagentChange(ctx context.Context, tx pgx.Tx, orgID, parentChatID, childChatID string) error {
	if err := notifyJSON(ctx, tx, "guild_subagent_runs", map[string]string{
		"org_id":         orgID,
		"parent_chat_id": parentChatID,
		"child_chat_id":  childChatID,
	}); err != nil {
		return err
	}
	targetChat := childChatID
	if targetChat == "" {
		targetChat = parentChatID
	}
	if targetChat == "" {
		return nil
	}
	return notifyJSON(ctx, tx, "guild_subagent_tree", map[string]string{
		"org_id":  orgID,
		"chat_id": targetChat,
	})
}

func (s *PGStore) IsCompacting(ctx context.Context, chat string) bool {
	if s == nil || s.Pool == nil || !crypto.IsUUID(chat) {
		return false
	}
	var compacting bool
	err := s.Pool.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM turn_commands
		WHERE chat_id = $1::uuid
		  AND kind = 'compaction'
		  AND status IN ('pending', 'running')
		  AND finished_at IS NULL
	)`, chat).Scan(&compacting)
	return err == nil && compacting
}

func (s *PGStore) CompactionAvailable(ctx context.Context, chat string) bool {
	if s == nil || s.Pool == nil || !crypto.IsUUID(chat) {
		return false
	}
	var available bool
	err := s.Pool.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM chats c
		WHERE c.id = $1::uuid
		  AND c.deleted_at IS NULL
		  AND c.archived_at IS NULL
		  AND NOT c.generating
		  AND NOT EXISTS (
			SELECT 1 FROM turn_commands tc
			WHERE tc.chat_id = c.id
			  AND tc.status IN ('pending', 'submitted', 'running')
			  AND tc.finished_at IS NULL
		  )
	)`, chat).Scan(&available)
	return err == nil && available
}

func (s *PGStore) Finish(ctx context.Context, in SubmitRequest, out TurnResult) error {
	return db.WithTx(ctx, s.Pool, func(tx pgx.Tx) error {
		if in.ApprovalChatID != "" {
			if _, err := tx.Exec(ctx, `SELECT id FROM chats WHERE id=$1 FOR UPDATE`, in.ApprovalChatID); err != nil {
				return err
			}
		}
		var invocation string
		err := tx.QueryRow(ctx, `SELECT invocation_id FROM turn_commands WHERE id=$1 AND chat_id=$2 AND finished_at IS NULL`, in.MessageID, in.ChatID).Scan(&invocation)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		commandStatus := out.Status
		if commandStatus == "timed_out" {
			commandStatus = "cancelled"
		}
		changed, err := threads.FinishCommandTx(ctx, tx, in.ChatID, in.OrgID, in.UserID, in.MessageID, invocation, commandStatus)
		if err != nil || !changed {
			return err
		}
		status := commandStatus
		if status == "completed" {
			status = "succeeded"
		}
		if _, err := tx.Exec(ctx, `UPDATE agent_runs SET status=$2,finished_at=now(),summary=NULLIF(left($3,500),''),error_message=NULLIF($4,''),tokens=$5 WHERE id=$1`,
			in.MessageID, status, out.Text, out.Error, out.Usage.TotalTokens); err != nil {
			return err
		}
		if err := notifyAgentRun(ctx, tx, in.OrgID, in.UserID, in.MessageID); err != nil {
			return err
		}
		if in.SubagentID != "" {
			if _, err := tx.Exec(ctx, `UPDATE subagent_runs SET status=$2,result_text=COALESCE(NULLIF($3,''),result_text),error_text=NULLIF($4,''),usage_json=$5,completed_at=now(),updated_at=now() WHERE id=$1`,
				in.SubagentID, out.Status, out.Text, out.Error, out.Usage); err != nil {
				return err
			}
			if err := notifySubagentChange(ctx, tx, in.OrgID, in.ParentChatID, in.ChatID); err != nil {
				return err
			}
		}
		if in.SubagentID != "" && in.ApprovalChatID != "" {
			if err := expireChildApprovals(ctx, tx, in); err != nil {
				return err
			}
		}
		if out.Error != "" && out.Status == "failed" {
			if err := appendEvents(ctx, tx, in.ChatID, []Event{{ID: eventID(in.MessageID, "terminal-error"), Type: "turn_error",
				Payload: map[string]any{"type": "turn_error", "message": out.Error}}}); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE turn_commands SET payload=payload || jsonb_build_object('restate_end_seq', COALESCE((SELECT max(seq) FROM thread_events WHERE chat_id=$1), 0)) WHERE id=$2 AND chat_id=$1`, in.ChatID, in.MessageID); err != nil {
			return err
		}
		if err := recordUsage(ctx, tx, in, out.Usage); err != nil {
			return err
		}
		if in.Kind == "compaction" {
			if err := db.Notify(ctx, tx, "guild_compaction", in.ChatID); err != nil {
				return err
			}
		}

		o := out.Occupancy
		if o.ContextLimit <= 0 {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE chats SET context_occupied_tokens=$2,context_limit_tokens=$3,context_session_id=NULL,context_updated_at=now() WHERE id=$1`, in.ChatID, o.Tokens, o.ContextLimit); err != nil {
			return err
		}
		return notifyJSON(ctx, tx, "guild_context_usage", map[string]any{"org_id": in.OrgID, "user_id": in.UserID, "chat_id": in.ChatID, "tokens": o.Tokens, "context_limit": o.ContextLimit, "model": o.Model})
	})
}

func expireChildApprovals(ctx context.Context, tx pgx.Tx, in SubmitRequest) error {
	rows, err := tx.Query(ctx, `SELECT req.id::text,req.payload->>'call_id'
		FROM dispatch_approvals da JOIN thread_events req ON req.id=da.request_event_id
		WHERE da.subagent_run_id=$1 AND da.runtime_run_id=$2 AND req.chat_id=$3
		AND NOT EXISTS(SELECT 1 FROM thread_events d WHERE d.chat_id=req.chat_id AND d.type='approval_decision'
			AND d.seq>req.seq AND d.payload->>'call_id'=req.payload->>'call_id')`, in.SubagentID, in.MessageID, in.ApprovalChatID)
	if err != nil {
		return err
	}
	events, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Event, error) {
		var req, call string
		if err := row.Scan(&req, &call); err != nil {
			return Event{}, err
		}
		return Event{ID: threads.KagentEventID("approval-decision:" + in.ApprovalChatID + ":" + call),
			Type: "approval_decision", RequestEventID: req,
			Payload: map[string]any{"type": "approval_decision", "call_id": call, "approved": false, "expired": true}}, nil
	})
	if err != nil {
		return err
	}
	return appendEvents(ctx, tx, in.ApprovalChatID, events)
}

func recordUsage(ctx context.Context, tx pgx.Tx, in SubmitRequest, u agentloop.Usage) error {
	if u.Model == "" {
		return nil
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('usage_reconcile:' || $1,0))`, in.ChatID); err != nil {
		return err
	}
	var authoritative bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM usage_events WHERE org_id=$1 AND run_id=$2 AND source='gateway')`, in.OrgID, in.MessageID).Scan(&authoritative); err != nil {
		return err
	}
	if authoritative {
		return nil
	}
	_, err := threads.RecordUsageEventTx(ctx, tx, threads.UsageEventInput{OrgID: in.OrgID, UserID: &in.UserID, ChatID: &in.ChatID, RunID: &in.MessageID,
		ExecutionKey: "substrate:" + in.MessageID, Model: u.Model, InputTokens: &u.InputTokens, OutputTokens: &u.OutputTokens,
		ReasoningTokens: &u.ReasoningTokens, CachedTokens: &u.CachedTokens, TokenKnown: true})
	return err
}

func pgTerminal(err error) error {
	var api interface{ HTTPStatus() int }
	if errors.As(err, &api) && api.HTTPStatus() >= 400 && api.HTTPStatus() < 500 {
		return restate.ToTerminalError(err, restate.WithErrorCode(restate.Code(api.HTTPStatus())))
	}
	return err
}

func (s *PGStore) SaveSandbox(ctx context.Context, chat string, ref SandboxRef) error {
	return db.WithTx(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE chats SET active_actor_uid=NULLIF($2,''),active_actor_name=NULLIF($3,'') WHERE id=$1`, chat, ref.ActorUID, ref.ActorName); err != nil {
			return err
		}
		data, err := json.Marshal(ref)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `WITH bound AS (
    UPDATE turn_commands SET payload=jsonb_set(payload,'{restate_sandbox}',$2::jsonb)
      WHERE chat_id=$1 AND status='running' AND finished_at IS NULL RETURNING id
  ) UPDATE agent_runs SET actor_uid=NULLIF($3,'') WHERE id IN(SELECT id FROM bound)`, chat, data, ref.ActorUID)
		return err
	})
}

func profileToolPolicy(policy runtime.MCPPolicy, in SubmitRequest) agentloop.ToolPolicy {
	out := agentloop.ToolPolicy{
		Mode:                  policy.Mode,
		Integrations:          policy.Integrations,
		ToolAllowlist:         policy.ToolAllowlist,
		ToolDenylist:          policy.ToolDenylist,
		ApprovalRequiredTools: policy.ApprovalRequiredTools,
		DisableMachineTools:   policy.IncludeMachineTools != nil && !*policy.IncludeMachineTools,
		DisableAppTools:       policy.IncludeAppTools != nil && !*policy.IncludeAppTools,
		DisableHistoryTools:   policy.IncludeGuildHistoryTools != nil && !*policy.IncludeGuildHistoryTools,
		DisableSpaceTools:     policy.IncludeSpaceTools != nil && !*policy.IncludeSpaceTools,
	}
	if in.ParentToolPolicy != nil {
		out.Inherited = append(out.Inherited, *in.ParentToolPolicy)
	}
	if in.ChildToolPolicy != nil {
		out.Inherited = append(out.Inherited, *in.ChildToolPolicy)
	}
	return out
}

func (s *PGStore) ChildTarget(ctx context.Context, parent SubmitRequest, id string) (subagentTarget, error) {
	if !crypto.IsUUID(id) {
		return subagentTarget{}, badRequest("invalid subagent run ID", 400)
	}
	profile, err := s.profile(ctx, parent)
	if err != nil {
		return subagentTarget{}, err
	}
	if profile == nil || !profile.SubagentPolicy.Enabled {
		return subagentTarget{}, badRequest("subagents are disabled", 403)
	}
	var chat string
	err = s.Pool.QueryRow(ctx, `SELECT child_chat_id::text FROM subagent_runs
		WHERE id=$1 AND org_id=$2 AND parent_chat_id=$3 AND child_chat_id IS NOT NULL`, id, parent.OrgID, parent.ChatID).Scan(&chat)
	if errors.Is(err, pgx.ErrNoRows) {
		return subagentTarget{}, badRequest("subagent does not belong to this thread", 404)
	}
	if err != nil {
		return subagentTarget{}, err
	}
	var activeTurn string
	if err := s.Pool.QueryRow(ctx, `SELECT id::text FROM turn_commands
		WHERE chat_id=$1 AND finished_at IS NULL
		ORDER BY CASE WHEN status='running' THEN 0 ELSE 1 END, position ASC
		LIMIT 1`, chat).Scan(&activeTurn); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return subagentTarget{}, err
	}
	if activeTurn == "" {
		activeTurn = eventID(id, "child-turn")
	}
	return subagentTarget{ChatID: chat, TurnID: activeTurn}, nil
}

func (s *PGStore) ReserveChild(ctx context.Context, parent TurnInput, call agentloop.ToolCall, id string) (SubmitRequest, bool, error) {
	var args struct {
		Prompt          string
		Mode            string
		Role            string
		ProfileOverride string   `json:"profile_override"`
		ModelOverride   string   `json:"model_override"`
		ToolAllowlist   []string `json:"tool_allowlist"`
		TimeoutSeconds  int      `json:"timeout_seconds"`
	}
	if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil || strings.TrimSpace(args.Prompt) == "" {
		return SubmitRequest{}, false, badRequest("subagent prompt is required", 400)
	}
	profile, err := s.profile(ctx, parent.SubmitRequest)
	if err != nil {
		return SubmitRequest{}, false, err
	}
	if profile == nil || !profile.SubagentPolicy.Enabled {
		return SubmitRequest{}, false, badRequest("subagents are disabled", 403)
	}
	policy := profile.SubagentPolicy.Normalized()
	if lim := parent.SubagentLimits; lim != nil {
		if lim.MaxDepth > 0 && lim.MaxDepth < policy.MaxDepth {
			policy.MaxDepth = lim.MaxDepth
		}
		if lim.MaxConcurrent > 0 && lim.MaxConcurrent < policy.MaxConcurrent {
			policy.MaxConcurrent = lim.MaxConcurrent
		}
		if lim.MaxTotalPerTurn > 0 && lim.MaxTotalPerTurn < policy.MaxTotalPerTurn {
			policy.MaxTotalPerTurn = lim.MaxTotalPerTurn
		}
		if lim.DefaultTimeoutSeconds > 0 && lim.DefaultTimeoutSeconds < policy.DefaultTimeoutSeconds {
			policy.DefaultTimeoutSeconds = lim.DefaultTimeoutSeconds
		}
		if lim.MaxTimeoutSeconds > 0 && lim.MaxTimeoutSeconds < policy.MaxTimeoutSeconds {
			policy.MaxTimeoutSeconds = lim.MaxTimeoutSeconds
		}
	}
	if parent.Depth >= policy.MaxDepth {
		return SubmitRequest{}, false, badRequest("subagent depth limit reached", 409)
	}
	effectiveLimits := &SubagentLimits{
		MaxDepth:              policy.MaxDepth,
		MaxConcurrent:         policy.MaxConcurrent,
		MaxTotalPerTurn:       policy.MaxTotalPerTurn,
		DefaultTimeoutSeconds: policy.DefaultTimeoutSeconds,
		MaxTimeoutSeconds:     policy.MaxTimeoutSeconds,
	}
	projectID := parent.ProjectID
	if projectID == nil {
		var admittedProject *string
		if err := s.Pool.QueryRow(ctx, `SELECT COALESCE(
			NULLIF(tc.payload->>'project_id',''),
			c.project_id::text)
			FROM chats c LEFT JOIN turn_commands tc ON tc.id=$2 AND tc.chat_id=c.id
			WHERE c.id=$1 AND c.org_id=$3`, parent.ChatID, parent.MessageID, parent.OrgID).Scan(&admittedProject); err == nil && admittedProject != nil && *admittedProject != "" {
			projectID = admittedProject
		}
	}
	parentPolicy := profileToolPolicy(profile.MCPPolicy, parent.SubmitRequest)
	resumeTimeout := parent.TimeoutSeconds
	if parent.SubagentID != "" && resumeTimeout <= 0 {
		resumeTimeout = policy.DefaultTimeoutSeconds
	}
	parentResume := SubmitRequest{ChatID: parent.ChatID, OrgID: parent.OrgID, UserID: parent.UserID, ProfileID: &profile.ID,
		ProjectID: projectID, Principal: parent.Principal, Depth: parent.Depth, Ephemeral: parent.Ephemeral, Unattended: parent.Unattended,
		SubagentID: parent.SubagentID, SubagentRole: parent.SubagentRole, ModelOverride: parent.ModelOverride, ParentChatID: parent.ParentChatID,
		ApprovalChatID: parent.ApprovalChatID, SubagentApprovalMode: parent.SubagentApprovalMode,
		ParentToolPolicy: parent.ParentToolPolicy, ChildToolPolicy: parent.ChildToolPolicy, SubagentLimits: parent.SubagentLimits,
		TimeoutSeconds: resumeTimeout,
		RootTraceID:    RootTraceID(parent.SubmitRequest), ParentSpanID: parent.ParentSpanID}
	childPolicy := parent.ChildToolPolicy
	if args.ToolAllowlist != nil {
		requested := agentloop.ToolPolicy{ToolAllowlist: slices.DeleteFunc(slices.Clone(args.ToolAllowlist), func(pattern string) bool {
			return strings.TrimSpace(pattern) == ""
		})}
		if len(requested.ToolAllowlist) == 0 {
			requested.Mode = "none"
		}
		if childPolicy != nil {
			requested.Inherited = []agentloop.ToolPolicy{*childPolicy}
		}
		childPolicy = &requested
	}
	principal := parent.Principal
	if override := strings.TrimSpace(args.ProfileOverride); override != "" && override != profile.Slug {
		if len(profile.CanInvoke) > 0 && !slices.Contains(profile.CanInvoke, override) {
			return SubmitRequest{}, false, badRequest("agent graph does not permit invoking profile "+override, 403)
		}
		if len(policy.AllowedProfiles) > 0 && !slices.Contains(policy.AllowedProfiles, override) {
			return SubmitRequest{}, false, badRequest("subagent profile override is not allowed", 403)
		}
		target, err := s.Runtime.GetProfileBySlug(ctx, parent.OrgID, override)
		if err != nil {
			return SubmitRequest{}, false, pgTerminal(err)
		}
		isBotOrWorkload := principal != nil && (principal.IsBot || principal.Role == "bot" || principal.PrincipalKind == "bot" || principal.PrincipalKind == "workload")
		if isBotOrWorkload {
			verified, err := s.GatewayCaller(ctx, parent.SubmitRequest)
			if err != nil {
				return SubmitRequest{}, false, err
			}
			if !teamAllowed(target.AllowedTeams, verified) {
				return SubmitRequest{}, false, badRequest("caller is not authorized for the subagent profile", 403)
			}
		} else {
			live := parent.SubmitRequest
			live.Principal = nil
			caller, err := s.GatewayCaller(ctx, live)
			if err != nil {
				return SubmitRequest{}, false, err
			}
			if !teamAllowed(target.AllowedTeams, caller) {
				return SubmitRequest{}, false, badRequest("caller is not authorized for the subagent profile", 403)
			}
			// Resolve the Member's current teams again when admitting the child.
			principal = nil
		}
		profile = target
	}
	role := strings.TrimSpace(args.Role)
	if role == "" {
		role = "assistant"
	}
	model := strings.TrimSpace(args.ModelOverride)
	if model == "" {
		model = strings.TrimSpace(policy.DefaultModelRoute)
	}
	storedModel := model
	if storedModel == "" {
		storedModel = profile.ModelRoute
	}
	var parentID *string
	if parent.SubagentID != "" {
		parentID = &parent.SubagentID
	}
	mode := "sync"
	switch args.Mode {
	case "", "sync":
	case "async":
		mode = "async"
	default:
		return SubmitRequest{}, false, badRequest("invalid subagent mode", 400)
	}
	var childChat string
	err = db.WithTx(ctx, s.Pool, func(tx pgx.Tx) error {
		var root string
		if err := tx.QueryRow(ctx, `WITH RECURSIVE lineage AS (
   SELECT id,parent_chat_id,type FROM chats WHERE id=$1
   UNION ALL
   SELECT c.id,c.parent_chat_id,c.type FROM chats c JOIN lineage l ON c.id=l.parent_chat_id WHERE l.type='subagent'
  ) SELECT id::text FROM lineage WHERE type<>'subagent' OR parent_chat_id IS NULL LIMIT 1`, parent.ChatID).Scan(&root); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('subagent_quota:' || $1,0))`, root); err != nil {
			return err
		}

		requestID := call.ID
		if parent.Step > 0 {
			requestID = fmt.Sprintf("step:%d:%s", parent.Step, call.ID)
		}

		var existingChat *string
		err := tx.QueryRow(ctx, `SELECT id::text,child_chat_id::text,mode,prompt FROM subagent_runs
   WHERE parent_turn_id=$1 AND request_id=$2`, parent.MessageID, requestID).Scan(&id, &existingChat, &mode, &args.Prompt)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if existingChat != nil {
			childChat = *existingChat
			return nil
		}
		if errors.Is(err, pgx.ErrNoRows) {
			rootTurn := parent.MessageID
			if parentID != nil {
				if err := tx.QueryRow(ctx, `WITH RECURSIVE chain AS (
     SELECT id,parent_turn_id,parent_subagent_id FROM subagent_runs WHERE id=$1
     UNION ALL
     SELECT s.id,s.parent_turn_id,s.parent_subagent_id FROM subagent_runs s JOIN chain c ON s.id=c.parent_subagent_id
    ) SELECT parent_turn_id::text FROM chain WHERE parent_subagent_id IS NULL`, *parentID).Scan(&rootTurn); err != nil {
					return err
				}
			}
			var active, total int
			if err := tx.QueryRow(ctx, `WITH RECURSIVE chat_tree AS (
    SELECT id FROM chats WHERE id=$1
    UNION ALL
    SELECT c.id FROM chats c JOIN chat_tree t ON c.parent_chat_id=t.id WHERE c.type='subagent'
   ), turn_tree AS (
    SELECT id FROM subagent_runs WHERE parent_turn_id=$2
    UNION
    SELECT s.id FROM subagent_runs s JOIN turn_tree t ON s.parent_subagent_id=t.id
   ) SELECT (SELECT count(*) FROM subagent_runs s JOIN chat_tree t ON s.parent_chat_id=t.id
     WHERE s.status IN ('spawning','running','waiting_approval')),
    (SELECT count(*) FROM turn_tree)`, root, rootTurn).Scan(&active, &total); err != nil {
				return err
			}
			if active >= policy.MaxConcurrent || total >= policy.MaxTotalPerTurn {
				return badRequest("subagent quota reached", 409)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO subagent_runs(id,org_id,parent_chat_id,parent_turn_id,parent_subagent_id,profile_id,request_id,role,prompt,mode,depth,status,model_route,tool_allowlist)
    VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,'spawning',$12,$13)`, id, parent.OrgID, parent.ChatID, parent.MessageID, parentID,
				profile.ID, requestID, role, args.Prompt, mode, parent.Depth+1, storedModel, args.ToolAllowlist); err != nil {
				return err
			}
		}
		childChat = eventID(id, "child-thread")
		var childProject string
		if projectID != nil {
			childProject = *projectID
		}
		childTitle := nextAgentThreadTitle(ctx, tx, profile.ID, profile.Slug, childChat)
		if _, err := tx.Exec(ctx, `INSERT INTO chats(id,org_id,user_id,title,profile_id,project_id,parent_chat_id,subagent_run_id,type,internal)
    VALUES($1,$2,$3,$4,$5,NULLIF($6,'')::uuid,$7,$8,'subagent',true) ON CONFLICT(id) DO NOTHING`, childChat, parent.OrgID, parent.UserID, childTitle, profile.ID, childProject, parent.ChatID, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE subagent_runs SET child_chat_id=$2 WHERE id=$1 AND child_chat_id IS NULL`, id, childChat); err != nil {
			return err
		}
		return notifySubagentChange(ctx, tx, parent.OrgID, parent.ChatID, childChat)
	})
	if err != nil {
		return SubmitRequest{}, false, err
	}
	turn := eventID(id, "child-turn")

	kind, approvalMode := "user_message", policy.SyncApprovalMode
	if mode == "async" {
		kind, approvalMode = "async_subagent", policy.AsyncApprovalMode
	}
	unattended := parent.Unattended || mode == "async" || approvalMode != "bubble_to_parent"
	approvalChat := ""
	if !unattended {
		approvalChat = parent.ApprovalChatID
		if approvalChat == "" {
			approvalChat = parent.ChatID
		}
	}
	timeout := args.TimeoutSeconds
	if timeout <= 0 {
		timeout = policy.DefaultTimeoutSeconds
	}
	timeout = min(max(timeout, 30), max(policy.MaxTimeoutSeconds, 30))
	return SubmitRequest{MessageID: turn, OrgID: parent.OrgID, UserID: parent.UserID, ChatID: childChat, ProjectID: projectID, Text: args.Prompt, Principal: principal,
		ProfileID: &profile.ID, ProfileSlug: profile.Slug, Kind: kind, SubagentID: id, SubagentRole: role, ModelOverride: model, ParentToolPolicy: &parentPolicy, ChildToolPolicy: childPolicy,
		ParentChatID: parent.ChatID, ParentResume: &parentResume, Ephemeral: true, Unattended: unattended, ParentUnattended: parent.Unattended,
		ApprovalChatID: approvalChat, SubagentApprovalMode: approvalMode, SubagentLimits: effectiveLimits, TimeoutSeconds: timeout, Depth: parent.Depth + 1,
		RootTraceID: RootTraceID(parent.SubmitRequest)}, mode == "async", nil
}

func (s *PGStore) FailChild(ctx context.Context, id, reason string) error {
	return db.WithTx(ctx, s.Pool, func(tx pgx.Tx) error {
		var orgID, parentChatID, childChatID string
		err := tx.QueryRow(ctx, `UPDATE subagent_runs
			SET status='failed', error_text=NULLIF($2,''), completed_at=COALESCE(completed_at,now()), updated_at=now()
			WHERE id=$1 AND status='spawning'
			RETURNING org_id::text, parent_chat_id::text, COALESCE(child_chat_id::text,'')`,
			id, reason).Scan(&orgID, &parentChatID, &childChatID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return notifySubagentChange(ctx, tx, orgID, parentChatID, childChatID)
	})
}

func (s *PGStore) DeliverChild(ctx context.Context, id string) error {
	_, err := s.Runtime.MarkSubagentDelivered(ctx, id)
	return err
}

func (s *PGStore) ResolveAttachments(ctx context.Context, chat string, ids []string) ([]agentloop.AttachmentRef, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.Pool.Query(ctx, `SELECT id::text,filename,content_type,size_bytes FROM attachments WHERE chat_id=$1 AND id=ANY($2::uuid[]) ORDER BY array_position($2::uuid[],id)`, chat, ids)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (agentloop.AttachmentRef, error) {
		var ref agentloop.AttachmentRef
		err := row.Scan(&ref.ID, &ref.Filename, &ref.ContentType, &ref.SizeBytes)
		ref.Modality = threads.ModalityOf(ref.ContentType)
		return ref, err
	})
}

func (s *PGStore) HydrateAttachment(ctx context.Context, in SubmitRequest, id string) ([]byte, string, error) {
	if s.Objects == nil {
		return nil, "", fmt.Errorf("object storage is unavailable")
	}
	row, err := s.Threads.GetAttachment(ctx, in.OrgID, id)
	if err != nil {
		return nil, "", err
	}
	if row.ChatID != in.ChatID {
		return nil, "", threads.ErrNotFound("attachment does not belong to this thread")
	}
	data, err := s.Objects.Get(ctx, row.ObjectKey)
	return data, row.ContentType, err
}

func (s *PGStore) StageMCPAttachment(ctx context.Context, in SubmitRequest, block mcp.ContentBlock) (agentloop.AttachmentRef, error) {
	if s.Objects == nil {
		return agentloop.AttachmentRef{}, fmt.Errorf("object storage is unavailable")
	}
	raw, err := base64.StdEncoding.DecodeString(block.Data)
	if err != nil {
		return agentloop.AttachmentRef{}, fmt.Errorf("invalid tool image encoding")
	}
	contentType, err := threads.SafeContentType(block.Mime)
	if err != nil || len(raw) > threads.MaxAttachmentBytes {
		return agentloop.AttachmentRef{}, fmt.Errorf("invalid tool image attachment")
	}
	const filename = "tool-image"
	id := eventID(in.MessageID, contentType, crypto.SHA256Hex(raw))
	ref, err := s.storeAgentAttachment(ctx, in, id, filename, contentType, raw)
	ref.Modality = "image"
	return ref, err
}

func (s *PGStore) StoreSandboxArtifact(ctx context.Context, in SubmitRequest, key, filename, contentType string, data []byte) (agentloop.AttachmentRef, error) {
	filename, ok := threads.SafeFilename(filename)
	if !ok || len(data) > threads.MaxAttachmentBytes {
		return agentloop.AttachmentRef{}, threads.ErrBadRequest("invalid attachment filename or size")
	}
	contentType, err := threads.SafeContentType(contentType)
	if err != nil {
		return agentloop.AttachmentRef{}, err
	}
	return s.storeAgentAttachment(ctx, in, eventID(in.MessageID, key, "sandbox-artifact"), filename, contentType, data)
}

func (s *PGStore) storeAgentAttachment(ctx context.Context, in SubmitRequest, id, filename, contentType string, data []byte) (agentloop.AttachmentRef, error) {
	var ref agentloop.AttachmentRef
	if s.Objects == nil {
		return ref, fmt.Errorf("object storage is unavailable")
	}
	err := db.WithTx(ctx, s.Pool, func(tx pgx.Tx) error {
		// Serialize attachment retries with each other and with Turn settlement.
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM turn_commands WHERE id=$1 AND chat_id=$2 AND org_id=$3 FOR UPDATE`,
			in.MessageID, in.ChatID, in.OrgID).Scan(&status); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `SELECT id::text,filename,content_type,size_bytes FROM attachments
   WHERE id=$1 AND org_id=$2 AND hosted_command_id=$3`, id, in.OrgID, in.MessageID).
			Scan(&ref.ID, &ref.Filename, &ref.ContentType, &ref.SizeBytes)
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if status != "running" {
			return fmt.Errorf("tool attachment turn is no longer running")
		}
		key := threads.AttachmentObjectKey(in.OrgID, id, filename)
		if err := s.Objects.Put(ctx, key, data, contentType); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO attachments(id,org_id,chat_id,filename,content_type,size_bytes,object_key,author_kind,author_id,hosted_command_id)
   SELECT $1,org_id,chat_id,$2,$3,$4,$5,'agent',COALESCE(profile_id,user_id),id FROM turn_commands WHERE id=$6`,
			id, filename, contentType, len(data), key, in.MessageID); err != nil {
			return err
		}
		ref = agentloop.AttachmentRef{ID: id, Filename: filename, ContentType: contentType, SizeBytes: int64(len(data))}
		return nil
	})
	ref.Modality = threads.ModalityOf(ref.ContentType)
	return ref, err
}

var _ Store = (*PGStore)(nil)
var _ SubagentStore = (*PGStore)(nil)

func (s *PGStore) UpdateSchedule(ctx context.Context, id string, next time.Time, paused bool) error {
	var nextAt *time.Time
	if !next.IsZero() {
		nextAt = &next
	}
	return db.WithTx(ctx, s.Pool, func(tx pgx.Tx) error {
		var org, user string
		err := tx.QueryRow(ctx, `UPDATE agent_routines SET next_run_at=$2,enabled=NOT $3,
  auto_paused_at=CASE WHEN $3 AND consecutive_failures>=3 THEN COALESCE(auto_paused_at,now()) ELSE auto_paused_at END,
  updated_at=now() WHERE id=$1 RETURNING org_id::text,owner_user_id::text`, id, nextAt, paused).Scan(&org, &user)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return routineNotify(ctx, tx, id, org, user)
	})
}

func routineNotify(ctx context.Context, tx pgx.Tx, id, org, user string) error {
	return notifyJSON(ctx, tx, "guild_routines", map[string]string{"routine_id": id, "org_id": org, "user_id": user, "action": "updated"})
}

func (s *PGStore) BeginRoutine(ctx context.Context, in RoutineInput, turnID string) (SubmitRequest, error) {
	r, err := s.RoutineStore.GetByID(ctx, in.RoutineID)
	if err != nil {
		return SubmitRequest{}, err
	}
	if r == nil {
		return SubmitRequest{}, badRequest("routine delivery thread is unavailable", 422)
	}
	profileID := r.ProfileID
	if profileID == nil {
		profile, err := s.Runtime.GetDefaultRoutineProfile(ctx, r.OrgID)
		if err != nil {
			return SubmitRequest{}, err
		}
		if profile != nil {
			profileID = &profile.ID
		}
	}
	chat := eventID(in.OccurrenceID, "routine-thread")
	input := SubmitRequest{MessageID: turnID, ChatID: chat, OrgID: r.OrgID, UserID: r.OwnerUserID, ProfileID: profileID, Kind: "routine",
		ManualTrigger: !in.Scheduled, RoutineID: r.ID, RoutineName: r.Name, RoutineTimezone: r.Timezone, RoutineDelivery: r.Delivery,
		Text: r.Prompt, Unattended: true, Ephemeral: true}
	key := routines.ManualOccurrenceKey(in.OccurrenceID)
	if in.Scheduled {
		key = routines.ScheduledOccurrenceKey(in.RoutineID, in.ScheduledFor)
	}
	if _, err := s.Settings(ctx, input); err != nil {
		return input, err
	}
	err = db.WithTx(ctx, s.Pool, func(tx pgx.Tx) error {
		// An existing run chat preserves idempotency across worker retries.
		var existingParent, existingProject *string
		err := tx.QueryRow(ctx, `SELECT parent_chat_id::text, project_id::text FROM chats WHERE id=$1`, chat).Scan(&existingParent, &existingProject)
		if err == nil {
			if existingParent != nil {
				input.DeliveryChatID = *existingParent
			}
			if existingProject != nil {
				input.ProjectID = existingProject
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var delivery string
		var activeChat, activeProject *string
		var activeApproval []byte
		err = tx.QueryRow(ctx, `SELECT r.delivery,c.id::text,c.project_id::text,c.approval FROM agent_routines r
 LEFT JOIN chats c ON c.id=r.delivery_chat_id AND c.org_id=r.org_id AND c.user_id=r.owner_user_id
 AND c.archived_at IS NULL AND c.deleted_at IS NULL
 WHERE r.id=$1 FOR UPDATE OF r`, r.ID).Scan(&delivery, &activeChat, &activeProject, &activeApproval)
		if err != nil {
			return err
		}
		// Only link an existing active delivery thread up front (inheriting its project
		// binding and per-thread approval override so project-scoped routines keep
		// paired-Machine tools/AGENTS.md and honor stricter delivery-thread policies).
		// New delivery threads are created lazily in FinishRoutine when the run actually
		// posts output.
		var parentChatID *string
		var runApproval []byte
		if delivery == "thread" && activeChat != nil {
			input.DeliveryChatID = *activeChat
			parentChatID = activeChat
			runApproval = activeApproval
			if activeProject != nil {
				input.ProjectID = activeProject
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO chats(id,org_id,user_id,profile_id,parent_chat_id,project_id,type,internal,title,approval)
   VALUES($1,$2,$3,$4,$5,$6,'routine',true,$7,$8) ON CONFLICT(id) DO NOTHING`, chat, r.OrgID, r.OwnerUserID, profileID, parentChatID, input.ProjectID, r.Name, runApproval); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO routine_occurrences(id,routine_id,occurrence_key,scheduled_for,status,run_chat_id)
   VALUES($1,$2,$3,$4,'running',$5) ON CONFLICT(id) DO NOTHING`, in.OccurrenceID, r.ID, key, in.ScheduledFor, chat)
		return err
	})
	return input, err
}

func isSilentRoutineReply(text string) bool {
	trimmed := strings.TrimSpace(text)
	return trimmed == "" || strings.EqualFold(strings.Trim(trimmed, "` \t\r\n"), "NO_REPLY")
}

func (s *PGStore) FinishRoutine(ctx context.Context, in RoutineInput, out TurnResult) (string, error) {
	var deliveredChat string
	err := db.WithTx(ctx, s.Pool, func(tx pgx.Tx) error {
		var org, user, routineName, deliveryMode string
		var delivery, runChatID, routineProfileID *string
		err := tx.QueryRow(ctx, `SELECT r.org_id::text,r.owner_user_id::text,r.name,r.delivery,
 COALESCE(c.parent_chat_id, CASE WHEN r.delivery='thread' THEN dc.id ELSE NULL END)::text,
 o.run_chat_id::text, COALESCE(c.profile_id, r.profile_id)::text
 FROM agent_routines r
 LEFT JOIN routine_occurrences o ON o.routine_id=r.id AND o.id=$2
 LEFT JOIN chats c ON c.id=o.run_chat_id
 LEFT JOIN chats dc ON dc.id=r.delivery_chat_id AND dc.org_id=r.org_id AND dc.user_id=r.owner_user_id
  AND dc.archived_at IS NULL AND dc.deleted_at IS NULL
 WHERE r.id=$1 FOR UPDATE OF r`, in.RoutineID, in.OccurrenceID).Scan(&org, &user, &routineName, &deliveryMode, &delivery, &runChatID, &routineProfileID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		ensureDeliveryChat := func() (string, error) {
			if delivery != nil && *delivery != "" {
				return *delivery, nil
			}
			newChatID := eventID(in.OccurrenceID, "routine-delivery-chat")
			if _, err := tx.Exec(ctx, `INSERT INTO chats(id,org_id,user_id,title,profile_id) VALUES($1,$2,$3,$4,$5)
 ON CONFLICT(id) DO NOTHING`, newChatID, org, user, routineName, routineProfileID); err != nil {
				return "", err
			}
			if deliveryMode == "thread" {
				if _, err := tx.Exec(ctx, `UPDATE agent_routines SET delivery_chat_id=$2,updated_at=now() WHERE id=$1`, in.RoutineID, newChatID); err != nil {
					return "", err
				}
			}
			if runChatID != nil && *runChatID != "" {
				if _, err := tx.Exec(ctx, `UPDATE chats SET parent_chat_id=$2 WHERE id=$1`, *runChatID, newChatID); err != nil {
					return "", err
				}
			}
			if err := notifyJSON(ctx, tx, routines.NotifyChannelWorkspace, map[string]any{"org_id": org, "user_id": user, "parts": []string{"chats"}}); err != nil {
				return "", err
			}
			delivery = &newChatID
			return newChatID, nil
		}
		status := "succeeded"
		if out.Status != "completed" {
			status = "failed"
		}
		key := routines.ManualOccurrenceKey(in.OccurrenceID)
		if in.Scheduled {
			key = routines.ScheduledOccurrenceKey(in.RoutineID, in.ScheduledFor)
		}
		change, err := tx.Exec(ctx, `INSERT INTO routine_occurrences(id,routine_id,occurrence_key,scheduled_for,status,error_text,settled_at,run_id)
   VALUES($1,$2,$3,$4,$5,NULLIF($6,''),now(),(SELECT id FROM agent_runs WHERE id=$7))
   ON CONFLICT(id) DO UPDATE SET status=excluded.status,error_text=excluded.error_text,settled_at=excluded.settled_at,run_id=excluded.run_id
   WHERE routine_occurrences.settled_at IS NULL`, in.OccurrenceID, in.RoutineID, key, in.ScheduledFor, status, out.Error, out.TurnID)
		if err != nil {
			return err
		}
		if change.RowsAffected() == 0 {
			var existingDelivered string
			if qErr := tx.QueryRow(ctx, `SELECT chat_id::text FROM thread_events WHERE id=$1`, eventID(in.OccurrenceID, "routine-delivery")).Scan(&existingDelivered); qErr == nil {
				deliveredChat = existingDelivered
			}
			return nil
		}
		if out.TurnID != "" {
			if _, err := tx.Exec(ctx, `UPDATE agent_runs SET routine_id=$2 WHERE id=$1`, out.TurnID, in.RoutineID); err != nil {
				return err
			}
			if err := notifyAgentRun(ctx, tx, org, user, out.TurnID); err != nil {
				return err
			}
		}
		var newFailures int
		if status == "succeeded" {
			if _, err := tx.Exec(ctx, `UPDATE agent_routines SET consecutive_failures=0,updated_at=now() WHERE id=$1`, in.RoutineID); err != nil {
				return err
			}
		} else if in.Scheduled {
			if err := tx.QueryRow(ctx, `UPDATE agent_routines SET consecutive_failures=consecutive_failures+1,
    last_failure_at=now(),updated_at=now() WHERE id=$1 RETURNING consecutive_failures`, in.RoutineID).Scan(&newFailures); err != nil {
				return err
			}
		}
		if status == "succeeded" {
			rows, err := tx.Query(ctx, `SELECT a.id::text,a.filename,a.content_type,a.size_bytes FROM attachments a
     JOIN routine_occurrences ro ON a.chat_id=ro.run_chat_id
     WHERE ro.id=$1 AND a.hosted_command_id=$2 ORDER BY a.created_at,a.id`, in.OccurrenceID, out.TurnID)
			if err != nil {
				return err
			}
			refs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (agentloop.AttachmentRef, error) {
				var ref agentloop.AttachmentRef
				err := row.Scan(&ref.ID, &ref.Filename, &ref.ContentType, &ref.SizeBytes)
				ref.Modality = threads.ModalityOf(ref.ContentType)
				return ref, err
			})
			if err != nil {
				return err
			}
			silent := isSilentRoutineReply(out.Text)
			if !silent || len(refs) > 0 {
				targetChat, err := ensureDeliveryChat()
				if err != nil {
					return err
				}
				deliveredChat = targetChat
				blocks := make([]map[string]string, 0, 1)
				if !silent {
					blocks = append(blocks, map[string]string{"type": "text", "text": out.Text})
				}
				event := Event{ID: eventID(in.OccurrenceID, "routine-delivery"), Type: "assistant_message", Payload: map[string]any{
					"type": "assistant_message", "turn": 0, "step": 0, "usage": map[string]any{}, "model": "", "posted": true, "blocks": blocks}}
				var ids []string
				for _, ref := range refs {
					ids = append(ids, ref.ID)
				}
				if len(ids) > 0 {
					event.Payload["attachments"] = refs
				}
				if err := appendEvents(ctx, tx, targetChat, []Event{event}); err != nil {
					return err
				}
				if len(ids) > 0 {
					if _, err := tx.Exec(ctx, `UPDATE attachments SET chat_id=$1,event_id=$2 WHERE id=ANY($3::uuid[])`, targetChat, event.ID, ids); err != nil {
						return err
					}
				}
			}
		} else if in.Scheduled {
			targetChat, err := ensureDeliveryChat()
			if err != nil {
				return err
			}
			deliveredChat = targetChat
			noticeText := fmt.Sprintf("Scheduled routine %q failed: %s", routineName, out.Error)
			if newFailures >= routines.AutoPauseFailureThreshold {
				noticeText = fmt.Sprintf("Scheduled routine %q failed (%d consecutive failures) and was automatically paused: %s", routineName, newFailures, out.Error)
			}
			event := Event{
				ID:   eventID(in.OccurrenceID, "routine-delivery"),
				Type: "system_message",
				Payload: map[string]any{
					"type":    "system_message",
					"content": noticeText,
				},
			}
			if err := appendEvents(ctx, tx, targetChat, []Event{event}); err != nil {
				return err
			}
		}
		return routineNotify(ctx, tx, in.RoutineID, org, user)
	})
	return deliveredChat, err
}

func (s *PGStore) ActiveRoutines(ctx context.Context) ([]routines.Routine, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id::text FROM agent_routines WHERE enabled AND kind='cron' AND kagent_schedule_id IS NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	result := make([]routines.Routine, 0, len(ids))
	for _, id := range ids {
		r, err := s.RoutineStore.GetByID(ctx, id)
		if err != nil {
			return nil, err
		}
		if r != nil {
			result = append(result, *r)
		}
	}
	return result, nil
}

func (s *PGStore) GetRoutine(ctx context.Context, id string) (*routines.Routine, error) {
	if s.RoutineStore == nil {
		return nil, nil
	}
	r, err := s.RoutineStore.GetByID(ctx, id)
	if err != nil {
		var apiErr *routines.APIError
		if errors.As(err, &apiErr) && apiErr.Status == 404 {
			return nil, nil
		}
		return nil, err
	}
	return r, nil
}

// legacyPendingTurn captures a pre-Restate queued turn_commands row to transfer into Restate.
type legacyPendingTurn struct {
	ID            string
	OrgID         string
	UserID        string
	ChatID        string
	Kind          string
	ProfileID     *string
	ProjectID     *string
	UserText      string
	AttachmentIDs []string
	Unattended    bool
	StopAndSend   bool
	SendMode      string
}

// SettleLegacyRunningCommands cancels unfinished pre-Restate running/submitted
// turn_commands (rows lacking Restate's request.message_id / payload.restate_start_seq
// markers) and recomputes chats.generating so upgraded Threads do not stay stuck.
func (s *PGStore) SettleLegacyRunningCommands(ctx context.Context) (int, error) {
	var settled int
	err := db.WithTx(ctx, s.Pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			UPDATE turn_commands
			SET status = 'cancelled', finished_at = now()
			WHERE finished_at IS NULL
			  AND status IN ('running', 'submitted')
			  AND NOT (request ? 'message_id')
			  AND NOT (payload ? 'restate_start_seq')
			RETURNING id::text, org_id::text, user_id::text, chat_id::text, COALESCE(subagent_run_id::text, '')
		`)
		if err != nil {
			return err
		}
		type settledRow struct {
			id, orgID, userID, chatID, subagentID string
		}
		list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (settledRow, error) {
			var r settledRow
			return r, row.Scan(&r.id, &r.orgID, &r.userID, &r.chatID, &r.subagentID)
		})
		if err != nil {
			return err
		}
		settled = len(list)
		if settled == 0 {
			return nil
		}
		seenChats := make(map[string]settledRow, len(list))
		for _, r := range list {
			seenChats[r.chatID] = r
			if _, err := tx.Exec(ctx, `
				UPDATE agent_runs
				SET status = 'cancelled', finished_at = now(),
				    error_message = COALESCE(NULLIF(error_message, ''), 'interrupted by runtime upgrade')
				WHERE id = $1::uuid AND finished_at IS NULL
			`, r.id); err != nil {
				return err
			}
			if err := notifyAgentRun(ctx, tx, r.orgID, r.userID, r.id); err != nil {
				return err
			}
			if r.subagentID != "" {
				var parentChat string
				qErr := tx.QueryRow(ctx, `
					UPDATE subagent_runs
					SET status = 'cancelled',
					    error_text = COALESCE(NULLIF(error_text, ''), 'interrupted by runtime upgrade'),
					    completed_at = COALESCE(completed_at, now()),
					    updated_at = now()
					WHERE id = $1::uuid AND status IN ('spawning', 'running', 'waiting_approval')
					RETURNING parent_chat_id::text
				`, r.subagentID).Scan(&parentChat)
				if qErr != nil && !errors.Is(qErr, pgx.ErrNoRows) {
					return qErr
				}
				if qErr == nil {
					if err := notifySubagentChange(ctx, tx, r.orgID, parentChat, r.chatID); err != nil {
						return err
					}
				}
			}
		}
		for chatID, r := range seenChats {
			var generating bool
			if err := tx.QueryRow(ctx, `
				UPDATE chats c
				SET generating = EXISTS(
					SELECT 1 FROM turn_commands tc
					WHERE tc.chat_id = c.id
					  AND tc.status IN ('pending', 'submitted', 'running')
					  AND tc.finished_at IS NULL
				)
				WHERE c.id = $1::uuid
				RETURNING generating
			`, chatID).Scan(&generating); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if err := notifyJSON(ctx, tx, "guild_chat_status", map[string]any{
				"org_id": r.orgID, "user_id": r.userID, "chat_id": chatID, "generating": generating,
			}); err != nil {
				return err
			}
			if err := db.Notify(ctx, tx, "guild_turn_queue", chatID); err != nil {
				return err
			}
			if err := db.Notify(ctx, tx, "guild_thread_committed", chatID); err != nil {
				return err
			}
		}
		return nil
	})
	return settled, err
}

// ListLegacyPendingCommands returns unfinished pre-Restate pending turn_commands
// ordered by queue position so startup can transfer them into Restate.
func (s *PGStore) ListLegacyPendingCommands(ctx context.Context) ([]legacyPendingTurn, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT id::text, org_id::text, user_id::text, chat_id::text, kind,
		       profile_id::text,
		       NULLIF(payload->>'project_id', ''),
		       COALESCE(payload->>'user_text', ''),
		       COALESCE(payload->'attachment_ids', '[]'::jsonb),
		       COALESCE((payload->>'unattended')::boolean, false),
		       stop_and_send,
		       COALESCE(payload->>'send_mode', '')
		FROM turn_commands
		WHERE finished_at IS NULL
		  AND status = 'pending'
		  AND NOT (request ? 'message_id')
		ORDER BY position ASC
	`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (legacyPendingTurn, error) {
		var out legacyPendingTurn
		var attRaw []byte
		if err := row.Scan(
			&out.ID, &out.OrgID, &out.UserID, &out.ChatID, &out.Kind,
			&out.ProfileID, &out.ProjectID, &out.UserText, &attRaw,
			&out.Unattended, &out.StopAndSend, &out.SendMode,
		); err != nil {
			return out, err
		}
		_ = json.Unmarshal(attRaw, &out.AttachmentIDs)
		return out, nil
	})
}

// CancelLegacyPendingCommand cancels a legacy pending command that has been transferred
// or cannot be transferred (for example, a deleted/archived thread or a legacy subagent_result
// wakeup) and refreshes chats.generating.
func (s *PGStore) CancelLegacyPendingCommand(ctx context.Context, id, orgID, userID, chatID string) error {
	return db.WithTx(ctx, s.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE turn_commands
			SET status = 'cancelled', finished_at = now()
			WHERE id = $1::uuid AND status = 'pending' AND finished_at IS NULL
		`, id)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		var generating bool
		if err := tx.QueryRow(ctx, `
			UPDATE chats c
			SET generating = EXISTS(
				SELECT 1 FROM turn_commands tc
				WHERE tc.chat_id = c.id
				  AND tc.status IN ('pending', 'submitted', 'running')
				  AND tc.finished_at IS NULL
			)
			WHERE c.id = $1::uuid
			RETURNING generating
		`, chatID).Scan(&generating); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := notifyJSON(ctx, tx, "guild_chat_status", map[string]any{
			"org_id": orgID, "user_id": userID, "chat_id": chatID, "generating": generating,
		}); err != nil {
			return err
		}
		return db.Notify(ctx, tx, "guild_turn_queue", chatID)
	})
}

var (
	_ RoutineStore       = (*PGStore)(nil)
	_ RoutineStateReader = (*PGStore)(nil)
)
