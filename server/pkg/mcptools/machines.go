package mcptools

import (
	"context"
	"strings"

	"guild.dev/server/pkg/machines"
)

// TeamMachinesLister is the narrow boundary implemented by machines.Store for
// inspecting enrolled org-owned Team Machines.
type TeamMachinesLister interface {
	ListTeamExecutors(ctx context.Context, orgID string) ([]machines.TeamExecutor, error)
}

// PersonalMachinesLister is an optional extension implemented by machines.Store
// for listing a Member's own connected personal machines and discovered harnesses.
type PersonalMachinesLister interface {
	ListForUser(ctx context.Context, orgID, userID string) ([]machines.MachineRow, error)
}

// MachineOnlineChecker reports whether a machine currently has an active socket.
type MachineOnlineChecker func(machineID string) bool

type machineHarnessSummary struct {
	Name         string   `json:"name"`
	DisplayName  string   `json:"display_name,omitempty"`
	Installed    bool     `json:"installed"`
	Status       string   `json:"status"`
	Healthy      bool     `json:"healthy"`
	ModelsCount  int      `json:"models_count"`
	Models       []string `json:"models,omitempty"`
	RemainingPct *float64 `json:"remaining_pct,omitempty"`
	Error        string   `json:"error,omitempty"`
}

type machineSummary struct {
	ID                string                   `json:"id"`
	Scope             string                   `json:"scope"` // "personal" | "team"
	Name              string                   `json:"name"`
	Label             string                   `json:"label,omitempty"`
	Hostname          string                   `json:"hostname,omitempty"`
	Pool              string                   `json:"pool,omitempty"`
	Status            string                   `json:"status"` // "online" | "offline"
	Online            bool                     `json:"online"`
	OS                string                   `json:"os,omitempty"`
	OSVersion         string                   `json:"os_version,omitempty"`
	AppVersion        string                   `json:"app_version,omitempty"`
	ActiveRuns        int                      `json:"active_runs"`
	MaxConcurrentRuns int                      `json:"max_concurrent_runs"`
	GPUs              []machines.GPUTelemetry  `json:"gpus,omitempty"`
	Disks             []machines.DiskTelemetry `json:"disks,omitempty"`
	Harnesses         []machineHarnessSummary  `json:"harnesses"`
	LastSeenAt        string                   `json:"last_seen_at,omitempty"`
}

func machineToolDefinitions() []toolDefinition {
	return []toolDefinition{
		{
			Name:        "list_machines",
			Description: "List your connected personal Machines (scope='personal') and enrolled org Team Machines (scope='team') with online/offline status, pool, OS, GPU/disk hardware telemetry, active run load, and discovered external harnesses (with health status and available models). Use this before creating or running swarms or hardware-/harness-dependent work.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"scope": map[string]any{
						"type":        "string",
						"enum":        []string{"all", "personal", "team"},
						"description": "Optional scope filter: 'personal' for your own connected machines, 'team' for org Team Machines, or 'all' (default).",
					},
					"status": map[string]any{
						"type":        "string",
						"enum":        []string{"online", "offline"},
						"description": "Optional status filter ('online' or 'offline').",
					},
					"harness": map[string]any{
						"type":        "string",
						"description": "Optional external harness filter (e.g. 'claude', 'codex', 'pi', 'agy').",
					},
					"pool": map[string]any{
						"type":        "string",
						"description": "Optional pool tag or machine ID filter.",
					},
				},
			},
		},
	}
}

