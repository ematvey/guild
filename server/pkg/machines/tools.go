package machines

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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
	maxMachineReadBytes  = 2 * 1024 * 1024 // 2 MiB exact binary read cap
	maxMachineWriteBytes = 2 * 1024 * 1024 // 2 MiB exact binary write cap
	MaxExecOutputBytes   = 32 * 1024

	// The connector resolves relative paths against the approved root.
	daemonOpRead  = "project_read"
	daemonOpWrite = "project_write"
	daemonOpExec  = "project_exec"
)

// MachineCallScope holds the verified Member, Turn, and approved local folder
// context for a paired-Machine tool invocation.
type MachineCallScope struct {
	OrgID             string
	UserID            string
	ChatID            string
	TurnID            string
	MachineID         string
	Folder            string
	IsolationMode     string
	ApprovalEventID   string
	ExecPolicyAllowed bool
	PreApproved       bool
}

// ToolHandlerConfig configures paired-Machine tool discovery and dispatch.
type ToolHandlerConfig struct {
	Pool       *pgxpool.Pool
	Dispatcher *Dispatcher
	Approvals  *ApprovalStore
	Policy     *ExecPolicy
}

// ToolHandler exposes root-addressed paired-Machine tools (`machine_list`,
// `machine_read`, `machine_write`, `machine_edit`, `machine_exec`) to hosted Turns.
type ToolHandler struct {
	pool       *pgxpool.Pool
	dispatcher *Dispatcher
	approvals  *ApprovalStore
	policy     *ExecPolicy
}

// NewToolHandler creates a ToolHandler for paired-Machine tool calls.
func NewToolHandler(cfg ToolHandlerConfig) *ToolHandler {
	approvals := cfg.Approvals
	if approvals == nil && cfg.Pool != nil {
		approvals = NewApprovalStore(cfg.Pool)
	}
	return &ToolHandler{
		pool:       cfg.Pool,
		dispatcher: cfg.Dispatcher,
		approvals:  approvals,
		policy:     cfg.Policy,
	}
}

// IsMachineTool reports whether name is a root-addressed paired-Machine tool.
func IsMachineTool(name string) bool {
	switch name {
	case "machine_list", "machine_read", "machine_write", "machine_edit", "machine_exec":
		return true
	default:
		return false
	}
}

// IsMachineReadTool reports whether name is a read-only paired-Machine tool.
func IsMachineReadTool(name string) bool {
	switch name {
	case "machine_list", "machine_read":
		return true
	default:
		return false
	}
}

