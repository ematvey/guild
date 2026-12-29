package machines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// HarnessHealthStatus values reported by a Team Machine runner.
const (
	HarnessStatusHealthy     = "healthy"
	HarnessStatusExpired     = "expired"
	HarnessStatusRateLimited = "rate_limited"
	HarnessStatusOutOfUsage  = "out_of_usage"
	HarnessStatusUnavailable = "unavailable"
)

// GPUTelemetry captures live hardware utilization for one GPU on a Team Machine.
type GPUTelemetry struct {
	Index        int    `json:"index"`
	Name         string `json:"name"`
	VRAMUsedMiB  int64  `json:"vram_used_mib"`
	VRAMTotalMiB int64  `json:"vram_total_mib"`
	UtilPct      int    `json:"util_pct"`
	TempC        int    `json:"temp_c,omitempty"`
}

// DiskTelemetry captures free/total disk headroom for one mount point.
type DiskTelemetry struct {
	Mount      string `json:"mount"`
	FreeBytes  int64  `json:"free_bytes"`
	TotalBytes int64  `json:"total_bytes"`
}

// MachineTelemetry holds live hardware and load telemetry for a Team Machine.
type MachineTelemetry struct {
	GPUs       []GPUTelemetry  `json:"gpus,omitempty"`
	Disks      []DiskTelemetry `json:"disks,omitempty"`
	ActiveRuns int             `json:"active_runs"`
	UpdatedAt  string          `json:"updated_at,omitempty"`
}

// HarnessHealth reports sign-in status, discovered models, and remaining usage
// quota for one external CLI/ACP harness (`agy`, `claude`, `codex`, `pi`) on a Team Machine.
type HarnessHealth struct {
	Harness      string   `json:"harness"`
	DisplayName  string   `json:"display_name,omitempty"`
	Installed    bool     `json:"installed"`
	BinaryPath   string   `json:"binary_path,omitempty"`
	Status       string   `json:"status"` // healthy | expired | rate_limited | out_of_usage | unavailable
	SignedIn     bool     `json:"signed_in"`
	Models       []string `json:"models,omitempty"`
	RemainingPct *float64 `json:"remaining_pct,omitempty"`
	ResetAt      string   `json:"reset_at,omitempty"`
	AccountLabel string   `json:"account_label,omitempty"`
	Error        string   `json:"error,omitempty"`
}

// HarnessAlertTransition records one edge-triggered state change for a harness.
type HarnessAlertTransition struct {
	MachineID      string
	MachineLabel   string
	Harness        string
	PreviousStatus string
	CurrentStatus  string
	Message        string
	PostedChannels []string
}

// ChannelAlertPoster posts automatic machine/harness health alerts into Guild channels.
type ChannelAlertPoster interface {
	PostHarnessAlert(ctx context.Context, orgID, channelID, body string) error
}

func isBadHarnessStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case HarnessStatusExpired, HarnessStatusRateLimited, HarnessStatusOutOfUsage, HarnessStatusUnavailable:
		return true
	default:
		return false
	}
}

func normalizeHarnessStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case HarnessStatusHealthy:
		return HarnessStatusHealthy
	case HarnessStatusExpired:
		return HarnessStatusExpired
	case HarnessStatusRateLimited:
		return HarnessStatusRateLimited
	case HarnessStatusOutOfUsage:
		return HarnessStatusOutOfUsage
	case HarnessStatusUnavailable:
		return HarnessStatusUnavailable
	default:
		return HarnessStatusUnavailable
	}
}

// FormatHarnessAlertMessage builds a concise, plain-text channel alert message
// for an edge-triggered harness status transition.
func FormatHarnessAlertMessage(machineLabel string, h HarnessHealth, prevStatus string) string {
	if machineLabel == "" {
		machineLabel = "team-machine"
	}
	if !isBadHarnessStatus(h.Status) {
		return fmt.Sprintf("Harness `%s` on **%s** recovered (`%s` -> `healthy`).", h.Harness, machineLabel, prevStatus)
	}
	var detail string
	switch h.Status {
	case HarnessStatusExpired:
		detail = "sign-in/auth expired — re-authentication required"
	case HarnessStatusRateLimited:
		detail = "rate-limited"
	case HarnessStatusOutOfUsage:
		detail = "usage quota exhausted"
	default:
		detail = "unavailable"
	}
	if h.Error != "" {
		detail += " (" + truncateUTF8(strings.TrimSpace(h.Error), 160) + ")"
	}
	if h.ResetAt != "" {
		detail += ", resets at " + h.ResetAt
	}
	return fmt.Sprintf("Harness `%s` on **%s** is **%s**: %s.", h.Harness, machineLabel, h.Status, detail)
}

