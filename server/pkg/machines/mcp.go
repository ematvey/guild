package machines

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/mcp"
)

const (
	AudienceMachineTools      = "guild-machine-tools"
	AudienceMachineToolsWrite = "guild-machine-tools-write"

	maxProjectReadBytes  = 2 * 1024 * 1024 // 2 MiB exact binary read cap
	maxProjectWriteBytes = 2 * 1024 * 1024 // 2 MiB exact binary write cap
	maxExecCommandLen    = 4096
	maxExecOutputBytes   = 32 * 1024
	maxMCPBodyBytes      = 4 * 1024 * 1024
)

// ActorIdentity is the verified kagent Actor session and agent resolved from a bearer token.
type ActorIdentity struct {
	SessionID      string
	AgentNamespace string
	AgentName      string
	ToolAllowlist  []string
	ToolDenylist   []string
}

// ActorResolver verifies an Actor bearer token for a given audience.
type ActorResolver interface {
	ResolveActor(ctx context.Context, audience, authHeader string) (*ActorIdentity, error)
}

// ActiveProjectBinding is the verified Thread + Project/Root + Member ownership context for an Actor call.
type ActiveProjectBinding struct {
	OrgID           string
	UserID          string
	ChatID          string
	ProjectID       string
	MachineID       string
	Folder          string
	TaskID          string
	WriteBound        bool
	DynamicRoot       bool
	toolName          string
	approvalEventID   string
	execPolicyAllowed bool
}

func (b *ActiveProjectBinding) effectiveTool(fallback string) string {
	if b != nil && b.toolName != "" {
		return b.toolName
	}
	return fallback
}

// MCPConfig configures the read-only and write/exec paired-Machine Actor MCP endpoints.
type MCPConfig struct {
	Pool       *pgxpool.Pool
	Resolver   ActorResolver
	Dispatcher *Dispatcher
	Approvals  *ApprovalStore
	Policy     *ExecPolicy
}

// MCPHandler serves POST /api/v1/internal/machine-tools (read-only) and
// POST /api/v1/internal/machine-tools-write (write/edit/exec).
type MCPHandler struct {
	pool       *pgxpool.Pool
	resolver   ActorResolver
	dispatcher *Dispatcher
	approvals  *ApprovalStore
	policy     *ExecPolicy
}

// NewMCPHandler creates an MCPHandler for paired-Machine Actor tools.
func NewMCPHandler(cfg MCPConfig) *MCPHandler {
	approvals := cfg.Approvals
	if approvals == nil && cfg.Pool != nil {
		approvals = NewApprovalStore(cfg.Pool)
	}
	return &MCPHandler{
		pool:       cfg.Pool,
		resolver:   cfg.Resolver,
		dispatcher: cfg.Dispatcher,
		approvals:  approvals,
		policy:     cfg.Policy,
	}
}

// RegisterRoutes attaches the read-only and write/exec internal Actor MCP endpoints.
func (h *MCPHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/internal/machine-tools", h.handleReadMCP)
	mux.HandleFunc("POST /api/v1/internal/machine-tools-write", h.handleWriteMCP)
}

