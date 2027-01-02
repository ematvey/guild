package mcptools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"guild.dev/server/pkg/access"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/apps"
	"guild.dev/server/pkg/channels"

	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/projects"
	"guild.dev/server/pkg/skills"
	"guild.dev/server/pkg/spaces"
)

const (
	// ProtocolVersion is the MCP JSON-RPC protocol revision spoken by guild-tools.
	ProtocolVersion = "2025-03-26"
	// MaxToolResultChars caps oversized App function text results returned to an Agent.
	MaxToolResultChars = 64 * 1024
)

// ActorIdentity carries the authenticated Actor's Member and Thread scope.
type ActorIdentity struct {
	OrgID                 string
	UserID                string
	ChatID                string
	ProfileID             string
	ProfileLabel          string
	Role                  string
	Email                 string
	Label                 string
	External              bool
	DisableHistoryTools   bool
	DisableAppTools       bool
	DisableSpaceTools     bool
	ProjectID             string
	SpaceRefs             []SpaceRefPrompt
	ToolAllowlist         []string
	ToolDenylist          []string
	ApprovalRequiredTools []string
	ToolPolicy            *agentloop.ToolPolicy
}

// AllowsTool reports whether actor's effective tool policy permits toolName on
// the built-in guild-tools server (honoring composed inherited policies when present).
func (a *ActorIdentity) AllowsTool(toolName string) bool {
	if a == nil {
		return false
	}
	if a.ToolPolicy != nil {
		return a.ToolPolicy.Allows("guild-tools", toolName)
	}
	return mcp.ToolPermitted(a.ToolAllowlist, a.ToolDenylist, "guild-tools", toolName)
}

// RequiresApproval reports whether actor's profile/inherited tool policy marks
// toolName as requiring explicit human approval.
func (a *ActorIdentity) RequiresApproval(toolName string) bool {
	if a == nil {
		return false
	}
	if a.ToolPolicy != nil && a.ToolPolicy.RequiresApproval("guild-tools", toolName) {
		return true
	}
	if len(a.ApprovalRequiredTools) > 0 {
		return (agentloop.ToolPolicy{ApprovalRequiredTools: a.ApprovalRequiredTools}).RequiresApproval("guild-tools", toolName)
	}
	return false
}

// ActorResolver authenticates an inbound guild-tools HTTP request and returns its ActorIdentity.
type ActorResolver interface {
	ResolveActor(r *http.Request) (*ActorIdentity, error)
}

// ActorResolverFunc adapts a function into an ActorResolver.
type ActorResolverFunc func(r *http.Request) (*ActorIdentity, error)

func (f ActorResolverFunc) ResolveActor(r *http.Request) (*ActorIdentity, error) {
	return f(r)
}

