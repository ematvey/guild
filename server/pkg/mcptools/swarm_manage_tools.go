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
	ListVisibleSwarmInstances(ctx context.Context, orgID, userID string) ([]channels.SwarmInstance, error)
	CheckSwarmAccess(ctx context.Context, orgID, userID string, isAdmin bool, swarmIDOrSlug string, requireManage bool) (*channels.AgentSwarm, error)
	CanUserAccessProfile(ctx context.Context, orgID, userID string, isAdmin bool, profileID, profileSlug string) error
	CreateAgentSwarm(ctx context.Context, orgID, userID string, in channels.CreateAgentSwarmInput) (*channels.AgentSwarm, error)
	UpdateAgentSwarm(ctx context.Context, orgID, swarmID string, in channels.UpdateAgentSwarmInput) (*channels.AgentSwarm, error)
	DeleteAgentSwarm(ctx context.Context, orgID, swarmID string) error
	StartDirectSwarm(ctx context.Context, orgID, userID string, isAdmin bool, swarmID, body, taskID string) (string, error)
	StartDirectSwarmWithOptions(ctx context.Context, orgID, userID string, isAdmin bool, swarmID, body, taskID string, opts channels.DirectSwarmStartOptions) (string, error)
	CreateAdHocSwarmInstance(ctx context.Context, orgID, userID string, isAdmin bool, in channels.CreateAdHocSwarmInput) (*channels.SwarmInstance, bool, error)
	GetSwarmInstance(ctx context.Context, orgID, userID string, isAdmin bool, instanceID string, query channels.SwarmPeerQuery) (*channels.SwarmInstance, error)
	UpdateSwarmInstance(ctx context.Context, orgID, userID string, isAdmin bool, instanceID string, in channels.UpdateSwarmInstanceInput) (*channels.SwarmInstance, error)
	PostHumanSwarmMessage(ctx context.Context, orgID, userID string, isAdmin bool, instanceID, body, taskID, addProfileID string) (channels.SwarmPost, error)
	CheckSwarmInstanceAccess(ctx context.Context, orgID, userID string, isAdmin bool, instanceID string, requireWrite bool) (*channels.SwarmInstanceMeta, error)
	AddSwarmPeer(ctx context.Context, orgID, instanceID string, in channels.AddSwarmPeerInput) (channels.SwarmPeer, error)
	UpdateSwarmPeer(ctx context.Context, orgID, userID string, isAdmin bool, instanceID, peerRef string, in channels.UpdateSwarmPeerInput) (channels.SwarmPeer, bool, error)
	RetireSwarmPeer(ctx context.Context, orgID, userID string, isAdmin bool, instanceID, peerRef string) (channels.SwarmPeer, error)
	SetSwarmPeerStatus(ctx context.Context, orgID, userID string, isAdmin bool, instanceID, peerRef, targetStatus string) (channels.SwarmPeer, bool, error)
	SetSwarmInstancePaused(ctx context.Context, orgID, userID string, isAdmin bool, instanceID string, paused bool) (*channels.SwarmInstance, bool, error)
	EndDirectSwarm(ctx context.Context, orgID, userID, instanceID string) error
	SaveSwarmInstanceAsTemplate(ctx context.Context, orgID, userID string, isAdmin bool, instanceID string, in channels.SaveSwarmInstanceAsTemplateInput) (*channels.AgentSwarm, error)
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

func swarmParticipantSchema(requireLabel bool) map[string]any {
	s := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"label":            map[string]any{"type": "string", "description": "Display name of the agent."},
			"slug":             map[string]any{"type": "string", "description": "Optional handle/slug (lowercase letters, digits, hyphens, underscores; derived from label when omitted)."},
			"description":      map[string]any{"type": "string", "description": "Short role summary."},
			"system_prompt":    map[string]any{"type": "string", "description": "System instructions for this participant."},
			"runtime_kind":     map[string]any{"type": "string", "enum": []string{"guild", "external_harness"}, "description": "Execution runtime ('guild' hosted or 'external_harness' on a connected machine)."},
			"external_harness": map[string]any{"type": "string", "description": "External harness name when runtime_kind='external_harness' (e.g. 'claude', 'codex', 'pi', 'agy')."},
			"model_route":      map[string]any{"type": "string", "description": "Optional model name/route (from list_machines harnesses for external_harness)."},
			"machine_pool":     map[string]any{"type": "string", "description": "Optional machine ID or pool override for this participant."},
		},
	}
	if requireLabel {
		s["required"] = []string{"label"}
	}
	return s
}

