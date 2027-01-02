package mcptools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/runtime"
)

// SwarmManagementStore is the narrow swarm template and direct instance
// management boundary implemented by channels.Store.
type SwarmManagementStore interface {
	VisibleSwarms(ctx context.Context, orgID, userID string) ([]channels.AgentSwarm, error)
	CheckSwarmAccess(ctx context.Context, orgID, userID string, isAdmin bool, swarmIDOrSlug string, requireManage bool) (*channels.AgentSwarm, error)
	CanUserAccessProfile(ctx context.Context, orgID, userID string, isAdmin bool, profileID, profileSlug string) error
	CreateAgentSwarm(ctx context.Context, orgID, userID string, in channels.CreateAgentSwarmInput) (*channels.AgentSwarm, error)
	UpdateAgentSwarm(ctx context.Context, orgID, swarmID string, in channels.UpdateAgentSwarmInput) (*channels.AgentSwarm, error)
	DeleteAgentSwarm(ctx context.Context, orgID, swarmID string) error
	StartDirectSwarm(ctx context.Context, orgID, userID string, isAdmin bool, swarmID, body, taskID string) (string, error)
	GetSwarmInstance(ctx context.Context, orgID, userID string, isAdmin bool, instanceID string, query channels.SwarmPeerQuery) (*channels.SwarmInstance, error)
	PostHumanSwarmMessage(ctx context.Context, orgID, userID string, isAdmin bool, instanceID, body, taskID, addProfileID string) (channels.SwarmPost, error)
	CheckSwarmInstanceAccess(ctx context.Context, orgID, userID string, isAdmin bool, instanceID string, requireWrite bool) (*channels.SwarmInstanceMeta, error)
	AddSwarmPeer(ctx context.Context, orgID, instanceID string, in channels.AddSwarmPeerInput) (channels.SwarmPeer, error)
	SetSwarmPeerStatus(ctx context.Context, orgID, userID string, isAdmin bool, instanceID, peerRef, targetStatus string) (channels.SwarmPeer, bool, error)
	SetSwarmInstancePaused(ctx context.Context, orgID, userID string, isAdmin bool, instanceID string, paused bool) (*channels.SwarmInstance, bool, error)
	EndDirectSwarm(ctx context.Context, orgID, userID, instanceID string) error
}

func (h *Handler) swarmManager() SwarmManagementStore {
	if h.deps.SwarmManager != nil {
		return h.deps.SwarmManager
	}
	if m, ok := h.deps.ChannelTasks.(SwarmManagementStore); ok && m != nil {
		return m
	}
	if m, ok := h.deps.SwarmRuntime.(SwarmManagementStore); ok && m != nil {
		return m
	}
	if h.deps.SwarmWorkspace != nil && h.deps.SwarmWorkspace.Store != nil {
		return h.deps.SwarmWorkspace.Store
	}
	return nil
}

func swarmTemplateURL(swarmID string) string {
	return "/agents/swarm:" + strings.TrimSpace(swarmID)
}

func swarmInstanceURL(instanceID string) string {
	return "/agents/swarm:run:" + strings.TrimSpace(instanceID)
}

func peerThreadURL(chatID string) string {
	return "/thread/" + strings.TrimSpace(chatID)
}

func swarmParticipantSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"required": []string{
			"label",
		},
		"properties": map[string]any{
			"label":            map[string]any{"type": "string", "description": "Display name of the agent."},
			"slug":             map[string]any{"type": "string", "description": "Handle/slug (lowercase letters, digits, hyphens, underscores)."},
			"description":      map[string]any{"type": "string", "description": "Short role summary."},
			"system_prompt":    map[string]any{"type": "string", "description": "System instructions for this participant."},
			"runtime_kind":     map[string]any{"type": "string", "enum": []string{"guild", "external_harness"}, "description": "Execution runtime ('guild' hosted or 'external_harness' on a connected machine)."},
			"external_harness": map[string]any{"type": "string", "description": "External harness name when runtime_kind='external_harness' (e.g. 'claude', 'codex', 'pi', 'agy')."},
			"model_route":      map[string]any{"type": "string", "description": "Optional model name/route (from list_machines harnesses for external_harness)."},
			"machine_pool":     map[string]any{"type": "string", "description": "Optional machine ID or pool override for this participant."},
		},
	}
}