// ValidateProjectRelPath validates that p is a strictly relative path inside the Project folder,
// rejecting empty paths, NUL bytes, drive/UNC prefixes, leading slashes, and any ".." segment.
func ValidateProjectRelPath(p string) error {
	if p == "" || len(p) > 1024 {
		return errors.New("expected a non-empty relative path (max 1024 bytes)")
	}
	if strings.ContainsAny(p, ":\x00") {
		return errors.New("path contains forbidden characters")
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return errors.New("path must be relative to the Project folder")
	}
	normalized := strings.ReplaceAll(p, `\`, "/")
	segments := strings.Split(normalized, "/")
	for _, seg := range segments {
		if seg == "" || seg == ".." {
			return errors.New("path traversal outside the Project folder is forbidden")
		}
	}
	cleaned := path.Clean(normalized)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return errors.New("path traversal outside the Project folder is forbidden")
	}
	return nil
}

// joinProjectWorkdir resolves an optional relative subdirectory inside folder without escaping it.
func joinProjectWorkdir(folder, relCwd string) (string, error) {
	relCwd = strings.TrimSpace(relCwd)
	if relCwd == "" || relCwd == "." {
		return folder, nil
	}
	if err := ValidateProjectRelPath(relCwd); err != nil {
		return "", err
	}
	sep := "/"
	if strings.Contains(folder, `\`) && !strings.Contains(folder, "/") {
		sep = `\`
	}
	trimmedBase := strings.TrimRight(folder, `\/`)
	rel := strings.ReplaceAll(relCwd, `\`, "/")
	rel = path.Clean(rel)
	if sep == `\` {
		rel = strings.ReplaceAll(rel, "/", `\`)
	}
	return trimmedBase + sep + rel, nil
}

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type mcpToolResult struct {
	Content []mcpContent `json:"content"`
	IsError bool         `json:"isError"`
}

type mcpContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func mcpText(text string, isErr bool) mcpToolResult {
	return mcpToolResult{
		Content: []mcpContent{{Type: "text", Text: text}},
		IsError: isErr,
	}
}

func mcpJSON(v any, isErr bool) mcpToolResult {
	b, _ := json.Marshal(v)
	return mcpText(string(b), isErr)
}

func (h *MCPHandler) handleReadMCP(w http.ResponseWriter, r *http.Request) {
	h.serveMCP(w, r, AudienceMachineTools, "guild-machine-tools", false)
}

func (h *MCPHandler) handleWriteMCP(w http.ResponseWriter, r *http.Request) {
	h.serveMCP(w, r, AudienceMachineToolsWrite, "guild-machine-tools-write", true)
}

func (h *MCPHandler) serveMCP(w http.ResponseWriter, r *http.Request, audience, serverName string, writeSurface bool) {
	if h.resolver == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Actor identity required"})
		return
	}
	actor, err := h.resolver.ResolveActor(r.Context(), audience, r.Header.Get("Authorization"))
	if err != nil || actor == nil || actor.AgentNamespace == "" || actor.AgentName == "" || !crypto.IsUUID(actor.SessionID) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Actor identity required"})
		return
	}

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, maxMCPBodyBytes+1))
	if err != nil || len(rawBody) > maxMCPBodyBytes {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	var rpc jsonRPCRequest
	if err := json.Unmarshal(rawBody, &rpc); err != nil || rpc.Method == "" {
		writeJSON(w, http.StatusBadRequest, jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &jsonRPCError{Code: -32700, Message: "parse error"},
		})
		return
	}

	// JSON-RPC notifications (no id) get 202 Accepted.
	if len(rpc.ID) == 0 && strings.HasPrefix(rpc.Method, "notifications/") {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	id := rpc.ID
	if len(id) == 0 {
		id = json.RawMessage("null")
	}

	switch rpc.Method {
	case "initialize":
		writeJSON(w, http.StatusOK, jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result: map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": serverName, "version": "1.0.0"},
			},
		})
	case "ping":
		writeJSON(w, http.StatusOK, jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result:  map[string]any{},
		})
	case "tools/list":
		writeJSON(w, http.StatusOK, jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result:  map[string]any{"tools": h.filterToolDefinitions(writeSurface, actor.ToolAllowlist, actor.ToolDenylist)},
		})
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(rpc.Params, &params); err != nil || params.Name == "" {
			writeJSON(w, http.StatusOK, jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      id,
				Error:   &jsonRPCError{Code: -32602, Message: "invalid tools/call params"},
			})
			return
		}
		result := h.callTool(r.Context(), actor, writeSurface, params.Name, params.Arguments)
		writeJSON(w, http.StatusOK, jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result:  result,
		})
	default:
		writeJSON(w, http.StatusOK, jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &jsonRPCError{Code: -32601, Message: "method not found: " + rpc.Method},
		})
	}
}

func (h *MCPHandler) filterToolDefinitions(writeSurface bool, allowlist, denylist []string) []map[string]any {
	all := h.toolDefinitions(writeSurface)
	if len(allowlist) == 0 && len(denylist) == 0 {
		return all
	}
	serverSlug := "guild-machine"
	if writeSurface {
		serverSlug = "guild-machine-write"
	}
	out := make([]map[string]any, 0, len(all))
	for _, def := range all {
		name, _ := def["name"].(string)
		if mcp.ToolPermitted(allowlist, denylist, serverSlug, name) {
			out = append(out, def)
		}
	}
	return out
}

func (h *MCPHandler) toolDefinitions(writeSurface bool) []map[string]any {
	if !writeSurface {
		return []map[string]any{
			{
				"name":        "project_status",
				"description": "Check whether the Project folder bound to this Thread is available on the paired Machine.",
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
				"annotations": map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true},
			},
			{
				"name":        "project_read",
				"description": "Read exact bytes (text with optional line range or binary base64) from a relative file inside the bound Project folder.",
				"inputSchema": map[string]any{
					"type":     "object",
					"required": []string{"path"},
					"properties": map[string]any{
						"path":        map[string]any{"type": "string"},
						"encoding":    map[string]any{"type": "string", "enum": []string{"utf8", "base64"}},
						"offset":      map[string]any{"type": "integer", "minimum": 1},
						"limit":       map[string]any{"type": "integer", "minimum": 1},
						"byte_offset": map[string]any{"type": "integer", "minimum": 0},
						"byte_limit":  map[string]any{"type": "integer", "minimum": 1},
					},
				},
				"annotations": map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true},
			},
		}
	}

	tools := []map[string]any{
		{
			"name":        "project_write",
			"description": "Write exact UTF-8 text or base64 binary bytes to a relative file inside the bound Project folder after exact-call approval.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"path"},
				"properties": map[string]any{
					"path":     map[string]any{"type": "string"},
					"content":  map[string]any{"type": "string"},
					"data_b64": map[string]any{"type": "string"},
					"encoding": map[string]any{"type": "string", "enum": []string{"utf8", "base64"}},
				},
			},
			"annotations": map[string]any{"readOnlyHint": false, "destructiveHint": true, "idempotentHint": false},
		},
		{
			"name":        "project_edit",
			"description": "Apply a targeted string or line-range edit to a relative file inside the bound Project folder after exact-call approval.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"path", "new_text"},
				"properties": map[string]any{
					"path":        map[string]any{"type": "string"},
					"old_text":    map[string]any{"type": "string"},
					"new_text":    map[string]any{"type": "string"},
					"replace_all": map[string]any{"type": "boolean"},
					"start_line":  map[string]any{"type": "integer", "minimum": 1},
					"end_line":    map[string]any{"type": "integer", "minimum": 1},
				},
			},
			"annotations": map[string]any{"readOnlyHint": false, "destructiveHint": true, "idempotentHint": false},
		},
	}
	tools = append(tools, map[string]any{
		"name":        "project_exec",
		"description": "Execute a shell command inside the bound Project folder (or relative subdirectory) on the paired Machine, gated by static exec policy and exact-call approval.",
		"inputSchema": map[string]any{
			"type":     "object",
			"required": []string{"command"},
			"properties": map[string]any{
				"command":    map[string]any{"type": "string"},
				"cwd":        map[string]any{"type": "string"},
				"timeout_ms": map[string]any{"type": "integer", "minimum": 1000, "maximum": 30000},
			},
		},
		"annotations": map[string]any{"readOnlyHint": false, "destructiveHint": true, "idempotentHint": false},
	})
	return tools
}

func (h *MCPHandler) resolveActiveProject(ctx context.Context, actor *ActorIdentity) (*ActiveProjectBinding, error) {
	actorTarget := actor.AgentNamespace + "/" + actor.AgentName
	var b ActiveProjectBinding
	err := h.pool.QueryRow(ctx,
		`SELECT c.org_id::text, c.user_id::text, c.id::text, p.id::text, p.machine_id, p.folder,
		        COALESCE(tc.runtime_run_id, tc.kagent_task_id, ''),
		        COALESCE(
		          tc.id IS NOT NULL AND (
		            tc.payload->'machine_binding' = jsonb_build_object(
		              'project_id', p.id::text,
		              'machine_id', p.machine_id,
		              'folder_path', p.folder
		            )
		            OR tc.payload->'machine_binding' = jsonb_build_array(
		              p.id::text, p.machine_id, p.folder
		            )
		          ),
		          false
		        ) AS write_bound
		 FROM chats c
		 LEFT JOIN LATERAL (
		   SELECT tc2.id, tc2.runtime_run_id, tc2.kagent_task_id, tc2.payload, tc2.position
		   FROM turn_commands tc2
		   WHERE tc2.chat_id = c.id
		     AND tc2.org_id = c.org_id
		     AND tc2.user_id = c.user_id
		     AND tc2.status IN ('running', 'submitted')
		   ORDER BY tc2.position DESC
		   LIMIT 1
		 ) tc ON true
		 JOIN projects p
		   ON p.id = COALESCE(
		        CASE
		          WHEN jsonb_typeof(tc.payload->'machine_binding') = 'object'
		            AND COALESCE(tc.payload->'machine_binding'->>'project_id', '') ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
		            THEN (tc.payload->'machine_binding'->>'project_id')::uuid
		          WHEN jsonb_typeof(tc.payload->'machine_binding') = 'array'
		            AND COALESCE(tc.payload->'machine_binding'->>0, '') ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
		            THEN (tc.payload->'machine_binding'->>0)::uuid
		          ELSE NULL
		        END,
		        c.project_id
		      )
		  AND p.org_id = c.org_id
		  AND p.user_id = c.user_id
		  AND p.machine_id <> ''
		  AND p.folder <> ''
		  AND p.archived_at IS NULL
		 JOIN machines m
		   ON m.machine_id = p.machine_id
		  AND m.org_id = p.org_id
		  AND m.user_id = p.user_id
		 WHERE c.archived_at IS NULL
		   AND c.deleted_at IS NULL
		   AND (
		     (c.id::text = $1 AND (
		       c.active_actor_name = $3
		       OR EXISTS (
		         SELECT 1 FROM actor_bindings ab
		         WHERE ab.chat_id = c.id
		           AND ab.atespace = $4
		           AND ab.actor_name = $3
		           AND ab.revoked_at IS NULL
		       )
		     ))
		     OR (c.active_actor_uid = $1 AND c.active_actor_name = $3)
		     OR (c.kagent_session_id = $1 AND (c.kagent_agent = $2 OR c.kagent_agent = $3))
		   )
		 ORDER BY tc.position DESC NULLS LAST
		 LIMIT 1`,
		actor.SessionID, actorTarget, actor.AgentName, actor.AgentNamespace,
	).Scan(&b.OrgID, &b.UserID, &b.ChatID, &b.ProjectID, &b.MachineID, &b.Folder, &b.TaskID, &b.WriteBound)
	if errors.Is(err, pgx.ErrNoRows) {
		err = h.pool.QueryRow(ctx,
			`SELECT c.org_id::text, c.user_id::text, c.id::text, p.id::text, p.machine_id, p.folder,
			        COALESCE(tc.runtime_run_id, tc.kagent_task_id, ''),
			        COALESCE(
			          tc.payload->'machine_binding' = jsonb_build_object(
			            'project_id', p.id::text,
			            'machine_id', p.machine_id,
			            'folder_path', p.folder
			          )
			          OR tc.payload->'machine_binding' = jsonb_build_array(
			            p.id::text, p.machine_id, p.folder
			          ),
			          false
			        ) AS write_bound
			 FROM chats c
			 JOIN turn_commands tc
			   ON tc.chat_id = c.id
			  AND tc.org_id = c.org_id
			  AND tc.user_id = c.user_id
			  AND tc.status = 'running'
			  AND (tc.invocation_id LIKE 'inv_%' OR tc.invocation_id LIKE 'runtime:%' OR tc.invocation_id LIKE 'kagent:%' OR tc.runtime_run_id IS NOT NULL)
			 JOIN projects p
			   ON p.id = COALESCE(
			        CASE
			          WHEN jsonb_typeof(tc.payload->'machine_binding') = 'object'
			            AND COALESCE(tc.payload->'machine_binding'->>'project_id', '') ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
			            THEN (tc.payload->'machine_binding'->>'project_id')::uuid
			          WHEN jsonb_typeof(tc.payload->'machine_binding') = 'array'
			            AND COALESCE(tc.payload->'machine_binding'->>0, '') ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
			            THEN (tc.payload->'machine_binding'->>0)::uuid
			          ELSE NULL
			        END,
			        c.project_id
			      )
			  AND p.org_id = c.org_id
			  AND p.user_id = c.user_id
			  AND p.machine_id <> ''
			  AND p.folder <> ''
			  AND p.archived_at IS NULL
			 JOIN machines m
			   ON m.machine_id = p.machine_id
			  AND m.org_id = p.org_id
			  AND m.user_id = p.user_id
			 WHERE c.archived_at IS NULL
			   AND c.deleted_at IS NULL
			   AND COALESCE((tc.payload->>'force_kagent_target')::boolean, false)
			   AND tc.payload->>'kagent_session_id' = $1
			   AND (tc.payload->>'kagent_target' = $2 OR tc.payload->>'kagent_target' = $3)
			 ORDER BY tc.position DESC
			 LIMIT 1`,
			actor.SessionID, actorTarget, actor.AgentName,
		).Scan(&b.OrgID, &b.UserID, &b.ChatID, &b.ProjectID, &b.MachineID, &b.Folder, &b.TaskID, &b.WriteBound)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &b, nil
}

func (h *MCPHandler) callTool(ctx context.Context, actor *ActorIdentity, writeSurface bool, tool string, rawArgs json.RawMessage) mcpToolResult {
	if !writeSurface {
		switch tool {
		case "project_status", "project_read":
		default:
			return mcpText("Tool not available on read-only machine-tools endpoint: "+tool, true)
		}
	} else {
		switch tool {
		case "project_write", "project_edit", "project_exec":
		default:
			return mcpText("Tool not available on write machine-tools endpoint: "+tool, true)
		}
	}

	serverSlug := "guild-machine"
	if writeSurface {
		serverSlug = "guild-machine-write"
	}
	if !mcp.ToolPermitted(actor.ToolAllowlist, actor.ToolDenylist, serverSlug, tool) {
		return mcpText("Tool not permitted by actor tool policy: "+tool, true)
	}

	binding, err := h.resolveActiveProject(ctx, actor)
	if err != nil {
		return mcpText("Failed to resolve active Project binding.", true)
	}
	if binding == nil {
		return mcpText("No active paired-Machine Project is bound to this Thread.", true)
	}

	switch tool {
	case "project_status":
		return h.execProjectStatus(ctx, binding)
	case "project_read":
		return h.execProjectRead(ctx, binding, rawArgs)
	case "project_write":
		return h.execProjectWrite(ctx, binding, rawArgs)
	case "project_edit":
		return h.execProjectEdit(ctx, binding, rawArgs)
	case "project_exec":
		return h.execProjectExec(ctx, binding, rawArgs)
	default:
		return mcpText("Unknown tool: "+tool, true)
	}
}

func (h *MCPHandler) dispatchErrorText(err error) string {
	if errors.Is(err, ErrMachineOffline) {
		return "machine_offline: paired Machine is offline"
	}
	if errors.Is(err, ErrMachineTimeout) {
		return "machine_timeout: paired Machine did not respond in time"
	}
	return "The paired Machine could not complete this Project request."
}

func (h *MCPHandler) execProjectStatus(ctx context.Context, b *ActiveProjectBinding) mcpToolResult {
	out, err := h.dispatcher.Dispatch(ctx, ToolDispatchRequest{
		MachineID: b.MachineID,
		OrgID:     b.OrgID,
		ChatID:    b.ChatID,
		Tool:      "fs.stat_v1",
		Args:      map[string]any{"path": "."},
		Workdir:   b.Folder,
		Timeout:   8 * time.Second,
	})
	if err != nil {
		return mcpText(h.dispatchErrorText(err), true)
	}
	if out.IsError {
		return mcpText("Project folder unavailable on the paired Machine.", true)
	}
	var stat struct {
		Exists bool   `json:"exists"`
		Kind   string `json:"kind"`
	}
	if err := json.Unmarshal([]byte(out.Content), &stat); err != nil {
		return mcpText("The paired Machine returned an invalid Project status.", true)
	}
	if stat.Exists && stat.Kind == "directory" {
		return mcpText("Project folder available on the paired Machine.", false)
	}
	return mcpText("Project folder unavailable on the paired Machine.", true)
}

func decodeRawArgsMap(raw json.RawMessage) (map[string]any, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	var out map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, errors.New("arguments must be a JSON object")
	}
	return out, nil
}

func extractMachineError(out *ToolDispatchOutcome, fallback string) string {
	if out.Error != "" {
		return out.Error
	}
	if out.Content != "" {
		var parsed struct {
			Message string `json:"message"`
		}
		if json.Unmarshal([]byte(out.Content), &parsed) == nil && parsed.Message != "" {
			return parsed.Message
		}
		return out.Content
	}
	return fallback
}

func decodeProjectReadBytes(content string) ([]byte, error) {
	var payload struct {
		DataB64       string  `json:"data_b64"`
		ContentBase64 string  `json:"content_base64"`
		Content       *string `json:"content"`
		Encoding      string  `json:"encoding"`
	}
	if err := json.Unmarshal([]byte(content), &payload); err != nil {
		return nil, errors.New("The paired Machine returned an invalid file payload.")
	}
	b64 := payload.DataB64
	if b64 == "" {
		b64 = payload.ContentBase64
	}
	if b64 != "" {
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, errors.New("The paired Machine returned invalid base64 bytes.")
		}
		return raw, nil
	}
	if payload.Content != nil {
		return []byte(*payload.Content), nil
	}
	return []byte{}, nil
}

func (h *MCPHandler) execProjectRead(ctx context.Context, b *ActiveProjectBinding, rawArgs json.RawMessage) mcpToolResult {
	var args struct {
		Path       string `json:"path"`
		Encoding   string `json:"encoding"`
		Offset     *int   `json:"offset"`
		Limit      *int   `json:"limit"`
		ByteOffset *int   `json:"byte_offset"`
		ByteLimit  *int   `json:"byte_limit"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return mcpText("Invalid project_read arguments.", true)
	}
	if err := ValidateProjectRelPath(args.Path); err != nil {
		return mcpText(err.Error(), true)
	}
	if args.Encoding != "" && args.Encoding != "utf8" && args.Encoding != "base64" {
		return mcpText("encoding must be utf8 or base64", true)
	}
	if args.Offset != nil && *args.Offset < 1 {
		return mcpText("offset must be >= 1", true)
	}
	if args.Limit != nil && *args.Limit < 1 {
		return mcpText("limit must be >= 1", true)
	}
	if args.ByteOffset != nil && *args.ByteOffset < 0 {
		return mcpText("byte_offset must be >= 0", true)
	}
	if args.ByteLimit != nil && *args.ByteLimit < 1 {
		return mcpText("byte_limit must be >= 1", true)
	}

	out, err := h.dispatcher.Dispatch(ctx, ToolDispatchRequest{
		MachineID: b.MachineID,
		OrgID:     b.OrgID,
		ChatID:    b.ChatID,
		Tool:      "project_read",
		Args:      map[string]any{"path": args.Path},
		Workdir:   b.Folder,
		Timeout:   8 * time.Second,
	})
	if err != nil {
		return mcpText(h.dispatchErrorText(err), true)
	}
	if out.IsError {
		return mcpText(extractMachineError(out, "The paired Machine could not read this file."), true)
	}
	raw, err := decodeProjectReadBytes(out.Content)
	if err != nil {
		return mcpText(err.Error(), true)
	}
	if len(raw) > maxProjectReadBytes {
		return mcpText("File exceeds maximum read size (2 MiB).", true)
	}

	isBinary := bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw)
	if args.Encoding == "base64" || (args.Encoding == "" && isBinary) {
		slice := raw
		start := 0
		if args.ByteOffset != nil {
			start = *args.ByteOffset
			if start > len(slice) {
				start = len(slice)
			}
			slice = slice[start:]
		}
		if args.ByteLimit != nil && *args.ByteLimit < len(slice) {
			slice = slice[:*args.ByteLimit]
		}
		return mcpJSON(map[string]any{
			"path":        args.Path,
			"encoding":    "base64",
			"total_bytes": len(raw),
			"byte_offset": start,
			"size_bytes":  len(slice),
			"data_b64":    base64.StdEncoding.EncodeToString(slice),
		}, false)
	}
	if isBinary {
		return mcpText("File is binary; request encoding=\"base64\" to read exact bytes.", true)
	}

	text := string(raw)
	if args.Offset != nil || args.Limit != nil {
		lines := strings.Split(text, "\n")
		startIdx := 0
		if args.Offset != nil {
			startIdx = *args.Offset - 1
			if startIdx > len(lines) {
				startIdx = len(lines)
			}
		}
		endIdx := len(lines)
		if args.Limit != nil && startIdx+*args.Limit < endIdx {
			endIdx = startIdx + *args.Limit
		}
		text = strings.Join(lines[startIdx:endIdx], "\n")
	}
	return mcpText(text, false)
}