func swarmInlinePeerProperties() map[string]any {
	return map[string]any{
		"profile_id":       map[string]any{"type": "string", "description": "Optional existing Profile UUID to clone into this swarm instance."},
		"profile_slug":     map[string]any{"type": "string", "description": "Optional existing Profile slug to clone into this swarm instance."},
		"handle":           map[string]any{"type": "string", "description": "Optional @handle inside the swarm (auto-allocated if omitted or taken)."},
		"label":            map[string]any{"type": "string", "description": "Display name of the peer."},
		"role_summary":     map[string]any{"type": "string", "description": "Short role summary for this peer."},
		"system_prompt":    map[string]any{"type": "string", "description": "System prompt / instructions for this peer."},
		"model_route":      map[string]any{"type": "string", "description": "Model name/route for this peer."},
		"model_override":   map[string]any{"type": "string", "description": "Optional legacy model override (prefer model_route)."},
		"runtime_kind":     map[string]any{"type": "string", "enum": []string{"guild", "external_harness"}, "description": "Execution runtime ('guild' hosted or 'external_harness' on a connected machine)."},
		"external_harness": map[string]any{"type": "string", "description": "External harness name when runtime_kind='external_harness' (e.g. 'claude', 'codex', 'pi', 'agy')."},
		"machine_pool":     map[string]any{"type": "string", "description": "Optional machine ID or pool override for this peer."},
		"harness_id":       map[string]any{"type": "string", "description": "Optional Harness UUID (defaults to org built-in general harness)."},
		"mcp_policy":       map[string]any{"type": "object", "description": "Optional MCP tool policy object for this peer."},
		"brief":            map[string]any{"type": "string", "description": "Optional opening brief for this peer."},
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
						"items":       swarmParticipantSchema(true),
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
						"items": swarmParticipantSchema(true),
					},
					"participant_updates": map[string]any{
						"type":                 "object",
						"additionalProperties": swarmParticipantSchema(false),
						"description":          "Map of existing participant profile UUID -> partial agent fields to update (omitted fields are preserved).",
					},
				},
			},
		},
		{
			Name:        "swarm_delete",
			Description: "Delete a Swarm template you own (personal) or administer (team). Running and historical swarm instances remain intact and independent.",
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
			Description: "Launch a new live Swarm conversation instance either from a visible Swarm template (`swarm_id`/`slug`, with optional `instructions`/`machine_pool`/`label` overrides) OR ad-hoc with no template (`label`, `participants`, `message`/`body`, `personal`/`team_id`, optional `instructions`/`machine_pool`). Returns the `instance_id`, `slug`, and clickable Guild URL (`/agents/swarm:run:<instance_id>`).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"swarm_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID or slug of a Swarm template to launch from. Omit to launch an ad-hoc swarm directly.",
					},
					"slug": map[string]any{
						"type":        "string",
						"description": "Template slug (when launching from a template) or custom instance slug (for ad-hoc swarms).",
					},
					"body": map[string]any{
						"type":        "string",
						"description": "Opening brief/prompt to send to the swarm (alias: message).",
					},
					"message": map[string]any{
						"type":        "string",
						"description": "Opening brief/prompt to send to the swarm (alias: body).",
					},
					"label": map[string]any{
						"type":        "string",
						"description": "Display name for the live swarm instance (optional override when launching from template, or name for an ad-hoc swarm).",
					},
					"instructions": map[string]any{
						"type":        "string",
						"description": "Shared coordination instructions for the live swarm instance.",
					},
					"machine_pool": map[string]any{
						"type":        "string",
						"description": "Optional machine ID or pool override for the live swarm instance.",
					},
					"personal": map[string]any{
						"type":        "boolean",
						"description": "For ad-hoc swarms: true (default when team_id is omitted) creates a private personal swarm; false requires team_id.",
					},
					"team_id": map[string]any{
						"type":        "string",
						"description": "For ad-hoc team swarms: owning Team UUID (caller must belong to the team).",
					},
					"participants": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type":       "object",
							"properties": swarmInlinePeerProperties(),
						},
						"description": "For ad-hoc swarms (at least 1 participant): each entry is a profile_id/profile_slug ref (with optional overrides) or an inline custom peer spec.",
					},
					"task_id": map[string]any{
						"type":        "string",
						"description": "Optional readable Task UUID to link as context (does not assign the swarm to the task).",
					},
				},
			},
		},
		{
			Name:        "swarm_instance_update",
			Description: "Update a live Swarm instance's display name (`label`), shared `instructions`, or `machine_pool` without modifying any template.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"instance_id"},
				"properties": map[string]any{
					"instance_id": map[string]any{
						"type":        "string",
						"description": "UUID of the live Swarm instance.",
					},
					"label": map[string]any{
						"type":        "string",
						"description": "New display name for the live swarm instance.",
					},
					"instructions": map[string]any{
						"type":        "string",
						"description": "Updated shared coordination instructions for the live swarm.",
					},
					"machine_pool": map[string]any{
						"type":        "string",
						"description": "Updated machine ID or pool for the live swarm (empty string clears).",
					},
				},
			},
		},
		{
			Name:        "swarm_instance_add_peer",
			Description: "Add a live participant to an active Swarm instance from an existing profile (`profile_id`/`profile_slug`, cloned into the instance with optional overrides) OR a pure inline custom peer spec (`handle`, `label`, `role_summary`, `system_prompt`, `model_route`, `runtime_kind`, `external_harness`, `machine_pool`, `mcp_policy`, `brief`).",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"instance_id"},
				"properties": func() map[string]any {
					props := swarmInlinePeerProperties()
					props["instance_id"] = map[string]any{
						"type":        "string",
						"description": "UUID of the live Swarm instance.",
					}
					props["start"] = map[string]any{
						"type":        "boolean",
						"description": "Whether to start the added peer immediately (defaults to false; pass true to wake and start immediately).",
					}
					return props
				}(),
			},
		},
		{
			Name:        "swarm_instance_update_peer",
			Description: "Edit a live participant's configuration or status in an active Swarm instance (status, handle, label, role_summary, system_prompt, model_route, runtime_kind, external_harness, machine_pool, mcp_policy, brief). Set status='done' to retire the peer while keeping its thread history.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"instance_id", "peer"},
				"properties": map[string]any{
					"instance_id": map[string]any{
						"type":        "string",
						"description": "UUID of the live Swarm instance.",
					},
					"peer": map[string]any{
						"type":        "string",
						"description": "Peer @handle or UUID to update.",
					},
					"status": map[string]any{
						"type":        "string",
						"enum":        []string{"idle", "paused", "done"},
						"description": "Target peer status ('idle' to resume/re-activate, 'paused' to pause, 'done' to retire).",
					},
					"handle":           map[string]any{"type": "string", "description": "New @handle for this peer (must be unique in the swarm)."},
					"label":            map[string]any{"type": "string", "description": "Updated display name."},
					"role_summary":     map[string]any{"type": "string", "description": "Updated short role summary."},
					"system_prompt":    map[string]any{"type": "string", "description": "Updated system instructions for subsequent turns."},
					"model_route":      map[string]any{"type": "string", "description": "Updated model name/route for subsequent turns."},
					"runtime_kind":     map[string]any{"type": "string", "enum": []string{"guild", "external_harness"}},
					"external_harness": map[string]any{"type": "string"},
					"machine_pool":     map[string]any{"type": "string"},
					"harness_id":       map[string]any{"type": "string"},
					"mcp_policy":       map[string]any{"type": "object"},
					"brief":            map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:        "swarm_instance_save_template",
			Description: "Snapshot a live Swarm instance (its label, instructions, machine pool, and active non-retired peers) into a new reusable Swarm template.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"instance_id"},
				"properties": map[string]any{
					"instance_id": map[string]any{
						"type":        "string",
						"description": "UUID of the live Swarm instance.",
					},
					"label":       map[string]any{"type": "string", "description": "Optional name for the saved template (defaults to instance label/slug)."},
					"slug":        map[string]any{"type": "string", "description": "Optional slug for the saved template."},
					"description": map[string]any{"type": "string", "description": "Optional template description."},
					"team_id":     map[string]any{"type": "string", "description": "Optional Team UUID when saving a team template from a task-assigned swarm."},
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
						"description": "Whether to start the added peer immediately (defaults to false; pass true to wake and start immediately).",
					},
				},
			},
		},
	}
}

