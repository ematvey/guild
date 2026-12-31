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
			Description: "List enrolled Team Machines in the organization with online/offline status, pool, OS, GPU/disk hardware telemetry, active run load, and installed external harnesses (with health status and model counts). Use this before assigning or running hardware- or harness-dependent work.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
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
		return toolError("team machines listing is not configured on this server")
	}
	executors, err := h.deps.Machines.ListTeamExecutors(ctx, actor.OrgID)
	if err != nil {
		return toolError("failed to list team machines: " + err.Error())
	}

	statusFilter := strings.ToLower(strings.TrimSpace(strArg(args, "status")))
	harnessFilter := strings.ToLower(strings.TrimSpace(strArg(args, "harness")))
	poolFilter := strings.TrimSpace(strArg(args, "pool"))

	out := make([]machineSummary, 0, len(executors))
	for _, ex := range executors {
		online := ex.Online
		if h.deps.MachineOnline != nil {
			online = h.deps.MachineOnline(ex.MachineID)
		}
		status := "offline"
		if online {
			status = "online"
		}
		if statusFilter != "" && status != statusFilter {
			continue
		}

		label := ""
		if ex.Label != nil {
			label = strings.TrimSpace(*ex.Label)
		}
		hostname := ""
		if ex.DeviceName != nil {
			hostname = strings.TrimSpace(*ex.DeviceName)
		}
		name := ex.MachineID
		if label != "" {
			name = label
		} else if hostname != "" {
			name = hostname
		}

		if poolFilter != "" &&
			ex.MachineID != poolFilter &&
			!strings.EqualFold(strings.TrimSpace(ex.Pool), poolFilter) &&
			!strings.EqualFold(label, poolFilter) {
			continue
		}

		harnesses := make([]machineHarnessSummary, 0, len(ex.Harnesses))
		matchedHarness := harnessFilter == ""
		for _, hh := range ex.Harnesses {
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
			continue
		}

		summary := machineSummary{
			ID:                ex.MachineID,
			Name:              name,
			Label:             label,
			Hostname:          hostname,
			Pool:              strings.TrimSpace(ex.Pool),
			Status:            status,
			Online:            online,
			ActiveRuns:        ex.Telemetry.ActiveRuns,
			MaxConcurrentRuns: ex.MaxConcurrentRuns,
			GPUs:              ex.Telemetry.GPUs,
			Disks:             ex.Telemetry.Disks,
			Harnesses:         harnesses,
			LastSeenAt:        ex.LastSeenAt,
		}
		if ex.OS != nil {
			summary.OS = strings.TrimSpace(*ex.OS)
		}
		if ex.OSVersion != nil {
			summary.OSVersion = strings.TrimSpace(*ex.OSVersion)
		}
		if ex.AppVersion != nil {
			summary.AppVersion = strings.TrimSpace(*ex.AppVersion)
		}
		out = append(out, summary)
	}

	return toolJSON(map[string]any{
		"machines": out,
		"count":    len(out),
	})
}