func swarmManagementToolDefinitions() []toolDefinition {
	return []toolDefinition{
		{
			Name:        "swarm_get",
			Description: "Inspect a single Swarm template (personal or team) by UUID or slug, including its participants, instructions, machine placement, active instances, and clickable Guild URLs.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"swarm_id"},
				"properties": map[string]any{
					"swarm_id": map[string]any{
						"type":        "string",
						"description": "UUID or slug of the Swarm template.",
					},
				},
			},
		},
		{
			Name:        "swarm_create",
			Description: "Create a new Swarm template (defaults to a private personal swarm runnable on your connected personal machines; org admins may pass team_id with personal=false to create a team swarm). Provide at least two total participants via participant_profile_ids and/or new_participants. Returns the created swarm and its clickable Guild URL.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"label"},
				"properties": map[string]any{
					"label": map[string]any{
						"type":        "string",
						"description": "Display name for the Swarm template.",
					},
					"slug": map[string]any{
						"type":        "string",
						"description": "Optional lowercase handle/slug (derived from label if omitted).",
					},
					"description": map[string]any{
						"type":        "string",
						"description": "Optional short summary of what this swarm does.",
					},
					"personal": map[string]any{
						"type":        "boolean",
						"description": "When true (default when team_id is omitted), creates a private personal swarm owned by the caller.",
					},
					"team_id": map[string]any{
						"type":        "string",
						"description": "Optional Team UUID (org admins only, when personal=false).",
					},
					"instructions": map[string]any{
						"type":        "string",
						"description": "Shared coordination instructions for all swarm participants.",
					},
					"machine_pool": map[string]any{
						"type":        "string",
						"description": "Optional connected machine ID or pool name (from list_machines). Omit to auto-route.",
					},
					"participant_profile_ids": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Optional existing Work Profile UUIDs to copy into this swarm template (repeat a UUID for multiple instances).",
					},
					"new_participants": map[string]any{
						"type":        "array",
						"items":       swarmParticipantSchema(),
						"description": "Optional inline agent definitions to create inside this swarm template.",
					},
				},
			},
		},
		{
			Name:        "swarm_update",
			Description: "Update an existing Swarm template you own (personal swarm) or administer (team swarm). Returns the updated swarm and its clickable Guild URL.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"swarm_id"},
				"properties": map[string]any{
					"swarm_id": map[string]any{
						"type":        "string",
						"description": "UUID or slug of the Swarm template to update.",
					},
					"label":        map[string]any{"type": "string"},
					"slug":         map[string]any{"type": "string"},
					"description":  map[string]any{"type": "string"},
					"instructions": map[string]any{"type": "string"},
					"machine_pool": map[string]any{"type": "string"},
					"participant_profile_ids": map[string]any{
						"type":  "array",
						"items": map[string]any{"type": "string"},
					},
					"new_participants": map[string]any{
						"type":  "array",
						"items": swarmParticipantSchema(),
					},
					"participant_updates": map[string]any{
						"type":                 "object",
						"additionalProperties": swarmParticipantSchema(),
						"description":          "Map of existing participant profile UUID -> updated agent fields.",
					},
				},
			},
		},
		{
			Name:        "swarm_delete",
			Description: "Delete an idle Swarm template you own (personal) or administer (team). End active swarm instances first.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"swarm_id"},
				"properties": map[string]any{
					"swarm_id": map[string]any{
						"type":        "string",
						"description": "UUID or slug of the Swarm template to delete.",
					},
				},
			},
		},
		{
			Name:        "swarm_start",
			Description: "Launch a new live Swarm conversation instance from a visible personal or team Swarm template with an opening message. Returns the instance_id, slug, and clickable Guild URL (`/agents/swarm:run:<instance_id>`).",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"swarm_id", "body"},
				"properties": map[string]any{
					"swarm_id": map[string]any{
						"type":        "string",
						"description": "UUID or slug of the Swarm template to launch.",
					},
					"body": map[string]any{
						"type":        "string",
						"description": "Opening brief/prompt to send to the swarm.",
					},
					"task_id": map[string]any{
						"type":        "string",
						"description": "Optional readable Task UUID to link as context (does not assign the swarm to the task).",
					},
				},
			},
		},
		{
			Name:        "swarm_instance_get",
			Description: "Inspect a live Swarm instance: peer statuses, turn counts, active focus, recent posts, shared workspace files, and clickable Guild URLs for the instance and each peer thread.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"instance_id"},
				"properties": map[string]any{
					"instance_id": map[string]any{
						"type":        "string",
						"description": "UUID of the live Swarm instance.",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "Optional max idle peers to include alongside active/attention peers (default 12).",
					},
					"include_dormant": map[string]any{
						"type":        "boolean",
						"description": "When true, include all dormant peers.",
					},
				},
			},
		},
		{
			Name:        "swarm_instance_message",
			Description: "Send a message into an active Swarm instance on behalf of the caller (use @handle to address specific peers or omit @handle to address the active team). Returns the posted message and clickable instance URL.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"instance_id", "body"},
				"properties": map[string]any{
					"instance_id": map[string]any{
						"type":        "string",
						"description": "UUID of the live Swarm instance.",
					},
					"body": map[string]any{
						"type":        "string",
						"description": "Message body (Markdown; @handle addresses specific peers).",
					},
					"task_id": map[string]any{
						"type":        "string",
						"description": "Optional readable Task UUID to link.",
					},
					"add_profile_id": map[string]any{
						"type":        "string",
						"description": "Optional template participant profile UUID to add as a new peer with this message as their brief.",
					},
				},
			},
		},
		{
			Name:        "swarm_instance_control",
			Description: "Control a live Swarm instance: pause, resume, end (when idle), add_peer, or set_peer_status ('idle', 'paused', 'done').",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"instance_id", "action"},
				"properties": map[string]any{
					"instance_id": map[string]any{
						"type":        "string",
						"description": "UUID of the live Swarm instance.",
					},
					"action": map[string]any{
						"type":        "string",
						"enum":        []string{"pause", "resume", "end", "add_peer", "set_peer_status"},
						"description": "Control action to perform.",
					},
					"peer": map[string]any{
						"type":        "string",
						"description": "Peer handle or UUID (required when action='set_peer_status').",
					},
					"status": map[string]any{
						"type":        "string",
						"enum":        []string{"idle", "paused", "done"},
						"description": "Target peer status (required when action='set_peer_status').",
					},
					"profile_id": map[string]any{
						"type":        "string",
						"description": "Profile UUID (for action='add_peer').",
					},
					"profile_slug": map[string]any{
						"type":        "string",
						"description": "Profile slug (for action='add_peer').",
					},
					"handle": map[string]any{
						"type":        "string",
						"description": "Optional handle for the added peer (for action='add_peer').",
					},
					"brief": map[string]any{
						"type":        "string",
						"description": "Optional opening brief for the added peer (for action='add_peer').",
					},
					"model_override": map[string]any{
						"type":        "string",
						"description": "Optional model override (for action='add_peer').",
					},
					"start": map[string]any{
						"type":        "boolean",
						"description": "Whether to start the added peer immediately (defaults to true when brief is non-empty).",
					},
				},
			},
		},
	}
}