func (h *Handler) callListMachines(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.Machines == nil {
		return toolError("machines listing is not configured on this server")
	}

	scopeFilter := strings.ToLower(strings.TrimSpace(strArg(args, "scope")))
	statusFilter := strings.ToLower(strings.TrimSpace(strArg(args, "status")))
	harnessFilter := strings.ToLower(strings.TrimSpace(strArg(args, "harness")))
	poolFilter := strings.TrimSpace(strArg(args, "pool"))

	out := make([]machineSummary, 0)

	appendMachine := func(scope, id, label, hostname, pool string, osName, osVer, appVer *string, online bool, activeRuns, maxRuns int, gpus []machines.GPUTelemetry, disks []machines.DiskTelemetry, rawHarnesses []machines.HarnessHealth, lastSeen string) {
		if h.deps.MachineOnline != nil {
			online = h.deps.MachineOnline(id)
		}
		status := "offline"
		if online {
			status = "online"
		}
		if statusFilter != "" && status != statusFilter {
			return
		}
		name := id
		if label != "" {
			name = label
		} else if hostname != "" {
			name = hostname
		}
		if poolFilter != "" &&
			id != poolFilter &&
			!strings.EqualFold(pool, poolFilter) &&
			!strings.EqualFold(label, poolFilter) &&
			!strings.EqualFold(hostname, poolFilter) {
			return
		}
		harnesses := make([]machineHarnessSummary, 0, len(rawHarnesses))
		matchedHarness := harnessFilter == ""
		for _, hh := range rawHarnesses {
			if harnessFilter != "" && strings.EqualFold(strings.TrimSpace(hh.Harness), harnessFilter) {
				matchedHarness = true
			}
			_, healthy := machines.HarnessIsHealthy([]machines.HarnessHealth{hh}, hh.Harness)
			harnesses = append(harnesses, machineHarnessSummary{
				Name:         hh.Harness,
				DisplayName:  hh.DisplayName,
				Installed:    hh.Installed,
				Status:       hh.Status,
				Healthy:      healthy,
				ModelsCount:  len(hh.Models),
				Models:       hh.Models,
				RemainingPct: hh.RemainingPct,
				Error:        hh.Error,
			})
		}
		if !matchedHarness {
			return
		}
		summary := machineSummary{
			ID:                id,
			Scope:             scope,
			Name:              name,
			Label:             label,
			Hostname:          hostname,
			Pool:              pool,
			Status:            status,
			Online:            online,
			ActiveRuns:        activeRuns,
			MaxConcurrentRuns: maxRuns,
			GPUs:              gpus,
			Disks:             disks,
			Harnesses:         harnesses,
			LastSeenAt:        lastSeen,
		}
		if osName != nil {
			summary.OS = strings.TrimSpace(*osName)
		}
		if osVer != nil {
			summary.OSVersion = strings.TrimSpace(*osVer)
		}
		if appVer != nil {
			summary.AppVersion = strings.TrimSpace(*appVer)
		}
		out = append(out, summary)
	}

	if scopeFilter != "team" && !actor.External && strings.TrimSpace(actor.UserID) != "" {
		if personalLister, ok := h.deps.Machines.(PersonalMachinesLister); ok {
			if rows, err := personalLister.ListForUser(ctx, actor.OrgID, actor.UserID); err == nil {
				for _, m := range rows {
					label := ""
					if m.Label != nil {
						label = strings.TrimSpace(*m.Label)
					}
					hostname := ""
					if m.DeviceName != nil {
						hostname = strings.TrimSpace(*m.DeviceName)
					}
					appendMachine("personal", m.MachineID, label, hostname, "", m.OS, m.OSVersion, m.AppVersion, m.Online, 0, 0, nil, nil, m.Harnesses, m.LastSeenAt)
				}
			}
		}
	}

	if scopeFilter != "personal" {
		executors, err := h.deps.Machines.ListTeamExecutors(ctx, actor.OrgID)
		if err != nil {
			return toolError("failed to list team machines: " + err.Error())
		}
		for _, ex := range executors {
			label := ""
			if ex.Label != nil {
				label = strings.TrimSpace(*ex.Label)
			}
			hostname := ""
			if ex.DeviceName != nil {
				hostname = strings.TrimSpace(*ex.DeviceName)
			}
			appendMachine("team", ex.MachineID, label, hostname, strings.TrimSpace(ex.Pool), ex.OS, ex.OSVersion, ex.AppVersion, ex.Online, ex.Telemetry.ActiveRuns, ex.MaxConcurrentRuns, ex.Telemetry.GPUs, ex.Telemetry.Disks, ex.Harnesses, ex.LastSeenAt)
		}
	}

	return toolJSON(map[string]any{
		"machines": out,
		"count":    len(out),
	})
}
