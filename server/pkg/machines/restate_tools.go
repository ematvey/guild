package machines

import (
	"context"
	"encoding/json"

	"guild.dev/server/pkg/mcp"
)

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

func (h *MCPHandler) RestateToolDefinitions(allow, deny []string) []map[string]any {
	var tools []map[string]any
	for _, write := range []bool{false, true} {
		for _, def := range h.filterToolDefinitions(write, allow, deny) {
			name, _ := def["name"].(string)
			if name == "project_exec" && (!h.allowShellTools || h.policy == nil) {
				continue
			}
			tools = append(tools, def)
		}
	}
	return tools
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
	if slug != "guild-machine" {
		if receipt == "" {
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
