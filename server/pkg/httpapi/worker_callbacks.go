package httpapi

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/apps"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/bus"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/mcptools"
	"guild.dev/server/pkg/projects"
	"guild.dev/server/pkg/push"
	"guild.dev/server/pkg/restateexec"
	"guild.dev/server/pkg/routines"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/skills"
)

const defaultClientToolTimeout = 300 * time.Second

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
	users *auth.Store, profiles *runtime.Store, machineTools *machines.MCPHandler, guildTools *mcptools.Handler,
	notifier *push.Notifier, logger *slog.Logger, skillsSvc *skills.Service, projectsStore *projects.Store,
	machineReader projects.MachineFileReader, personalMCP *mcp.Aggregator,
	clientToolTimeout time.Duration, dispatchWG *sync.WaitGroup, natsBus *bus.Bus) {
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
		var profileID string
		var chatProjectID *string
		var rawRequest []byte
		err := pool.QueryRow(ctx, `SELECT COALESCE(tc.profile_id,c.profile_id)::text,
		    COALESCE(NULLIF(tc.payload->>'project_id',''), c.project_id::text),
		    tc.request
		  FROM turn_commands tc
		  JOIN chats c ON c.id=tc.chat_id AND c.org_id=tc.org_id AND c.user_id=tc.user_id
		  WHERE tc.id=$1 AND c.id=$2 AND c.org_id=$3 AND c.user_id=$4 AND tc.status='running'
		    AND NOT tc.stop_requested AND c.deleted_at IS NULL AND c.archived_at IS NULL`,
			turn.MessageID, turn.ChatID, turn.OrgID, turn.UserID).Scan(&profileID, &chatProjectID, &rawRequest)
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
		profile, err := profiles.GetProfile(ctx, turn.OrgID, profileID)
		if err != nil {
			return resolvedWorkerTurn{}, err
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
		var projectID, projectSpaceID string
		if chatProjectID != nil {
			projectID = strings.TrimSpace(*chatProjectID)
		}
		if projectID == "" && admitted.ProjectID != nil {
			projectID = strings.TrimSpace(*admitted.ProjectID)
		}
		if projectID == "" && turn.ProjectID != nil {
			projectID = strings.TrimSpace(*turn.ProjectID)
		}
		if crypto.IsUUID(projectID) && projectsStore != nil {
			if proj, perr := projectsStore.Get(ctx, turn.OrgID, projectID, turn.UserID); perr == nil && proj != nil && proj.ArchivedAt == nil && proj.SpaceID != nil {
				if sid := strings.TrimSpace(*proj.SpaceID); crypto.IsUUID(sid) {
					projectSpaceID = sid
				}
			}
		}
		rawRefs := admitted.SpaceRefs
		if len(rawRefs) == 0 {
			rawRefs = turn.SpaceRefs
		}
		var spaceRefs []mcptools.SpaceRefPrompt
		if len(rawRefs) > 0 {
			var projectBySpaceID map[string]projects.ProjectRow
			if projectsStore != nil {
				if accessibleProjects, perr := projectsStore.ListForCaller(ctx, turn.OrgID, turn.UserID, role == "admin", false); perr == nil && len(accessibleProjects) > 0 {
					projectBySpaceID = make(map[string]projects.ProjectRow, len(accessibleProjects))
					for _, p := range accessibleProjects {
						if p.SpaceID != nil && strings.TrimSpace(*p.SpaceID) != "" {
							projectBySpaceID[strings.TrimSpace(*p.SpaceID)] = p
						}
					}
				}
			}
			spaceRefs = make([]mcptools.SpaceRefPrompt, 0, len(rawRefs))
			for _, ref := range rawRefs {
				promptRef := mcptools.SpaceRefPrompt{
					Kind:  ref.Kind,
					ID:    ref.ID,
					Label: ref.Label,
				}
				if strings.EqualFold(strings.TrimSpace(ref.Kind), "space") {
					if proj, ok := projectBySpaceID[strings.TrimSpace(ref.ID)]; ok {
						promptRef.ProjectID = proj.ID
						promptRef.ProjectName = proj.Name
						promptRef.ProjectDescription = proj.Description
						promptRef.ProjectInstructions = proj.Instructions
						promptRef.ProjectFolder = proj.Folder
						if proj.MachineLabel != nil {
							promptRef.ProjectMachineLabel = *proj.MachineLabel
						}
						promptRef.ProjectDocCount = proj.DocCount
						promptRef.IsCurrentProject = proj.ID == projectID
					}
				}
				spaceRefs = append(spaceRefs, promptRef)
			}
		}
		policy := profile.MCPPolicy
		toolPolicy := composeWorkerToolPolicy(policy, admitted)
		return resolvedWorkerTurn{
			actor: &mcptools.ActorIdentity{
				OrgID:               turn.OrgID,
				UserID:              user.ID,
				ChatID:              turn.ChatID,
				Email:               user.Email,
				Label:               label,
				Role:                role,
				ProjectID:           projectID,
				ProjectSpaceID:      projectSpaceID,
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
		var sections agentloop.PromptSections
		if !actor.DisableAppTools {
			sections.OpenUIGuidance = apps.OpenUIPrompt()
		}
		if assembled, err := skillsSvc.AssembleTurnSkills(ctx, turn.OrgID, turn.UserID, turn.Text); err != nil {
			logger.Warn("assemble turn skills failed", "error", err)
		} else if assembled != nil {
			sections.SkillsCatalog = assembled.Instructions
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
			if binding, err := machineTools.RestateProject(ctx, turn.OrgID, turn.UserID, turn.ChatID, turn.MessageID); err == nil {
				if instructions := projects.ReadProjectAgentsMD(ctx, projectsStore, binding.ProjectID, machineReader); instructions != "" {
					header := "## Project Instructions (AGENTS.md)"
					if project, err := projectsStore.Get(ctx, turn.OrgID, binding.ProjectID, turn.UserID); err == nil && project != nil && strings.TrimSpace(project.Name) != "" {
						header = "## Project Instructions (AGENTS.md — " + strings.TrimSpace(project.Name) + ")"
					}
					instructionParts = append(instructionParts, header+"\n\n"+instructions)
				}
			}
			if machineSection := machineTools.BuildMachinesPromptSection(ctx, turn.OrgID, turn.UserID); machineSection != "" {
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
		_, hasProjectBinding := machineTools.RestateProject(r.Context(), turn.OrgID, turn.UserID, turn.ChatID, turn.MessageID)
		hasDynamicRoots := machineTools.HasDynamicRoots(r.Context(), turn.OrgID, turn.UserID)
		if hasProjectBinding != nil && !hasDynamicRoots {
			WriteJSON(w, http.StatusOK, []agentloop.ToolDef{})
			return
		}
		tools := make([]agentloop.ToolDef, 0)
		appendDefs := func(defs []map[string]any) {
			for _, def := range defs {
				name, _ := def["name"].(string)
				if !toolPolicy.Allows(machineToolServerSlug(name), name) {
					continue
				}
				description, _ := def["description"].(string)
				schema, _ := json.Marshal(def["inputSchema"])
				tools = append(tools, agentloop.ToolDef{Name: name, Description: description, InputSchema: schema})
			}
		}
		if hasProjectBinding == nil {
			appendDefs(machineTools.RestateToolDefinitions(actor.ToolAllowlist, actor.ToolDenylist))
		}
		if hasDynamicRoots {
			appendDefs(machineTools.RestateDynamicToolDefinitions(actor.ToolAllowlist, actor.ToolDenylist))
		}
		WriteJSON(w, http.StatusOK, tools)
	})
	workerCallback(mux, restateexec.MachineDispatchPath, key, func(w http.ResponseWriter, r *http.Request, req restateexec.MachineDispatch) {
		turn := req.Turn
		isReadMachineTool := machines.IsMachineReadTool(req.Call.Name)
		if ingress == nil || req.AwakeableID == "" || len(req.AwakeableID) > 256 ||
			strings.ContainsAny(req.AwakeableID, "/?#") ||
			(req.ApprovalEventID != "" && !crypto.IsUUID(req.ApprovalEventID)) ||
			(!isReadMachineTool && req.ApprovalEventID == "") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		resolved, err := resolve(r.Context(), turn)
		if err != nil || !resolved.includeMachine || !resolved.toolPolicy.Allows(machineToolServerSlug(req.Call.Name), req.Call.Name) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		actor := resolved.actor
		isDynamic := machines.IsDynamicMachineTool(req.Call.Name)
		var binding *machines.ActiveProjectBinding
		if !isDynamic {
			binding, err = machineTools.RestateProject(r.Context(), turn.OrgID, turn.UserID, turn.ChatID, turn.MessageID)
			if err != nil {
				w.WriteHeader(http.StatusConflict)
				return
			}
		}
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
			var content string
			var failed bool
			if isDynamic {
				content, failed = machineTools.ExecuteDynamicRestateTool(
					ctx, turn.OrgID, turn.UserID, turn.ChatID, turn.MessageID,
					req.Call.Name, req.Call.Arguments, req.ApprovalEventID,
					actor.ToolAllowlist, actor.ToolDenylist,
				)
			} else {
				content, failed = machineTools.ExecuteRestateTool(ctx, binding, req.Call.Name, req.Call.Arguments, req.ApprovalEventID, actor.ToolAllowlist, actor.ToolDenylist)
			}
			result := agentloop.ToolResult{Content: content, IsError: failed}
			resolveCtx, resolveCancel := context.WithTimeout(context.Background(), 5*time.Second)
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