// ResolveAlertChannels returns the Guild channel IDs that should receive
// automatic harness-health alerts for machineID:
//  1. If machines.alert_channel_id is pinned, returns that channel (if active).
//  2. Otherwise, when machines.allow_channels is true, resolves all active
//     channels shared with machines.allowed_teams via channel_access.
func (s *Store) ResolveAlertChannels(ctx context.Context, orgID, machineID string) (machineLabel string, channelIDs []string, err error) {
	if s == nil || s.pool == nil {
		return "", nil, nil
	}
	var label, deviceName *string
	var alertChannelID *string
	var allowedTeams []string
	var allowChannels bool
	err = s.pool.QueryRow(ctx, `
		SELECT label, device_name, alert_channel_id::text, COALESCE(allowed_teams, '{}'), allow_channels
		FROM machines
		WHERE org_id = $1::uuid AND machine_id = $2`,
		orgID, machineID,
	).Scan(&label, &deviceName, &alertChannelID, &allowedTeams, &allowChannels)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil, errNotFound("no such machine")
	}
	if err != nil {
		return "", nil, err
	}
	machineLabel = machineID
	if label != nil && strings.TrimSpace(*label) != "" {
		machineLabel = strings.TrimSpace(*label)
	} else if deviceName != nil && strings.TrimSpace(*deviceName) != "" {
		machineLabel = strings.TrimSpace(*deviceName)
	}

	if alertChannelID != nil && strings.TrimSpace(*alertChannelID) != "" {
		var activeID string
		qErr := s.pool.QueryRow(ctx, `
			SELECT id::text FROM channels
			WHERE id = $1::uuid AND org_id = $2::uuid AND deleted_at IS NULL AND archived = false`,
			*alertChannelID, orgID,
		).Scan(&activeID)
		if qErr == nil && activeID != "" {
			return machineLabel, []string{activeID}, nil
		}
	}

	if !allowChannels {
		return machineLabel, nil, nil
	}

	var rows pgx.Rows
	if len(allowedTeams) > 0 {
		rows, err = s.pool.Query(ctx, `
			SELECT DISTINCT c.id::text
			FROM channels c
			JOIN channel_access ca ON ca.channel_id = c.id
			JOIN teams t ON t.id = ca.team_id
			WHERE c.org_id = $1::uuid
			  AND c.deleted_at IS NULL
			  AND c.archived = false
			  AND (t.id::text = ANY($2) OR lower(t.name) = ANY(SELECT lower(x) FROM unnest($2::text[]) x))
			ORDER BY c.id::text ASC`,
			orgID, allowedTeams,
		)
	} else {
		rows, err = s.pool.Query(ctx, `
			SELECT id::text
			FROM channels
			WHERE org_id = $1::uuid AND deleted_at IS NULL AND archived = false AND visibility = 'org'
			ORDER BY id::text ASC`,
			orgID,
		)
	}
	if err != nil {
		return machineLabel, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid string
		if err := rows.Scan(&cid); err != nil {
			return machineLabel, nil, err
		}
		channelIDs = append(channelIDs, cid)
	}
	return machineLabel, channelIDs, rows.Err()
}