func decodeParticipantRow(raw any) (runtime.ProfileRow, error) {
	b, err := json.Marshal(raw)
	if err != nil {
		return runtime.ProfileRow{}, err
	}
	var p runtime.ProfileRow
	if err := json.Unmarshal(b, &p); err != nil {
		return runtime.ProfileRow{}, err
	}
	p.Label = strings.TrimSpace(p.Label)
	p.Slug = strings.TrimSpace(p.Slug)
	if p.Label == "" {
		return runtime.ProfileRow{}, fmt.Errorf("participant label is required")
	}
	if p.RuntimeKind == "" {
		if strings.TrimSpace(p.ExternalHarness) != "" {
			p.RuntimeKind = "external_harness"
		} else {
			p.RuntimeKind = "guild"
		}
	}
	if p.SessionMode == "" {
		p.SessionMode = "per_task"
	}
	return p, nil
}

func decodeParticipantList(args map[string]any, key string) ([]runtime.ProfileRow, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("%s must be an array", key)
	}
	out := make([]runtime.ProfileRow, 0, len(items))
	for _, item := range items {
		row, err := decodeParticipantRow(item)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, nil
}

func decodeParticipantUpdates(args map[string]any) (map[string]runtime.ProfileRow, error) {
	raw, ok := args["participant_updates"]
	if !ok || raw == nil {
		return nil, nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("participant_updates must be an object")
	}
	out := make(map[string]runtime.ProfileRow, len(m))
	for id, val := range m {
		row, err := decodeParticipantRow(val)
		if err != nil {
			return nil, err
		}
		out[strings.TrimSpace(id)] = row
	}
	return out, nil
}

