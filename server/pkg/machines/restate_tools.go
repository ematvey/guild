package machines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/mcp"
)

// IsDynamicMachineTool reports whether name is a root-addressed paired-Machine tool.
func IsDynamicMachineTool(name string) bool {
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
	case "project_status", "project_read", "machine_list", "machine_read":
		return true
	default:
		return false
	}
}

// RestateProject resolves the immutable binding recorded at turn admission.
func (h *MCPHandler) RestateProject(ctx context.Context, org, user, chat, turn string) (*ActiveProjectBinding, error) {
	b := ActiveProjectBinding{OrgID: org, UserID: user, ChatID: chat, TaskID: turn, WriteBound: true}
	err := h.pool.QueryRow(ctx, `SELECT p.id::text, p.machine_id, p.folder
	  FROM turn_commands tc
	  JOIN chats c ON c.id=tc.chat_id AND c.org_id=tc.org_id AND c.user_id=tc.user_id
	  JOIN projects p ON p.org_id=c.org_id AND p.user_id=c.user_id
	    AND p.machine_id <> '' AND p.folder <> ''
	    AND tc.payload->'machine_binding'=jsonb_build_object('project_id',p.id::text,'machine_id',p.machine_id,'folder_path',p.folder)
	  JOIN machines m ON m.machine_id=p.machine_id AND m.org_id=p.org_id AND m.user_id=p.user_id
	  WHERE tc.id=$4 AND c.id=$3 AND c.org_id=$1 AND c.user_id=$2 AND tc.status='running'
	    AND c.deleted_at IS NULL AND c.archived_at IS NULL AND p.archived_at IS NULL`,
		org, user, chat, turn).Scan(&b.ProjectID, &b.MachineID, &b.Folder)
	return &b, err
}

// HasDynamicRoots reports whether (orgID, userID) has at least one approved local
// root folder on an owned paired Machine.
func (h *MCPHandler) HasDynamicRoots(ctx context.Context, orgID, userID string) bool {
	if h == nil || h.pool == nil || orgID == "" || userID == "" {
		return false
	}
	var exists bool
	if err := h.pool.QueryRow(ctx,
		`SELECT EXISTS (
		   SELECT 1 FROM machine_roots r
		   JOIN machines m ON m.machine_id = r.machine_id AND m.org_id = r.org_id AND m.user_id = r.user_id
		   WHERE r.org_id = $1 AND r.user_id = $2
		 )`,
		orgID, userID,
	).Scan(&exists); err != nil {
		return false
	}
	return exists
}

type dynamicMachinePromptRow struct {
	MachineID string
	Name      string
	Online    bool
	Roots     []MachineRoot
}

