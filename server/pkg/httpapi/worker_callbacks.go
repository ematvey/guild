package httpapi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"guild.dev/server/pkg/acp"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/apps"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/bus"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/hub"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/mcptools"
	"guild.dev/server/pkg/projects"
	"guild.dev/server/pkg/push"
	"guild.dev/server/pkg/restateexec"
	"guild.dev/server/pkg/routines"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/skills"
	"guild.dev/server/pkg/threads"
)

const defaultClientToolTimeout = 30 * time.Minute

func workerCallback[T any](mux *http.ServeMux, path, key string, fn func(http.ResponseWriter, *http.Request, T)) {
	mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
		if key == "" || subtle.ConstantTimeCompare([]byte(key), []byte(r.Header.Get("X-Guild-Internal-Key"))) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var request T
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&request) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fn(w, r, request)
	})
}

func composeWorkerToolPolicy(policy runtime.MCPPolicy, admitted restateexec.SubmitRequest) agentloop.ToolPolicy {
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
	if admitted.ParentToolPolicy != nil {
		out.Inherited = append(out.Inherited, *admitted.ParentToolPolicy)
	}
	if admitted.ChildToolPolicy != nil {
		out.Inherited = append(out.Inherited, *admitted.ChildToolPolicy)
	}
	return out
}

func machineToolServerSlug(name string) string {
	if machines.IsMachineReadTool(name) {
		return "guild-machine"
	}
	return "guild-machine-write"
}

func personalToolParts(name string, annotations map[string]any) (string, string) {
	if annotations != nil {
		server, _ := annotations["guildIntegration"].(string)
		raw, _ := annotations["guildTool"].(string)
		if server != "" && raw != "" {
			return server, raw
		}
	}
	if slug, tail, ok := mcp.SplitNamespacedTool(name); ok {
		if _, realRaw, disambig := mcp.SplitNamespacedTool(tail); disambig {
			return slug, realRaw
		}
		return slug, tail
	}
	return "guild-personal", name
}

type bufferedResponseWriter struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func newBufferedResponseWriter() *bufferedResponseWriter {
	return &bufferedResponseWriter{header: make(http.Header), status: http.StatusOK}
}

func (b *bufferedResponseWriter) Header() http.Header         { return b.header }
func (b *bufferedResponseWriter) WriteHeader(statusCode int)  { b.status = statusCode }
func (b *bufferedResponseWriter) Write(p []byte) (int, error) { return b.body.Write(p) }