// HistoryEvent represents one durable Thread event returned by thread_history and thread_search.
type HistoryEvent struct {
	ChatID    string          `json:"chat_id,omitempty"`
	ChatTitle string          `json:"chat_title,omitempty"`
	Seq       int64           `json:"seq"`
	Kind      string          `json:"kind"`
	Role      string          `json:"role,omitempty"`
	Text      string          `json:"text,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	CreatedAt string          `json:"created_at"`
}

// HistoryPage is one paginated slice of durable Thread events.
type HistoryPage struct {
	Events        []HistoryEvent `json:"events"`
	HasMore       bool           `json:"has_more"`
	NextBeforeSeq *int64         `json:"next_before_seq,omitempty"`
	NextAfterSeq  *int64         `json:"next_after_seq,omitempty"`
}

// HistoryReadOptions filters and paginates ReadHistory calls.
type HistoryReadOptions struct {
	BeforeSeq *int64
	AfterSeq  *int64
	AroundSeq *int64
	Role      string
	Limit     int
}

// HistorySearchOptions filters and bounds SearchHistory calls.
type HistorySearchOptions struct {
	ProjectID     string
	After         *time.Time
	Before        *time.Time
	TargetChatID  string
	ExcludeChatID string
	Limit         int
}

// RecentThreadsOptions filters and bounds ListRecentThreads calls.
type RecentThreadsOptions struct {
	ProjectID       string
	After           *time.Time
	Before          *time.Time
	IncludeArchived bool
	ExcludeChatID   string
	Limit           int
}

// RecentThreadSummary is one Thread overview returned by recent_threads.
type RecentThreadSummary struct {
	ChatID               string `json:"chat_id"`
	Title                string `json:"title,omitempty"`
	ProjectID            string `json:"project_id,omitempty"`
	ProjectName          string `json:"project_name,omitempty"`
	Archived             bool   `json:"archived"`
	CreatedAt            string `json:"created_at"`
	LastActivityAt       string `json:"last_activity_at"`
	MessageCount         int    `json:"message_count"`
	FirstUserPreview     string `json:"first_user_preview,omitempty"`
	LastAssistantPreview string `json:"last_assistant_preview,omitempty"`
}

// RecentThreadsPage is the bounded output of ListRecentThreads.
type RecentThreadsPage struct {
	Threads   []RecentThreadSummary `json:"threads"`
	Truncated bool                  `json:"truncated"`
}

// HistoryReader is the narrow Thread history boundary implemented by threads.Store.
type HistoryReader interface {
	ReadHistory(ctx context.Context, orgID, userID, chatID string, opts HistoryReadOptions) (*HistoryPage, error)
	SearchHistory(ctx context.Context, orgID, userID, chatID, query string, opts HistorySearchOptions) ([]HistoryEvent, error)
	ListRecentThreads(ctx context.Context, orgID, userID string, opts RecentThreadsOptions) (*RecentThreadsPage, error)
}

// AppApprovalVerifier verifies and claims a Thread approval decision authorizing
// an Actor-initiated write, admin, or always-ask App data-function invocation.
type AppApprovalVerifier interface {
	ClaimAppCallApproval(ctx context.Context, orgID, userID, chatID, appID, fnName string, rawArgs map[string]any) error
}

// Deps bundles the services backing the built-in Guild Actor MCP tools.
type Deps struct {
	Resolver       ActorResolver
	History        HistoryReader
	Apps           *apps.Service
	AppApprovals   AppApprovalVerifier
	Skills         *skills.Service
	Routines       RoutineService
	Spaces         *spaces.Service
	Projects       *projects.Store
	ChannelTasks   ChannelTasksStore
	SwarmWorkspace *channels.SwarmWorkspace
	SwarmRuntime   SwarmRuntimeStore
	SwarmManager   SwarmManagementStore
	SwarmDispatch  channels.SwarmDispatcher
	AgentMemory    AgentMemoryService
	Machines       TeamMachinesLister
	MachineOnline  MachineOnlineChecker
}

// Handler serves MCP JSON-RPC 2.0 on POST /api/v1/internal/guild-tools.
type Handler struct {
	deps Deps
}

// NewHandler creates a Guild Actor MCP tools Handler.
func NewHandler(deps Deps) *Handler {
	return &Handler{deps: deps}
}

// WithAppApprovals attaches an AppApprovalVerifier for Actor-initiated App writes and returns h.
func (h *Handler) WithAppApprovals(v AppApprovalVerifier) *Handler {
	h.deps.AppApprovals = v
	return h
}

// WithRoutines attaches a Member-owned RoutineService to the Handler and returns h.
func (h *Handler) WithRoutines(svc RoutineService) *Handler {
	h.deps.Routines = svc
	return h
}

// WithSpaces attaches a Spaces Service to the Handler and returns h.
func (h *Handler) WithSpaces(svc *spaces.Service) *Handler {
	h.deps.Spaces = svc
	return h
}

// WithProjects attaches a Projects Store to the Handler (for linked Spaces and project_link_space) and returns h.
func (h *Handler) WithProjects(store *projects.Store) *Handler {
	h.deps.Projects = store
	return h
}

// WithChannelTasks attaches a ChannelTasksStore to the Handler and returns h.
func (h *Handler) WithChannelTasks(store ChannelTasksStore) *Handler {
	h.deps.ChannelTasks = store
	return h
}

// WithSwarmRuntime attaches the unified instance-bound swarm tools and async peer dispatcher.
func (h *Handler) WithSwarmRuntime(store SwarmRuntimeStore, dispatch channels.SwarmDispatcher) *Handler {
	h.deps.SwarmRuntime = store
	h.deps.SwarmDispatch = dispatch
	return h
}

// WithAgentMemory attaches an AgentMemoryService to the Handler and returns h.
func (h *Handler) WithAgentMemory(svc AgentMemoryService) *Handler {
	h.deps.AgentMemory = svc
	return h
}

// WithMachines attaches a TeamMachinesLister and online checker to the Handler and returns h.
func (h *Handler) WithMachines(store TeamMachinesLister, isOnline MachineOnlineChecker) *Handler {
	h.deps.Machines = store
	h.deps.MachineOnline = isOnline
	return h
}

// RegisterRoutes mounts POST /api/v1/internal/guild-tools onto mux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.Handle("POST /api/v1/internal/guild-tools", h)
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// externalToolNames is the fixed set of read-only Guild tools exposed to external MCP callers.
var externalToolNames = map[string]struct{}{
	"thread_history":       {},
	"thread_search":        {},
	"recent_threads":       {},
	"spaces_list":          {},
	"spaces_search":        {},
	"space_list_documents": {},
	"space_read_document":  {},
	"app_list":             {},
	"app_get":              {},
	"app_call_function":    {},
	"skill_search":         {},
	"skill_read":           {},
	"list_routines":        {},
	"list_machines":        {},
}

// isExternalTool reports whether name is in the read-only external MCP tool set.
func isExternalTool(name string) bool {
	_, ok := externalToolNames[name]
	return ok
}

// ServeExternal handles one JSON-RPC tools/list or tools/call request for an external caller.
// External callers have no active Thread: ChatID is cleared and tools are limited to read-only Guild tools.
func (h *Handler) ServeExternal(w http.ResponseWriter, r *http.Request, actor *ActorIdentity) {
	if r.Method != http.MethodPost {
		writeHTTPJSON(w, http.StatusMethodNotAllowed, map[string]any{
			"error": map[string]string{"code": "method_not_allowed", "message": "POST required"},
		})
		return
	}
	if actor == nil || actor.OrgID == "" || actor.UserID == "" {
		writeHTTPJSON(w, http.StatusUnauthorized, map[string]any{
			"error": map[string]string{"code": "unauthorized", "message": "invalid actor credentials"},
		})
		return
	}
	external := *actor
	external.External = true
	external.ChatID = ""
	external.ProjectID = ""
	external.SpaceRefs = nil
	actor = &external

	req, ok := decodeRPCRequest(w, r)
	if !ok {
		return
	}
	if req.Method != "tools/list" && req.Method != "tools/call" {
		writeRPCError(w, req.ID, -32601, fmt.Sprintf("method not found: %s", req.Method))
		return
	}
	h.handleRPC(w, r, actor, req)
}

// ServeHTTP handles MCP JSON-RPC 2.0 requests for built-in Guild Actor tools.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeHTTPJSON(w, http.StatusMethodNotAllowed, map[string]any{
			"error": map[string]string{"code": "method_not_allowed", "message": "POST required"},
		})
		return
	}
	if h.deps.Resolver == nil {
		writeHTTPJSON(w, http.StatusUnauthorized, map[string]any{
			"error": map[string]string{"code": "unauthorized", "message": "actor authentication not configured"},
		})
		return
	}
	actor, err := h.deps.Resolver.ResolveActor(r)
	if err != nil || actor == nil || actor.OrgID == "" || actor.UserID == "" {
		writeHTTPJSON(w, http.StatusUnauthorized, map[string]any{
			"error": map[string]string{"code": "unauthorized", "message": "invalid actor credentials"},
		})
		return
	}
	req, ok := decodeRPCRequest(w, r)
	if !ok {
		return
	}
	h.handleRPC(w, r, actor, req)
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func decodeRPCRequest(w http.ResponseWriter, r *http.Request) (rpcRequest, bool) {
	if r.Body == nil {
		writeRPCError(w, nil, -32700, "empty request body")
		return rpcRequest{}, false
	}
	var req rpcRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		writeRPCError(w, nil, -32700, "parse error")
		return rpcRequest{}, false
	}
	if req.JSONRPC != "" && req.JSONRPC != "2.0" {
		writeRPCError(w, req.ID, -32600, "jsonrpc must be 2.0")
		return rpcRequest{}, false
	}
	return req, true
}

func (h *Handler) handleRPC(w http.ResponseWriter, r *http.Request, actor *ActorIdentity, req rpcRequest) {
	includeHistory := parseBoolQueryDefault(r.URL.Query().Get("history"), true) && !actor.DisableHistoryTools
	includeApps := parseBoolQueryDefault(r.URL.Query().Get("apps"), true) && !actor.DisableAppTools
	includeSpaces := parseBoolQueryDefault(r.URL.Query().Get("spaces"), true) && !actor.DisableSpaceTools

	switch req.Method {
	case "initialize":
		writeRPCResult(w, req.ID, map[string]any{
			"protocolVersion": ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]string{
				"name":    "guild-tools",
				"version": "0.8.0",
			},
		})
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "ping":
		writeRPCResult(w, req.ID, map[string]any{})
	case "tools/list":
		writeRPCResult(w, req.ID, map[string]any{"tools": h.toolDefinitions(includeHistory, includeApps, includeSpaces, actor)})
	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if len(req.Params) > 0 {
			if err := json.Unmarshal(req.Params, &params); err != nil {
				writeRPCError(w, req.ID, -32602, "invalid tools/call params")
				return
			}
		}
		if params.Name == "" {
			writeRPCError(w, req.ID, -32602, "missing tool name")
			return
		}
		if actor.External && !isExternalTool(params.Name) {
			writeRPCError(w, req.ID, -32602, fmt.Sprintf("tool %q is not available to external callers", params.Name))
			return
		}
		if (!includeHistory && isHistoryTool(params.Name)) ||
			(!includeApps && isAppTool(params.Name)) ||
			(!includeSpaces && isSpaceTool(params.Name)) {
			writeRPCError(w, req.ID, -32602, fmt.Sprintf("tool %q is disabled by profile policy", params.Name))
			return
		}
		if !actor.AllowsTool(params.Name) {
			writeRPCError(w, req.ID, -32602, fmt.Sprintf("tool %q is not permitted by actor tool policy", params.Name))
			return
		}
		if actor.RequiresApproval(params.Name) {
			writeRPCResult(w, req.ID, toolError(fmt.Sprintf("tool %q requires explicit human approval and cannot be executed unattended via the external MCP endpoint", params.Name)))
			return
		}
		if params.Arguments == nil {
			params.Arguments = map[string]any{}
		}
		res, callErr := h.dispatchTool(r.Context(), actor, params.Name, params.Arguments)
		if callErr != nil {
			writeRPCError(w, req.ID, callErr.Code, callErr.Message)
			return
		}
		writeRPCResult(w, req.ID, res)
	default:
		writeRPCError(w, req.ID, -32601, fmt.Sprintf("method not found: %s", req.Method))
	}
}

func parseBoolQueryDefault(raw string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return def
	case "0", "false", "no", "off":
		return false
	case "1", "true", "yes", "on":
		return true
	default:
		return def
	}
}

func isHistoryTool(name string) bool {
	return name == "thread_history" || name == "thread_search" || name == "recent_threads"
}

func isAppTool(name string) bool {
	return strings.HasPrefix(name, "app_")
}

func (h *Handler) toolDefinitions(includeHistory, includeApps, includeSpaces bool, actor *ActorIdentity) []toolDefinition {
	all := []toolDefinition{
		{
			Name:        "thread_history",
			Description: "Read paginated durable messages from the active Thread (or another Thread owned by the Member). Supports backward (before_seq), forward (after_seq), or centered (around_seq) navigation around a search hit.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"chat_id":    map[string]any{"type": "string", "description": "Thread UUID; defaults to the active Thread."},
					"before_seq": map[string]any{"type": "integer", "description": "Return messages strictly before this sequence number (newest first)."},
					"after_seq":  map[string]any{"type": "integer", "description": "Return messages strictly after this sequence number (chronological order)."},
					"around_seq": map[string]any{"type": "integer", "description": "Return messages before and after this sequence number (chronological order). Cannot be combined with before_seq or after_seq."},
					"role":       map[string]any{"type": "string", "enum": []string{"user", "assistant"}, "description": "Optional role filter ('user' or 'assistant')."},
					"limit":      map[string]any{"type": "integer", "description": "Maximum messages to return (1-100, default 40)."},
				},
			},
		},
		{
			Name:        "thread_search",
			Description: "Search durable messages and titles across all non-deleted Threads owned by the active Member using full-text search, returning ranked snippets with each hit's source chat_id and chat_title (which can be passed to thread_history with around_seq to read full surrounding messages).",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"query"},
				"properties": map[string]any{
					"query":          map[string]any{"type": "string", "description": "Full-text search query (supports phrases, OR, negation, exact identifiers, English/Russian stems) across the Member's Thread history."},
					"chat_id":        map[string]any{"type": "string", "description": "Optional anchor Thread UUID (defaults to the active Thread) used to verify owner scope while searching across all Threads owned by the Member."},
					"target_chat_id": map[string]any{"type": "string", "description": "Optional Thread UUID to restrict search results to one specific Thread."},
					"project_id":     map[string]any{"type": "string", "description": "Optional Project UUID to restrict search results to Threads in that Project."},
					"after":          map[string]any{"type": "string", "description": "Optional RFC 3339 lower bound timestamp (inclusive)."},
					"before":         map[string]any{"type": "string", "description": "Optional RFC 3339 upper bound timestamp (inclusive)."},
					"limit":          map[string]any{"type": "integer", "description": "Maximum matches to return (1-30, default 15)."},
				},
			},
		},
		{
			Name:        "recent_threads",
			Description: "List the Member's most recently active non-deleted Threads with titles, timestamps, message counts, and short opening/latest previews. Use this to orient on recent past conversations before reading a specific Thread with thread_history.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"limit":            map[string]any{"type": "integer", "description": "Maximum Threads to return (1-30, default 10)."},
					"project_id":       map[string]any{"type": "string", "description": "Optional Project UUID filter."},
					"after":            map[string]any{"type": "string", "description": "Optional RFC 3339 lower bound on last_activity_at (inclusive)."},
					"before":           map[string]any{"type": "string", "description": "Optional RFC 3339 upper bound on last_activity_at (inclusive)."},
					"include_archived": map[string]any{"type": "boolean", "description": "Include archived Threads (default false)."},
					"exclude_current":  map[string]any{"type": "boolean", "description": "Exclude the active Thread when bound (default true)."},
				},
			},
		},
		{
			Name:        "app_list",
			Description: "List Guild Apps visible to the active Member (own and shared Apps).",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			Name:        "app_get",
			Description: "Inspect one visible Guild App: metadata, viewer-resolved data functions, and HTML source.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"app_id"},
				"properties": map[string]any{
					"app_id":       map[string]any{"type": "string", "description": "The App UUID."},
					"include_html": map[string]any{"type": "boolean", "description": "Include the App HTML page source (default true)."},
				},
			},
		},
		{
			Name:        "app_publish",
			Description: "Publish a new Guild App (v1) with self-contained HTML and optional Gateway data functions.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"name", "html"},
				"properties": map[string]any{
					"name":        map[string]any{"type": "string", "description": "App display name (1-80 chars)."},
					"description": map[string]any{"type": "string", "description": "Short description (up to 500 chars)."},
					"html":        map[string]any{"type": "string", "description": "Self-contained HTML document (up to 2 MiB)."},
					"functions":   map[string]any{"type": "array", "description": "Named data functions bound to Gateway/MCP tools."},
				},
			},
		},
		{
			Name:        "app_update",
			Description: "Publish a new version of an existing Guild App that the Member may edit.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"app_id", "name", "html"},
				"properties": map[string]any{
					"app_id":      map[string]any{"type": "string", "description": "The existing App UUID."},
					"name":        map[string]any{"type": "string", "description": "Updated App display name."},
					"description": map[string]any{"type": "string", "description": "Updated description."},
					"html":        map[string]any{"type": "string", "description": "Updated self-contained HTML page."},
					"functions":   map[string]any{"type": "array", "description": "Updated data functions list."},
				},
			},
		},
		{
			Name:        "app_share",
			Description: "Replace sharing grants on a Guild App (org, team, or user entries with read/edit levels).",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"app_id", "entries"},
				"properties": map[string]any{
					"app_id": map[string]any{"type": "string", "description": "The App UUID."},
					"entries": map[string]any{
						"type":        "array",
						"description": "Access grant entries [{subject_kind: 'org'|'team'|'user', subject_id?: uuid, level: 'read'|'edit'}].",
					},
				},
			},
		},
		{
			Name:        "app_call_function",
			Description: "Invoke a named data function on a visible Guild App as the active Member.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"app_id", "function"},
				"properties": map[string]any{
					"app_id":   map[string]any{"type": "string", "description": "The App UUID."},
					"function": map[string]any{"type": "string", "description": "Name of the declared data function."},
					"params":   map[string]any{"type": "object", "description": "Parameter values matching the function's schema."},
				},
			},
		},
		{
			Name:        "skill_search",
			Description: "Search the organization's Skill catalog by keyword.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{"type": "string", "description": "Search query (empty lists recent org Skills)."},
					"limit": map[string]any{"type": "integer", "description": "Maximum results (1-100, default 20)."},
				},
			},
		},
		{
			Name:        "skill_read",
			Description: "Read a Skill's SKILL.md instructions and bounded inline UTF-8 contents of supporting bundle files (records a read event and installs on use).",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"slug"},
				"properties": map[string]any{
					"slug":    map[string]any{"type": "string", "description": "Skill slug."},
					"version": map[string]any{"type": "string", "description": "Optional version (defaults to Member's pin or latest)."},
				},
			},
		},
		{
			Name:        "skill_publish",
			Description: "Publish a new org Skill (v1) or publish the next version of an existing Skill.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"slug", "body"},
				"properties": map[string]any{
					"slug":          map[string]any{"type": "string", "description": "Skill slug ([a-z0-9_-]{1,64})."},
					"description":   map[string]any{"type": "string", "description": "Single-line Skill description."},
					"body":          map[string]any{"type": "string", "description": "Full SKILL.md markdown body."},
					"files":         map[string]any{"type": "array", "description": "Optional extra files [{path, content}]."},
					"owner_team_id": map[string]any{"type": "string", "description": "Optional team UUID for team ownership (new Skills only)."},
				},
			},
		},
	}
	if h.deps.Routines != nil {
		all = append(all, routineToolDefinitions()...)
	}
	if h.deps.Spaces != nil {
		all = append(all, spaceToolDefinitions()...)
	}
	if h.deps.Projects != nil {
		all = append(all, projectLocalFolderToolDefinitions()...)
	}
	if h.deps.ChannelTasks != nil {
		all = append(all, channelTaskToolDefinitions()...)
	}
	if h.swarmManager() != nil {
		all = append(all, swarmManagementToolDefinitions()...)
	}
	if h.deps.SwarmWorkspace != nil && actor.ChatID != "" && actor.ProfileID != "" {
		all = append(all, swarmFilesDefinition(), swarmChannelDefinition())
	}
	if h.swarmRuntime() != nil && actor.ChatID != "" && actor.ProfileID != "" {
		all = append(all, swarmToolDefinitions()...)
	}
	if h.deps.AgentMemory != nil && strings.TrimSpace(actor.ProfileID) != "" {
		all = append(all, agentMemoryToolDefinitions()...)
	}
	if h.deps.Machines != nil {
		all = append(all, machineToolDefinitions()...)
	}
	defs := make([]toolDefinition, 0, len(all))
	for _, d := range all {
		if !includeHistory && isHistoryTool(d.Name) {
			continue
		}
		if !includeApps && isAppTool(d.Name) {
			continue
		}
		if !includeSpaces && isSpaceTool(d.Name) {
			continue
		}
		if actor.External && !isExternalTool(d.Name) {
			continue
		}
		if !actor.AllowsTool(d.Name) {
			continue
		}
		defs = append(defs, d)
	}
	return defs
}

func (h *Handler) dispatchTool(ctx context.Context, actor *ActorIdentity, name string, args map[string]any) (map[string]any, *rpcError) {
	if actor.External && !isExternalTool(name) {
		return nil, &rpcError{Code: -32602, Message: fmt.Sprintf("tool %q is not available to external callers", name)}
	}
	switch name {
	case "thread_history":
		return h.callThreadHistory(ctx, actor, args), nil
	case "thread_search":
		return h.callThreadSearch(ctx, actor, args), nil
	case "recent_threads":
		return h.callRecentThreads(ctx, actor, args), nil
	case "app_list":
		return h.callAppList(ctx, actor), nil
	case "app_get":
		return h.callAppGet(ctx, actor, args), nil
	case "app_publish":
		return h.callAppPublish(ctx, actor, args), nil
	case "app_update":
		return h.callAppUpdate(ctx, actor, args), nil
	case "app_share":
		return h.callAppShare(ctx, actor, args), nil
	case "app_call_function":
		return h.callAppCallFunction(ctx, actor, args), nil
	case "skill_search":
		return h.callSkillSearch(ctx, actor, args), nil
	case "skill_read":
		return h.callSkillRead(ctx, actor, args), nil
	case "skill_publish":
		return h.callSkillPublish(ctx, actor, args), nil
	case "list_routines":
		return h.callListRoutines(ctx, actor), nil
	case "create_routine":
		return h.callCreateRoutine(ctx, actor, args), nil
	case "update_routine":
		return h.callUpdateRoutine(ctx, actor, args), nil
	case "delete_routine":
		return h.callDeleteRoutine(ctx, actor, args), nil
	case "spaces_list":
		return h.callSpaceList(ctx, actor), nil
	case "spaces_search":
		return h.callSpaceSearch(ctx, actor, args), nil
	case "space_list_documents":
		return h.callSpaceListDocuments(ctx, actor, args), nil
	case "space_read_document":
		return h.callSpaceReadDocument(ctx, actor, args), nil
	case "space_create_document":
		return h.callSpaceCreateDocument(ctx, actor, args), nil
	case "space_update_document":
		return h.callSpaceUpdateDocument(ctx, actor, args), nil
	case "space_create":
		return h.callSpaceCreate(ctx, actor, args), nil
	case "project_link_space":
		return h.callProjectLinkSpace(ctx, actor, args), nil
	case "project_link_local_folder":
		return h.callProjectLinkLocalFolder(ctx, actor, args), nil
	case "channel_tasks_list":
		return h.callChannelTasksList(ctx, actor, args), nil
	case "channel_task_create":
		return h.callChannelTaskCreate(ctx, actor, args), nil
	case "channel_task_claim":
		return h.callChannelTaskClaim(ctx, actor, args), nil
	case "channel_task_update":
		return h.callChannelTaskUpdate(ctx, actor, args), nil
	case "channel_read_messages":
		return h.callChannelReadMessages(ctx, actor, args), nil
	case "channel_post_message":
		return h.callChannelPostMessage(ctx, actor, args), nil
	case "task_comment_post":
		return h.callTaskCommentPost(ctx, actor, args), nil
	case "list_swarms":
		return h.callListSwarms(ctx, actor, args), nil
	case "swarm_get":
		return h.callSwarmGet(ctx, actor, args), nil
	case "swarm_create":
		return h.callSwarmCreate(ctx, actor, args), nil
	case "swarm_update":
		return h.callSwarmUpdate(ctx, actor, args), nil
	case "swarm_delete":
		return h.callSwarmDelete(ctx, actor, args), nil
	case "swarm_start":
		return h.callSwarmStart(ctx, actor, args), nil
	case "swarm_instance_get":
		return h.callSwarmInstanceGet(ctx, actor, args), nil
	case "swarm_instance_update":
		return h.callSwarmInstanceUpdate(ctx, actor, args), nil
	case "swarm_instance_add_peer":
		return h.callSwarmInstanceAddPeer(ctx, actor, args), nil
	case "swarm_instance_update_peer":
		return h.callSwarmInstanceUpdatePeer(ctx, actor, args), nil
	case "swarm_instance_save_template":
		return h.callSwarmInstanceSaveTemplate(ctx, actor, args), nil
	case "swarm_instance_message":
		return h.callSwarmInstanceMessage(ctx, actor, args), nil
	case "swarm_instance_control":
		return h.callSwarmInstanceControl(ctx, actor, args), nil
	case "list_boards":
		return h.callListBoards(ctx, actor, args), nil
	case "swarm_post":
		return h.callSwarmPost(ctx, actor, args), nil
	case "swarm_read":
		return h.callSwarmRead(ctx, actor, args), nil
	case "swarm_roster":
		return h.callSwarmRoster(ctx, actor, args), nil
	case "swarm_add_peer":
		return h.callSwarmAddPeer(ctx, actor, args), nil
	case "swarm_channel":
		return h.callSwarmChannel(ctx, actor, args), nil
	case "swarm_memory":
		return h.callSwarmFiles(ctx, actor, args), nil
	case "memory_list":
		return h.callMemoryList(ctx, actor), nil
	case "memory_read":
		return h.callMemoryRead(ctx, actor, args), nil
	case "memory_write":
		return h.callMemoryWrite(ctx, actor, args), nil
	case "memory_delete":
		return h.callMemoryDelete(ctx, actor, args), nil
	case "list_machines":
		return h.callListMachines(ctx, actor, args), nil
	default:
		return nil, &rpcError{Code: -32602, Message: fmt.Sprintf("unknown tool: %s", name)}
	}
}

func (h *Handler) callThreadHistory(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.History == nil {
		return toolError("thread history reader is not configured")
	}
	chatID := strArg(args, "chat_id")
	if chatID == "" {
		chatID = actor.ChatID
	}
	if chatID == "" {
		return toolError("chat_id is required when no active Thread is bound")
	}
	opts := HistoryReadOptions{
		Role:  strings.TrimSpace(strArg(args, "role")),
		Limit: 40,
	}
	if v, ok := int64Arg(args, "before_seq"); ok {
		opts.BeforeSeq = &v
	}
	if v, ok := int64Arg(args, "after_seq"); ok {
		opts.AfterSeq = &v
	}
	if v, ok := int64Arg(args, "around_seq"); ok {
		opts.AroundSeq = &v
	}
	if v, ok := int64Arg(args, "limit"); ok && v > 0 {
		opts.Limit = int(v)
		if opts.Limit > 100 {
			opts.Limit = 100
		}
	}
	page, err := h.deps.History.ReadHistory(ctx, actor.OrgID, actor.UserID, chatID, opts)
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(page)
}

func (h *Handler) callThreadSearch(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.History == nil {
		return toolError("thread history reader is not configured")
	}
	query := strings.TrimSpace(strArg(args, "query"))
	if query == "" {
		return toolError("query is required")
	}
	chatID := strArg(args, "chat_id")
	if chatID == "" {
		chatID = actor.ChatID
	}
	opts := HistorySearchOptions{
		ProjectID:    strings.TrimSpace(strArg(args, "project_id")),
		TargetChatID: strings.TrimSpace(strArg(args, "target_chat_id")),
		Limit:        15,
	}
	if v, ok := int64Arg(args, "limit"); ok && v > 0 {
		opts.Limit = int(v)
		if opts.Limit > 30 {
			opts.Limit = 30
		}
	}
	if raw := strings.TrimSpace(strArg(args, "after")); raw != "" {
		t, err := parseOptionalRFC3339(raw)
		if err != nil {
			return toolError("invalid after timestamp; expected RFC3339")
		}
		opts.After = &t
	}
	if raw := strings.TrimSpace(strArg(args, "before")); raw != "" {
		t, err := parseOptionalRFC3339(raw)
		if err != nil {
			return toolError("invalid before timestamp; expected RFC3339")
		}
		opts.Before = &t
	}
	events, err := h.deps.History.SearchHistory(ctx, actor.OrgID, actor.UserID, chatID, query, opts)
	if err != nil {
		return toolError(err.Error())
	}
	if events == nil {
		events = []HistoryEvent{}
	}
	return toolJSON(map[string]any{"events": events})
}

func (h *Handler) callRecentThreads(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.History == nil {
		return toolError("thread history reader is not configured")
	}
	opts := RecentThreadsOptions{
		ProjectID: strings.TrimSpace(strArg(args, "project_id")),
		Limit:     10,
	}
	if v, ok := int64Arg(args, "limit"); ok && v > 0 {
		opts.Limit = int(v)
		if opts.Limit > 30 {
			opts.Limit = 30
		}
	}
	if v, ok := args["include_archived"].(bool); ok {
		opts.IncludeArchived = v
	}
	excludeCurrent := true
	if v, ok := args["exclude_current"].(bool); ok {
		excludeCurrent = v
	}
	if excludeCurrent && actor.ChatID != "" {
		opts.ExcludeChatID = actor.ChatID
	}
	if raw := strings.TrimSpace(strArg(args, "after")); raw != "" {
		t, err := parseOptionalRFC3339(raw)
		if err != nil {
			return toolError("invalid after timestamp; expected RFC3339")
		}
		opts.After = &t
	}
	if raw := strings.TrimSpace(strArg(args, "before")); raw != "" {
		t, err := parseOptionalRFC3339(raw)
		if err != nil {
			return toolError("invalid before timestamp; expected RFC3339")
		}
		opts.Before = &t
	}
	page, err := h.deps.History.ListRecentThreads(ctx, actor.OrgID, actor.UserID, opts)
	if err != nil {
		return toolError(err.Error())
	}
	if page == nil {
		page = &RecentThreadsPage{Threads: []RecentThreadSummary{}}
	}
	if page.Threads == nil {
		page.Threads = []RecentThreadSummary{}
	}
	return toolJSON(page)
}

func parseOptionalRFC3339(raw string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, raw)
}

func (h *Handler) callAppList(ctx context.Context, actor *ActorIdentity) map[string]any {
	if h.deps.Apps == nil {
		return toolError("apps service is not configured")
	}
	rows, err := h.deps.Apps.ListVisible(ctx, appViewer(actor))
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(map[string]any{"apps": rows})
}

func (h *Handler) callAppGet(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.Apps == nil {
		return toolError("apps service is not configured")
	}
	appID := strArg(args, "app_id")
	if appID == "" {
		return toolError("app_id is required")
	}
	viewer := appViewer(actor)
	detail, err := h.deps.Apps.GetDetail(ctx, viewer, appID)
	if err != nil {
		return toolError(err.Error())
	}
	includeHTML := true
	if v, ok := args["include_html"].(bool); ok {
		includeHTML = v
	}
	out := map[string]any{
		"app":       detail.App,
		"functions": detail.Functions,
	}
	if includeHTML {
		if _, html, err := h.deps.Apps.Page(ctx, viewer, appID); err == nil {
			out["html"] = html
		}
	}
	return toolJSON(out)
}

func (h *Handler) callAppPublish(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.Apps == nil {
		return toolError("apps service is not configured")
	}
	fns, err := apps.ParseAppFunctions(args["functions"])
	if err != nil {
		return toolError("functions: " + err.Error())
	}
	var chatID *string
	if actor.ChatID != "" {
		c := actor.ChatID
		chatID = &c
	}
	row, err := h.deps.Apps.Publish(ctx, appViewer(actor), apps.PublishInput{
		ChatID:      chatID,
		Name:        strArg(args, "name"),
		Description: strArg(args, "description"),
		HTML:        strArg(args, "html"),
		Functions:   fns,
	})
	if err != nil {
		return toolError(err.Error())
	}
	fnNames := make([]string, 0, len(row.Functions))
	for _, fn := range row.Functions {
		fnNames = append(fnNames, fn.Name)
	}
	return toolJSON(map[string]any{
		"app_id":    row.ID,
		"version":   row.Version,
		"url":       "/apps/" + row.ID,
		"name":      row.Name,
		"functions": fnNames,
	})
}

func (h *Handler) callAppUpdate(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.Apps == nil {
		return toolError("apps service is not configured")
	}
	appID := strArg(args, "app_id")
	if appID == "" {
		return toolError("app_id is required")
	}
	fns, err := apps.ParseAppFunctions(args["functions"])
	if err != nil {
		return toolError("functions: " + err.Error())
	}
	var chatID *string
	if actor.ChatID != "" {
		c := actor.ChatID
		chatID = &c
	}
	row, err := h.deps.Apps.Update(ctx, appViewer(actor), appID, apps.PublishInput{
		ChatID:      chatID,
		Name:        strArg(args, "name"),
		Description: strArg(args, "description"),
		HTML:        strArg(args, "html"),
		Functions:   fns,
	})
	if err != nil {
		return toolError(err.Error())
	}
	fnNames := make([]string, 0, len(row.Functions))
	for _, fn := range row.Functions {
		fnNames = append(fnNames, fn.Name)
	}
	return toolJSON(map[string]any{
		"app_id":    row.ID,
		"version":   row.Version,
		"url":       "/apps/" + row.ID,
		"name":      row.Name,
		"functions": fnNames,
	})
}

func (h *Handler) callAppShare(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.Apps == nil {
		return toolError("apps service is not configured")
	}
	appID := strArg(args, "app_id")
	if appID == "" {
		return toolError("app_id is required")
	}
	rawEntries, ok := args["entries"]
	if !ok {
		return toolError("entries is required")
	}
	b, err := json.Marshal(rawEntries)
	if err != nil {
		return toolError("invalid entries")
	}
	var entries []access.Input
	if err := json.Unmarshal(b, &entries); err != nil {
		return toolError("entries must be an array of access grants")
	}
	updated, err := h.deps.Apps.Share(ctx, appViewer(actor), appID, entries)
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(map[string]any{
		"app_id":  appID,
		"entries": updated,
	})
}

func (h *Handler) callAppCallFunction(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.Apps == nil {
		return toolError("apps service is not configured")
	}
	appID := strArg(args, "app_id")
	fnName := strArg(args, "function")
	if appID == "" || fnName == "" {
		return toolError("app_id and function are required")
	}
	var params map[string]any
	if rawParams, exists := args["params"]; exists && rawParams != nil {
		m, ok := rawParams.(map[string]any)
		if !ok {
			return toolError("params must be an object")
		}
		params = m
	}

	// Never honor model-supplied confirmed/remember flags; Actor calls are gated solely
	// by viewer visibility, viewer tool reach, and (for non-read calls) a verified Thread approval.
	viewer := appViewer(actor)
	res, err := h.deps.Apps.ActorCallFunction(ctx, viewer, appID, fnName, params, false)
	if err != nil && errors.Is(err, apps.ErrApprovalRequired) {
		if h.deps.AppApprovals == nil || actor.ChatID == "" {
			return appApprovalRequiredError(err, "")
		}
		if claimErr := h.deps.AppApprovals.ClaimAppCallApproval(ctx, actor.OrgID, actor.UserID, actor.ChatID, appID, fnName, args); claimErr != nil {
			return appApprovalRequiredError(err, claimErr.Error())
		}
		res, err = h.deps.Apps.ActorCallFunction(ctx, viewer, appID, fnName, params, true)
	}
	if err != nil {
		if errors.Is(err, apps.ErrApprovalRequired) {
			return appApprovalRequiredError(err, "")
		}
		return toolError(err.Error())
	}
	if !res.OK {
		return toolJSON(map[string]any{"ok": false, "error": res.Error})
	}
	content := res.Content
	if len(content) > MaxToolResultChars {
		content = content[:MaxToolResultChars] + "\n\n(the result is longer and was cut; narrow the query)"
	}
	return toolJSON(map[string]any{
		"ok":      true,
		"content": content,
		"meta":    res.Meta,
	})
}

func appApprovalRequiredError(err error, reason string) map[string]any {
	payload := map[string]any{
		"error":   "approval_required",
		"message": err.Error(),
	}
	var apiErr *apps.APIError
	if errors.As(err, &apiErr) {
		if apiErr.Code != "" {
			payload["error"] = apiErr.Code
		}
		if apiErr.Message != "" {
			payload["message"] = apiErr.Message
		}
		for k, v := range apiErr.Details {
			payload[k] = v
		}
	}
	if reason != "" {
		payload["reason"] = reason
	}
	return toolErrorJSON(payload)
}

func (h *Handler) callSkillSearch(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.Skills == nil {
		return toolError("skills service is not configured")
	}
	query := strArg(args, "query")
	limit := 20
	if v, ok := int64Arg(args, "limit"); ok && v > 0 {
		limit = int(v)
		if limit > 100 {
			limit = 100
		}
	}
	items, err := h.deps.Skills.SearchSkills(ctx, actor.OrgID, query, limit)
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(map[string]any{"skills": items})
}

func (h *Handler) callSkillRead(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.Skills == nil {
		return toolError("skills service is not configured")
	}
	slug := strings.TrimSpace(strArg(args, "slug"))
	if slug == "" {
		return toolError("slug is required")
	}
	version := strings.TrimSpace(strArg(args, "version"))
	res, err := h.deps.Skills.ReadSkill(ctx, actor.OrgID, actor.UserID, slug, version)
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(res)
}

func (h *Handler) callSkillPublish(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.Skills == nil {
		return toolError("skills service is not configured")
	}
	slug := strings.TrimSpace(strArg(args, "slug"))
	bodyMD, ok := args["body"].(string)
	if slug == "" || !ok {
		return toolError("slug and body are required")
	}
	desc := strArg(args, "description")
	extra := make(map[string]string)
	if rawFiles, exists := args["files"]; exists && rawFiles != nil {
		list, ok := rawFiles.([]any)
		if !ok {
			return toolError("files must be an array")
		}
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				return toolError("each file entry must be an object with path and content")
			}
			p, _ := m["path"].(string)
			c, ok := m["content"].(string)
			if !ok || p == "" {
				return toolError("each file entry must include path and content")
			}
			extra[p] = c
		}
	}
	var ownerTeamID *string
	if tid := strings.TrimSpace(strArg(args, "owner_team_id")); tid != "" {
		ownerTeamID = &tid
	}
	label := actor.Label
	if label == "" {
		label = actor.Email
	}
	if label == "" {
		label = actor.UserID
	}
	version, created, err := h.deps.Skills.PublishOrUpdateSkill(ctx, skills.Actor{
		OrgID:  actor.OrgID,
		UserID: actor.UserID,
		Role:   actor.Role,
		Label:  label,
	}, slug, desc, bodyMD, extra, ownerTeamID)
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(map[string]any{
		"slug":    slug,
		"version": version,
		"created": created,
	})
}

func appViewer(a *ActorIdentity) apps.Viewer {
	return apps.Viewer{
		OrgID:  a.OrgID,
		UserID: a.UserID,
		Email:  a.Email,
		Role:   a.Role,
	}
}

func strArg(args map[string]any, key string) string {
	s, _ := args[key].(string)
	return s
}

func int64Arg(args map[string]any, key string) (int64, bool) {
	switch v := args[key].(type) {
	case float64:
		return int64(v), true
	case int:
		return int64(v), true
	case int64:
		return v, true
	default:
		return 0, false
	}
}

func toolJSON(v any) map[string]any {
	b, _ := json.Marshal(v)
	return map[string]any{
		"content":           []map[string]string{{"type": "text", "text": string(b)}},
		"structuredContent": json.RawMessage(b),
		"isError":           false,
	}
}

func toolError(msg string) map[string]any {
	return map[string]any{
		"content": []map[string]string{{"type": "text", "text": msg}},
		"isError": true,
	}
}

func toolErrorJSON(v any) map[string]any {
	b, _ := json.Marshal(v)
	return map[string]any{
		"content":           []map[string]string{{"type": "text", "text": string(b)}},
		"structuredContent": json.RawMessage(b),
		"isError":           true,
	}
}

func writeHTTPJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	resp := map[string]any{"jsonrpc": "2.0", "result": result}
	if len(id) > 0 {
		resp["id"] = id
	}
	writeHTTPJSON(w, http.StatusOK, resp)
}

func writeRPCError(w http.ResponseWriter, id json.RawMessage, code int, msg string) {
	resp := map[string]any{
		"jsonrpc": "2.0",
		"error":   rpcError{Code: code, Message: msg},
	}
	if len(id) > 0 {
		resp["id"] = id
	}
	writeHTTPJSON(w, http.StatusOK, resp)
}