// ValidateMachineRelPath validates that p is a strictly relative path inside an
// approved local folder, rejecting empty paths, NUL bytes, drive/UNC prefixes,
// leading slashes, and any ".." segment.
func ValidateMachineRelPath(p string) error {
	if p == "" || len(p) > 1024 {
		return errors.New("expected a non-empty relative path (max 1024 bytes)")
	}
	if strings.ContainsAny(p, ":\x00") {
		return errors.New("path contains forbidden characters")
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return errors.New("path must be relative to the approved folder")
	}
	normalized := strings.ReplaceAll(p, `\`, "/")
	for _, seg := range strings.Split(normalized, "/") {
		if seg == "" || seg == ".." {
			return errors.New("path traversal outside the approved folder is forbidden")
		}
	}
	cleaned := path.Clean(normalized)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return errors.New("path traversal outside the approved folder is forbidden")
	}
	return nil
}

// HasDynamicRoots reports whether (orgID, userID) has at least one approved local
// root folder on an owned paired Machine or an authorized org Team Executor.
func (h *ToolHandler) HasDynamicRoots(ctx context.Context, orgID, userID string) bool {
	if h == nil || h.pool == nil || orgID == "" || userID == "" {
		return false
	}
	var exists bool
	if err := h.pool.QueryRow(ctx,
		`SELECT EXISTS (
		   SELECT 1 FROM machine_roots r
		   JOIN machines m ON m.machine_id = r.machine_id AND m.org_id = r.org_id
		   WHERE r.org_id = $1 AND (
		     (m.owner_kind = 'member' AND m.user_id = $2 AND r.user_id = $2)
		     OR (m.owner_kind = 'org' AND (
		         cardinality(m.allowed_teams) = 0 OR EXISTS (
		           SELECT 1 FROM team_members tm
		           JOIN teams t ON t.id = tm.team_id
		           WHERE tm.user_id = $2 AND (t.id::text = ANY(m.allowed_teams) OR lower(t.name) = ANY(SELECT lower(x) FROM unnest(m.allowed_teams) x))
		         )
		     ))
		   )
		 )`,
		orgID, userID,
	).Scan(&exists); err != nil {
		return false
	}
	return exists
}

type machinePromptRow struct {
	MachineID string
	Name      string
	Online    bool
	Roots     []MachineRoot
}

func (h *ToolHandler) isChannelOriginatedChat(ctx context.Context, orgID, chatID string) bool {
	if h == nil || h.pool == nil || !crypto.IsUUID(orgID) || !crypto.IsUUID(chatID) {
		return false
	}
	var shared bool
	err := h.pool.QueryRow(ctx, `
		WITH RECURSIVE ancestry AS (
			SELECT id, parent_chat_id, 0 AS depth
			FROM chats
			WHERE id = $1::uuid AND org_id = $2::uuid
			UNION ALL
			SELECT c.id, c.parent_chat_id, a.depth + 1
			FROM chats c
			JOIN ancestry a ON c.id = a.parent_chat_id
			WHERE c.org_id = $2::uuid AND a.depth < 16
		)
		SELECT (
			EXISTS (
				SELECT 1 FROM thread_subscriptions ts
				WHERE ts.org_id = $2::uuid
				  AND ts.chat_id IN (SELECT id FROM ancestry)
				  AND ts.source = 'channel_thread'
			)
			OR EXISTS (
				SELECT 1 FROM channel_tasks ct
				WHERE ct.org_id = $2::uuid
				  AND ct.chat_id IN (SELECT id FROM ancestry)
			)
			OR EXISTS (
				SELECT 1 FROM swarm_peers sp
				JOIN swarm_instances si ON si.id = sp.instance_id
				WHERE si.org_id = $2::uuid
				  AND sp.chat_id IN (SELECT id FROM ancestry)
			)
			OR EXISTS (
				SELECT 1 FROM task_execution_chats tec
				WHERE tec.org_id = $2::uuid
				  AND tec.chat_id IN (SELECT id FROM ancestry)
			)
			OR EXISTS (
				SELECT 1 FROM profiles p
				WHERE p.org_id = $2::uuid
				  AND p.singleton_chat_id IN (SELECT id FROM ancestry)
			)
		)`,
		chatID, orgID,
	).Scan(&shared)
	return err == nil && shared
}

func (h *ToolHandler) loadMemberMachinesWithRoots(ctx context.Context, orgID, userID string, channelOnly bool) ([]machinePromptRow, error) {
	if h == nil || h.pool == nil {
		return nil, nil
	}
	rows, err := h.pool.Query(ctx,
		`SELECT m.machine_id, COALESCE(NULLIF(trim(m.label), ''), NULLIF(trim(m.device_name), ''), m.machine_id),
		        r.id::text, r.label, r.folder, r.created_at
		 FROM machine_roots r
		 JOIN machines m ON m.machine_id = r.machine_id AND m.org_id = r.org_id
		 WHERE r.org_id = $1 AND (
		   ($3::boolean = FALSE AND m.owner_kind = 'member' AND m.user_id = $2 AND r.user_id = $2)
		   OR (m.owner_kind = 'org' AND ($3::boolean = FALSE OR m.allow_channels = TRUE) AND (
		       cardinality(m.allowed_teams) = 0 OR EXISTS (
		         SELECT 1 FROM team_members tm
		         JOIN teams t ON t.id = tm.team_id
		         WHERE tm.user_id = $2 AND (t.id::text = ANY(m.allowed_teams) OR lower(t.name) = ANY(SELECT lower(x) FROM unnest(m.allowed_teams) x))
		       )
		   ))
		 )
		 ORDER BY lower(COALESCE(NULLIF(trim(m.label), ''), NULLIF(trim(m.device_name), ''), m.machine_id)) ASC, lower(r.label) ASC, r.created_at ASC`,
		orgID, userID, channelOnly,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	idxByID := make(map[string]int)
	out := make([]machinePromptRow, 0)
	for rows.Next() {
		var machineID, machineName string
		var root MachineRoot
		var created time.Time
		if err := rows.Scan(&machineID, &machineName, &root.ID, &root.Label, &root.Folder, &created); err != nil {
			return nil, err
		}
		root.MachineID = machineID
		root.CreatedAt = created.UTC().Format(time.RFC3339Nano)
		idx, ok := idxByID[machineID]
		if !ok {
			idx = len(out)
			idxByID[machineID] = idx
			out = append(out, machinePromptRow{
				MachineID: machineID,
				Name:      machineName,
				Online:    h.dispatcher != nil && h.dispatcher.IsMachineOnline(machineID),
			})
		}
		out[idx].Roots = append(out[idx].Roots, root)
	}
	return out, rows.Err()
}

// BuildMachinesPromptSection builds a concise dynamic context block listing the
// calling Member's paired Machines, their live online/offline status, and their
// approved local root folders. Strictly scoped to the calling Member.
func (h *ToolHandler) BuildMachinesPromptSection(ctx context.Context, orgID, userID string) string {
	return h.BuildMachinesPromptSectionForChat(ctx, orgID, userID, "")
}

// BuildMachinesPromptSectionForChat builds the paired-Machine dynamic context
// block for chatID, filtering out personal member Machines when chatID belongs
// to a shared channel, task, swarm, or singleton execution.
func (h *ToolHandler) BuildMachinesPromptSectionForChat(ctx context.Context, orgID, userID, chatID string) string {
	channelOnly := h.isChannelOriginatedChat(ctx, orgID, chatID)
	machines, err := h.loadMemberMachinesWithRoots(ctx, orgID, userID, channelOnly)
	if err != nil || len(machines) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Paired Machines & Approved Folders\n")
	b.WriteString("You can access the calling Member's paired Machines and approved local folders in any chat using `machine_list`, `machine_read`, `machine_write`, `machine_edit`, and `machine_exec` by passing the folder's `root_id`:\n")
	for _, m := range machines {
		status := "offline"
		if m.Online {
			status = "online"
		}
		fmt.Fprintf(&b, "- **%s** (%s)\n", m.Name, status)
		for _, r := range m.Roots {
			fmt.Fprintf(&b, "  - **%s** (`root_id`: `%s`, path `%s`)\n", r.Label, r.ID, r.Folder)
		}
	}
	b.WriteString("Use `machine_list(root_id)` to browse directories and `machine_read(root_id, path)` to read files inside an approved folder. Writes, edits, and shell commands require approval and follow the static exec policy.")
	return b.String()
}

// ToolDefinitions returns root-addressed paired-Machine tools
// (`machine_list`, `machine_read`, `machine_write`, `machine_edit`, `machine_exec`)
// filtered by Profile allow/deny rules.
func (h *ToolHandler) ToolDefinitions(allow, deny []string) []map[string]any {
	readDefs := []map[string]any{
		{
			"name":        "machine_list",
			"description": "List the calling Member's paired Machines and approved local folders (with live online status and root_id), or browse a directory inside an approved folder by passing root_id and optional relative path.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"root_id": map[string]any{"type": "string", "description": "Optional approved folder root_id to browse."},
					"path":    map[string]any{"type": "string", "description": "Optional relative subdirectory path inside root_id (defaults to root)."},
				},
			},
			"annotations": map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true},
		},
		{
			"name":        "machine_read",
			"description": "Read exact bytes (text with optional line range or binary base64) from a relative file inside an approved local folder on a paired Machine.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"root_id", "path"},
				"properties": map[string]any{
					"root_id":     map[string]any{"type": "string", "description": "Approved folder root_id from machine_list or Paired Machines context."},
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
	writeDefs := []map[string]any{
		{
			"name":        "machine_write",
			"description": "Write exact UTF-8 text or base64 binary bytes to a relative file inside an approved local folder on a paired Machine after exact-call approval.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"root_id", "path"},
				"properties": map[string]any{
					"root_id":  map[string]any{"type": "string"},
					"path":     map[string]any{"type": "string"},
					"content":  map[string]any{"type": "string"},
					"data_b64": map[string]any{"type": "string"},
					"encoding": map[string]any{"type": "string", "enum": []string{"utf8", "base64"}},
				},
			},
			"annotations": map[string]any{"readOnlyHint": false, "destructiveHint": true, "idempotentHint": false},
		},
		{
			"name":        "machine_edit",
			"description": "Apply a targeted string or line-range edit to a relative file inside an approved local folder on a paired Machine after exact-call approval.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"root_id", "path", "new_text"},
				"properties": map[string]any{
					"root_id":     map[string]any{"type": "string"},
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
	if h.policy != nil {
		writeDefs = append(writeDefs, map[string]any{
			"name":        "machine_exec",
			"description": "Execute a shell command inside an approved local folder (or relative subdirectory) on a paired Machine, gated by static exec policy and exact-call approval.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"root_id", "command"},
				"properties": map[string]any{
					"root_id":    map[string]any{"type": "string"},
					"command":    map[string]any{"type": "string"},
					"cwd":        map[string]any{"type": "string"},
					"timeout_ms": map[string]any{"type": "integer", "minimum": 1000, "maximum": 1800000},
				},
			},
			"annotations": map[string]any{"readOnlyHint": false, "destructiveHint": true, "idempotentHint": false},
		})
	}

	var tools []map[string]any
	for _, def := range readDefs {
		name, _ := def["name"].(string)
		if mcp.ToolPermitted(allow, deny, "guild-machine", name) {
			tools = append(tools, def)
		}
	}
	for _, def := range writeDefs {
		name, _ := def["name"].(string)
		if mcp.ToolPermitted(allow, deny, "guild-machine-write", name) {
			tools = append(tools, def)
		}
	}
	return tools
}

func (h *ToolHandler) resolveApprovedRoot(ctx context.Context, orgID, userID, rootID string, channelOnly bool) (machineID, folder, isolationMode string, err error) {
	rootID = strings.TrimSpace(rootID)
	if !crypto.IsUUID(rootID) {
		return "", "", "", errors.New("root_id must be a valid approved folder UUID (call machine_list to see available root_id values)")
	}
	err = h.pool.QueryRow(ctx,
		`SELECT r.machine_id, r.folder, COALESCE(r.isolation_mode, 'shared')
		 FROM machine_roots r
		 JOIN machines m ON m.machine_id = r.machine_id AND m.org_id = r.org_id
		 WHERE r.id = $1::uuid AND r.org_id = $2 AND (
		   ($4::boolean = FALSE AND m.owner_kind = 'member' AND m.user_id = $3 AND r.user_id = $3)
		   OR (m.owner_kind = 'org' AND ($4::boolean = FALSE OR m.allow_channels = TRUE) AND (
		       cardinality(m.allowed_teams) = 0 OR EXISTS (
		         SELECT 1 FROM team_members tm
		         JOIN teams t ON t.id = tm.team_id
		         WHERE tm.user_id = $3 AND (t.id::text = ANY(m.allowed_teams) OR lower(t.name) = ANY(SELECT lower(x) FROM unnest(m.allowed_teams) x))
		       )
		   ))
		 )`,
		rootID, orgID, userID, channelOnly,
	).Scan(&machineID, &folder, &isolationMode)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", "", errors.New("approved folder not found for this Member")
	}
	if err != nil {
		return "", "", "", err
	}
	return machineID, folder, isolationMode, nil
}

func (h *ToolHandler) execPolicyAllows(rawArgs json.RawMessage) bool {
	if h.policy == nil {
		return false
	}
	var args struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil || strings.TrimSpace(args.Command) == "" {
		return false
	}
	return h.policy.EvaluateCommand(args.Command).Kind == DecisionAllow
}

// ExecPolicyAllows reports whether a machine_exec call matches a static allow
// rule in the handler's exec policy and may dispatch without an approval receipt.
func (h *ToolHandler) ExecPolicyAllows(name string, rawArgs json.RawMessage) bool {
	return name == "machine_exec" && h.execPolicyAllows(rawArgs)
}

// ExecuteTool runs a root-addressed paired-Machine tool call
// (`machine_list`, `machine_read`, `machine_write`, `machine_edit`, `machine_exec`)
// strictly scoped to the calling Member's own paired Machines and approved roots.
func (h *ToolHandler) ExecuteTool(
	ctx context.Context,
	orgID, userID, chatID, turnID, name, arguments, receipt string,
	allow, deny []string,
) (string, bool) {
	return h.ExecuteToolWithPreApproval(ctx, orgID, userID, chatID, turnID, name, arguments, receipt, false, allow, deny)
}

// ExecuteToolWithPreApproval runs a root-addressed paired-Machine tool call.
// When preApproved is true (set only by the authenticated internal TurnWorkflow
// callback after in-workflow approval settlement via full_access/allow/unattended/judge),
// Postgres dispatch_approvals receipt claiming is skipped while static exec_policy
// deny rules, path validation, and root ownership remain strictly enforced.
func (h *ToolHandler) ExecuteToolWithPreApproval(
	ctx context.Context,
	orgID, userID, chatID, turnID, name, arguments, receipt string,
	preApproved bool,
	allow, deny []string,
) (string, bool) {
	args := json.RawMessage(arguments)
	slug := "guild-machine-write"
	if IsMachineReadTool(name) {
		slug = "guild-machine"
	}
	if !mcp.ToolPermitted(allow, deny, slug, name) {
		return "Tool is disabled by profile policy.", true
	}
	execAllowed := name == "machine_exec" && h.execPolicyAllows(args)
	if slug != "guild-machine" && receipt == "" && !execAllowed && !preApproved {
		return "Missing tool approval receipt.", true
	}

	var rootArg struct {
		RootID string `json:"root_id"`
		Path   string `json:"path"`
	}
	_ = json.Unmarshal(args, &rootArg)

	if name == "machine_list" {
		return h.execMachineList(ctx, orgID, userID, chatID, rootArg.RootID, rootArg.Path)
	}

	machineID, folder, isolationMode, err := h.resolveApprovedRoot(ctx, orgID, userID, rootArg.RootID, h.isChannelOriginatedChat(ctx, orgID, chatID))
	if err != nil {
		return err.Error(), true
	}
	scope := &MachineCallScope{
		OrgID:             orgID,
		UserID:            userID,
		ChatID:            chatID,
		TurnID:            turnID,
		MachineID:         machineID,
		Folder:            folder,
		IsolationMode:     isolationMode,
		ApprovalEventID:   receipt,
		ExecPolicyAllowed: execAllowed,
		PreApproved:       preApproved,
	}
	if slug == "guild-machine" && receipt != "" && !preApproved {
		raw, err := decodeRawArgsMap(args)
		if err != nil {
			return "Invalid Machine tool arguments.", true
		}
		claimed, err := h.claimTurnApproval(ctx, scope, name, raw)
		if err != nil || !claimed {
			return "Machine tool approval is unavailable.", true
		}
	}

	switch name {
	case "machine_read":
		return h.execMachineRead(ctx, scope, args)
	case "machine_write":
		return h.execMachineWrite(ctx, scope, args)
	case "machine_edit":
		return h.execMachineEdit(ctx, scope, args)
	case "machine_exec":
		if h.policy == nil {
			return "Paired Machine shell policy is unavailable.", true
		}
		return h.execMachineExec(ctx, scope, args)
	default:
		return "Unknown paired Machine tool.", true
	}
}

func (h *ToolHandler) execMachineList(ctx context.Context, orgID, userID, chatID, rootID, relPath string) (string, bool) {
	if strings.TrimSpace(rootID) == "" {
		machines, err := h.loadMemberMachinesWithRoots(ctx, orgID, userID, h.isChannelOriginatedChat(ctx, orgID, chatID))
		if err != nil {
			return "Could not list paired Machines.", true
		}
		type rootOut struct {
			RootID string `json:"root_id"`
			Label  string `json:"label"`
			Folder string `json:"folder"`
		}
		type machineOut struct {
			MachineID string    `json:"machine_id"`
			Name      string    `json:"name"`
			Online    bool      `json:"online"`
			Roots     []rootOut `json:"roots"`
		}
		list := make([]machineOut, 0, len(machines))
		for _, m := range machines {
			roots := make([]rootOut, 0, len(m.Roots))
			for _, r := range m.Roots {
				roots = append(roots, rootOut{RootID: r.ID, Label: r.Label, Folder: r.Folder})
			}
			list = append(list, machineOut{
				MachineID: m.MachineID,
				Name:      m.Name,
				Online:    m.Online,
				Roots:     roots,
			})
		}
		return marshalToolJSON(map[string]any{"machines": list}), false
	}

	machineID, folder, isolationMode, err := h.resolveApprovedRoot(ctx, orgID, userID, rootID, h.isChannelOriginatedChat(ctx, orgID, chatID))
	if err != nil {
		return err.Error(), true
	}
	rel := strings.TrimSpace(relPath)
	if rel != "" && rel != "." {
		if err := ValidateMachineRelPath(rel); err != nil {
			return err.Error(), true
		}
	} else {
		rel = "."
	}
	listArgs := map[string]any{"list_dir": rel}
	if isolationMode == "worktree" {
		listArgs["isolation_mode"] = "worktree"
	}
	out, err := h.dispatcher.Dispatch(ctx, ToolDispatchRequest{
		MachineID: machineID,
		OrgID:     orgID,
		ChatID:    chatID,
		Tool:      daemonOpExec,
		Args:      listArgs,
		Workdir:   folder,
		Timeout:   8 * time.Second,
	})
	if err != nil {
		return h.dispatchErrorText(err), true
	}
	if out.IsError {
		return extractMachineError(out, "The paired Machine could not list this directory."), true
	}
	return out.Content, false
}

func (h *ToolHandler) execMachineRead(ctx context.Context, scope *MachineCallScope, rawArgs json.RawMessage) (string, bool) {
	var args struct {
		Path       string `json:"path"`
		Encoding   string `json:"encoding"`
		Offset     *int   `json:"offset"`
		Limit      *int   `json:"limit"`
		ByteOffset *int   `json:"byte_offset"`
		ByteLimit  *int   `json:"byte_limit"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "Invalid machine_read arguments.", true
	}
	if err := ValidateMachineRelPath(args.Path); err != nil {
		return err.Error(), true
	}
	if args.Encoding != "" && args.Encoding != "utf8" && args.Encoding != "base64" {
		return "encoding must be utf8 or base64", true
	}
	if args.Offset != nil && *args.Offset < 1 {
		return "offset must be >= 1", true
	}
	if args.Limit != nil && *args.Limit < 1 {
		return "limit must be >= 1", true
	}
	if args.ByteOffset != nil && *args.ByteOffset < 0 {
		return "byte_offset must be >= 0", true
	}
	if args.ByteLimit != nil && *args.ByteLimit < 1 {
		return "byte_limit must be >= 1", true
	}

	readArgs := map[string]any{"path": args.Path}
	if scope.IsolationMode == "worktree" {
		readArgs["isolation_mode"] = "worktree"
	}
	out, err := h.dispatcher.Dispatch(ctx, ToolDispatchRequest{
		MachineID: scope.MachineID,
		OrgID:     scope.OrgID,
		ChatID:    scope.ChatID,
		Tool:      daemonOpRead,
		Args:      readArgs,
		Workdir:   scope.Folder,
		Timeout:   8 * time.Second,
	})
	if err != nil {
		return h.dispatchErrorText(err), true
	}
	if out.IsError {
		return extractMachineError(out, "The paired Machine could not read this file."), true
	}
	raw, err := decodeMachineReadBytes(out.Content)
	if err != nil {
		return err.Error(), true
	}
	if len(raw) > maxMachineReadBytes {
		return "File exceeds maximum read size (2 MiB).", true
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
		return marshalToolJSON(map[string]any{
			"path":        args.Path,
			"encoding":    "base64",
			"total_bytes": len(raw),
			"byte_offset": start,
			"size_bytes":  len(slice),
			"data_b64":    base64.StdEncoding.EncodeToString(slice),
		}), false
	}
	if isBinary {
		return `File is binary; request encoding="base64" to read exact bytes.`, true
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
	return text, false
}

func (h *ToolHandler) execMachineWrite(ctx context.Context, scope *MachineCallScope, rawArgs json.RawMessage) (string, bool) {
	origArgs, err := decodeRawArgsMap(rawArgs)
	if err != nil {
		return "Invalid machine_write arguments.", true
	}
	var args struct {
		Path     string  `json:"path"`
		Content  *string `json:"content"`
		DataB64  *string `json:"data_b64"`
		Encoding string  `json:"encoding"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "Invalid machine_write arguments.", true
	}
	if err := ValidateMachineRelPath(args.Path); err != nil {
		return err.Error(), true
	}
	if args.Content == nil && args.DataB64 == nil {
		return "machine_write requires content or data_b64", true
	}
	if args.Content != nil && args.DataB64 != nil {
		return "machine_write accepts either content or data_b64, not both", true
	}

	var rawBytes []byte
	dispatchArgs := map[string]any{"path": args.Path}
	if args.DataB64 != nil {
		decoded, err := base64.StdEncoding.DecodeString(*args.DataB64)
		if err != nil {
			return "data_b64 must be valid base64", true
		}
		if len(decoded) > maxMachineWriteBytes {
			return "Write exceeds maximum size (2 MiB).", true
		}
		rawBytes = decoded
		b64 := base64.StdEncoding.EncodeToString(rawBytes)
		dispatchArgs["data_b64"] = b64
		dispatchArgs["content_base64"] = b64
		dispatchArgs["encoding"] = "base64"
	} else {
		if len(*args.Content) > maxMachineWriteBytes {
			return "Write exceeds maximum size (2 MiB).", true
		}
		rawBytes = []byte(*args.Content)
		b64 := base64.StdEncoding.EncodeToString(rawBytes)
		dispatchArgs["content"] = *args.Content
		dispatchArgs["data_b64"] = b64
		dispatchArgs["content_base64"] = b64
	}

	if !scope.PreApproved {
		claimed, err := h.claimTurnApproval(ctx, scope, "machine_write", origArgs)
		if err != nil {
			return "Failed to verify approval for machine_write.", true
		}
		if !claimed {
			return "approval_required: machine_write requires an unused approval for this exact approved folder and arguments.", true
		}
	}

	if scope.IsolationMode == "worktree" {
		dispatchArgs["isolation_mode"] = "worktree"
	}
	out, err := h.dispatcher.Dispatch(ctx, ToolDispatchRequest{
		MachineID: scope.MachineID,
		OrgID:     scope.OrgID,
		ChatID:    scope.ChatID,
		Tool:      daemonOpWrite,
		Args:      dispatchArgs,
		Workdir:   scope.Folder,
		Timeout:   10 * time.Second,
	})
	if err != nil {
		return h.dispatchErrorText(err), true
	}
	if out.IsError {
		return extractMachineError(out, "The paired Machine could not write this file."), true
	}
	return marshalToolJSON(map[string]any{
		"ok":         true,
		"path":       args.Path,
		"size_bytes": len(rawBytes),
	}), false
}

func (h *ToolHandler) execMachineEdit(ctx context.Context, scope *MachineCallScope, rawArgs json.RawMessage) (string, bool) {
	origArgs, err := decodeRawArgsMap(rawArgs)
	if err != nil {
		return "Invalid machine_edit arguments.", true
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
		return "Invalid machine_edit arguments.", true
	}
	if err := ValidateMachineRelPath(args.Path); err != nil {
		return err.Error(), true
	}
	if args.NewText == nil {
		return "machine_edit requires new_text", true
	}
	byText := args.OldText != nil
	byRange := args.StartLine != nil || args.EndLine != nil
	if !byText && !byRange {
		return "machine_edit requires old_text or start_line/end_line", true
	}
	if byText && byRange {
		return "machine_edit accepts either old_text or start_line/end_line, not both", true
	}
	if byText && *args.OldText == "" {
		return "old_text must not be empty", true
	}
	if byRange {
		if args.StartLine == nil || args.EndLine == nil || *args.StartLine < 1 || *args.EndLine < *args.StartLine {
			return "start_line and end_line must satisfy 1 <= start_line <= end_line", true
		}
	}

	if !scope.PreApproved {
		claimed, err := h.claimTurnApproval(ctx, scope, "machine_edit", origArgs)
		if err != nil {
			return "Failed to verify approval for machine_edit.", true
		}
		if !claimed {
			return "approval_required: machine_edit requires an unused approval for this exact approved folder and arguments.", true
		}
	}

	editReadArgs := map[string]any{"path": args.Path}
	if scope.IsolationMode == "worktree" {
		editReadArgs["isolation_mode"] = "worktree"
	}
	readOut, err := h.dispatcher.Dispatch(ctx, ToolDispatchRequest{
		MachineID: scope.MachineID,
		OrgID:     scope.OrgID,
		ChatID:    scope.ChatID,
		Tool:      daemonOpRead,
		Args:      editReadArgs,
		Workdir:   scope.Folder,
		Timeout:   8 * time.Second,
	})
	if err != nil {
		return h.dispatchErrorText(err), true
	}
	if readOut.IsError {
		return extractMachineError(readOut, "The paired Machine could not read the file to edit."), true
	}
	raw, err := decodeMachineReadBytes(readOut.Content)
	if err != nil || bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
		return "Target file is not valid UTF-8 text and cannot be edited with machine_edit.", true
	}

	original := string(raw)
	var updated string
	var replacements int
	if byText {
		count := strings.Count(original, *args.OldText)
		if count == 0 {
			return "old_text was not found in the file.", true
		}
		if count > 1 && !args.ReplaceAll {
			return fmt.Sprintf("old_text matched %d times; specify more context or set replace_all=true.", count), true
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
			return fmt.Sprintf("end_line %d exceeds file line count %d", *args.EndLine, len(lines)), true
		}
		replacementLines := strings.Split(*args.NewText, "\n")
		outLines := make([]string, 0, len(lines)-(*args.EndLine-*args.StartLine+1)+len(replacementLines))
		outLines = append(outLines, lines[:*args.StartLine-1]...)
		outLines = append(outLines, replacementLines...)
		outLines = append(outLines, lines[*args.EndLine:]...)
		updated = strings.Join(outLines, "\n")
		replacements = 1
	}

	if len(updated) > maxMachineWriteBytes {
		return "Edited file exceeds maximum size (2 MiB).", true
	}

	updatedB64 := base64.StdEncoding.EncodeToString([]byte(updated))
	editWriteArgs := map[string]any{
		"path":           args.Path,
		"content":        updated,
		"data_b64":       updatedB64,
		"content_base64": updatedB64,
	}
	if scope.IsolationMode == "worktree" {
		editWriteArgs["isolation_mode"] = "worktree"
	}
	writeOut, err := h.dispatcher.Dispatch(ctx, ToolDispatchRequest{
		MachineID: scope.MachineID,
		OrgID:     scope.OrgID,
		ChatID:    scope.ChatID,
		Tool:      daemonOpWrite,
		Args:      editWriteArgs,
		Workdir:   scope.Folder,
		Timeout:   10 * time.Second,
	})
	if err != nil {
		return h.dispatchErrorText(err), true
	}
	if writeOut.IsError {
		return extractMachineError(writeOut, "The paired Machine could not save the edited file."), true
	}
	return marshalToolJSON(map[string]any{
		"ok":           true,
		"path":         args.Path,
		"replacements": replacements,
		"size_bytes":   len(updated),
	}), false
}

func (h *ToolHandler) execMachineExec(ctx context.Context, scope *MachineCallScope, rawArgs json.RawMessage) (string, bool) {
	origArgs, err := decodeRawArgsMap(rawArgs)
	if err != nil {
		return "Invalid machine_exec arguments.", true
	}
	var args struct {
		Command   string `json:"command"`
		Cwd       string `json:"cwd"`
		TimeoutMs int    `json:"timeout_ms"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "Invalid machine_exec arguments.", true
	}
	if strings.TrimSpace(args.Command) == "" || strings.ContainsRune(args.Command, 0) {
		return "Expected a non-empty command without NUL bytes.", true
	}
	cwd := strings.TrimSpace(args.Cwd)
	if cwd != "" {
		if err := ValidateMachineRelPath(cwd); err != nil {
			return "Invalid cwd: " + err.Error(), true
		}
		cwd = path.Clean(strings.ReplaceAll(cwd, `\`, "/"))
	}
	timeoutMs := args.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = 120_000
	}
	if timeoutMs < 1_000 {
		timeoutMs = 1_000
	}
	if timeoutMs > 1_800_000 {
		timeoutMs = 1_800_000
	}

	policyAllowed := false
	if h.policy != nil {
		decision := h.policy.EvaluateCommand(args.Command)
		switch decision.Kind {
		case DecisionDeny:
			return "exec_policy_denied: " + decision.Reason, true
		case DecisionAllow:
			policyAllowed = true
		}
	}

	if !scope.PreApproved && !(scope.ExecPolicyAllowed && policyAllowed && scope.ApprovalEventID == "") {
		claimed, err := h.claimTurnApproval(ctx, scope, "machine_exec", origArgs)
		if err != nil {
			return "Failed to verify approval for machine_exec.", true
		}
		if !claimed {
			return "approval_required: machine_exec requires an unused approval for this exact approved folder and command.", true
		}
	}

	execArgs := map[string]any{
		"cwd":        cwd,
		"command":    args.Command,
		"timeout_ms": timeoutMs,
	}
	if scope.IsolationMode == "worktree" {
		execArgs["isolation_mode"] = "worktree"
	}
	out, err := h.dispatcher.Dispatch(ctx, ToolDispatchRequest{
		MachineID: scope.MachineID,
		OrgID:     scope.OrgID,
		ChatID:    scope.ChatID,
		Tool:      daemonOpExec,
		Args:      execArgs,
		Workdir:   scope.Folder,
		Timeout:   time.Duration(timeoutMs+2000) * time.Millisecond,
	})
	if err != nil {
		return h.dispatchErrorText(err), true
	}
	if out.IsError {
		msg := strings.TrimSpace(out.Error)
		content := strings.TrimSpace(out.Content)
		if msg != "" && content != "" && !strings.Contains(msg, content) {
			msg = msg + "\n" + content
		} else if msg == "" {
			msg = content
		}
		if msg == "" {
			msg = "The paired Machine could not execute this command."
		}
		return truncateExecOutputHeadTail(msg, MaxExecOutputBytes), true
	}
	return truncateExecOutputHeadTail(out.Content, MaxExecOutputBytes), false
}

// truncateExecOutputHeadTail bounds command output using UTF-8-safe head+tail
// retention with an explicit omission marker so trailing errors/stack traces are preserved.
func truncateExecOutputHeadTail(s string, maxBytes int) string {
	if len(s) <= maxBytes || maxBytes <= 0 {
		return s
	}
	headBudget := maxBytes / 3
	tailBudget := maxBytes - headBudget
	head := s[:headBudget]
	for len(head) > 0 && !utf8.ValidString(head) {
		head = head[:len(head)-1]
	}
	tailStart := len(s) - tailBudget
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	tail := s[tailStart:]
	omitted := len(s) - len(head) - len(tail)
	if omitted <= 0 {
		return s
	}
	return fmt.Sprintf("%s\n\n... [%d bytes of command output omitted; showing head and tail] ...\n\n%s", head, omitted, tail)
}

func (h *ToolHandler) claimTurnApproval(ctx context.Context, scope *MachineCallScope, tool string, canonicalArgs any) (bool, error) {
	_, hash, err := ArgsHash(canonicalArgs)
	if err != nil {
		return false, err
	}
	return h.approvals.ClaimTurnApproval(ctx, scope, tool, hash)
}

func (h *ToolHandler) dispatchErrorText(err error) string {
	if errors.Is(err, ErrMachineOffline) {
		return "machine_offline: paired Machine is offline"
	}
	if errors.Is(err, ErrMachineTimeout) {
		return "machine_timeout: paired Machine did not respond in time"
	}
	return "The paired Machine could not complete this request."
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

func decodeMachineReadBytes(content string) ([]byte, error) {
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

func marshalToolJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