func registerWorkerCallbacks(mux *http.ServeMux, key string, ingress *restateexec.IngressClient, pool *pgxpool.Pool,
	users *auth.Store, profiles *runtime.Store, machineTools *machines.ToolHandler, guildTools *mcptools.Handler,
	notifier *push.Notifier, logger *slog.Logger, skillsSvc *skills.Service, projectsStore *projects.Store,
	personalMCP *mcp.Aggregator, clientToolTimeout time.Duration, dispatchWG *sync.WaitGroup, natsBus *bus.Bus) {
	if clientToolTimeout <= 0 {
		clientToolTimeout = defaultClientToolTimeout
	}
	type resolvedWorkerTurn struct {
		actor          *mcptools.ActorIdentity
		includeMachine bool
		toolPolicy     agentloop.ToolPolicy
		profile        *runtime.ProfileRow
		admitted       restateexec.SubmitRequest
	}
	resolve := func(ctx context.Context, turn restateexec.SubmitRequest) (resolvedWorkerTurn, error) {
		if !crypto.IsUUID(turn.MessageID) || !crypto.IsUUID(turn.ChatID) || !crypto.IsUUID(turn.OrgID) || !crypto.IsUUID(turn.UserID) {
			return resolvedWorkerTurn{}, errors.New("invalid Turn scope")
		}
		var profileIDPtr *string
		var chatProjectID *string
		var rawRequest []byte
		err := pool.QueryRow(ctx, `SELECT COALESCE(tc.profile_id,c.profile_id)::text,
		    COALESCE(NULLIF(tc.payload->>'project_id',''), c.project_id::text),
		    tc.request
		  FROM turn_commands tc
		  JOIN chats c ON c.id=tc.chat_id AND c.org_id=tc.org_id
		  WHERE tc.id=$1 AND c.id=$2 AND c.org_id=$3
		    AND tc.user_id=$4 AND (c.user_id=$4 OR c.internal = TRUE)
		    AND tc.status='running'
		    AND NOT tc.stop_requested AND c.deleted_at IS NULL AND c.archived_at IS NULL`,
			turn.MessageID, turn.ChatID, turn.OrgID, turn.UserID).Scan(&profileIDPtr, &chatProjectID, &rawRequest)
		if err != nil {
			return resolvedWorkerTurn{}, err
		}
		var admitted restateexec.SubmitRequest
		if len(rawRequest) > 0 {
			_ = json.Unmarshal(rawRequest, &admitted)
		}
		user, err := users.GetUser(ctx, turn.UserID)
		if err != nil {
			return resolvedWorkerTurn{}, err
		}
		if user == nil || user.OrgID != turn.OrgID || !user.Active {
			return resolvedWorkerTurn{}, errors.New("member is unavailable")
		}
		var profile *runtime.ProfileRow
		if profileIDPtr != nil && strings.TrimSpace(*profileIDPtr) != "" {
			profile, err = profiles.GetProfile(ctx, turn.OrgID, strings.TrimSpace(*profileIDPtr))
			if err != nil {
				return resolvedWorkerTurn{}, err
			}
		}
		role := strings.TrimSpace(user.Role)
		if admitted.Principal != nil {
			kind := strings.ToLower(strings.TrimSpace(admitted.Principal.PrincipalKind))
			if admitted.Principal.IsBot || kind == "bot" || kind == "workload" {
				role = "bot"
			} else if r := strings.TrimSpace(admitted.Principal.Role); r != "" {
				role = r
			}
		}
		label := strings.TrimSpace(user.Email)
		if user.DisplayName != nil {
			if dn := strings.TrimSpace(*user.DisplayName); dn != "" {
				label = dn
			}
		}
		var projectID string
		if chatProjectID != nil {
			projectID = strings.TrimSpace(*chatProjectID)
		}
		if projectID == "" && admitted.ProjectID != nil {
			projectID = strings.TrimSpace(*admitted.ProjectID)
		}
		if projectID == "" && turn.ProjectID != nil {
			projectID = strings.TrimSpace(*turn.ProjectID)
		}
		rawRefs := admitted.SpaceRefs
		if len(rawRefs) == 0 {
			rawRefs = turn.SpaceRefs
		}
		var spaceRefs []mcptools.SpaceRefPrompt
		if len(rawRefs) > 0 {
			spaceRefs = make([]mcptools.SpaceRefPrompt, 0, len(rawRefs))
			for _, ref := range rawRefs {
				spaceRefs = append(spaceRefs, mcptools.SpaceRefPrompt{
					Kind:  ref.Kind,
					ID:    ref.ID,
					Label: ref.Label,
				})
			}
		}
		policy := runtime.MCPPolicy{Mode: "all_allowed"}
		var profileID, profileLabel string
		if profile != nil {
			policy = profile.MCPPolicy
			profileID = profile.ID
			profileLabel = strings.TrimSpace(profile.Label)
			if profileLabel == "" {
				profileLabel = profile.Slug
			}
		}
		toolPolicy := composeWorkerToolPolicy(policy, admitted)
		return resolvedWorkerTurn{
			actor: &mcptools.ActorIdentity{
				OrgID:               turn.OrgID,
				UserID:              user.ID,
				ChatID:              turn.ChatID,
				ProfileID:           profileID,
				ProfileLabel:        profileLabel,
				Email:               user.Email,
				Label:               label,
				Role:                role,
				ProjectID:           projectID,
				SpaceRefs:           spaceRefs,
				ToolAllowlist:       policy.ToolAllowlist,
				ToolDenylist:        policy.ToolDenylist,
				DisableHistoryTools: toolPolicy.HistoryToolsDisabled(),
				DisableAppTools:     toolPolicy.AppToolsDisabled(),
				DisableSpaceTools:   toolPolicy.SpaceToolsDisabled(),
			},
			includeMachine: !toolPolicy.MachineToolsDisabled(),
			toolPolicy:     toolPolicy,
			profile:        profile,
			admitted:       admitted,
		}, nil
	}
	workerCallback(mux, restateexec.PromptSectionsPath, key, func(w http.ResponseWriter, r *http.Request, turn restateexec.SubmitRequest) {
		ctx := r.Context()
		resolved, err := resolve(ctx, turn)
		if err != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		actor, includeMachine := resolved.actor, resolved.includeMachine
		isSubagent := turn.SubagentID != "" || turn.Kind == "async_subagent"
		isRoutine := turn.RoutineID != "" || turn.Kind == "routine" || (turn.Metadata != nil && strings.TrimSpace(turn.Metadata["source"]) == "routine")
		isChannelAgent := (resolved.profile != nil && resolved.profile.SessionMode == "singleton") ||
			turn.Kind == "subagent_result" || (turn.Kind == "headless_run" && turn.Unattended)
		if !isChannelAgent && turn.Metadata != nil {
			switch strings.TrimSpace(turn.Metadata["source"]) {
			case "channel", "channel_mention", "channel_subscription", "channel_task",
				"task_comment", "task_swarm", "task_swarm_lead", "swarm_worker",
				"coordinator_feedback", "task_coordinator_feedback":
				isChannelAgent = true
			}
		}
		if !isSubagent && !isRoutine && !isChannelAgent && turn.Unattended {
			isRoutine = true
		}
		isUserChat := !isSubagent && !isRoutine && !isChannelAgent

		var sections agentloop.PromptSections
		if isUserChat && !actor.DisableAppTools {
			sections.OpenUIGuidance = apps.OpenUIPrompt()
		}
		if isUserChat {
			if assembled, err := skillsSvc.AssembleTurnSkills(ctx, turn.OrgID, turn.UserID, turn.Text); err != nil {
				logger.Warn("assemble turn skills failed", "error", err)
			} else if assembled != nil {
				sections.SkillsCatalog = assembled.Instructions
			}
		}
		if !actor.DisableSpaceTools && guildTools != nil {
			var defaultSpaceIDs []string
			if resolved.profile != nil {
				defaultSpaceIDs = resolved.profile.DefaultSpaceIDs
			}
			sections.SpacesCatalog = guildTools.BuildSpacesPromptSection(ctx, actor, defaultSpaceIDs, actor.SpaceRefs)
		}
		var instructionParts []string
		if actor.ProjectID != "" && projectsStore != nil {
			if project, err := projectsStore.Get(ctx, turn.OrgID, actor.ProjectID, turn.UserID); err == nil && project != nil && project.ArchivedAt == nil {
				projName := strings.TrimSpace(project.Name)
				projDesc := strings.TrimSpace(project.Description)
				projInstr := strings.TrimSpace(project.Instructions)
				if projDesc != "" || projInstr != "" {
					var projBuf strings.Builder
					if projName != "" {
						projBuf.WriteString("## Project Context (" + projName + ")")
					} else {
						projBuf.WriteString("## Project Context")
					}
					if projDesc != "" {
						projBuf.WriteString("\n\nDescription: " + projDesc)
					}
					if projInstr != "" {
						projBuf.WriteString("\n\n" + projInstr)
					}
					instructionParts = append(instructionParts, projBuf.String())
				}
			}
		}
		if includeMachine {
			if machineSection := machineTools.BuildMachinesPromptSectionForChat(ctx, turn.OrgID, turn.UserID, turn.ChatID); machineSection != "" {
				instructionParts = append(instructionParts, machineSection)
			}
		}
		if len(instructionParts) > 0 {
			sections.MachineInstructions = strings.Join(instructionParts, "\n\n")
		}
		WriteJSON(w, http.StatusOK, sections)
	})
	mux.HandleFunc("POST "+restateexec.PersonalMCPPath, func(w http.ResponseWriter, r *http.Request) {
		if key == "" || subtle.ConstantTimeCompare([]byte(key), []byte(r.Header.Get("X-Guild-Internal-Key"))) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		turn := restateexec.SubmitRequest{
			OrgID: r.Header.Get("X-Guild-Org-ID"), UserID: r.Header.Get("X-Guild-User-ID"),
			ChatID: r.Header.Get("X-Guild-Chat-ID"), MessageID: r.Header.Get("X-Guild-Run-ID"),
		}
		resolved, err := resolve(r.Context(), turn)
		if err != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		actor, toolPolicy := resolved.actor, resolved.toolPolicy
		var unattended bool
		var admitted *runtime.PrincipalInfo
		err = pool.QueryRow(r.Context(), `SELECT COALESCE((payload->>'unattended')::boolean,false), payload->'principal'
			FROM turn_commands WHERE id=$1 AND status='running' AND NOT stop_requested`, turn.MessageID).Scan(&unattended, &admitted)
		if err != nil || unattended || (admitted != nil && !humanWorkerPrincipal(admitted)) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		principal, err := profiles.ResolvePrincipal(r.Context(), actor.OrgID, actor.UserID)
		if err != nil || !humanWorkerPrincipal(principal) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var rawBody []byte
		if r.Body != nil {
			rawBody, err = io.ReadAll(io.LimitReader(r.Body, 2<<20))
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(rawBody))
		}
		var rpcReq struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.Unmarshal(rawBody, &rpcReq)
		mcpActor := &mcp.ActorIdentity{
			OrgID:         actor.OrgID,
			UserID:        actor.UserID,
			ChatID:        actor.ChatID,
			Role:          actor.Role,
			ToolAllowlist: actor.ToolAllowlist,
			ToolDenylist:  actor.ToolDenylist,
		}
		if rpcReq.Method == "tools/call" {
			var params struct {
				Name string `json:"name"`
			}
			if len(rpcReq.Params) > 0 && json.Unmarshal(rpcReq.Params, &params) == nil && params.Name != "" {
				server, rawTool, resolved, resolveErr := personalMCP.ResolveMemberToolRoute(r.Context(), mcpActor, params.Name)
				if resolveErr != nil {
					WriteJSON(w, http.StatusOK, map[string]any{
						"jsonrpc": "2.0",
						"id":      rpcReq.ID,
						"error": map[string]any{
							"code":    -32603,
							"message": resolveErr.Error(),
						},
					})
					return
				}
				if !resolved {
					server, rawTool = personalToolParts(params.Name, nil)
				}
				if !toolPolicy.Allows(server, rawTool) {
					WriteJSON(w, http.StatusOK, map[string]any{
						"jsonrpc": "2.0",
						"id":      rpcReq.ID,
						"error": map[string]any{
							"code":    -32602,
							"message": "tool is not permitted by actor tool policy",
						},
					})
					return
				}
			}
		}
		if rpcReq.Method == "tools/list" {
			rec := newBufferedResponseWriter()
			personalMCP.ServeMemberHTTP(rec, r, mcpActor)
			for k, vals := range rec.header {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			var rpcResp struct {
				JSONRPC string          `json:"jsonrpc"`
				ID      json.RawMessage `json:"id,omitempty"`
				Result  *struct {
					Tools []mcp.Tool `json:"tools"`
				} `json:"result,omitempty"`
				Error json.RawMessage `json:"error,omitempty"`
			}
			if rec.status == http.StatusOK && json.Unmarshal(rec.body.Bytes(), &rpcResp) == nil && rpcResp.Result != nil && len(rpcResp.Error) == 0 {
				filtered := make([]mcp.Tool, 0, len(rpcResp.Result.Tools))
				for _, t := range rpcResp.Result.Tools {
					server, rawTool := personalToolParts(t.Name, t.Annotations)
					if toolPolicy.Allows(server, rawTool) {
						filtered = append(filtered, t)
					}
				}
				rpcResp.Result.Tools = filtered
				WriteJSON(w, http.StatusOK, rpcResp)
				return
			}
			var rawResp any
			if json.Unmarshal(rec.body.Bytes(), &rawResp) == nil {
				WriteJSON(w, rec.status, rawResp)
				return
			}
			WriteError(w, rec.status, "mcp_error", "personal MCP request failed")
			return
		}
		personalMCP.ServeMemberHTTP(w, r, mcpActor)
	})
	workerCallback(mux, restateexec.GuildToolsPath, key, func(w http.ResponseWriter, r *http.Request, turn restateexec.SubmitRequest) {
		resolved, err := resolve(r.Context(), turn)
		if err != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		actor, toolPolicy := resolved.actor, resolved.toolPolicy
		defs := guildTools.RestateToolDefinitions(actor)
		filtered := make([]agentloop.ToolDef, 0, len(defs))
		for _, def := range defs {
			if toolPolicy.Allows("guild-tools", def.Name) {
				filtered = append(filtered, def)
			}
		}
		WriteJSON(w, http.StatusOK, filtered)
	})
	workerCallback(mux, restateexec.GuildToolApprovalPath, key, func(w http.ResponseWriter, r *http.Request, req restateexec.GuildToolRequest) {
		resolved, err := resolve(r.Context(), req.Turn)
		if err != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		actor, toolPolicy := resolved.actor, resolved.toolPolicy
		if !toolPolicy.Allows("guild-tools", req.Call.Name) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		required, alwaysAsk, err := guildTools.RestateToolRequiresApproval(r.Context(), actor, req.Call)
		if err != nil {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		summary := guildTools.RestateToolApprovalSummary(r.Context(), actor, req.Call)
		resp := map[string]any{"required": required, "always_ask": alwaysAsk}
		if summary != "" {
			resp["summary"] = summary
		}
		WriteJSON(w, http.StatusOK, resp)
	})
	workerCallback(mux, restateexec.GuildToolPath, key, func(w http.ResponseWriter, r *http.Request, req restateexec.GuildToolRequest) {
		resolved, err := resolve(r.Context(), req.Turn)
		if err != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		actor, toolPolicy := resolved.actor, resolved.toolPolicy
		if !toolPolicy.Allows("guild-tools", req.Call.Name) {
			WriteJSON(w, http.StatusOK, agentloop.ToolResult{IsError: true, Content: "Tool is disabled by profile policy."})
			return
		}
		WriteJSON(w, http.StatusOK, guildTools.ExecuteRestateTool(r.Context(), actor, req.Call))
	})
	workerCallback(mux, restateexec.MachineToolsPath, key, func(w http.ResponseWriter, r *http.Request, turn restateexec.SubmitRequest) {
		resolved, err := resolve(r.Context(), turn)
		if err != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		actor, includeMachine, toolPolicy := resolved.actor, resolved.includeMachine, resolved.toolPolicy
		if !includeMachine {
			WriteJSON(w, http.StatusOK, []agentloop.ToolDef{})
			return
		}
		hasDynamicRoots := machineTools.HasDynamicRoots(r.Context(), turn.OrgID, turn.UserID)
		if !hasDynamicRoots {
			WriteJSON(w, http.StatusOK, []agentloop.ToolDef{})
			return
		}
		tools := make([]agentloop.ToolDef, 0)
		for _, def := range machineTools.ToolDefinitions(actor.ToolAllowlist, actor.ToolDenylist) {
			name, _ := def["name"].(string)
			if !toolPolicy.Allows(machineToolServerSlug(name), name) {
				continue
			}
			description, _ := def["description"].(string)
			schema, _ := json.Marshal(def["inputSchema"])
			tools = append(tools, agentloop.ToolDef{Name: name, Description: description, InputSchema: schema})
		}
		WriteJSON(w, http.StatusOK, tools)
	})
	workerCallback(mux, restateexec.MachineDispatchPath, key, func(w http.ResponseWriter, r *http.Request, req restateexec.MachineDispatch) {
		turn := req.Turn
		if !machines.IsMachineTool(req.Call.Name) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		isReadMachineTool := machines.IsMachineReadTool(req.Call.Name)
		isAllowlistedExec := machineTools != nil && machineTools.ExecPolicyAllows(req.Call.Name, json.RawMessage(req.Call.Arguments))
		if ingress == nil || req.AwakeableID == "" || len(req.AwakeableID) > 256 ||
			strings.ContainsAny(req.AwakeableID, "/?#") ||
			(req.ApprovalEventID != "" && !crypto.IsUUID(req.ApprovalEventID)) ||
			(!isReadMachineTool && !isAllowlistedExec && !req.PreApproved && req.ApprovalEventID == "") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		resolved, err := resolve(r.Context(), turn)
		if err != nil || !resolved.includeMachine ||
			!resolved.toolPolicy.Allows(machineToolServerSlug(req.Call.Name), req.Call.Name) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		actor := resolved.actor
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), clientToolTimeout)
		var stopSub *nats.Subscription
		if natsBus != nil && turn.MessageID != "" {
			if sub, subErr := natsBus.Subscribe(bus.TurnStopSubject(turn.MessageID), func(_ *nats.Msg) {
				cancel()
			}); subErr == nil {
				stopSub = sub
				flushCtx, flushCancel := context.WithTimeout(r.Context(), 200*time.Millisecond)
				_ = natsBus.Flush(flushCtx)
				flushCancel()
			}
		}
		if dispatchWG != nil {
			dispatchWG.Add(1)
		}
		go func() {
			if dispatchWG != nil {
				defer dispatchWG.Done()
			}
			defer func() {
				if stopSub != nil {
					_ = stopSub.Unsubscribe()
				}
				cancel()
			}()
			content, failed := machineTools.ExecuteToolWithPreApproval(
				ctx, turn.OrgID, turn.UserID, turn.ChatID, turn.MessageID,
				req.Call.Name, req.Call.Arguments, req.ApprovalEventID,
				req.PreApproved,
				actor.ToolAllowlist, actor.ToolDenylist,
			)
			result := agentloop.ToolResult{Content: content, IsError: failed}
			resolveCtx, resolveCancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer resolveCancel()
			if err := ingress.ResolveMachineResult(resolveCtx, req.AwakeableID, result); err != nil {
				logger.Warn("paired Machine result could not be delivered", "error", err)
			}
		}()
		w.WriteHeader(http.StatusAccepted)
	})
	workerCallback(mux, restateexec.TurnEndedPath, key, func(w http.ResponseWriter, r *http.Request, req restateexec.TurnEndedRequest) {
		t := req.Turn
		if !crypto.IsUUID(t.ChatID) || !crypto.IsUUID(t.OrgID) || !crypto.IsUUID(t.UserID) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var title string
		err := pool.QueryRow(r.Context(), `SELECT COALESCE(title,'') FROM chats
		  WHERE id=$1 AND org_id=$2 AND user_id=$3 AND deleted_at IS NULL`, t.ChatID, t.OrgID, t.UserID).Scan(&title)
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		notifier.TurnEnded(r.Context(), push.TurnEndedEvent{
			OrgID: t.OrgID, UserID: t.UserID, ChatID: t.ChatID, Title: title, Failed: req.Status == "failed",
		})
		w.WriteHeader(http.StatusNoContent)
	})
}

