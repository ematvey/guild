package mcptools

import (
	"context"

	"guild.dev/server/pkg/gitmemory"
)

func swarmFilesDefinition() toolDefinition {
	return toolDefinition{Name: "swarm_files", Description: "Active swarm only. List or read shared text files, optionally at an exact Git revision. Publish a new path with content. To update, pass the blob returned by read as base. On conflict re-read and reconcile. Share the path and revision with peers. Private profile memory is separate.", InputSchema: map[string]any{
		"type": "object", "required": []string{"action"}, "additionalProperties": false, "properties": map[string]any{
			"action": map[string]any{"type": "string", "enum": []string{"list", "read", "publish"}},
			"path":   map[string]string{"type": "string"}, "content": map[string]string{"type": "string"},
			"revision": map[string]string{"type": "string"}, "base": map[string]string{"type": "string"},
		}}}
}
func (h *Handler) callSwarmFiles(ctx context.Context, a *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.SwarmFiles == nil {
		return toolError("shared files are unavailable")
	}
	req := gitmemory.Request{Action: strArg(args, "action"), Path: strArg(args, "path"), Revision: strArg(args, "revision"), Base: strArg(args, "base")}
	if content, ok := args["content"].(string); ok {
		req.Content = &content
	}
	result, err := h.deps.SwarmFiles.Apply(ctx, a.OrgID, a.UserID, a.ChatID, a.ProfileID, req)
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(result)
}