func (h *MCPHandler) loadMemberMachinesWithRoots(ctx context.Context, orgID, userID string) ([]dynamicMachinePromptRow, error) {
	if h == nil || h.pool == nil {
		return nil, nil
	}
	rows, err := h.pool.Query(ctx,
		`SELECT m.machine_id, COALESCE(NULLIF(trim(m.label), ''), m.machine_id),
		        r.id::text, r.label, r.folder, r.created_at
		 FROM machine_roots r
		 JOIN machines m ON m.machine_id = r.machine_id AND m.org_id = r.org_id AND m.user_id = r.user_id
		 WHERE r.org_id = $1 AND r.user_id = $2
		 ORDER BY lower(COALESCE(NULLIF(trim(m.label), ''), m.machine_id)) ASC, lower(r.label) ASC, r.created_at ASC`,
		orgID, userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	idxByID := make(map[string]int)
	out := make([]dynamicMachinePromptRow, 0)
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
			out = append(out, dynamicMachinePromptRow{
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
func (h *MCPHandler) BuildMachinesPromptSection(ctx context.Context, orgID, userID string) string {
	machines, err := h.loadMemberMachinesWithRoots(ctx, orgID, userID)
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

func (h *MCPHandler) RestateToolDefinitions(allow, deny []string) []map[string]any {
	var tools []map[string]any
	for _, write := range []bool{false, true} {
		for _, def := range h.filterToolDefinitions(write, allow, deny) {
			name, _ := def["name"].(string)
			if name == "project_exec" && h.policy == nil {
				continue
			}
			tools = append(tools, def)
		}
	}
	return tools
}

// RestateDynamicToolDefinitions returns root-addressed paired-Machine tools
// (`machine_list`, `machine_read`, `machine_write`, `machine_edit`, `machine_exec`)
// filtered by Profile allow/deny rules.
func (h *MCPHandler) RestateDynamicToolDefinitions(allow, deny []string) []map[string]any {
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
					"timeout_ms": map[string]any{"type": "integer", "minimum": 1000, "maximum": 30000},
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

func (h *MCPHandler) resolveDynamicRoot(ctx context.Context, orgID, userID, rootID string) (machineID, folder string, err error) {
	rootID = strings.TrimSpace(rootID)
	if !crypto.IsUUID(rootID) {
		return "", "", errors.New("root_id must be a valid approved folder UUID (call machine_list to see available root_id values)")
	}
	err = h.pool.QueryRow(ctx,
		`SELECT r.machine_id, r.folder
		 FROM machine_roots r
		 JOIN machines m ON m.machine_id = r.machine_id AND m.org_id = r.org_id AND m.user_id = r.user_id
		 WHERE r.id = $1::uuid AND r.org_id = $2 AND r.user_id = $3`,
		rootID, orgID, userID,
	).Scan(&machineID, &folder)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", errors.New("approved folder not found for this Member")
	}
	if err != nil {
		return "", "", err
	}
	return machineID, folder, nil
}

func (h *MCPHandler) execPolicyAllows(rawArgs json.RawMessage) bool {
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

// ExecuteDynamicRestateTool runs a root-addressed paired-Machine tool call
// (`machine_list`, `machine_read`, `machine_write`, `machine_edit`, `machine_exec`)
// strictly scoped to the calling Member's own paired Machines and approved roots.
func (h *MCPHandler) ExecuteDynamicRestateTool(
	ctx context.Context,
	orgID, userID, chatID, turnID, name, arguments, receipt string,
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
	if slug != "guild-machine" && receipt == "" && !execAllowed {
		return "Missing tool approval receipt.", true
	}

	var rootArg struct {
		RootID string `json:"root_id"`
		Path   string `json:"path"`
	}
	_ = json.Unmarshal(args, &rootArg)

	if name == "machine_list" {
		if strings.TrimSpace(rootArg.RootID) == "" {
			machines, err := h.loadMemberMachinesWithRoots(ctx, orgID, userID)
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
			res := mcpJSON(map[string]any{"machines": list}, false)
			return res.Content[0].Text, res.IsError
		}
		machineID, folder, err := h.resolveDynamicRoot(ctx, orgID, userID, rootArg.RootID)
		if err != nil {
			return err.Error(), true
		}
		rel := strings.TrimSpace(rootArg.Path)
		if rel != "" && rel != "." {
			if err := ValidateProjectRelPath(rel); err != nil {
				return err.Error(), true
			}
		} else {
			rel = "."
		}
		out, err := h.dispatcher.Dispatch(ctx, ToolDispatchRequest{
			MachineID: machineID,
			OrgID:     orgID,
			ChatID:    chatID,
			Tool:      "project_exec",
			Args:      map[string]any{"list_dir": rel},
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

	machineID, folder, err := h.resolveDynamicRoot(ctx, orgID, userID, rootArg.RootID)
	if err != nil {
		return err.Error(), true
	}
	b := ActiveProjectBinding{
		OrgID:             orgID,
		UserID:            userID,
		ChatID:            chatID,
		TaskID:            turnID,
		MachineID:         machineID,
		Folder:            folder,
		WriteBound:        true,
		DynamicRoot:       true,
		toolName:          name,
		approvalEventID:   receipt,
		execPolicyAllowed: execAllowed,
	}
	if slug == "guild-machine" && receipt != "" {
		raw, err := decodeRawArgsMap(args)
		if err != nil {
			return "Invalid Machine tool arguments.", true
		}
		claimed, err := h.claimWriteApproval(ctx, &b, name, raw)
		if err != nil || !claimed {
			return "Machine tool approval is unavailable.", true
		}
	}

	var result mcpToolResult
	switch name {
	case "machine_read":
		result = h.execProjectRead(ctx, &b, args)
	case "machine_write":
		result = h.execProjectWrite(ctx, &b, args)
	case "machine_edit":
		result = h.execProjectEdit(ctx, &b, args)
	case "machine_exec":
		if h.policy == nil {
			return "Paired Machine shell policy is unavailable.", true
		}
		result = h.execProjectExec(ctx, &b, args)
	default:
		return "Unknown paired Machine tool.", true
	}
	return result.Content[0].Text, result.IsError
}

func (h *MCPHandler) ExecuteRestateTool(ctx context.Context, binding *ActiveProjectBinding, name, arguments, receipt string, allow, deny []string) (string, bool) {
	b := *binding
	b.approvalEventID = receipt
	args := json.RawMessage(arguments)
	slug := "guild-machine-write"
	if name == "project_status" || name == "project_read" {
		slug = "guild-machine"
	}
	if !mcp.ToolPermitted(allow, deny, slug, name) {
		return "Tool is disabled by profile policy.", true
	}
	execAllowed := name == "project_exec" && h.execPolicyAllows(args)
	b.execPolicyAllowed = execAllowed
	if slug != "guild-machine" {
		if receipt == "" && !execAllowed {
			return "Missing tool approval receipt.", true
		}
	} else if receipt != "" {
		raw, err := decodeRawArgsMap(args)
		if err != nil {
			return "Invalid Project tool arguments.", true
		}
		claimed, err := h.claimWriteApproval(ctx, &b, name, raw)
		if err != nil || !claimed {
			return "Project tool approval is unavailable.", true
		}
	}
	var result mcpToolResult
	switch name {
	case "project_status":
		result = h.execProjectStatus(ctx, &b)
	case "project_read":
		result = h.execProjectRead(ctx, &b, args)
	case "project_write":
		result = h.execProjectWrite(ctx, &b, args)
	case "project_edit":
		result = h.execProjectEdit(ctx, &b, args)
	case "project_exec":
		if h.policy == nil {
			return "Paired Machine shell policy is unavailable.", true
		}
		result = h.execProjectExec(ctx, &b, args)
	default:
		return "Unknown paired Machine tool.", true
	}
	return result.Content[0].Text, result.IsError
}