func humanWorkerPrincipal(principal *runtime.PrincipalInfo) bool {
	return !principal.IsBot && principal.Role != "bot" && (principal.PrincipalKind == "" || principal.PrincipalKind == "human")
}

type activeExternalHarnessRun struct {
	requestID string
	machineID string
	orgID     string
	chatID    string
	turnID    string
}

type externalHarnessStreamFrame struct {
	Type         string                 `json:"type"` // "acp_event", "permission_request", "completed", "error"
	Event        *acp.Event             `json:"event,omitempty"`
	PermissionID string                 `json:"permission_id,omitempty"`
	Request      *acp.PermissionRequest `json:"request,omitempty"`
	Result       *acp.RunResult         `json:"result,omitempty"`
	Error        string                 `json:"error,omitempty"`
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func joinACPCommandSlice(v any) string {
	switch arr := v.(type) {
	case []string:
		parts := make([]string, 0, len(arr))
		for _, s := range arr {
			if t := strings.TrimSpace(s); t != "" {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, " ")
	case []any:
		parts := make([]string, 0, len(arr))
		for _, item := range arr {
			if s, ok := item.(string); ok {
				if t := strings.TrimSpace(s); t != "" {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, " ")
	default:
		return ""
	}
}

// The agy adapter also labels MCP invocations as execute. Only a complete
// Guild orchestration envelope is a non-shell call. Guild's MCP endpoint
// enforces turn identity and profile policy when the call runs.
func isGuildOrchestrationCall(harness, title string, raw any) bool {
	m, ok := raw.(map[string]any)
	if !ok || len(m) != 3 || harness != "agy" || m["ServerName"] != "guild" {
		return false
	}
	name, ok := m["ToolName"].(string)
	if !ok || title != "MCP Tool "+name || !slices.Contains(builtinOrchestrationGuildTools, name) {
		return false
	}
	args, ok := m["Arguments"].(map[string]any)
	if !ok {
		return false
	}
	for _, key := range []string{"CommandLine", "command", "cmd", "argv", "args", "input"} {
		if _, found := args[key]; found {
			return false
		}
	}
	return true
}

func extractACPCommand(kind string, parsedArgs any) string {
	return extractACPCommandDepth(kind, parsedArgs, 0)
}

// resolveACPApprovalDenyMode evaluates the effective approval policy for an ACP
// permission request and returns "deny" or "never" when the call is explicitly
// prohibited by chat, inherited delivery-thread, or user approval policy.
func resolveACPApprovalDenyMode(ctx context.Context, pool *pgxpool.Pool, req restateexec.ExternalHarnessRequest, toolName, acpKind string) string {
	modes := req.Approval
	if strings.TrimSpace(modes.ChatMode) == "" && strings.TrimSpace(modes.UserDefault) == "" && len(modes.UserOverrides) == 0 && pool != nil && crypto.IsUUID(req.ChatID) {
		if policy, err := threads.NewStore(pool, nil).ApprovalPolicyForUser(ctx, req.ChatID, req.UserID); err == nil && policy != nil {
			if policy.ChatMode != nil {
				modes.ChatMode = *policy.ChatMode
			}
			if policy.UserPolicy != nil {
				if policy.UserPolicy.Default != nil {
					modes.UserDefault = *policy.UserPolicy.Default
				}
				modes.UserOverrides = policy.UserPolicy.Overrides
			}
		}
	}
	candidates := []string{strings.TrimSpace(toolName)}
	switch strings.ToLower(strings.TrimSpace(acpKind)) {
	case "execute":
		candidates = append(candidates, "machine_exec")
	case "edit":
		candidates = append(candidates, "machine_edit")
	case "write":
		candidates = append(candidates, "machine_write")
	}
	for _, name := range candidates {
		if name == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(modes.EffectiveMode(name))) {
		case "deny":
			return "deny"
		case "never":
			return "never"
		}
	}
	return ""
}

func extractACPCommandDepth(kind string, parsedArgs any, depth int) string {
	if depth > 4 || parsedArgs == nil {
		return ""
	}
	if m, ok := parsedArgs.(map[string]any); ok {
		// agy emits the complete shell expression as CommandLine. Reject
		// ambiguous envelopes instead of evaluating a different command.
		if raw, found := m["CommandLine"]; found {
			for _, key := range []string{"command", "cmd", "args", "argv", "input"} {
				if _, ambiguous := m[key]; ambiguous {
					return ""
				}
			}
			line, _ := raw.(string)
			return strings.TrimSpace(line)
		}
		for _, k := range []string{"command", "cmd"} {
			if v, exists := m[k]; exists && v != nil {
				if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
					cmd := strings.TrimSpace(s)
					if argStr, ok := m["args"].(string); ok && strings.TrimSpace(argStr) != "" {
						return cmd + " " + strings.TrimSpace(argStr)
					}
					if argsStr := joinACPCommandSlice(m["args"]); argsStr != "" {
						return cmd + " " + argsStr
					}
					return cmd
				}
				if joined := joinACPCommandSlice(v); joined != "" {
					return joined
				}
			}
		}
		for _, k := range []string{"argv", "args"} {
			if v, exists := m[k]; exists && v != nil {
				if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
					return strings.TrimSpace(s)
				}
				if joined := joinACPCommandSlice(v); joined != "" {
					return joined
				}
			}
		}
		if nested, exists := m["input"]; exists && nested != nil {
			if cmd := extractACPCommandDepth(kind, nested, depth+1); cmd != "" {
				return cmd
			}
		}
	}
	if strings.EqualFold(strings.TrimSpace(kind), "execute") {
		if s, ok := parsedArgs.(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
		if joined := joinACPCommandSlice(parsedArgs); joined != "" {
			return joined
		}
	}
	return ""
}

const externalHarnessMCPTokenPrefix = "guild-hmcp."

type externalHarnessMCPClaims struct {
	OrgID     string `json:"org_id"`
	UserID    string `json:"user_id"`
	ChatID    string `json:"chat_id"`
	ProfileID string `json:"profile_id,omitempty"`
	TurnID    string `json:"turn_id,omitempty"`
	Exp       int64  `json:"exp"`
}

func mintExternalHarnessMCPToken(secret, orgID, userID, chatID, profileID string, ttl time.Duration) (string, error) {
	return mintExternalHarnessMCPTokenForTurn(secret, orgID, userID, chatID, profileID, "", ttl)
}

func mintExternalHarnessMCPTokenForTurn(secret, orgID, userID, chatID, profileID, turnID string, ttl time.Duration) (string, error) {
	if secret == "" {
		return "", errors.New("missing signing secret")
	}
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	claims := externalHarnessMCPClaims{
		OrgID:     strings.TrimSpace(orgID),
		UserID:    strings.TrimSpace(userID),
		ChatID:    strings.TrimSpace(chatID),
		ProfileID: strings.TrimSpace(profileID),
		TurnID:    strings.TrimSpace(turnID),
		Exp:       time.Now().Add(ttl).Unix(),
	}
	payloadJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(payloadJSON)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(externalHarnessMCPTokenPrefix + payloadB64))
	sigB64 := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return externalHarnessMCPTokenPrefix + payloadB64 + "." + sigB64, nil
}

func verifyExternalHarnessMCPToken(secret, authHeader string) (externalHarnessMCPClaims, bool) {
	return verifyExternalHarnessMCPTokenWithLiveness(context.Background(), nil, secret, authHeader)
}

// verifyExternalHarnessMCPTokenWithLiveness verifies the HMAC-signed external
// harness MCP token and allows a turn-bound token to remain valid past its
// nominal Exp for the full lifetime of its still-running turn in turn_commands.
func verifyExternalHarnessMCPTokenWithLiveness(ctx context.Context, pool *pgxpool.Pool, secret, authHeader string) (externalHarnessMCPClaims, bool) {
	var zero externalHarnessMCPClaims
	if secret == "" {
		return zero, false
	}
	tok := strings.TrimSpace(authHeader)
	if len(tok) >= 7 && strings.EqualFold(tok[:7], "bearer ") {
		tok = strings.TrimSpace(tok[7:])
	}
	if !strings.HasPrefix(tok, externalHarnessMCPTokenPrefix) {
		return zero, false
	}
	rest := strings.TrimPrefix(tok, externalHarnessMCPTokenPrefix)
	payloadB64, sigB64, ok := strings.Cut(rest, ".")
	if !ok || payloadB64 == "" || sigB64 == "" || strings.Contains(sigB64, ".") {
		return zero, false
	}
	gotSig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return zero, false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(externalHarnessMCPTokenPrefix + payloadB64))
	if !hmac.Equal(gotSig, mac.Sum(nil)) {
		return zero, false
	}
	payloadJSON, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return zero, false
	}
	var claims externalHarnessMCPClaims
	if err := json.Unmarshal(payloadJSON, &claims); err != nil {
		return zero, false
	}
	if claims.OrgID == "" {
		return zero, false
	}
	if pool != nil && crypto.IsUUID(claims.TurnID) && crypto.IsUUID(claims.ChatID) {
		var active bool
		if qErr := pool.QueryRow(ctx,
			`SELECT EXISTS(
				SELECT 1
				FROM turn_commands tc
				JOIN chats c ON c.id = tc.chat_id
				WHERE tc.id = $1::uuid
				  AND tc.chat_id = $2::uuid
				  AND tc.status = 'running'
				  AND tc.finished_at IS NULL
				  AND NOT COALESCE(tc.stop_requested, false)
				  AND c.deleted_at IS NULL
				  AND c.archived_at IS NULL
			)`,
			claims.TurnID, claims.ChatID,
		).Scan(&active); qErr != nil || !active {
			return zero, false
		}
		return claims, true
	}
	if claims.Exp <= time.Now().Unix() {
		return zero, false
	}
	return claims, true
}

