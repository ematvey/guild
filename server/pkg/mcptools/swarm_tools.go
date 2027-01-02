package mcptools

import (
	"context"
	"strings"

	"guild.dev/server/pkg/channels"
)

// SwarmRuntimeStore is the narrow instance-bound swarm MCP boundary
// implemented by channels.Store.
type SwarmRuntimeStore interface {
	PostAgentSwarmMessage(ctx context.Context, orgID, userID string, isAdmin bool, chatID, profileID string, in channels.SwarmPostInput) (string, channels.SwarmPost, error)
	ReadSwarmPosts(ctx context.Context, orgID, userID, chatID, profileID string, includeDMs bool, beforeID int64, limit int) ([]channels.SwarmPost, error)
	GetSwarmRosterForPeer(ctx context.Context, orgID, userID, chatID, profileID string, query channels.SwarmPeerQuery) (*channels.SwarmRosterView, error)
	AddSwarmPeerFromAgent(ctx context.Context, orgID, userID string, isAdmin bool, chatID, profileID string, in channels.AddSwarmPeerInput) (string, channels.SwarmPeer, error)
	IsActiveAssignedTaskSwarmPeer(ctx context.Context, orgID, taskID, chatID, profileID string) bool
}

func (h *Handler) isActiveAssignedTaskSwarmPeer(ctx context.Context, actor *ActorIdentity, taskID string) bool {
	if h.deps.SwarmRuntime == nil || actor == nil || strings.TrimSpace(actor.ChatID) == "" {
		return false
	}
	return h.deps.SwarmRuntime.IsActiveAssignedTaskSwarmPeer(ctx, actor.OrgID, taskID, actor.ChatID, actor.ProfileID)
}

func swarmToolDefinitions() []toolDefinition {
	return []toolDefinition{
		{
			Name:        "swarm_post",
			Description: "Active swarm only. Post to your swarm conversation. Mention peers with @handle in the body (or pass explicit recipients) to wake them, set broadcast=true to wake everyone, or set to_handle for a private DM. All room posts stay visible in shared room history; addressing controls who wakes up.",
			InputSchema: map[string]any{
				"type":                 "object",
				"required":             []string{"body"},
				"additionalProperties": false,
				"properties": map[string]any{
					"body": map[string]any{
						"type":        "string",
						"description": "Concise Markdown message body.",
					},
					"recipients": map[string]any{
						"type":        "array",
						"minItems":    1,
						"items":       map[string]any{"type": "string"},
						"description": "Peer handles to wake and include in context.",
					},
					"broadcast": map[string]any{
						"type":        "boolean",
						"description": "Set true only when every peer needs this message.",
					},
					"to_handle": map[string]any{
						"type":        "string",
						"description": "Peer @handle for a private agent-to-agent DM (quiet on the public conversation; wakes that peer).",
					},
				},
			},
		},
		{
			Name:        "swarm_read",
			Description: "Active swarm only. Read recent messages from your swarm conversation and optionally private peer DMs involving you.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"include_dms": map[string]any{
						"type":        "boolean",
						"description": "When true (default), include private DMs sent to or from you.",
					},
					"before_id": map[string]any{
						"type":        "integer",
						"description": "Optional post ID cursor to read older messages.",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "Maximum messages to return (default 30, max 100).",
					},
				},
			},
		},
		{
			Name:        "swarm_roster",
			Description: "Active swarm only. List active/attention peers (working, paused, failed) plus the most recently active idle peers (default 12), along with total_peers and dormant_count. Pass include_dormant=true to inspect older dormant peers.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"limit": map[string]any{
						"type":        "integer",
						"description": "Maximum recently active idle peers to include alongside active/attention peers (default 12).",
					},
					"include_dormant": map[string]any{
						"type":        "boolean",
						"description": "When true, include all older dormant peers beyond limit.",
					},
				},
			},
		},
		{
			Name:        "swarm_add_peer",
			Description: "Active swarm only. Add another persistent teammate to your current swarm and start them with a brief. Specify profile_slug/profile_id (cloned into this swarm with optional overrides) OR an inline custom peer spec (handle, label, role_summary, system_prompt, model_route, runtime_kind, external_harness, machine_pool, mcp_policy).",
			InputSchema: map[string]any{
				"type":                 "object",
				"required":             []string{"brief"},
				"additionalProperties": false,
				"properties": map[string]any{
					"profile_slug": map[string]any{
						"type":        "string",
						"description": "Slug of the Work Profile to clone (defaults to your own profile if neither profile nor inline spec is supplied).",
					},
					"profile_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID of the Work Profile to clone.",
					},
					"handle": map[string]any{
						"type":        "string",
						"description": "Optional handle for the new peer (auto-numbered if omitted or taken).",
					},
					"label": map[string]any{
						"type":        "string",
						"description": "Optional display name for a custom inline peer (or override).",
					},
					"role_summary": map[string]any{
						"type":        "string",
						"description": "Optional short role summary for a custom inline peer (or override).",
					},
					"system_prompt": map[string]any{
						"type":        "string",
						"description": "Optional system instructions for a custom inline peer (or override).",
					},
					"model_route": map[string]any{
						"type":        "string",
						"description": "Optional model name/route for this peer.",
					},
					"runtime_kind": map[string]any{
						"type":        "string",
						"enum":        []string{"guild", "external_harness"},
						"description": "Optional execution runtime ('guild' or 'external_harness').",
					},
					"external_harness": map[string]any{
						"type":        "string",
						"description": "Optional external harness name when runtime_kind='external_harness'.",
					},
					"machine_pool": map[string]any{
						"type":        "string",
						"description": "Optional machine ID or pool override for this peer.",
					},
					"mcp_policy": map[string]any{
						"type":        "object",
						"description": "Optional MCP tool policy object for this peer.",
					},
					"brief": map[string]any{
						"type":        "string",
						"description": "Clear brief describing what this peer owns and what done looks like.",
					},
					"model_override": map[string]any{
						"type":        "string",
						"description": "Optional model override for heterogeneous multi-model swarms.",
					},
				},
			},
		},
	}
}

