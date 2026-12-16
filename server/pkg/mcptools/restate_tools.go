package mcptools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/mcp"
)

func (h *Handler) RestateToolDefinitions(actor *ActorIdentity) []agentloop.ToolDef {
	var tools []agentloop.ToolDef
	for _, def := range h.toolDefinitions(!actor.DisableHistoryTools, !actor.DisableAppTools, actor.ToolAllowlist, actor.ToolDenylist) {
		if strings.HasSuffix(def.Name, "_routine") || def.Name == "list_routines" {
			continue
		}
		schema, _ := json.Marshal(def.InputSchema)
		tools = append(tools, agentloop.ToolDef{Name: def.Name, Description: def.Description, InputSchema: schema})
	}
	return tools
}

func (h *Handler) ExecuteRestateTool(ctx context.Context, actor *ActorIdentity, call agentloop.ToolCall) agentloop.ToolResult {
	if (actor.DisableHistoryTools && isHistoryTool(call.Name)) ||
		(actor.DisableAppTools && isAppTool(call.Name)) ||
		strings.HasSuffix(call.Name, "_routine") || call.Name == "list_routines" ||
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

func (h *Handler) RestateToolRequiresApproval(ctx context.Context, actor *ActorIdentity, call agentloop.ToolCall) (bool, error) {
	if h.deps.Apps == nil || actor.DisableAppTools || call.Name != "app_call_function" ||
		!mcp.ToolPermitted(actor.ToolAllowlist, actor.ToolDenylist, "guild-tools", call.Name) {
		return false, errors.New("App function is unavailable")
	}
	var args struct {
		AppID    string `json:"app_id"`
		Function string `json:"function"`
	}
	if json.Unmarshal([]byte(call.Arguments), &args) != nil || args.AppID == "" || args.Function == "" {
		return false, errors.New("app_id and function are required")
	}
	info, err := h.deps.Apps.InspectActorFunctionApproval(ctx, appViewer(actor), args.AppID, args.Function)
	return !info.ReadOnlyAutoAllow || info.AlwaysAsk, err
}