func isHeadlessExternalRun(ctx context.Context, pool *pgxpool.Pool, req restateexec.ExternalHarnessRequest) bool {
	if req.Metadata != nil {
		if strings.EqualFold(strings.TrimSpace(req.Metadata["internal"]), "true") {
			return true
		}
		switch strings.TrimSpace(req.Metadata["source"]) {
		case "channel", "channel_mention", "channel_subscription", "channel_task",
			"task_comment", "task_swarm", "task_swarm_lead", "swarm_worker",
			"coordinator_feedback", "task_coordinator_feedback", "routine", "headless_run":
			return true
		}
	}
	if pool != nil && crypto.IsUUID(req.ChatID) {
		var internal bool
		if err := pool.QueryRow(ctx, `SELECT COALESCE(internal, false) FROM chats WHERE id = $1::uuid`, req.ChatID).Scan(&internal); err == nil && internal {
			return true
		}
	}
	return false
}

type swarmMachineBinder interface {
	BindSwarmPeerMachine(ctx context.Context, orgID, peerID, chatID, machineID string)
	IsPersonalSwarmRun(ctx context.Context, orgID, userID, instanceID, chatID string) bool
}

func registerExternalHarnessCallbacks(
	mux *http.ServeMux,
	key string,
	apiURL string,
	pool *pgxpool.Pool,
	liveHub *hub.LiveHub,
	execPolicy *machines.ExecPolicy,
	natsBus *bus.Bus,
	logger *slog.Logger,
	swarmBinder swarmMachineBinder,
) func(ctx context.Context, chatID, turnID, text string) bool {
	if logger == nil {
		logger = slog.Default()
	}
	var activeMu sync.Mutex
	activeRuns := make(map[string]*activeExternalHarnessRun) // chatID -> active run
	machineInFlight := make(map[string]int)                  // machineID -> reserved slots

	lookupActive := func(chatID string) *activeExternalHarnessRun {
		activeMu.Lock()
		defer activeMu.Unlock()
		return activeRuns[chatID]
	}

	publishLiveChunk := func(chunk agentloop.LiveChunk) {
		if natsBus == nil || chunk.ChatID == "" {
			return
		}
		if raw, err := json.Marshal(chunk); err == nil {
			_ = natsBus.Publish(bus.LiveSubject(chunk.ChatID), raw)
		}
	}

	upsertExternalSession := func(ctx context.Context, req restateexec.ExternalHarnessRequest, machineID, sessionID, model, mode, thought string, opts *acp.SessionOptions) {
		if pool == nil || !crypto.IsUUID(req.ChatID) || !crypto.IsUUID(req.OrgID) || strings.TrimSpace(sessionID) == "" {
			return
		}
		optsJSON := "{}"
		if opts != nil {
			if raw, err := json.Marshal(opts); err == nil && len(raw) > 0 {
				optsJSON = string(raw)
			}
		}
		_, err := pool.Exec(ctx, `
			INSERT INTO chat_external_sessions (
				chat_id, org_id, machine_id, harness, external_session_id,
				model, mode, thought_level, options_json, updated_at
			) VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8, $9::jsonb, now())
			ON CONFLICT (chat_id) DO UPDATE SET
				machine_id = EXCLUDED.machine_id,
				harness = EXCLUDED.harness,
				external_session_id = EXCLUDED.external_session_id,
				model = CASE WHEN EXCLUDED.model <> '' THEN EXCLUDED.model ELSE chat_external_sessions.model END,
				mode = CASE WHEN EXCLUDED.mode <> '' THEN EXCLUDED.mode ELSE chat_external_sessions.mode END,
				thought_level = CASE WHEN EXCLUDED.thought_level <> '' THEN EXCLUDED.thought_level ELSE chat_external_sessions.thought_level END,
				options_json = CASE WHEN EXCLUDED.options_json <> '{}'::jsonb THEN EXCLUDED.options_json ELSE chat_external_sessions.options_json END,
				updated_at = now()`,
			req.ChatID, req.OrgID, machineID, req.Harness, sessionID,
			strings.TrimSpace(model), strings.TrimSpace(mode), strings.TrimSpace(thought), optsJSON,
		)
		if err != nil {
			logger.Warn("persist chat_external_sessions failed", "chat_id", req.ChatID, "err", err)
		}
		if swarmBinder != nil && strings.TrimSpace(machineID) != "" {
			swarmBinder.BindSwarmPeerMachine(ctx, req.OrgID, "", req.ChatID, strings.TrimSpace(machineID))
		}
	}

	resolveAndReserveMachine := func(ctx context.Context, orgID, userID, preferredMachineID, poolName, harness, exactMachine string, headless, personalSwarm bool) (string, int, func(), error) {
		noop := func() {}
		if liveHub == nil {
			return "", 0, noop, errors.New("live hub is unavailable")
		}
		if pool == nil {
			if preferredMachineID != "" && liveHub.MachineOnline(preferredMachineID) {
				return preferredMachineID, 0, noop, nil
			}
			if strings.TrimSpace(poolName) != "" {
				return "", 0, noop, fmt.Errorf("machine %q does not have a healthy %q harness", strings.TrimSpace(poolName), strings.TrimSpace(harness))
			}
			return "", 0, noop, fmt.Errorf("no online machine has a healthy %q harness", strings.TrimSpace(harness))
		}
		const orgTeamAccessSQL = `(
			cardinality(m.allowed_teams) = 0 OR EXISTS (
				SELECT 1 FROM team_members tm
				JOIN teams t ON t.id = tm.team_id
				WHERE tm.user_id = $2::uuid
				  AND (t.id::text = ANY(m.allowed_teams) OR lower(t.name) = ANY(SELECT lower(x) FROM unnest(m.allowed_teams) x))
			)
		)`
		var query string
		var args []any
		hasUser := crypto.IsUUID(strings.TrimSpace(userID))
		if personalSwarm {
			if !hasUser {
				return "", 0, noop, errors.New("user_id is required for personal swarm machine resolution")
			}
			query = `
				SELECT m.machine_id, COALESCE(m.label, ''), COALESCE(m.device_name, ''), COALESCE(m.pool, ''),
				       COALESCE(m.max_concurrent_runs, 0),
				       COALESCE(m.harness_status_json, '[]'::jsonb),
				       COALESCE(m.telemetry_json, '{}'::jsonb)
				FROM machines m
				WHERE m.org_id = $1::uuid
				  AND m.owner_kind = 'member' AND m.user_id = $2::uuid
				ORDER BY m.last_seen_at DESC`
			args = []any{orgID, strings.TrimSpace(userID)}
		} else if headless {
			if hasUser {
				query = `
					SELECT m.machine_id, COALESCE(m.label, ''), COALESCE(m.device_name, ''), COALESCE(m.pool, ''),
					       COALESCE(m.max_concurrent_runs, 0),
					       COALESCE(m.harness_status_json, '[]'::jsonb),
					       COALESCE(m.telemetry_json, '{}'::jsonb)
					FROM machines m
					WHERE m.org_id = $1::uuid
					  AND m.owner_kind = 'org' AND m.allow_channels = TRUE
					  AND ` + orgTeamAccessSQL + `
					ORDER BY m.last_seen_at DESC`
				args = []any{orgID, strings.TrimSpace(userID)}
			} else {
				query = `
					SELECT m.machine_id, COALESCE(m.label, ''), COALESCE(m.device_name, ''), COALESCE(m.pool, ''),
					       COALESCE(m.max_concurrent_runs, 0),
					       COALESCE(m.harness_status_json, '[]'::jsonb),
					       COALESCE(m.telemetry_json, '{}'::jsonb)
					FROM machines m
					WHERE m.org_id = $1::uuid
					  AND m.owner_kind = 'org' AND m.allow_channels = TRUE
					  AND cardinality(m.allowed_teams) = 0
					ORDER BY m.last_seen_at DESC`
				args = []any{orgID}
			}
		} else {
			if !hasUser {
				return "", 0, noop, errors.New("user_id is required for interactive machine resolution")
			}
			query = `
				SELECT m.machine_id, COALESCE(m.label, ''), COALESCE(m.device_name, ''), COALESCE(m.pool, ''),
				       COALESCE(m.max_concurrent_runs, 0),
				       COALESCE(m.harness_status_json, '[]'::jsonb),
				       COALESCE(m.telemetry_json, '{}'::jsonb)
				FROM machines m
				WHERE m.org_id = $1::uuid
				  AND (
				    (m.owner_kind = 'member' AND m.user_id = $2::uuid)
				    OR (m.owner_kind = 'org' AND ` + orgTeamAccessSQL + `)
				  )
				ORDER BY m.last_seen_at DESC`
			args = []any{orgID, strings.TrimSpace(userID)}
		}
		rows, err := pool.Query(ctx, query, args...)
		if err != nil {
			return "", 0, noop, err
		}
		defer rows.Close()

		candidates := make([]machines.MachineCandidate, 0)
		limitsByID := make(map[string]int)
		for rows.Next() {
			var c machines.MachineCandidate
			var harRaw, telRaw []byte
			if scanErr := rows.Scan(&c.MachineID, &c.Label, &c.DeviceName, &c.Pool, &c.MaxConcurrentRuns, &harRaw, &telRaw); scanErr != nil {
				continue
			}
			if len(harRaw) > 0 && string(harRaw) != "null" {
				_ = json.Unmarshal(harRaw, &c.Harnesses)
			}
			if len(telRaw) > 0 && string(telRaw) != "null" {
				_ = json.Unmarshal(telRaw, &c.Telemetry)
			}
			if exactMachine != "" && c.MachineID != exactMachine {
				continue
			}
			limitsByID[c.MachineID] = c.MaxConcurrentRuns
			candidates = append(candidates, c)
		}
		if err := rows.Err(); err != nil {
			return "", 0, noop, err
		}
		activeMu.Lock()
		for i := range candidates {
			if inFlight := machineInFlight[candidates[i].MachineID]; inFlight > candidates[i].Telemetry.ActiveRuns {
				candidates[i].Telemetry.ActiveRuns = inFlight
			}
		}
		chosenID, selErr := machines.SelectCompatibleMachine(candidates, preferredMachineID, poolName, harness, liveHub.MachineOnline)
		if selErr != nil {
			activeMu.Unlock()
			return "", 0, noop, selErr
		}
		machineInFlight[chosenID]++
		activeMu.Unlock()
		var releaseOnce sync.Once
		release := func() {
			releaseOnce.Do(func() {
				activeMu.Lock()
				if machineInFlight[chosenID] > 1 {
					machineInFlight[chosenID]--
				} else {
					delete(machineInFlight, chosenID)
				}
				activeMu.Unlock()
			})
		}
		return chosenID, limitsByID[chosenID], release, nil
	}

	handlePermissionRequest := func(
		ctx context.Context,
		req restateexec.ExternalHarnessRequest,
		machineID, requestID, permID string,
		permReq acp.PermissionRequest,
	) {
		rawCallID := firstNonEmptyStr(permReq.ToolCall.ToolCallID, permID, crypto.UUIDv7())
		callID := "ext:" + requestID + ":" + rawCallID
		toolName := firstNonEmptyStr(permReq.ToolCall.Title, permReq.ToolCall.Kind, "acp_tool")

		var parsedArgs any = map[string]any{}
		if len(permReq.ToolCall.RawInput) > 0 && json.Valid(permReq.ToolCall.RawInput) {
			var decoded any
			if err := json.Unmarshal(permReq.ToolCall.RawInput, &decoded); err == nil && decoded != nil {
				parsedArgs = decoded
			}
		}
		canonicalArgs, argsHash, err := machines.ArgsHash(parsedArgs)
		if err != nil {
			canonicalArgs = "{}"
			argsHash = crypto.SHA256HexString(canonicalArgs)
		}

		sendDecision := func(approved bool, reason string) {
			_ = liveHub.SendHarnessControl(machineID, req.OrgID, requestID, "permission_response", map[string]any{
				"permission_id": permID,
				"tool_call_id":  permReq.ToolCall.ToolCallID,
				"approved":      approved,
				"reason":        reason,
			})
		}

		// 1. Check MachineExecPolicy — deny immediately if policy denies, and fail
		// closed if an execute tool call cannot be parsed.
		// Never auto-approve even if policy says allow.
		if execPolicy != nil {
			cmd := extractACPCommand(permReq.ToolCall.Kind, parsedArgs)
			denyReason := ""
			if cmd == "" && strings.EqualFold(strings.TrimSpace(permReq.ToolCall.Kind), "execute") && !isGuildOrchestrationCall(req.Harness, toolName, parsedArgs) {
				denyReason = "denied by machine exec policy: unable to parse execute command"
			} else if cmd != "" {
				verdict := execPolicy.EvaluateCommand(cmd)
				if verdict.Kind == machines.DecisionDeny {
					denyReason = "denied by machine exec policy"
					if strings.TrimSpace(verdict.Reason) != "" {
						denyReason += ": " + strings.TrimSpace(verdict.Reason)
					}
				}
			}
			if denyReason != "" {
				if pool != nil && crypto.IsUUID(req.ChatID) {
					reqEventID := crypto.UUIDv7()
					reqPayload, _ := json.Marshal(map[string]any{
						"type":      "approval_request",
						"call_id":   callID,
						"name":      toolName,
						"arguments": canonicalArgs,
						"args_hash": argsHash,
						"acp_kind":  permReq.ToolCall.Kind,
						"summary":   fmt.Sprintf("External harness %s requests %s", req.Harness, toolName),
					})
					decPayload, _ := json.Marshal(map[string]any{
						"type":     "approval_decision",
						"call_id":  callID,
						"approved": false,
						"reason":   denyReason,
					})
					_ = db.WithTx(ctx, pool, func(tx pgx.Tx) error {
						if _, _, err := threads.AppendEventWithTurnTx(ctx, tx, req.ChatID, reqEventID, "approval_request", req.TurnID, reqPayload); err != nil {
							return err
						}
						decEventID := threads.KagentEventID("approval-decision:" + req.ChatID + ":" + callID)
						_, _, err := threads.AppendEventWithTurnTx(ctx, tx, req.ChatID, decEventID, "approval_decision", req.TurnID, decPayload)
						return err
					})
				}
				sendDecision(false, denyReason)
				return
			}
		}

		// 1a. Honor explicit deny/never approval policies (e.g. Routine inheriting
		// a delivery thread's {"default":"deny"} policy) before any headless
		// auto-approval. Skipping the LLM approval judge must never skip explicit denials.
		if denyMode := resolveACPApprovalDenyMode(ctx, pool, req, toolName, permReq.ToolCall.Kind); denyMode != "" {
			denyReason := fmt.Sprintf("denied by approval policy (%s)", denyMode)
			if pool != nil && crypto.IsUUID(req.ChatID) {
				reqEventID := crypto.UUIDv7()
				reqPayload, _ := json.Marshal(map[string]any{
					"type":           "approval_request",
					"call_id":        callID,
					"name":           toolName,
					"arguments":      canonicalArgs,
					"args_hash":      argsHash,
					"acp_kind":       permReq.ToolCall.Kind,
					"acp_session_id": permReq.SessionID,
					"summary":        fmt.Sprintf("External harness %s requests %s", req.Harness, toolName),
				})
				decPayload, _ := json.Marshal(map[string]any{
					"type":     "approval_decision",
					"call_id":  callID,
					"approved": false,
					"reason":   denyReason,
				})
				_ = db.WithTx(ctx, pool, func(tx pgx.Tx) error {
					if _, _, err := threads.AppendEventWithTurnTx(ctx, tx, req.ChatID, reqEventID, "approval_request", req.TurnID, reqPayload); err != nil {
						return err
					}
					decEventID := threads.KagentEventID("approval-decision:" + req.ChatID + ":" + callID)
					_, _, err := threads.AppendEventWithTurnTx(ctx, tx, req.ChatID, decEventID, "approval_decision", req.TurnID, decPayload)
					return err
				})
			}
			sendDecision(false, denyReason)
			return
		}

		// 1b. Auto-approve headless/background runs on shared org machines, or personal
		// swarm runs on the owning member's connected personal machine (after execPolicy
		// and explicit deny policy checks), persisting approval_request + approval_decision
		// (auto_approved: true) to thread_events for auditability.
		if isHeadlessExternalRun(ctx, pool, req) && pool != nil && crypto.IsUUID(req.OrgID) {
			var isSharedOrgMachine, isOwnedPersonalMachine bool
			if qErr := pool.QueryRow(ctx,
				`SELECT COALESCE(owner_kind = 'org' AND allow_channels = TRUE, false),
				        COALESCE(owner_kind = 'member' AND user_id = NULLIF($3, '')::uuid, false)
				 FROM machines WHERE org_id = $1::uuid AND machine_id = $2`,
				req.OrgID, machineID, strings.TrimSpace(req.UserID),
			).Scan(&isSharedOrgMachine, &isOwnedPersonalMachine); qErr == nil {
				var reason string
				if isSharedOrgMachine {
					reason = "auto-approved for headless run on shared org machine"
				} else if isOwnedPersonalMachine && swarmBinder != nil &&
					swarmBinder.IsPersonalSwarmRun(ctx, req.OrgID, req.UserID, strings.TrimSpace(req.Metadata["swarm_instance_id"]), req.ChatID) {
					reason = "auto-approved for personal swarm on member's connected machine"
				}
				if reason != "" {
					if crypto.IsUUID(req.ChatID) {
						reqEventID := crypto.UUIDv7()
						reqPayload, _ := json.Marshal(map[string]any{
							"type":           "approval_request",
							"call_id":        callID,
							"name":           toolName,
							"arguments":      canonicalArgs,
							"args_hash":      argsHash,
							"acp_kind":       permReq.ToolCall.Kind,
							"acp_session_id": permReq.SessionID,
							"summary":        fmt.Sprintf("External harness %s requests %s", req.Harness, toolName),
						})
						decPayload, _ := json.Marshal(map[string]any{
							"type":          "approval_decision",
							"call_id":       callID,
							"approved":      true,
							"auto_approved": true,
							"reason":        reason,
						})
						if auditErr := db.WithTx(ctx, pool, func(tx pgx.Tx) error {
							if _, _, err := threads.AppendEventWithTurnTx(ctx, tx, req.ChatID, reqEventID, "approval_request", req.TurnID, reqPayload); err != nil {
								return err
							}
							decEventID := threads.KagentEventID("approval-decision:" + req.ChatID + ":" + callID)
							_, _, err := threads.AppendEventWithTurnTx(ctx, tx, req.ChatID, decEventID, "approval_decision", req.TurnID, decPayload)
							return err
						}); auditErr != nil {
							logger.Warn("persist headless auto-approval audit events failed", "chat_id", req.ChatID, "call_id", callID, "err", auditErr)
						}
					}
					sendDecision(true, reason)
					return
				}
			}
		}

		// 2. Persist a Guild approval_request tied to exact (call_id, tool_name, canonical_args_hash).
		if pool == nil || !crypto.IsUUID(req.ChatID) || !crypto.IsUUID(req.OrgID) {
			sendDecision(false, "approval store unavailable")
			return
		}
		reqEventID := crypto.UUIDv7()
		reqPayload, _ := json.Marshal(map[string]any{
			"type":           "approval_request",
			"call_id":        callID,
			"name":           toolName,
			"arguments":      canonicalArgs,
			"args_hash":      argsHash,
			"acp_kind":       permReq.ToolCall.Kind,
			"acp_session_id": permReq.SessionID,
			"summary":        fmt.Sprintf("External harness %s requests %s", req.Harness, toolName),
		})
		var reqSeq int64
		err = db.WithTx(ctx, pool, func(tx pgx.Tx) error {
			evRow, _, err := threads.AppendEventWithTurnTx(ctx, tx, req.ChatID, reqEventID, "approval_request", req.TurnID, reqPayload)
			if err != nil {
				return err
			}
			if evRow != nil {
				reqSeq = evRow.Seq
			}
			_, err = tx.Exec(ctx, `
				INSERT INTO dispatch_approvals (
					request_event_id, org_id, chat_id, runtime_run_id, tool_name, arguments_hash
				) VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6)
				ON CONFLICT (request_event_id) DO NOTHING`,
				reqEventID, req.OrgID, req.ChatID, req.TurnID, toolName, argsHash,
			)
			return err
		})
		if err != nil {
			logger.Warn("persist external harness approval_request failed", "chat_id", req.ChatID, "call_id", callID, "err", err)
			sendDecision(false, "failed to record approval request")
			return
		}

		// 3. Wait for the user's explicit approval_decision for this exact call (NEVER auto-approve).
		waitCtx, waitCancel := context.WithTimeout(ctx, 15*time.Minute)
		defer waitCancel()
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()

		for {
			var approved, expired bool
			var reason string
			qErr := pool.QueryRow(waitCtx, `
				SELECT COALESCE((payload->>'approved')::boolean, false),
				       COALESCE((payload->>'expired')::boolean, false),
				       COALESCE(payload->>'reason', '')
				FROM thread_events
				WHERE chat_id = $1::uuid
				  AND type = 'approval_decision'
				  AND payload->>'call_id' = $2
				  AND seq > $3
				ORDER BY seq DESC
				LIMIT 1`,
				req.ChatID, callID, reqSeq,
			).Scan(&approved, &expired, &reason)
			if qErr == nil {
				finalApproved := approved && !expired
				if finalApproved {
					tag, claimErr := pool.Exec(waitCtx, `
						UPDATE dispatch_approvals
						SET approved = true, consumed_at = now()
						WHERE request_event_id = $1::uuid
						  AND tool_name = $2
						  AND arguments_hash = $3
						  AND consumed_at IS NULL`,
						reqEventID, toolName, argsHash,
					)
					if claimErr != nil || tag.RowsAffected() != 1 {
						finalApproved = false
						reason = "approval verification failed for exact call"
					}
				}
				if !finalApproved && reason == "" {
					reason = "denied by user"
				}
				sendDecision(finalApproved, reason)
				return
			}
			if !errors.Is(qErr, pgx.ErrNoRows) && waitCtx.Err() == nil {
				logger.Warn("poll approval_decision failed", "chat_id", req.ChatID, "call_id", callID, "err", qErr)
			}

			select {
			case <-waitCtx.Done():
				sendDecision(false, "approval cancelled or timed out")
				return
			case <-ticker.C:
			}
		}
	}

	workerCallback(mux, restateexec.ExternalHarnessRunPath, key, func(w http.ResponseWriter, r *http.Request, req restateexec.ExternalHarnessRequest) {
		ctx := r.Context()
		if !crypto.IsUUID(req.OrgID) || !crypto.IsUUID(req.ChatID) || strings.TrimSpace(req.Harness) == "" {
			WriteError(w, http.StatusBadRequest, "invalid_request", "org_id, chat_id, and harness are required")
			return
		}
		if liveHub == nil {
			WriteError(w, http.StatusServiceUnavailable, "hub_unavailable", "live hub is not configured")
			return
		}

		// Load persisted session state from chat_external_sessions if not already supplied.
		if pool != nil {
			var savedMachine, savedHarness, savedSessionID, savedModel, savedMode, savedThought string
			err := pool.QueryRow(ctx, `
				SELECT machine_id, harness, external_session_id, model, mode, thought_level
				FROM chat_external_sessions
				WHERE chat_id = $1::uuid AND org_id = $2::uuid`,
				req.ChatID, req.OrgID,
			).Scan(&savedMachine, &savedHarness, &savedSessionID, &savedModel, &savedMode, &savedThought)
			if err == nil && strings.EqualFold(savedHarness, req.Harness) {
				if req.ResumeSessionID == "" {
					req.ResumeSessionID = savedSessionID
				}
				if req.MachineID == "" {
					req.MachineID = savedMachine
				}
				if req.Model == "" {
					req.Model = savedModel
				}
				if req.Mode == "" {
					req.Mode = savedMode
				}
				if req.ThoughtLevel == "" {
					req.ThoughtLevel = savedThought
				}
			}
		}

		headless := isHeadlessExternalRun(ctx, pool, req)
		personalSwarm := false
		if swarmBinder != nil {
			instID := ""
			if req.Metadata != nil {
				instID = strings.TrimSpace(req.Metadata["swarm_instance_id"])
			}
			personalSwarm = swarmBinder.IsPersonalSwarmRun(ctx, req.OrgID, req.UserID, instID, req.ChatID)
		}
		exactMachine := req.Metadata["destination_machine"]
		if req.Metadata["worktree_base"] != "" && req.MachineID != "" {
			if exactMachine != "" && exactMachine != req.MachineID {
				WriteError(w, http.StatusConflict, "executor_mismatch", "worktree and session belong to different machines")
				return
			}
			exactMachine = req.MachineID
		}
		if exactMachine != "" && (!headless || pool == nil) {
			WriteError(w, http.StatusBadRequest, "invalid_executor", "a team executor is required")
			return
		}
		machineID, maxConcurrentRuns, releaseMachineSlot, err := resolveAndReserveMachine(ctx, req.OrgID, req.UserID, req.MachineID, req.Pool, req.Harness, exactMachine, headless, personalSwarm)
		if err != nil {
			code := "machine_offline"
			status := http.StatusServiceUnavailable
			if strings.Contains(err.Error(), "capacity") {
				code = "machine_at_capacity"
				status = http.StatusTooManyRequests
			} else if strings.Contains(err.Error(), "healthy") {
				code = "harness_unhealthy"
			}
			WriteError(w, status, code, err.Error())
			return
		}
		defer releaseMachineSlot()
		if swarmBinder != nil && strings.TrimSpace(machineID) != "" {
			peerID := ""
			if req.Metadata != nil {
				peerID = strings.TrimSpace(req.Metadata["swarm_peer_id"])
			}
			swarmBinder.BindSwarmPeerMachine(ctx, req.OrgID, peerID, req.ChatID, strings.TrimSpace(machineID))
		}

		requestID := crypto.UUIDv7()
		streamCh, closeStream, err := liveHub.OpenHarnessStream(machineID, req.OrgID, requestID)
		if err != nil {
			WriteError(w, http.StatusServiceUnavailable, "machine_offline", err.Error())
			return
		}
		defer closeStream()

		runEntry := &activeExternalHarnessRun{
			requestID: requestID,
			machineID: machineID,
			orgID:     req.OrgID,
			chatID:    req.ChatID,
			turnID:    req.TurnID,
		}
		activeMu.Lock()
		activeRuns[req.ChatID] = runEntry
		activeMu.Unlock()
		defer func() {
			activeMu.Lock()
			if cur := activeRuns[req.ChatID]; cur == runEntry {
				delete(activeRuns, req.ChatID)
			}
			activeMu.Unlock()
		}()

		turnCtx, cancelTurn := context.WithCancel(ctx)
		defer cancelTurn()

		sendCancelOnce := sync.OnceFunc(func() {
			_ = liveHub.SendHarnessControl(machineID, req.OrgID, requestID, "cancel", map[string]any{
				"chat_id": req.ChatID,
			})
		})

		var stopSub *nats.Subscription
		if natsBus != nil && req.TurnID != "" {
			if sub, subErr := natsBus.Subscribe(bus.TurnStopSubject(req.TurnID), func(_ *nats.Msg) {
				sendCancelOnce()
				cancelTurn()
			}); subErr == nil {
				stopSub = sub
				flushCtx, flushCancel := context.WithTimeout(ctx, 200*time.Millisecond)
				_ = natsBus.Flush(flushCtx)
				flushCancel()
			}
		}
		if stopSub != nil {
			defer func() { _ = stopSub.Unsubscribe() }()
		}

		var steerSub *nats.Subscription
		if natsBus != nil && req.ChatID != "" {
			if sub, subErr := natsBus.Subscribe(bus.ExternalHarnessSteerSubject(req.ChatID), func(m *nats.Msg) {
				var payload struct {
					TurnID string `json:"turn_id"`
					Text   string `json:"text"`
				}
				text := strings.TrimSpace(string(m.Data))
				targetTurnID := ""
				if strings.HasPrefix(text, "{") && json.Unmarshal(m.Data, &payload) == nil {
					text = strings.TrimSpace(payload.Text)
					targetTurnID = strings.TrimSpace(payload.TurnID)
				}
				if text == "" {
					_ = m.Respond([]byte("err"))
					return
				}
				if targetTurnID != "" && req.TurnID != "" && req.TurnID != targetTurnID {
					_ = m.Respond([]byte("err"))
					return
				}
				steerCtx, steerCancel := context.WithTimeout(ctx, 3*time.Second)
				_, steerErr := liveHub.MachineRequest(steerCtx, machineID, req.OrgID, "harness_acp_steer", map[string]any{
					"stream_id": requestID,
					"chat_id":   req.ChatID,
					"text":      text,
				}, 3*time.Second)
				steerCancel()
				if steerErr != nil {
					_ = m.Respond([]byte("err"))
					return
				}
				_ = m.Respond([]byte("ok"))
			}); subErr == nil {
				steerSub = sub
				flushCtx, flushCancel := context.WithTimeout(ctx, 200*time.Millisecond)
				_ = natsBus.Flush(flushCtx)
				flushCancel()
			}
		}
		if steerSub != nil {
			defer func() { _ = steerSub.Unsubscribe() }()
		}

		startPayload := map[string]any{
			"stream_id":           requestID,
			"chat_id":             req.ChatID,
			"harness":             req.Harness,
			"model":               req.Model,
			"mode":                req.Mode,
			"thought_level":       req.ThoughtLevel,
			"resume_session_id":   req.ResumeSessionID,
			"prompt":              req.Prompt,
			"fallback_prompt":     req.FallbackPrompt,
			"attachments":         req.Attachments,
			"working_dir":         req.WorkingDir,
			"max_concurrent_runs": maxConcurrentRuns,
		}
		if trimmedAPIURL := strings.TrimRight(strings.TrimSpace(apiURL), "/"); trimmedAPIURL != "" && key != "" {
			if mcpTok, tokErr := mintExternalHarnessMCPTokenForTurn(key, req.OrgID, req.UserID, req.ChatID, req.ProfileID, req.TurnID, 4*time.Hour); tokErr == nil {
				startPayload["mcp_servers"] = []acp.MCPServerConfig{{
					Name: "guild",
					Type: "http",
					URL:  trimmedAPIURL + "/api/v1/internal/guild-tools",
					Headers: []acp.HTTPHeader{
						{Name: "Authorization", Value: "Bearer " + mcpTok},
					},
				}}
			}
		}
		op := "harness_acp_start"
		if base := req.Metadata["worktree_base"]; base != "" {
			op = "harness_acp_start_worktree"
			startPayload["worktree_base"] = base
		}
		if _, err := liveHub.MachineRequest(turnCtx, machineID, req.OrgID, op, startPayload, 15*time.Second); err != nil {
			WriteError(w, http.StatusBadGateway, "harness_start_failed", err.Error())
			return
		}

		var (
			toolOrder  []string
			toolByID   = make(map[string]*restateexec.ExternalHarnessToolRecord)
			latestOpts *acp.SessionOptions
			latestSID  = req.ResumeSessionID
			permWG     sync.WaitGroup
		)
		defer func() {
			cancelTurn()
			permWG.Wait()
		}()

		collectTools := func() []restateexec.ExternalHarnessToolRecord {
			if len(toolOrder) == 0 {
				return nil
			}
			out := make([]restateexec.ExternalHarnessToolRecord, 0, len(toolOrder))
			for _, id := range toolOrder {
				if rec := toolByID[id]; rec != nil {
					out = append(out, *rec)
				}
			}
			return out
		}

		for {
			select {
			case <-turnCtx.Done():
				sendCancelOnce()
				WriteJSON(w, http.StatusOK, restateexec.ExternalHarnessResult{
					MachineID:    machineID,
					SessionID:    latestSID,
					Model:        req.Model,
					Mode:         req.Mode,
					ThoughtLevel: req.ThoughtLevel,
					StopReason:   "cancelled",
					Interrupted:  true,
					ToolCalls:    collectTools(),
				})
				return

			case raw, ok := <-streamCh:
				if !ok {
					WriteError(w, http.StatusBadGateway, "machine_disconnected", "machine disconnected during external harness turn")
					return
				}
				var frame externalHarnessStreamFrame
				if err := json.Unmarshal(raw, &frame); err != nil {
					continue
				}
				switch frame.Type {
				case "acp_event":
					if frame.Event == nil {
						continue
					}
					ev := frame.Event
					if ev.SessionID != "" {
						latestSID = ev.SessionID
					}
					if ev.Options != nil {
						cp := *ev.Options
						latestOpts = &cp
					}
					switch ev.Kind {
					case acp.EventDelta:
						publishLiveChunk(agentloop.LiveChunk{
							ChatID:  req.ChatID,
							TurnID:  req.TurnID,
							Step:    1,
							Kind:    agentloop.LiveDelta,
							Content: ev.Text,
						})
					case acp.EventThinkingDelta:
						publishLiveChunk(agentloop.LiveChunk{
							ChatID:   req.ChatID,
							TurnID:   req.TurnID,
							Step:     1,
							Kind:     agentloop.LiveThinkingDelta,
							Thinking: ev.Thinking,
						})
					case acp.EventToolCall:
						callID := ev.ToolCallID
						if callID == "" {
							callID = fmt.Sprintf("acp-tc-%d", len(toolOrder)+1)
						}
						name := firstNonEmptyStr(ev.ToolName, ev.ToolKind, "acp_tool")
						if _, exists := toolByID[callID]; !exists {
							toolOrder = append(toolOrder, callID)
							toolByID[callID] = &restateexec.ExternalHarnessToolRecord{
								CallID:    callID,
								Name:      name,
								Kind:      ev.ToolKind,
								Arguments: ev.ToolArgs,
							}
						}
						publishLiveChunk(agentloop.LiveChunk{
							ChatID:     req.ChatID,
							TurnID:     req.TurnID,
							Step:       1,
							Kind:       agentloop.LiveToolStarted,
							ToolCallID: callID,
							ToolName:   name,
							ToolArgs:   ev.ToolArgs,
							Executor:   "client",
						})
					case acp.EventToolCallUpdate:
						callID := ev.ToolCallID
						rec := toolByID[callID]
						if rec == nil && callID != "" {
							toolOrder = append(toolOrder, callID)
							rec = &restateexec.ExternalHarnessToolRecord{
								CallID: callID,
								Name:   firstNonEmptyStr(ev.ToolName, ev.ToolKind, "acp_tool"),
								Kind:   ev.ToolKind,
							}
							toolByID[callID] = rec
						}
						if rec != nil {
							if ev.Content != "" {
								rec.Content = ev.Content
							}
							if ev.IsError || ev.Status == "failed" {
								rec.IsError = true
							}
						}
						if ev.Status == "completed" || ev.Status == "failed" {
							toolName := firstNonEmptyStr(ev.ToolName, ev.ToolKind, "acp_tool")
							if rec != nil && rec.Name != "" {
								toolName = rec.Name
							}
							publishLiveChunk(agentloop.LiveChunk{
								ChatID:     req.ChatID,
								TurnID:     req.TurnID,
								Step:       1,
								Kind:       agentloop.LiveToolCompleted,
								ToolCallID: callID,
								ToolName:   toolName,
								Content:    ev.Content,
								IsError:    ev.IsError || ev.Status == "failed",
							})
						}
					}

				case "permission_request":
					if frame.Request == nil {
						continue
					}
					permReq := *frame.Request
					permID := frame.PermissionID
					permWG.Add(1)
					go func() {
						defer permWG.Done()
						handlePermissionRequest(turnCtx, req, machineID, requestID, permID, permReq)
					}()

				case "completed":
					var acpRes acp.RunResult
					if frame.Result != nil {
						acpRes = *frame.Result
					}
					sid := firstNonEmptyStr(acpRes.SessionID, latestSID)
					opts := latestOpts
					if acpRes.Options.Model != "" || acpRes.Options.Mode != "" || acpRes.Options.ThoughtLevel != "" || len(acpRes.Options.ConfigOptions) > 0 {
						cp := acpRes.Options
						opts = &cp
					}
					resolvedModel := firstNonEmptyStr(acpRes.Model, req.Model)
					resolvedMode := req.Mode
					resolvedThought := req.ThoughtLevel
					if opts != nil {
						resolvedModel = firstNonEmptyStr(acpRes.Model, opts.Model, req.Model)
						resolvedMode = firstNonEmptyStr(opts.Mode, req.Mode)
						resolvedThought = firstNonEmptyStr(opts.ThoughtLevel, req.ThoughtLevel)
					}
					var optsRaw json.RawMessage
					if opts != nil {
						optsRaw, _ = json.Marshal(opts)
					}
					upsertExternalSession(context.Background(), req, machineID, sid, resolvedModel, resolvedMode, resolvedThought, opts)

					WriteJSON(w, http.StatusOK, restateexec.ExternalHarnessResult{
						MachineID:       machineID,
						SessionID:       sid,
						Model:           resolvedModel,
						Mode:            resolvedMode,
						ThoughtLevel:    resolvedThought,
						OptionsJSON:     optsRaw,
						Text:            acpRes.Text,
						FinalPromptText: acpRes.FinalPromptText,
						Thinking:        acpRes.Thinking,
						StopReason:   acpRes.StopReason,
						Interrupted:  acpRes.Interrupted,
						Usage: agentloop.Usage{
							Model:        resolvedModel,
							InputTokens:  acpRes.Usage.InputTokens,
							OutputTokens: acpRes.Usage.OutputTokens,
							CachedTokens: acpRes.Usage.CachedReadTokens,
						},
						ToolCalls: collectTools(),
					})
					return

				case "error":
					if frame.Result != nil && frame.Result.SessionID != "" {
						upsertExternalSession(context.Background(), req, machineID, frame.Result.SessionID, firstNonEmptyStr(frame.Result.Model, req.Model), req.Mode, req.ThoughtLevel, latestOpts)
					}
					if frame.Result != nil && frame.Result.Interrupted {
						WriteJSON(w, http.StatusOK, restateexec.ExternalHarnessResult{
							MachineID:   machineID,
							SessionID:   firstNonEmptyStr(frame.Result.SessionID, latestSID),
							Model:       firstNonEmptyStr(frame.Result.Model, req.Model),
							Text:        frame.Result.Text,
							Thinking:    frame.Result.Thinking,
							StopReason:  "cancelled",
							Interrupted: true,
							ToolCalls:   collectTools(),
						})
						return
					}
					errMsg := firstNonEmptyStr(frame.Error, "external harness failed")
					WriteError(w, http.StatusBadGateway, "harness_error", errMsg)
					return
				}
			}
		}
	})

	workerCallback(mux, restateexec.ExternalHarnessSteerPath, key, func(w http.ResponseWriter, r *http.Request, req restateexec.ExternalHarnessSteerRequest) {
		if liveHub == nil || req.ChatID == "" || strings.TrimSpace(req.Text) == "" {
			WriteError(w, http.StatusBadRequest, "invalid_request", "chat_id and text are required")
			return
		}
		active := lookupActive(req.ChatID)
		if active == nil {
			WriteError(w, http.StatusConflict, "not_running", "no active external harness run for chat")
			return
		}
		if err := liveHub.SendHarnessControl(active.machineID, active.orgID, active.requestID, "steer", map[string]any{
			"chat_id": req.ChatID,
			"text":    req.Text,
		}); err != nil {
			WriteError(w, http.StatusBadGateway, "steer_failed", err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	workerCallback(mux, restateexec.ExternalHarnessSetOptionPath, key, func(w http.ResponseWriter, r *http.Request, req restateexec.ExternalHarnessSetOptionRequest) {
		if liveHub == nil || req.ChatID == "" || strings.TrimSpace(req.ConfigID) == "" {
			WriteError(w, http.StatusBadRequest, "invalid_request", "chat_id and config_id are required")
			return
		}
		active := lookupActive(req.ChatID)
		if active == nil {
			WriteError(w, http.StatusConflict, "not_running", "no active external harness run for chat")
			return
		}
		if err := liveHub.SendHarnessControl(active.machineID, active.orgID, active.requestID, "set_option", map[string]any{
			"chat_id":   req.ChatID,
			"config_id": req.ConfigID,
			"value":     req.Value,
		}); err != nil {
			WriteError(w, http.StatusBadGateway, "set_option_failed", err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	return func(ctx context.Context, chatID, turnID, text string) bool {
		chatID = strings.TrimSpace(chatID)
		turnID = strings.TrimSpace(turnID)
		text = strings.TrimSpace(text)
		if liveHub == nil || chatID == "" || text == "" {
			return false
		}
		if active := lookupActive(chatID); active != nil {
			if turnID != "" && active.turnID != "" && active.turnID != turnID {
				return false
			}
			steerCtx, steerCancel := context.WithTimeout(ctx, 3*time.Second)
			defer steerCancel()
			_, err := liveHub.MachineRequest(steerCtx, active.machineID, active.orgID, "harness_acp_steer", map[string]any{
				"stream_id": active.requestID,
				"chat_id":   chatID,
				"text":      text,
			}, 3*time.Second)
			return err == nil
		}
		if natsBus != nil {
			reqCtx, cancel := context.WithTimeout(ctx, 3500*time.Millisecond)
			defer cancel()
			raw, _ := json.Marshal(map[string]string{
				"turn_id": turnID,
				"text":    text,
			})
			reply, err := natsBus.Request(reqCtx, bus.ExternalHarnessSteerSubject(chatID), raw)
			return err == nil && reply != nil && string(reply.Data) == "ok"
		}
		return false
	}
}

type orchestratedRoutineService struct {
	store        *routines.Store
	orchestrator routines.RoutineOrchestrator
}

func (s *orchestratedRoutineService) List(ctx context.Context, orgID, userID string) ([]routines.Routine, error) {
	return s.store.List(ctx, orgID, userID)
}

func (s *orchestratedRoutineService) Create(ctx context.Context, orgID, userID string, in routines.CreateInput) (*routines.Routine, error) {
	created, err := s.store.Create(ctx, orgID, userID, in)
	if err != nil {
		return nil, err
	}
	if s.orchestrator != nil {
		if syncErr := s.orchestrator.SyncRoutine(ctx, *created); syncErr != nil {
			return nil, errors.New("routine was saved but scheduling failed")
		}
		if refreshed, rerr := s.store.Get(ctx, orgID, userID, created.ID); rerr == nil && refreshed != nil {
			return refreshed, nil
		}
	}
	return created, nil
}

func (s *orchestratedRoutineService) Update(ctx context.Context, orgID, userID, routineID string, patch routines.UpdateInput) (*routines.Routine, error) {
	updated, err := s.store.Update(ctx, orgID, userID, routineID, patch)
	if err != nil {
		return nil, err
	}
	if s.orchestrator != nil {
		if syncErr := s.orchestrator.SyncRoutine(ctx, *updated); syncErr != nil {
			return nil, errors.New("routine was saved but scheduling failed")
		}
		if refreshed, rerr := s.store.Get(ctx, orgID, userID, updated.ID); rerr == nil && refreshed != nil {
			return refreshed, nil
		}
	}
	return updated, nil
}

func (s *orchestratedRoutineService) Delete(ctx context.Context, orgID, userID, routineID string) error {
	if err := s.store.Delete(ctx, orgID, userID, routineID); err != nil {
		return err
	}
	if s.orchestrator != nil {
		if delErr := s.orchestrator.DeleteRoutine(ctx, routineID); delErr != nil {
			return errors.New("routine was deleted but schedule cleanup failed")
		}
	}
	return nil
}
