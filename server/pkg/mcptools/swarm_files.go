package mcptools

import (
	"context"

	"guild.dev/server/pkg/gitmemory"
)

func swarmFilesDefinition() toolDefinition {
	return toolDefinition{Name: "swarm_memory", Description: "Active swarm only. List or read shared swarm memory text files, optionally at an exact Git revision. Publish a new path with content. To update, pass the blob returned by read as base. On conflict re-read and reconcile. Share the path and revision with peers. Private profile memory is separate.", InputSchema: map[string]any{
		"type": "object", "required": []string{"action"}, "additionalProperties": false, "properties": map[string]any{
			"action": map[string]any{"type": "string", "enum": []string{"list", "read", "publish"}},
			"path":   map[string]string{"type": "string"}, "content": map[string]string{"type": "string"},
			"revision": map[string]string{"type": "string"}, "base": map[string]string{"type": "string"},
		}}}
}
func (h *Handler) callSwarmFiles(ctx context.Context, a *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.SwarmWorkspace == nil {
		return toolError("shared files are unavailable")
	}
	req := gitmemory.Request{Action: strArg(args, "action"), Path: strArg(args, "path"), Revision: strArg(args, "revision"), Base: strArg(args, "base")}
	if content, ok := args["content"].(string); ok {
		req.Content = &content
	}
	result, err := h.deps.SwarmWorkspace.Apply(ctx, a.OrgID, a.UserID, a.ChatID, a.ProfileID, req)
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(result)
}

func swarmChannelDefinition() toolDefinition {
	props := map[string]any{"action": map[string]any{"type": "string", "enum": []string{"list", "post", "read", "unread", "subscribe", "unsubscribe", "search"}}}
	for _, k := range []string{"channel", "body", "query"} {
		props[k] = map[string]string{"type": "string"}
	}
	return toolDefinition{Name: "swarm_channel", Description: "Flat shared channels within this swarm. List channels and unread counts. Post body to a channel (creates it) without waking anyone. Read all or unread posts by channel, or search by query without marking read. Subscribe to see unread counts on future turns. For urgent requests address peers in the main conversation.", InputSchema: map[string]any{"type": "object", "required": []string{"action"}, "properties": props}}
}

func (h *Handler) callSwarmChannel(ctx context.Context, a *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.SwarmWorkspace == nil {
		return toolError("shared channels unavailable")
	}
	channelName := strArg(args, "channel")
	if channelName == "" {
		channelName = strArg(args, "topic")
	}
	res, err := h.deps.SwarmWorkspace.Channel(ctx, a.OrgID, a.UserID, a.ChatID, a.ProfileID, strArg(args, "action"), channelName, strArg(args, "body"), strArg(args, "query"))
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(res)
}