// RecordTelemetry persists live GPU/disk and external harness health telemetry
// for machineID, and emits edge-triggered channel alerts whenever a harness
// transitions into or out of a bad state (expired / rate_limited / out_of_usage).
func (s *Store) RecordTelemetry(
	ctx context.Context,
	orgID, machineID string,
	telemetry MachineTelemetry,
	harnesses []HarnessHealth,
	alerter ChannelAlertPoster,
) ([]HarnessAlertTransition, error) {
	if s == nil || s.pool == nil {
		return nil, errInternal("machines store unavailable")
	}
	machineID = strings.TrimSpace(machineID)
	if machineID == "" {
		return nil, errBadRequest("invalid machine id")
	}
	now := time.Now().UTC()
	telemetry.UpdatedAt = now.Format(time.RFC3339Nano)
	for i := range harnesses {
		harnesses[i].Harness = strings.ToLower(strings.TrimSpace(harnesses[i].Harness))
		harnesses[i].Status = normalizeHarnessStatus(harnesses[i].Status)
	}

	telBytes, err := json.Marshal(telemetry)
	if err != nil {
		return nil, err
	}
	harBytes, err := json.Marshal(harnesses)
	if err != nil {
		return nil, err
	}

	tag, err := s.pool.Exec(ctx, `
		UPDATE machines
		SET telemetry_json = $3::jsonb,
		    harness_status_json = $4::jsonb,
		    telemetry_updated_at = $5,
		    last_seen_at = $5
		WHERE org_id = $1::uuid AND machine_id = $2`,
		orgID, machineID, string(telBytes), string(harBytes), now,
	)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, errNotFound("no such machine")
	}

	if len(harnesses) == 0 {
		return nil, nil
	}

	machineLabel, targetChannels, _ := s.ResolveAlertChannels(ctx, orgID, machineID)
	var transitions []HarnessAlertTransition

	for _, h := range harnesses {
		if h.Harness == "" || !h.Installed {
			continue
		}
		var prevStatus string
		err := s.pool.QueryRow(ctx, `
			SELECT last_status FROM machine_harness_alerts
			WHERE org_id = $1::uuid AND machine_id = $2 AND harness = $3`,
			orgID, machineID, h.Harness,
		).Scan(&prevStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			prevStatus = HarnessStatusHealthy
		} else if err != nil {
			return transitions, err
		}

		if prevStatus == h.Status {
			continue
		}

		// Record the new status edge.
		shouldPost := isBadHarnessStatus(h.Status) || (isBadHarnessStatus(prevStatus) && !isBadHarnessStatus(h.Status))
		var alertedAt *time.Time
		if shouldPost {
			alertedAt = &now
		}
		msg := FormatHarnessAlertMessage(machineLabel, h, prevStatus)
		_, err = s.pool.Exec(ctx, `
			INSERT INTO machine_harness_alerts (org_id, machine_id, harness, last_status, last_message, last_alerted_at, updated_at)
			VALUES ($1::uuid, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (org_id, machine_id, harness) DO UPDATE
				SET last_status = EXCLUDED.last_status,
				    last_message = EXCLUDED.last_message,
				    last_alerted_at = COALESCE(EXCLUDED.last_alerted_at, machine_harness_alerts.last_alerted_at),
				    updated_at = EXCLUDED.updated_at`,
			orgID, machineID, h.Harness, h.Status, msg, alertedAt, now,
		)
		if err != nil {
			return transitions, err
		}

		if !shouldPost {
			continue
		}
		tr := HarnessAlertTransition{
			MachineID:      machineID,
			MachineLabel:   machineLabel,
			Harness:        h.Harness,
			PreviousStatus: prevStatus,
			CurrentStatus:  h.Status,
			Message:        msg,
		}
		if alerter != nil {
			for _, chID := range targetChannels {
				if postErr := alerter.PostHarnessAlert(ctx, orgID, chID, msg); postErr == nil {
					tr.PostedChannels = append(tr.PostedChannels, chID)
				}
			}
		}
		transitions = append(transitions, tr)
	}
	return transitions, nil
}

// SelectTeamExecutorForHarness picks the best online org Team Executor matching
// pool (or machineID) that has the requested external harness in healthy status.
func (s *Store) SelectTeamExecutorForHarness(
	ctx context.Context,
	orgID, poolOrMachine, harness string,
	isOnline func(machineID string) bool,
) (*TeamExecutor, error) {
	executors, err := s.ListTeamExecutors(ctx, orgID)
	if err != nil {
		return nil, err
	}
	poolOrMachine = strings.TrimSpace(poolOrMachine)
	harness = strings.ToLower(strings.TrimSpace(harness))

	var best *TeamExecutor
	bestScore := -1.0
	for i := range executors {
		ex := &executors[i]
		if isOnline != nil && !isOnline(ex.MachineID) {
			continue
		}
		if poolOrMachine != "" && ex.MachineID != poolOrMachine && !strings.EqualFold(ex.Pool, poolOrMachine) {
			continue
		}
		score := 100.0
		if harness != "" && len(ex.Harnesses) > 0 {
			foundHealthy := false
			for _, h := range ex.Harnesses {
				if strings.EqualFold(h.Harness, harness) {
					if isBadHarnessStatus(h.Status) {
						foundHealthy = false
						break
					}
					foundHealthy = true
					if h.RemainingPct != nil {
						score = *h.RemainingPct
					}
					break
				}
			}
			if !foundHealthy {
				continue
			}
		}
		// Prefer machines with fewer active runs.
		score -= float64(ex.Telemetry.ActiveRuns) * 10.0
		if best == nil || score > bestScore {
			best = ex
			bestScore = score
		}
	}
	if best == nil {
		return nil, fmt.Errorf("no online healthy team executor available for pool=%q harness=%q", poolOrMachine, harness)
	}
	return best, nil
}