func (h *MCPHandler) claimWriteApproval(ctx context.Context, b *ActiveProjectBinding, tool string, canonicalArgs any) (bool, error) {
	if !b.WriteBound {
		return false, nil
	}
	canonical, hash, err := ArgsHash(canonicalArgs)
	if err != nil {
		return false, err
	}
	if b.approvalEventID != "" {
		if b.DynamicRoot {
			return h.approvals.claimRestateDynamic(ctx, b, tool, hash)
		}
		return h.approvals.claimRestate(ctx, b, tool, hash)
	}
	return h.approvals.Claim(ctx, ApprovalClaim{
		OrgID:      b.OrgID,
		UserID:     b.UserID,
		ChatID:     b.ChatID,
		ProjectID:  b.ProjectID,
		MachineID:  b.MachineID,
		FolderPath: b.Folder,
		TaskID:     b.TaskID,
		Tool:       tool,
		Args:       canonical,
		ArgsHash:   hash,
	})
}

func (h *MCPHandler) execProjectWrite(ctx context.Context, b *ActiveProjectBinding, rawArgs json.RawMessage) mcpToolResult {
	origArgs, err := decodeRawArgsMap(rawArgs)
	if err != nil {
		return mcpText("Invalid project_write arguments.", true)
	}
	var args struct {
		Path     string  `json:"path"`
		Content  *string `json:"content"`
		DataB64  *string `json:"data_b64"`
		Encoding string  `json:"encoding"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return mcpText("Invalid project_write arguments.", true)
	}
	if err := ValidateProjectRelPath(args.Path); err != nil {
		return mcpText(err.Error(), true)
	}
	if args.Content == nil && args.DataB64 == nil {
		return mcpText("project_write requires content or data_b64", true)
	}
	if args.Content != nil && args.DataB64 != nil {
		return mcpText("project_write accepts either content or data_b64, not both", true)
	}

	var rawBytes []byte
	dispatchArgs := map[string]any{"path": args.Path}
	if args.DataB64 != nil {
		decoded, err := base64.StdEncoding.DecodeString(*args.DataB64)
		if err != nil {
			return mcpText("data_b64 must be valid base64", true)
		}
		if len(decoded) > maxProjectWriteBytes {
			return mcpText("Write exceeds maximum size (2 MiB).", true)
		}
		rawBytes = decoded
		b64 := base64.StdEncoding.EncodeToString(rawBytes)
		dispatchArgs["data_b64"] = b64
		dispatchArgs["content_base64"] = b64
		dispatchArgs["encoding"] = "base64"
	} else {
		if len(*args.Content) > maxProjectWriteBytes {
			return mcpText("Write exceeds maximum size (2 MiB).", true)
		}
		rawBytes = []byte(*args.Content)
		b64 := base64.StdEncoding.EncodeToString(rawBytes)
		dispatchArgs["content"] = *args.Content
		dispatchArgs["data_b64"] = b64
		dispatchArgs["content_base64"] = b64
	}

	writeTool := b.effectiveTool("project_write")
	claimed, err := h.claimWriteApproval(ctx, b, writeTool, origArgs)
	if err != nil {
		return mcpText("Failed to verify approval for "+writeTool+".", true)
	}
	if !claimed {
		return mcpText("approval_required: project_write requires an unused approval for this exact Project and arguments.", true)
	}

	out, err := h.dispatcher.Dispatch(ctx, ToolDispatchRequest{
		MachineID: b.MachineID,
		OrgID:     b.OrgID,
		ChatID:    b.ChatID,
		Tool:      "project_write",
		Args:      dispatchArgs,
		Workdir:   b.Folder,
		Timeout:   10 * time.Second,
	})
	if err != nil {
		return mcpText(h.dispatchErrorText(err), true)
	}
	if out.IsError {
		return mcpText(extractMachineError(out, "The paired Machine could not write the Project file."), true)
	}
	return mcpJSON(map[string]any{
		"ok":         true,
		"path":       args.Path,
		"size_bytes": len(rawBytes),
	}, false)
}

func (h *MCPHandler) execProjectEdit(ctx context.Context, b *ActiveProjectBinding, rawArgs json.RawMessage) mcpToolResult {
	origArgs, err := decodeRawArgsMap(rawArgs)
	if err != nil {
		return mcpText("Invalid project_edit arguments.", true)
	}
	var args struct {
		Path       string  `json:"path"`
		OldText    *string `json:"old_text"`
		NewText    *string `json:"new_text"`
		ReplaceAll bool    `json:"replace_all"`
		StartLine  *int    `json:"start_line"`
		EndLine    *int    `json:"end_line"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return mcpText("Invalid project_edit arguments.", true)
	}
	if err := ValidateProjectRelPath(args.Path); err != nil {
		return mcpText(err.Error(), true)
	}
	if args.NewText == nil {
		return mcpText("project_edit requires new_text", true)
	}
	byText := args.OldText != nil
	byRange := args.StartLine != nil || args.EndLine != nil
	if !byText && !byRange {
		return mcpText("project_edit requires old_text or start_line/end_line", true)
	}
	if byText && byRange {
		return mcpText("project_edit accepts either old_text or start_line/end_line, not both", true)
	}
	if byText && *args.OldText == "" {
		return mcpText("old_text must not be empty", true)
	}
	if byRange {
		if args.StartLine == nil || args.EndLine == nil || *args.StartLine < 1 || *args.EndLine < *args.StartLine {
			return mcpText("start_line and end_line must satisfy 1 <= start_line <= end_line", true)
		}
	}

	editTool := b.effectiveTool("project_edit")
	claimed, err := h.claimWriteApproval(ctx, b, editTool, origArgs)
	if err != nil {
		return mcpText("Failed to verify approval for "+editTool+".", true)
	}
	if !claimed {
		return mcpText("approval_required: project_edit requires an unused approval for this exact Project and arguments.", true)
	}

	// Read current file bytes from the paired Machine.
	readOut, err := h.dispatcher.Dispatch(ctx, ToolDispatchRequest{
		MachineID: b.MachineID,
		OrgID:     b.OrgID,
		ChatID:    b.ChatID,
		Tool:      "project_read",
		Args:      map[string]any{"path": args.Path},
		Workdir:   b.Folder,
		Timeout:   8 * time.Second,
	})
	if err != nil {
		return mcpText(h.dispatchErrorText(err), true)
	}
	if readOut.IsError {
		return mcpText(extractMachineError(readOut, "The paired Machine could not read the file to edit."), true)
	}
	raw, err := decodeProjectReadBytes(readOut.Content)
	if err != nil || bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
		return mcpText("Target file is not valid UTF-8 text and cannot be edited with project_edit.", true)
	}

	original := string(raw)
	var updated string
	var replacements int
	if byText {
		count := strings.Count(original, *args.OldText)
		if count == 0 {
			return mcpText("old_text was not found in the file.", true)
		}
		if count > 1 && !args.ReplaceAll {
			return mcpText(fmt.Sprintf("old_text matched %d times; specify more context or set replace_all=true.", count), true)
		}
		if args.ReplaceAll {
			updated = strings.ReplaceAll(original, *args.OldText, *args.NewText)
			replacements = count
		} else {
			updated = strings.Replace(original, *args.OldText, *args.NewText, 1)
			replacements = 1
		}
	} else {
		lines := strings.Split(original, "\n")
		if *args.EndLine > len(lines) {
			return mcpText(fmt.Sprintf("end_line %d exceeds file line count %d", *args.EndLine, len(lines)), true)
		}
		replacementLines := strings.Split(*args.NewText, "\n")
		outLines := make([]string, 0, len(lines)-(*args.EndLine-*args.StartLine+1)+len(replacementLines))
		outLines = append(outLines, lines[:*args.StartLine-1]...)
		outLines = append(outLines, replacementLines...)
		outLines = append(outLines, lines[*args.EndLine:]...)
		updated = strings.Join(outLines, "\n")
		replacements = 1
	}

	if len(updated) > maxProjectWriteBytes {
		return mcpText("Edited file exceeds maximum size (2 MiB).", true)
	}

	updatedB64 := base64.StdEncoding.EncodeToString([]byte(updated))
	writeOut, err := h.dispatcher.Dispatch(ctx, ToolDispatchRequest{
		MachineID: b.MachineID,
		OrgID:     b.OrgID,
		ChatID:    b.ChatID,
		Tool:      "project_write",
		Args: map[string]any{
			"path":           args.Path,
			"content":        updated,
			"data_b64":       updatedB64,
			"content_base64": updatedB64,
		},
		Workdir: b.Folder,
		Timeout: 10 * time.Second,
	})
	if err != nil {
		return mcpText(h.dispatchErrorText(err), true)
	}
	if writeOut.IsError {
		return mcpText(extractMachineError(writeOut, "The paired Machine could not save the edited file."), true)
	}
	return mcpJSON(map[string]any{
		"ok":           true,
		"path":         args.Path,
		"replacements": replacements,
		"size_bytes":   len(updated),
	}, false)
}