func (h *Handler) callSwarmGet(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	mgr := h.swarmManager()
	if mgr == nil {
		return toolError("swarm management is not configured on this server")
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	sw, err := mgr.CheckSwarmAccess(ctx, actor.OrgID, actor.UserID, isAdmin, strArg(args, "swarm_id"), false)
	if err != nil {
		return toolError(err.Error())
	}
	// Hydrate active direct instances for this template if visible to the caller.
	var activeInstances []map[string]any
	if all, lErr := mgr.VisibleSwarms(ctx, actor.OrgID, actor.UserID); lErr == nil {
		for _, item := range all {
			if item.ID != sw.ID {
				continue
			}
			sw.CanStart = item.CanStart
			for _, inst := range item.Instances {
				working := 0
				for _, p := range inst.Peers {
					if p.Working || p.Status == channels.SwarmStatusWorking {
						working++
					}
				}
				activeInstances = append(activeInstances, map[string]any{
					"id":          inst.ID,
					"slug":        inst.Slug,
					"url":         swarmInstanceURL(inst.ID),
					"paused":      inst.Paused,
					"working":     working,
					"total_peers": inst.TotalPeers,
					"created_at":  inst.CreatedAt,
				})
			}
			break
		}
	}
	return toolJSON(map[string]any{
		"swarm":            sw,
		"url":              swarmTemplateURL(sw.ID),
		"active_instances": activeInstances,
	})
}

func (h *Handler) callSwarmCreate(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	mgr := h.swarmManager()
	if mgr == nil {
		return toolError("swarm management is not configured on this server")
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	teamID := strings.TrimSpace(strArg(args, "team_id"))
	personal := teamID == ""
	if raw, ok := args["personal"].(bool); ok {
		personal = raw
	}
	if personal {
		if teamID != "" {
			return toolError("Personal swarms cannot belong to a team.")
		}
	} else {
		if !isAdmin {
			return toolError("only organization admins can manage team agent swarms")
		}
		if teamID == "" {
			return toolError("Select a team_id or set personal=true.")
		}
	}
	profileIDs, err := strSliceArg(args, "participant_profile_ids")
	if err != nil {
		return toolError(err.Error())
	}
	for _, pid := range profileIDs {
		if trimmed := strings.TrimSpace(pid); trimmed != "" {
			if err := mgr.CanUserAccessProfile(ctx, actor.OrgID, actor.UserID, isAdmin, trimmed, ""); err != nil {
				return toolError(err.Error())
			}
		}
	}
	newParticipants, err := decodeParticipantList(args, "new_participants")
	if err != nil {
		return toolError(err.Error())
	}
	created, err := mgr.CreateAgentSwarm(ctx, actor.OrgID, actor.UserID, channels.CreateAgentSwarmInput{
		Personal:              personal,
		TeamID:                teamID,
		Slug:                  strArg(args, "slug"),
		Label:                 strArg(args, "label"),
		Description:           strArg(args, "description"),
		Instructions:          strArg(args, "instructions"),
		MachinePool:           strArg(args, "machine_pool"),
		ParticipantProfileIDs: profileIDs,
		NewParticipants:       newParticipants,
	})
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(map[string]any{
		"swarm": created,
		"url":   swarmTemplateURL(created.ID),
	})
}

func (h *Handler) callSwarmUpdate(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	mgr := h.swarmManager()
	if mgr == nil {
		return toolError("swarm management is not configured on this server")
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	existing, err := mgr.CheckSwarmAccess(ctx, actor.OrgID, actor.UserID, isAdmin, strArg(args, "swarm_id"), true)
	if err != nil {
		return toolError(err.Error())
	}
	var patch channels.UpdateAgentSwarmInput
	if v, ok := args["label"].(string); ok {
		patch.Label = &v
	}
	if v, ok := args["slug"].(string); ok {
		patch.Slug = &v
	}
	if v, ok := args["description"].(string); ok {
		patch.Description = &v
	}
	if v, ok := args["instructions"].(string); ok {
		patch.Instructions = &v
	}
	if v, ok := args["machine_pool"].(string); ok {
		patch.MachinePool = &v
	}
	if _, ok := args["participant_profile_ids"]; ok {
		ids, err := strSliceArg(args, "participant_profile_ids")
		if err != nil {
			return toolError(err.Error())
		}
		for _, pid := range ids {
			if trimmed := strings.TrimSpace(pid); trimmed != "" {
				if err := mgr.CanUserAccessProfile(ctx, actor.OrgID, actor.UserID, isAdmin, trimmed, ""); err != nil {
					return toolError(err.Error())
				}
			}
		}
		patch.ParticipantProfileIDs = &ids
	}
	newParticipants, err := decodeParticipantList(args, "new_participants")
	if err != nil {
		return toolError(err.Error())
	}
	patch.NewParticipants = newParticipants
	updates, err := decodeParticipantUpdates(args)
	if err != nil {
		return toolError(err.Error())
	}
	patch.ParticipantUpdates = updates

	updated, err := mgr.UpdateAgentSwarm(ctx, actor.OrgID, existing.ID, patch)
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(map[string]any{
		"swarm": updated,
		"url":   swarmTemplateURL(updated.ID),
	})
}

func (h *Handler) callSwarmDelete(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	mgr := h.swarmManager()
	if mgr == nil {
		return toolError("swarm management is not configured on this server")
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	existing, err := mgr.CheckSwarmAccess(ctx, actor.OrgID, actor.UserID, isAdmin, strArg(args, "swarm_id"), true)
	if err != nil {
		return toolError(err.Error())
	}
	if err := mgr.DeleteAgentSwarm(ctx, actor.OrgID, existing.ID); err != nil {
		return toolError(err.Error())
	}
	return toolJSON(map[string]any{
		"deleted": true,
		"id":      existing.ID,
	})
}

func (h *Handler) callSwarmStart(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	mgr := h.swarmManager()
	if mgr == nil {
		return toolError("swarm management is not configured on this server")
	}
	disp := h.swarmDispatch()
	if disp == nil {
		return toolError("swarm execution is unavailable on this server")
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	sw, err := mgr.CheckSwarmAccess(ctx, actor.OrgID, actor.UserID, isAdmin, strArg(args, "swarm_id"), false)
	if err != nil {
		return toolError(err.Error())
	}
	instanceID, err := mgr.StartDirectSwarm(ctx, actor.OrgID, actor.UserID, isAdmin, sw.ID, strArg(args, "body"), strArg(args, "task_id"))
	if err != nil {
		return toolError(err.Error())
	}
	go disp.RunPendingPeers(actor.OrgID, instanceID)

	slug := ""
	if inst, gErr := mgr.GetSwarmInstance(ctx, actor.OrgID, actor.UserID, isAdmin, instanceID, channels.SwarmPeerQuery{}); gErr == nil && inst != nil {
		slug = inst.Slug
	}
	return toolJSON(map[string]any{
		"instance_id": instanceID,
		"slug":        slug,
		"personal":    sw.Personal,
		"url":         swarmInstanceURL(instanceID),
		"swarm_url":   swarmTemplateURL(sw.ID),
	})
}

func (h *Handler) callSwarmInstanceGet(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	mgr := h.swarmManager()
	if mgr == nil {
		return toolError("swarm management is not configured on this server")
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	var query channels.SwarmPeerQuery
	if raw, ok := args["limit"].(float64); ok && int(raw) > 0 {
		query.Limit = int(raw)
	}
	if raw, ok := args["include_dormant"].(bool); ok {
		query.IncludeDormant = raw
	}
	inst, err := mgr.GetSwarmInstance(ctx, actor.OrgID, actor.UserID, isAdmin, strArg(args, "instance_id"), query)
	if err != nil {
		return toolError(err.Error())
	}
	peerURLs := make(map[string]string, len(inst.Peers))
	for _, p := range inst.Peers {
		if p.ChatID != nil && strings.TrimSpace(*p.ChatID) != "" {
			peerURLs["@"+p.Handle] = peerThreadURL(*p.ChatID)
		}
	}
	res := map[string]any{
		"instance":         inst,
		"url":              swarmInstanceURL(inst.ID),
		"peer_thread_urls": peerURLs,
	}
	if inst.SwarmID != "" {
		res["swarm_url"] = swarmTemplateURL(inst.SwarmID)
	}
	return toolJSON(res)
}

func (h *Handler) callSwarmInstanceMessage(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	mgr := h.swarmManager()
	if mgr == nil {
		return toolError("swarm management is not configured on this server")
	}
	disp := h.swarmDispatch()
	if disp == nil {
		return toolError("swarm execution is unavailable on this server")
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	instanceID := strings.TrimSpace(strArg(args, "instance_id"))
	post, err := mgr.PostHumanSwarmMessage(
		ctx, actor.OrgID, actor.UserID, isAdmin, instanceID,
		strArg(args, "body"), strArg(args, "task_id"), strArg(args, "add_profile_id"),
	)
	if err != nil {
		return toolError(err.Error())
	}
	go func() {
		disp.DeliverLivePeerPost(context.Background(), actor.OrgID, instanceID, post)
		disp.RunPendingPeers(actor.OrgID, instanceID)
	}()
	return toolJSON(map[string]any{
		"instance_id": instanceID,
		"post":        post,
		"url":         swarmInstanceURL(instanceID),
	})
}

func (h *Handler) callSwarmInstanceControl(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	mgr := h.swarmManager()
	if mgr == nil {
		return toolError("swarm management is not configured on this server")
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	instanceID := strings.TrimSpace(strArg(args, "instance_id"))
	action := strings.ToLower(strings.TrimSpace(strArg(args, "action")))
	switch action {
	case "pause", "resume":
		paused := action == "pause"
		inst, shouldDispatch, err := mgr.SetSwarmInstancePaused(ctx, actor.OrgID, actor.UserID, isAdmin, instanceID, paused)
		if err != nil {
			return toolError(err.Error())
		}
		if !paused && shouldDispatch {
			if disp := h.swarmDispatch(); disp != nil {
				go disp.RunPendingPeers(actor.OrgID, instanceID)
			}
		}
		return toolJSON(map[string]any{
			"instance": inst,
			"url":      swarmInstanceURL(instanceID),
		})
	case "end":
		if err := mgr.EndDirectSwarm(ctx, actor.OrgID, actor.UserID, instanceID); err != nil {
			return toolError(err.Error())
		}
		return toolJSON(map[string]any{
			"ended":       true,
			"instance_id": instanceID,
			"url":         swarmInstanceURL(instanceID),
		})
	case "set_peer_status":
		peerRef := strings.TrimSpace(strArg(args, "peer"))
		if peerRef == "" {
			return toolError("peer handle or UUID is required for set_peer_status")
		}
		updated, shouldDispatch, err := mgr.SetSwarmPeerStatus(ctx, actor.OrgID, actor.UserID, isAdmin, instanceID, peerRef, strings.TrimSpace(strArg(args, "status")))
		if err != nil {
			return toolError(err.Error())
		}
		if shouldDispatch {
			if disp := h.swarmDispatch(); disp != nil {
				go disp.RunPendingPeers(actor.OrgID, instanceID)
			}
		}
		return toolJSON(map[string]any{
			"peer": updated,
			"url":  swarmInstanceURL(instanceID),
		})
	case "add_peer":
		if _, err := mgr.CheckSwarmInstanceAccess(ctx, actor.OrgID, actor.UserID, isAdmin, instanceID, true); err != nil {
			return toolError(err.Error())
		}
		profileID := strings.TrimSpace(strArg(args, "profile_id"))
		profileSlug := strings.TrimSpace(strArg(args, "profile_slug"))
		if err := mgr.CanUserAccessProfile(ctx, actor.OrgID, actor.UserID, isAdmin, profileID, profileSlug); err != nil {
			return toolError(err.Error())
		}
		brief := strings.TrimSpace(strArg(args, "brief"))
		shouldStart := brief != ""
		if raw, ok := args["start"].(bool); ok {
			shouldStart = raw
		}
		peer, err := mgr.AddSwarmPeer(ctx, actor.OrgID, instanceID, channels.AddSwarmPeerInput{
			ProfileID:     profileID,
			ProfileSlug:   profileSlug,
			Handle:        strArg(args, "handle"),
			Brief:         brief,
			ModelOverride: strArg(args, "model_override"),
			CallerUserID:  actor.UserID,
			CallerIsAdmin: isAdmin,
			Start:         shouldStart,
		})
		if err != nil {
			return toolError(err.Error())
		}
		if shouldStart {
			if disp := h.swarmDispatch(); disp != nil {
				go disp.RunPendingPeers(actor.OrgID, instanceID)
			}
		}
		return toolJSON(map[string]any{
			"peer": peer,
			"url":  swarmInstanceURL(instanceID),
		})
	default:
		return toolError("action must be one of: pause, resume, end, add_peer, set_peer_status")
	}
}
