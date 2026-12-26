package mcptools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/mcp"
)

func (h *Handler) RestateToolDefinitions(actor *ActorIdentity) []agentloop.ToolDef {
	var tools []agentloop.ToolDef
	for _, def := range h.toolDefinitions(!actor.DisableHistoryTools, !actor.DisableAppTools, !actor.DisableSpaceTools, actor) {
		schema, _ := json.Marshal(def.InputSchema)
		tools = append(tools, agentloop.ToolDef{Name: def.Name, Description: def.Description, InputSchema: schema})
	}
	return tools
}

func (h *Handler) ExecuteRestateTool(ctx context.Context, actor *ActorIdentity, call agentloop.ToolCall) agentloop.ToolResult {
	if (actor.DisableHistoryTools && isHistoryTool(call.Name)) ||
		(actor.DisableAppTools && isAppTool(call.Name)) ||
		(actor.DisableSpaceTools && isSpaceTool(call.Name)) ||
		!mcp.ToolPermitted(actor.ToolAllowlist, actor.ToolDenylist, "guild-tools", call.Name) {
		return agentloop.ToolResult{IsError: true, Content: "Tool is disabled by profile policy."}
	}
	var args map[string]any
	if json.Unmarshal([]byte(call.Arguments), &args) != nil {
		return agentloop.ToolResult{IsError: true, Content: "Invalid tool arguments."}
	}
	result, rpcErr := h.dispatchTool(ctx, actor, call.Name, args)
	if rpcErr != nil {
		return agentloop.ToolResult{IsError: true, Content: rpcErr.Message}
	}
	blocks, _ := result["content"].([]map[string]string)
	var texts []string
	for _, block := range blocks {
		texts = append(texts, block["text"])
	}
	isError, _ := result["isError"].(bool)
	return agentloop.ToolResult{Content: strings.Join(texts, "\n"), IsError: isError}
}

func (h *Handler) RestateToolRequiresApproval(ctx context.Context, actor *ActorIdentity, call agentloop.ToolCall) (bool, bool, error) {
	if !mcp.ToolPermitted(actor.ToolAllowlist, actor.ToolDenylist, "guild-tools", call.Name) {
		return false, false, errors.New("tool is disabled by profile policy")
	}
	switch call.Name {
	case "space_create", "project_link_space", "project_link_local_folder":
		if actor.DisableSpaceTools {
			return false, false, errors.New("space tools are unavailable")
		}
		return true, true, nil
	case "app_call_function":
		if h.deps.Apps == nil || actor.DisableAppTools {
			return false, false, errors.New("App function is unavailable")
		}
		var args struct {
			AppID    string `json:"app_id"`
			Function string `json:"function"`
		}
		if json.Unmarshal([]byte(call.Arguments), &args) != nil || args.AppID == "" || args.Function == "" {
			return false, false, errors.New("app_id and function are required")
		}
		info, err := h.deps.Apps.InspectActorFunctionApproval(ctx, appViewer(actor), args.AppID, args.Function)
		if err != nil {
			return false, false, err
		}
		return !info.ReadOnlyAutoAllow || info.AlwaysAsk, info.AlwaysAsk, nil
	default:
		return false, false, errors.New("tool does not require dynamic approval inspection")
	}
}

// RestateToolApprovalSummary resolves a server-verified plain-English action
// summary for human approval cards (using authoritative Space and Project names
// from PostgreSQL rather than trusting agent prose).
func (h *Handler) RestateToolApprovalSummary(ctx context.Context, actor *ActorIdentity, call agentloop.ToolCall) string {
	var args map[string]any
	_ = json.Unmarshal([]byte(call.Arguments), &args)
	resolveProjectName := func(pid string) string {
		if h.deps.Projects == nil || !crypto.IsUUID(pid) {
			return ""
		}
		isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
		if p, err := h.deps.Projects.GetForCaller(ctx, actor.OrgID, pid, actor.UserID, isAdmin); err == nil && p != nil {
			return strings.TrimSpace(p.Name)
		}
		return ""
	}
	switch call.Name {
	case "space_create":
		name := strings.TrimSpace(strArg(args, "name"))
		linkToProject := true
		if raw, ok := args["link_to_project"].(bool); ok {
			linkToProject = raw
		}
		projName := ""
		if linkToProject && crypto.IsUUID(strings.TrimSpace(actor.ProjectID)) {
			projName = resolveProjectName(strings.TrimSpace(actor.ProjectID))
		}
		switch {
		case name != "" && projName != "":
			return fmt.Sprintf("Create new space %q and link it to project %q.", name, projName)
		case name != "":
			return fmt.Sprintf("Create new space %q.", name)
		case projName != "":
			return fmt.Sprintf("Create a new space and link it to project %q.", projName)
		default:
			return "Create a new space."
		}
	case "project_link_space":
		spaceID := strings.TrimSpace(strArg(args, "space_id"))
		spaceName := ""
		if h.deps.Spaces != nil && crypto.IsUUID(spaceID) {
			if sp, err := h.deps.Spaces.GetSummary(ctx, spaceViewer(actor), spaceID); err == nil && sp != nil {
				spaceName = strings.TrimSpace(sp.Name)
			}
		}
		pid := strings.TrimSpace(strArg(args, "project_id"))
		if pid == "" {
			pid = strings.TrimSpace(actor.ProjectID)
		}
		projName := resolveProjectName(pid)
		switch {
		case spaceName != "" && projName != "":
			return fmt.Sprintf("Link space %q to project %q.", spaceName, projName)
		case spaceName != "":
			return fmt.Sprintf("Link space %q to this project.", spaceName)
		case projName != "":
			return fmt.Sprintf("Link a space to project %q.", projName)
		default:
			return "Link an existing space to this project."
		}
	case "project_link_local_folder":
		rootID := strings.TrimSpace(strArg(args, "root_id"))
		folderDesc := ""
		if h.deps.Projects != nil && crypto.IsUUID(rootID) {
			if label, folder, ok, err := h.deps.Projects.LookupOwnedLocalFolder(ctx, actor.OrgID, actor.UserID, rootID); err == nil && ok {
				switch {
				case label != "" && folder != "":
					folderDesc = fmt.Sprintf("%q (%s)", label, folder)
				case label != "":
					folderDesc = fmt.Sprintf("%q", label)
				case folder != "":
					folderDesc = folder
				}
			}
		}
		pid := strings.TrimSpace(strArg(args, "project_id"))
		if pid == "" {
			pid = strings.TrimSpace(actor.ProjectID)
		}
		projName := resolveProjectName(pid)
		switch {
		case folderDesc != "" && projName != "":
			return fmt.Sprintf("Link local folder %s to project %q.", folderDesc, projName)
		case folderDesc != "":
			return fmt.Sprintf("Link local folder %s to this project.", folderDesc)
		case projName != "":
			return fmt.Sprintf("Link a local folder on your paired Machine to project %q.", projName)
		default:
			return "Link a local folder on your paired Machine to this project."
		}
	}
	return ""
}