func (h *MCPHandler) execProjectExec(ctx context.Context, b *ActiveProjectBinding, rawArgs json.RawMessage) mcpToolResult {
	origArgs, err := decodeRawArgsMap(rawArgs)
	if err != nil {
		return mcpText("Invalid project_exec arguments.", true)
	}
	var args struct {
		Command   string `json:"command"`
		Cwd       string `json:"cwd"`
		TimeoutMs int    `json:"timeout_ms"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return mcpText("Invalid project_exec arguments.", true)
	}
	if strings.TrimSpace(args.Command) == "" || len(args.Command) > maxExecCommandLen || strings.ContainsRune(args.Command, 0) {
		return mcpText("Expected a non-empty command (max 4096 bytes, no NUL).", true)
	}
	workdir, err := joinProjectWorkdir(b.Folder, args.Cwd)
	if err != nil {
		return mcpText("Invalid cwd: "+err.Error(), true)
	}
	timeoutMs := args.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = 10_000
	}
	if timeoutMs < 1_000 {
		timeoutMs = 1_000
	}
	if timeoutMs > 30_000 {
		timeoutMs = 30_000
	}

	policyAllowed := false
	if h.policy != nil {
		decision := h.policy.EvaluateCommand(args.Command)
		switch decision.Kind {
		case DecisionDeny:
			return mcpText("exec_policy_denied: "+decision.Reason, true)
		case DecisionAllow:
			policyAllowed = true
		}
	}

	if !(b.execPolicyAllowed && policyAllowed && b.approvalEventID == "") {
		execTool := b.effectiveTool("project_exec")
		claimed, err := h.claimWriteApproval(ctx, b, execTool, origArgs)
		if err != nil {
			return mcpText("Failed to verify approval for "+execTool+".", true)
		}
		if !claimed {
			return mcpText("approval_required: project_exec requires an unused approval for this exact Project and command.", true)
		}
	}

	out, err := h.dispatcher.Dispatch(ctx, ToolDispatchRequest{
		MachineID: b.MachineID,
		OrgID:     b.OrgID,
		ChatID:    b.ChatID,
		Tool:      "execute",
		Args: map[string]any{
			"command":    args.Command,
			"timeout_ms": timeoutMs,
		},
		Workdir: workdir,
		Timeout: time.Duration(timeoutMs+2000) * time.Millisecond,
	})
	if err != nil {
		return mcpText(h.dispatchErrorText(err), true)
	}
	if out.IsError {
		msg := out.Error
		if msg == "" {
			msg = out.Content
		}
		if msg == "" {
			msg = "The paired Machine could not execute this command."
		}
		return mcpText(msg, true)
	}
	text := out.Content
	if len(text) > maxExecOutputBytes {
		text = text[:maxExecOutputBytes]
	}
	return mcpText(text, false)
}