func (h *Handler) swarmRuntime() SwarmRuntimeStore {
	if h.deps.SwarmRuntime != nil {
		return h.deps.SwarmRuntime
	}
	if h.deps.SwarmWorkspace != nil && h.deps.SwarmWorkspace.Store != nil {
		return h.deps.SwarmWorkspace.Store
	}
	return nil
}

func (h *Handler) swarmDispatch() channels.SwarmDispatcher {
	if h.deps.SwarmDispatch != nil {
		return h.deps.SwarmDispatch
	}
	if h.deps.SwarmWorkspace != nil {
		return h.deps.SwarmWorkspace.Dispatcher
	}
	return nil
}

func (h *Handler) callSwarmPost(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	rt := h.swarmRuntime()
	if rt == nil {
		return toolError("swarm tools are not enabled on this server")
	}
	recipients, err := strSliceArg(args, "recipients")
	if err != nil {
		return toolError(err.Error())
	}
	broadcast, _ := args["broadcast"].(bool)
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	instanceID, post, err := rt.PostAgentSwarmMessage(ctx, actor.OrgID, actor.UserID, isAdmin, actor.ChatID, actor.ProfileID, channels.SwarmPostInput{
		Body:       strArg(args, "body"),
		Recipients: recipients,
		Broadcast:  broadcast,
		ToHandle:   strArg(args, "to_handle"),
	})
	if err != nil {
		return toolError(err.Error())
	}
	if disp := h.swarmDispatch(); disp != nil && instanceID != "" {
		go func() {
			disp.DeliverLivePeerPost(context.Background(), actor.OrgID, instanceID, post)
			disp.RunPendingPeers(actor.OrgID, instanceID)
		}()
	}
	return toolJSON(map[string]any{"post": post})
}

func (h *Handler) callSwarmRead(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	rt := h.swarmRuntime()
	if rt == nil {
		return toolError("swarm tools are not enabled on this server")
	}
	includeDMs := true
	if raw, ok := args["include_dms"].(bool); ok {
		includeDMs = raw
	}
	limit := 30
	if raw, ok := args["limit"].(float64); ok && int(raw) > 0 {
		limit = int(raw)
	}
	beforeID, _ := int64Arg(args, "before_id")
	posts, err := rt.ReadSwarmPosts(ctx, actor.OrgID, actor.UserID, actor.ChatID, actor.ProfileID, includeDMs, beforeID, limit)
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(map[string]any{"posts": posts})
}

func (h *Handler) callSwarmRoster(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	rt := h.swarmRuntime()
	if rt == nil {
		return toolError("swarm tools are not enabled on this server")
	}
	var query channels.SwarmPeerQuery
	if raw, ok := args["limit"].(float64); ok && int(raw) > 0 {
		query.Limit = int(raw)
	}
	if raw, ok := args["include_dormant"].(bool); ok {
		query.IncludeDormant = raw
	}
	roster, err := rt.GetSwarmRosterForPeer(ctx, actor.OrgID, actor.UserID, actor.ChatID, actor.ProfileID, query)
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(roster)
}

func (h *Handler) callSwarmAddPeer(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	rt := h.swarmRuntime()
	if rt == nil {
		return toolError("swarm tools are not enabled on this server")
	}
	in, err := decodeAddSwarmPeerArgs(args)
	if err != nil {
		return toolError(err.Error())
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	instanceID, peer, err := rt.AddSwarmPeerFromAgent(ctx, actor.OrgID, actor.UserID, isAdmin, actor.ChatID, actor.ProfileID, in)
	if err != nil {
		return toolError(err.Error())
	}
	disp := h.swarmDispatch()
	if disp != nil && instanceID != "" {
		go disp.RunPendingPeers(actor.OrgID, instanceID)
	}
	return toolJSON(map[string]any{
		"peer":       peer,
		"started":    disp != nil,
		"async_hint": "Teammate added. Coordinate directly using swarm_post.",
	})
}