func deriveParticipantSlug(label string) string {
	var b strings.Builder
	lastDash := true
	for _, r := range strings.ToLower(strings.TrimSpace(label)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
		if b.Len() >= 64 {
			break
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "agent"
	}
	if len(slug) > 64 {
		slug = strings.TrimRight(slug[:64], "-")
	}
	if slug == "" {
		return "agent"
	}
	return slug
}

func profileRowFromSummary(s channels.SwarmProfileSummary) runtime.ProfileRow {
	row := runtime.ProfileRow{
		ID:                 s.ID,
		Slug:               s.Slug,
		Label:              s.Label,
		Description:        s.RoleSummary,
		SystemPrompt:       s.SystemPrompt,
		RuntimeKind:        s.RuntimeKind,
		HarnessID:          s.HarnessID,
		ExternalHarness:    s.ExternalHarness,
		ModelRoute:         s.ModelRoute,
		MachinePool:        s.MachinePool,
		SwarmID:            s.SwarmID,
		DefaultSpaceIDs:    s.DefaultSpaceIDs,
		CanInvoke:          s.CanInvoke,
		SponsorID:          s.SponsorID,
		AllowedTeams:       s.AllowedTeams,
		DreamEnabled:       s.DreamEnabled,
		DreamIntervalHours: s.DreamIntervalHours,
		DreamMinEvents:     s.DreamMinEvents,
		SessionMode:        "per_task",
	}
	if row.RuntimeKind == "" {
		row.RuntimeKind = "guild"
	}
	if row.ExternalHarness == "" && row.RuntimeKind == "external_harness" {
		row.ExternalHarness = s.Harness
	}
	if s.MCPPolicy != nil {
		row.MCPPolicy = *s.MCPPolicy
	}
	if s.EgressProfile != nil {
		row.EgressProfile = *s.EgressProfile
	}
	if s.SubagentPolicy != nil {
		row.SubagentPolicy = *s.SubagentPolicy
	}
	return row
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
	if p.Slug == "" {
		p.Slug = deriveParticipantSlug(p.Label)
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

func decodeParticipantUpdates(args map[string]any, existing []channels.SwarmProfileSummary) (map[string]runtime.ProfileRow, error) {
	raw, ok := args["participant_updates"]
	if !ok || raw == nil {
		return nil, nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("participant_updates must be an object")
	}
	byID := make(map[string]channels.SwarmProfileSummary, len(existing))
	for _, p := range existing {
		byID[p.ID] = p
	}
	out := make(map[string]runtime.ProfileRow, len(m))
	for id, val := range m {
		pid := strings.TrimSpace(id)
		patchObj, ok := val.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("participant_updates[%q] must be an object", pid)
		}
		base, found := byID[pid]
		if !found {
			return nil, fmt.Errorf("edited agent %q is outside this roster", pid)
		}
		// Seed from the existing persisted participant so omitted fields are preserved.
		merged := profileRowFromSummary(base)
		b, err := json.Marshal(patchObj)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(b, &merged); err != nil {
			return nil, err
		}
		merged.Label = strings.TrimSpace(merged.Label)
		merged.Slug = strings.TrimSpace(merged.Slug)
		if merged.Label == "" {
			return nil, fmt.Errorf("participant label cannot be empty")
		}
		if merged.Slug == "" {
			merged.Slug = deriveParticipantSlug(merged.Label)
		}
		if _, explicitRuntime := patchObj["runtime_kind"]; !explicitRuntime {
			if rawHarness, hasHarness := patchObj["external_harness"]; hasHarness {
				if hStr, _ := rawHarness.(string); strings.TrimSpace(hStr) != "" {
					merged.RuntimeKind = "external_harness"
				}
			}
		}
		if merged.RuntimeKind == "" {
			merged.RuntimeKind = "guild"
		}
		if merged.SessionMode == "" {
			merged.SessionMode = "per_task"
		}
		out[pid] = merged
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
	updates, err := decodeParticipantUpdates(args, existing.Participants)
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

func decodeMCPPolicyArg(raw any) (*runtime.MCPPolicy, error) {
	if raw == nil {
		return nil, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var mp runtime.MCPPolicy
	if err := json.Unmarshal(b, &mp); err != nil {
		return nil, fmt.Errorf("invalid mcp_policy: %w", err)
	}
	return &mp, nil
}

func decodeAddSwarmPeerArgs(args map[string]any) (channels.AddSwarmPeerInput, error) {
	mp, err := decodeMCPPolicyArg(args["mcp_policy"])
	if err != nil {
		return channels.AddSwarmPeerInput{}, err
	}
	explicit := make(map[string]bool, len(args))
	for k, v := range args {
		if v != nil {
			explicit[k] = true
		}
	}
	return channels.AddSwarmPeerInput{
		ProfileID:       strings.TrimSpace(strArg(args, "profile_id")),
		ProfileSlug:     strings.TrimSpace(strArg(args, "profile_slug")),
		Handle:          strings.TrimSpace(strArg(args, "handle")),
		Label:           strings.TrimSpace(strArg(args, "label")),
		RoleSummary:     strings.TrimSpace(strArg(args, "role_summary")),
		Description:     strings.TrimSpace(strArg(args, "description")),
		SystemPrompt:    strings.TrimSpace(strArg(args, "system_prompt")),
		ModelRoute:      strings.TrimSpace(strArg(args, "model_route")),
		ModelOverride:   strings.TrimSpace(strArg(args, "model_override")),
		RuntimeKind:     strings.TrimSpace(strArg(args, "runtime_kind")),
		ExternalHarness: strings.TrimSpace(strArg(args, "external_harness")),
		MachinePool:     strings.TrimSpace(strArg(args, "machine_pool")),
		HarnessID:       strings.TrimSpace(strArg(args, "harness_id")),
		MCPPolicy:       mp,
		Brief:           strings.TrimSpace(strArg(args, "brief")),
		ExplicitFields:  explicit,
	}, nil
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

	body := strings.TrimSpace(strArg(args, "body"))
	if body == "" {
		body = strings.TrimSpace(strArg(args, "message"))
	}
	taskID := strings.TrimSpace(strArg(args, "task_id"))
	rawParticipants, hasParticipants := args["participants"]
	swarmRef := strings.TrimSpace(strArg(args, "swarm_id"))
	if swarmRef == "" && !hasParticipants {
		swarmRef = strings.TrimSpace(strArg(args, "slug"))
	}

	// Ad-hoc launch (no template needed) when participants are provided or no swarm_id/slug is given.
	if swarmRef == "" {
		items, ok := rawParticipants.([]any)
		if !ok || len(items) == 0 {
			return toolError("provide swarm_id (to launch from a template) or participants (to launch an ad-hoc swarm)")
		}
		peers := make([]channels.AddSwarmPeerInput, 0, len(items))
		for _, item := range items {
			obj, ok := item.(map[string]any)
			if !ok {
				return toolError("each participant must be an object")
			}
			peerIn, err := decodeAddSwarmPeerArgs(obj)
			if err != nil {
				return toolError(err.Error())
			}
			peers = append(peers, peerIn)
		}
		var personal *bool
		if raw, ok := args["personal"].(bool); ok {
			personal = &raw
		}
		inst, shouldDispatch, err := mgr.CreateAdHocSwarmInstance(ctx, actor.OrgID, actor.UserID, isAdmin, channels.CreateAdHocSwarmInput{
			Personal:     personal,
			TeamID:       strings.TrimSpace(strArg(args, "team_id")),
			Label:        strings.TrimSpace(strArg(args, "label")),
			Slug:         strings.TrimSpace(strArg(args, "slug")),
			Instructions: strings.TrimSpace(strArg(args, "instructions")),
			MachinePool:  strings.TrimSpace(strArg(args, "machine_pool")),
			TaskID:       taskID,
			Message:      body,
			Participants: peers,
		})
		if err != nil {
			return toolError(err.Error())
		}
		if shouldDispatch {
			go disp.RunPendingPeers(actor.OrgID, inst.ID)
		}
		return toolJSON(map[string]any{
			"instance_id": inst.ID,
			"slug":        inst.Slug,
			"label":       inst.Label,
			"personal":    inst.Personal,
			"instance":    inst,
			"url":         swarmInstanceURL(inst.ID),
		})
	}

	sw, err := mgr.CheckSwarmAccess(ctx, actor.OrgID, actor.UserID, isAdmin, swarmRef, false)
	if err != nil {
		return toolError(err.Error())
	}
	var opts channels.DirectSwarmStartOptions
	if v, ok := args["label"].(string); ok {
		opts.Label = &v
	}
	if v, ok := args["instructions"].(string); ok {
		opts.Instructions = &v
	}
	if v, ok := args["machine_pool"].(string); ok {
		opts.MachinePool = &v
	}
	instanceID, err := mgr.StartDirectSwarmWithOptions(ctx, actor.OrgID, actor.UserID, isAdmin, sw.ID, body, taskID, opts)
	if err != nil {
		return toolError(err.Error())
	}
	go disp.RunPendingPeers(actor.OrgID, instanceID)

	slug := ""
	label := sw.Label
	if inst, gErr := mgr.GetSwarmInstance(ctx, actor.OrgID, actor.UserID, isAdmin, instanceID, channels.SwarmPeerQuery{}); gErr == nil && inst != nil {
		slug = inst.Slug
		if inst.Label != "" {
			label = inst.Label
		}
	}
	return toolJSON(map[string]any{
		"instance_id": instanceID,
		"slug":        slug,
		"label":       label,
		"personal":    sw.Personal,
		"url":         swarmInstanceURL(instanceID),
		"swarm_url":   swarmTemplateURL(sw.ID),
	})
}

func (h *Handler) callSwarmInstanceUpdate(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	mgr := h.swarmManager()
	if mgr == nil {
		return toolError("swarm management is not configured on this server")
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	instanceID := strings.TrimSpace(strArg(args, "instance_id"))
	var patch channels.UpdateSwarmInstanceInput
	if v, ok := args["label"].(string); ok {
		patch.Label = &v
	}
	if v, ok := args["instructions"].(string); ok {
		patch.Instructions = &v
	}
	if v, ok := args["machine_pool"].(string); ok {
		patch.MachinePool = &v
	}
	updated, err := mgr.UpdateSwarmInstance(ctx, actor.OrgID, actor.UserID, isAdmin, instanceID, patch)
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(map[string]any{
		"instance": updated,
		"url":      swarmInstanceURL(instanceID),
	})
}

func (h *Handler) callSwarmInstanceAddPeer(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	mgr := h.swarmManager()
	if mgr == nil {
		return toolError("swarm management is not configured on this server")
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	instanceID := strings.TrimSpace(strArg(args, "instance_id"))
	if _, err := mgr.CheckSwarmInstanceAccess(ctx, actor.OrgID, actor.UserID, isAdmin, instanceID, true); err != nil {
		return toolError(err.Error())
	}
	in, err := decodeAddSwarmPeerArgs(args)
	if err != nil {
		return toolError(err.Error())
	}
	if in.ProfileID != "" || in.ProfileSlug != "" {
		if err := mgr.CanUserAccessProfile(ctx, actor.OrgID, actor.UserID, isAdmin, in.ProfileID, in.ProfileSlug); err != nil {
			return toolError(err.Error())
		}
	}
	shouldStart := false
	if raw, ok := args["start"].(bool); ok {
		shouldStart = raw
	}
	in.CallerUserID = actor.UserID
	in.CallerIsAdmin = isAdmin
	in.Start = shouldStart

	peer, err := mgr.AddSwarmPeer(ctx, actor.OrgID, instanceID, in)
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
}

func (h *Handler) callSwarmInstanceUpdatePeer(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	mgr := h.swarmManager()
	if mgr == nil {
		return toolError("swarm management is not configured on this server")
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	instanceID := strings.TrimSpace(strArg(args, "instance_id"))
	peerRef := strings.TrimSpace(strArg(args, "peer"))
	if peerRef == "" {
		return toolError("peer handle or UUID is required")
	}
	var patch channels.UpdateSwarmPeerInput
	if v, ok := args["status"].(string); ok {
		patch.Status = &v
	}
	if v, ok := args["handle"].(string); ok {
		patch.Handle = &v
	}
	if v, ok := args["brief"].(string); ok {
		patch.Brief = &v
	}
	if v, ok := args["label"].(string); ok {
		patch.Label = &v
	}
	if v, ok := args["role_summary"].(string); ok {
		patch.RoleSummary = &v
	}
	if v, ok := args["description"].(string); ok {
		patch.Description = &v
	}
	if v, ok := args["system_prompt"].(string); ok {
		patch.SystemPrompt = &v
	}
	if v, ok := args["model_route"].(string); ok {
		patch.ModelRoute = &v
	}
	if v, ok := args["runtime_kind"].(string); ok {
		patch.RuntimeKind = &v
	}
	if v, ok := args["external_harness"].(string); ok {
		patch.ExternalHarness = &v
	}
	if v, ok := args["machine_pool"].(string); ok {
		patch.MachinePool = &v
	}
	if v, ok := args["harness_id"].(string); ok {
		patch.HarnessID = &v
	}
	if raw, ok := args["mcp_policy"]; ok && raw != nil {
		mp, err := decodeMCPPolicyArg(raw)
		if err != nil {
			return toolError(err.Error())
		}
		patch.MCPPolicy = mp
	}
	updated, shouldDispatch, err := mgr.UpdateSwarmPeer(ctx, actor.OrgID, actor.UserID, isAdmin, instanceID, peerRef, patch)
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
}

func (h *Handler) callSwarmInstanceSaveTemplate(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	mgr := h.swarmManager()
	if mgr == nil {
		return toolError("swarm management is not configured on this server")
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	instanceID := strings.TrimSpace(strArg(args, "instance_id"))
	created, err := mgr.SaveSwarmInstanceAsTemplate(ctx, actor.OrgID, actor.UserID, isAdmin, instanceID, channels.SaveSwarmInstanceAsTemplateInput{
		Label:       strArg(args, "label"),
		Slug:        strArg(args, "slug"),
		Description: strArg(args, "description"),
		TeamID:      strArg(args, "team_id"),
	})
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(map[string]any{
		"swarm": created,
		"url":   swarmTemplateURL(created.ID),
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
		return h.callSwarmInstanceAddPeer(ctx, actor, args)
	default:
		return toolError("action must be one of: pause, resume, end, add_peer, set_peer_status")
	}
}
