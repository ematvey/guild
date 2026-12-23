package gateway

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

func clampDays(days, def, max int) int {
	if days <= 0 {
		return def
	}
	if days > max {
		return max
	}
	return days
}

func roundMsPtr(v *float64) *int {
	if v == nil {
		return nil
	}
	n := int(math.Round(*v))
	return &n
}

// GetUsageSummary returns per-integration and org-wide tool call analytics over the last N days.
func (s *Store) GetUsageSummary(ctx context.Context, orgID string, days int) (*UsageSummaryResponse, error) {
	days = clampDays(days, 30, 90)
	since := time.Now().UTC().AddDate(0, 0, -(days - 1)).Truncate(24 * time.Hour)

	res := &UsageSummaryResponse{
		Days:  days,
		Items: []IntegrationUsageSummaryItem{},
	}

	// Org-wide totals
	var p50, p95 *float64
	if err := s.pool.QueryRow(ctx, `
		SELECT
			COUNT(*)::int,
			COUNT(*) FILTER (WHERE outcome <> 'ok' AND outcome <> 'approval_required')::int,
			percentile_cont(0.50) WITHIN GROUP (ORDER BY latency_ms) FILTER (WHERE latency_ms > 0),
			percentile_cont(0.95) WITHIN GROUP (ORDER BY latency_ms) FILTER (WHERE latency_ms > 0),
			COUNT(DISTINCT user_id) FILTER (WHERE user_id IS NOT NULL)::int
		FROM integration_audit_events
		WHERE org_id = $1::uuid AND created_at >= $2
	`, orgID, since).Scan(&res.Totals.Calls, &res.Totals.Errors, &p50, &p95, &res.Totals.People); err != nil {
		return nil, err
	}
	res.Totals.P50Ms = roundMsPtr(p50)
	res.Totals.P95Ms = roundMsPtr(p95)

	// Per-integration totals
	rows, err := s.pool.Query(ctx, `
		SELECT
			integration_name,
			COUNT(*)::int,
			COUNT(*) FILTER (WHERE outcome <> 'ok' AND outcome <> 'approval_required')::int,
			COUNT(DISTINCT user_id) FILTER (WHERE user_id IS NOT NULL)::int,
			percentile_cont(0.50) WITHIN GROUP (ORDER BY latency_ms) FILTER (WHERE latency_ms > 0),
			percentile_cont(0.95) WITHIN GROUP (ORDER BY latency_ms) FILTER (WHERE latency_ms > 0)
		FROM integration_audit_events
		WHERE org_id = $1::uuid AND created_at >= $2
		GROUP BY integration_name
		ORDER BY COUNT(*) DESC, integration_name ASC
	`, orgID, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	bySlug := map[string]*IntegrationUsageSummaryItem{}
	order := []string{}
	for rows.Next() {
		var item IntegrationUsageSummaryItem
		var ip50, ip95 *float64
		if err := rows.Scan(&item.Slug, &item.Calls, &item.Errors, &item.People, &ip50, &ip95); err != nil {
			return nil, err
		}
		item.P50Ms = roundMsPtr(ip50)
		item.P95Ms = roundMsPtr(ip95)
		item.ByDay = []IntegrationUsageDay{}
		cp := item
		bySlug[item.Slug] = &cp
		order = append(order, item.Slug)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Daily buckets per integration for sparklines
	dRows, err := s.pool.Query(ctx, `
		SELECT
			integration_name,
			to_char(date_trunc('day', created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS day,
			COUNT(*)::int,
			COUNT(*) FILTER (WHERE outcome <> 'ok' AND outcome <> 'approval_required')::int
		FROM integration_audit_events
		WHERE org_id = $1::uuid AND created_at >= $2
		GROUP BY integration_name, day
		ORDER BY integration_name ASC, day ASC
	`, orgID, since)
	if err != nil {
		return nil, err
	}
	defer dRows.Close()
	for dRows.Next() {
		var slug string
		var d IntegrationUsageDay
		if err := dRows.Scan(&slug, &d.Day, &d.Calls, &d.Errors); err != nil {
			return nil, err
		}
		if item, ok := bySlug[slug]; ok {
			item.ByDay = append(item.ByDay, d)
		}
	}
	if err := dRows.Err(); err != nil {
		return nil, err
	}

	for _, slug := range order {
		res.Items = append(res.Items, *bySlug[slug])
	}
	return res, nil
}

// GetIntegrationUsage returns detailed windowed tool usage, latency, per-tool/per-person breakdowns,
// and recent failures for one Integration.
func (s *Store) GetIntegrationUsage(ctx context.Context, orgID, slug string, days int) (*IntegrationUsageResponse, error) {
	days = clampDays(days, 30, 90)
	since := time.Now().UTC().AddDate(0, 0, -(days - 1)).Truncate(24 * time.Hour)

	res := &IntegrationUsageResponse{
		Integration:    slug,
		Days:           days,
		ByDay:          []IntegrationUsageDay{},
		ByTool:         []IntegrationUsageTool{},
		ByPerson:       []IntegrationUsagePerson{},
		RecentFailures: []IntegrationUsageFailure{},
	}

	// 1. Totals
	var p50, p95 *float64
	if err := s.pool.QueryRow(ctx, `
		SELECT
			COUNT(*)::int,
			COUNT(*) FILTER (WHERE outcome <> 'ok' AND outcome <> 'approval_required')::int,
			percentile_cont(0.50) WITHIN GROUP (ORDER BY latency_ms) FILTER (WHERE latency_ms > 0),
			percentile_cont(0.95) WITHIN GROUP (ORDER BY latency_ms) FILTER (WHERE latency_ms > 0),
			COUNT(DISTINCT user_id) FILTER (WHERE user_id IS NOT NULL)::int
		FROM integration_audit_events
		WHERE org_id = $1::uuid AND integration_name = $2 AND created_at >= $3
	`, orgID, slug, since).Scan(&res.Totals.Calls, &res.Totals.Errors, &p50, &p95, &res.Totals.People); err != nil {
		return nil, err
	}
	res.Totals.P50Ms = roundMsPtr(p50)
	res.Totals.P95Ms = roundMsPtr(p95)

	// 2. By day
	dayRows, err := s.pool.Query(ctx, `
		SELECT
			to_char(date_trunc('day', created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS day,
			COUNT(*)::int,
			COUNT(*) FILTER (WHERE outcome <> 'ok' AND outcome <> 'approval_required')::int
		FROM integration_audit_events
		WHERE org_id = $1::uuid AND integration_name = $2 AND created_at >= $3
		GROUP BY day
		ORDER BY day ASC
	`, orgID, slug, since)
	if err != nil {
		return nil, err
	}
	defer dayRows.Close()
	for dayRows.Next() {
		var d IntegrationUsageDay
		if err := dayRows.Scan(&d.Day, &d.Calls, &d.Errors); err != nil {
			return nil, err
		}
		res.ByDay = append(res.ByDay, d)
	}
	if err := dayRows.Err(); err != nil {
		return nil, err
	}

	// 3. By tool
	toolRows, err := s.pool.Query(ctx, `
		SELECT
			tool_name,
			COUNT(*)::int,
			COUNT(*) FILTER (WHERE outcome <> 'ok' AND outcome <> 'approval_required')::int,
			percentile_cont(0.95) WITHIN GROUP (ORDER BY latency_ms) FILTER (WHERE latency_ms > 0)
		FROM integration_audit_events
		WHERE org_id = $1::uuid AND integration_name = $2 AND created_at >= $3
		GROUP BY tool_name
		ORDER BY COUNT(*) DESC, tool_name ASC
		LIMIT 50
	`, orgID, slug, since)
	if err != nil {
		return nil, err
	}
	defer toolRows.Close()
	for toolRows.Next() {
		var t IntegrationUsageTool
		var tp95 *float64
		if err := toolRows.Scan(&t.Tool, &t.Calls, &t.Errors, &tp95); err != nil {
			return nil, err
		}
		t.P95Ms = roundMsPtr(tp95)
		res.ByTool = append(res.ByTool, t)
	}
	if err := toolRows.Err(); err != nil {
		return nil, err
	}

	// 4. By person (with current personal connection status)
	personRows, err := s.pool.Query(ctx, `
		SELECT
			COALESCE(e.user_id::text, ''),
			COALESCE(u.email, 'Autonomous / system'),
			COALESCE(u.display_name, ''),
			COALESCE(u.avatar_url, ''),
			COUNT(*)::int,
			COUNT(*) FILTER (WHERE e.outcome <> 'ok' AND e.outcome <> 'approval_required')::int,
			MAX(e.created_at),
			COALESCE(mc.status, '')
		FROM integration_audit_events e
		LEFT JOIN users u ON u.id = e.user_id
		LEFT JOIN member_integration_connections mc
			ON mc.org_id = e.org_id AND mc.user_id = e.user_id AND mc.integration_name = e.integration_name
		WHERE e.org_id = $1::uuid AND e.integration_name = $2 AND e.created_at >= $3
		GROUP BY e.user_id, u.email, u.display_name, u.avatar_url, mc.status
		ORDER BY COUNT(*) DESC, u.email ASC
		LIMIT 50
	`, orgID, slug, since)
	if err != nil {
		return nil, err
	}
	defer personRows.Close()
	for personRows.Next() {
		var p IntegrationUsagePerson
		if err := personRows.Scan(
			&p.UserID, &p.Email, &p.DisplayName, &p.AvatarURL,
			&p.Calls, &p.Errors, &p.LastCallAt, &p.ConnectionStatus,
		); err != nil {
			return nil, err
		}
		res.ByPerson = append(res.ByPerson, p)
	}
	if err := personRows.Err(); err != nil {
		return nil, err
	}

	// 5. Recent failures
	failRows, err := s.pool.Query(ctx, `
		SELECT
			e.id::text,
			e.created_at,
			COALESCE(u.email, ''),
			COALESCE(u.display_name, ''),
			e.tool_name,
			COALESCE(e.connection_name, ''),
			e.via,
			e.outcome,
			COALESCE(NULLIF(e.error_text, ''), e.outcome)
		FROM integration_audit_events e
		LEFT JOIN users u ON u.id = e.user_id
		WHERE e.org_id = $1::uuid
		  AND e.integration_name = $2
		  AND e.created_at >= $3
		  AND e.outcome <> 'ok'
		  AND e.outcome <> 'approval_required'
		ORDER BY e.created_at DESC
		LIMIT 15
	`, orgID, slug, since)
	if err != nil {
		return nil, err
	}
	defer failRows.Close()
	for failRows.Next() {
		var f IntegrationUsageFailure
		if err := failRows.Scan(
			&f.ID, &f.At, &f.UserEmail, &f.DisplayName,
			&f.Tool, &f.ConnectionName, &f.Via, &f.Outcome, &f.Error,
		); err != nil {
			return nil, err
		}
		res.RecentFailures = append(res.RecentFailures, f)
	}
	if err := failRows.Err(); err != nil {
		return nil, err
	}

	return res, nil
}

type orgMemberActivity struct {
	id, email, displayName, avatarURL, role string
	teams                                   []string
	lastActiveAt                            *time.Time
	isActive                                bool
}

func (s *Store) loadOrgMembersWithActivity(ctx context.Context, orgID string, activeDays int) ([]orgMemberActivity, error) {
	activeCutoff := time.Now().UTC().AddDate(0, 0, -activeDays)

	uRows, err := s.pool.Query(ctx, `
		SELECT
			u.id::text,
			u.email,
			COALESCE(u.display_name, ''),
			COALESCE(u.avatar_url, ''),
			u.role,
			NULLIF(GREATEST(
				COALESCE(ue.last_at, '-infinity'::timestamptz),
				COALESCE(ae.last_at, '-infinity'::timestamptz)
			), '-infinity'::timestamptz) AS last_active_at
		FROM users u
		LEFT JOIN (
			SELECT user_id, MAX(created_at) AS last_at
			FROM usage_events
			WHERE org_id = $1::uuid AND user_id IS NOT NULL
			GROUP BY user_id
		) ue ON ue.user_id = u.id
		LEFT JOIN (
			SELECT user_id, MAX(created_at) AS last_at
			FROM integration_audit_events
			WHERE org_id = $1::uuid AND user_id IS NOT NULL
			GROUP BY user_id
		) ae ON ae.user_id = u.id
		WHERE u.org_id = $1::uuid AND u.active = true
		ORDER BY u.email ASC
	`, orgID)
	if err != nil {
		return nil, err
	}
	defer uRows.Close()

	members := []orgMemberActivity{}
	for uRows.Next() {
		var m orgMemberActivity
		if err := uRows.Scan(&m.id, &m.email, &m.displayName, &m.avatarURL, &m.role, &m.lastActiveAt); err != nil {
			return nil, err
		}
		if m.lastActiveAt != nil && !m.lastActiveAt.Before(activeCutoff) {
			m.isActive = true
		}
		members = append(members, m)
	}
	if err := uRows.Err(); err != nil {
		return nil, err
	}

	tmRows, err := s.pool.Query(ctx, `
		SELECT tm.user_id::text, t.name
		FROM team_members tm
		JOIN teams t ON t.id = tm.team_id
		WHERE t.org_id = $1::uuid
		ORDER BY t.name ASC
	`, orgID)
	if err != nil {
		return nil, err
	}
	defer tmRows.Close()

	teamsByUser := map[string][]string{}
	for tmRows.Next() {
		var uid, tname string
		if tmRows.Scan(&uid, &tname) == nil {
			teamsByUser[uid] = append(teamsByUser[uid], tname)
		}
	}
	if err := tmRows.Err(); err != nil {
		return nil, err
	}

	for i := range members {
		if ts := teamsByUser[members[i].id]; ts != nil {
			members[i].teams = ts
		} else {
			members[i].teams = []string{}
		}
	}
	return members, nil
}

func adoptionStatusSortRank(m AdoptionMemberRow) int {
	// 0: required + active + not_connected/expired/error
	// 1: required + inactive + not_connected/expired/error
	// 2: required + connected
	// 3: optional + not_connected/expired/error
	// 4: optional + connected
	connected := m.Status == "connected"
	if m.Required && !connected && m.IsActive {
		return 0
	}
	if m.Required && !connected {
		return 1
	}
	if m.Required && connected {
		return 2
	}
	if !connected {
		return 3
	}
	return 4
}

type memberConnInfo struct {
	status      string
	lastError   string
	connectedAt *time.Time
}

type memberCallCounts struct {
	calls  int
	failed int
}

func buildIntegrationAdoption(
	orgID string,
	it *IntegrationRow,
	activeDays int,
	members []orgMemberActivity,
	connByUser map[string]memberConnInfo,
	callsByUser map[string]memberCallCounts,
) *IntegrationAdoptionResponse {
	reqSet := map[string]bool{}
	for _, t := range it.MemberAuth.RequiredTeams {
		reqSet[strings.ToLower(strings.TrimSpace(t))] = true
	}

	res := &IntegrationAdoptionResponse{
		Integration:       it.Name,
		Label:             it.Label,
		ActiveDays:        activeDays,
		MemberAuthEnabled: it.MemberAuth.Enabled,
		Teams:             []AdoptionTeamRow{},
		Members:           []AdoptionMemberRow{},
	}

	teamStats := map[string]*AdoptionTeamRow{}
	teamOrder := []string{}
	ensureTeam := func(name string) *AdoptionTeamRow {
		if row, ok := teamStats[name]; ok {
			return row
		}
		row := &AdoptionTeamRow{
			Team:     name,
			Required: reqSet[strings.ToLower(strings.TrimSpace(name))],
		}
		teamStats[name] = row
		teamOrder = append(teamOrder, name)
		return row
	}

	for _, m := range members {
		caller := &CallerIdentity{
			OrgID:  orgID,
			UserID: m.id,
			Email:  m.email,
			Role:   m.role,
			Teams:  m.teams,
		}
		qual, _, _, _ := EvaluateMemberAuth(it, caller)
		req, reqTeams := RequiredTeamsForMember(it, m.teams)
		if !qual && !req {
			continue
		}

		ci, hasConn := connByUser[m.id]
		status := "not_connected"
		if hasConn && ci.status != "" && ci.status != "disconnected" {
			status = ci.status
		}
		cc := callsByUser[m.id]

		row := AdoptionMemberRow{
			UserID:         m.id,
			Email:          m.email,
			DisplayName:    m.displayName,
			AvatarURL:      m.avatarURL,
			Role:           m.role,
			Teams:          m.teams,
			Required:       req,
			RequiredTeams:  reqTeams,
			Status:         status,
			LastError:      ci.lastError,
			ConnectedAt:    ci.connectedAt,
			LastActiveAt:   m.lastActiveAt,
			IsActive:       m.isActive,
			Calls30d:       cc.calls,
			FailedCalls30d: cc.failed,
		}
		res.Members = append(res.Members, row)

		if req {
			res.RequiredAllTotal++
			if status == "connected" {
				res.RequiredAllConnected++
			} else if status == "expired" || status == "error" {
				res.RequiredAllExpired++
			} else {
				res.RequiredAllMissing++
			}
			if m.isActive {
				res.RequiredActiveTotal++
				if status == "connected" {
					res.RequiredActiveConnected++
				} else if status == "expired" || status == "error" {
					res.RequiredActiveExpired++
				} else {
					res.RequiredActiveMissing++
				}
			}
		} else {
			res.OptionalAllTotal++
			if status == "connected" {
				res.OptionalAllConnected++
			}
			if m.isActive {
				res.OptionalActiveTotal++
				if status == "connected" {
					res.OptionalActiveConnected++
				}
			}
		}

		for _, tname := range m.teams {
			if it.MemberAuth.AudienceMode == "teams" && !reqSet[strings.ToLower(tname)] {
				matched := false
				for _, at := range it.MemberAuth.AllowedTeams {
					if strings.EqualFold(at, tname) {
						matched = true
						break
					}
				}
				if !matched {
					continue
				}
			}
			ts := ensureTeam(tname)
			ts.AllTotal++
			if status == "connected" {
				ts.AllConnected++
			} else if status == "expired" || status == "error" {
				ts.AllExpired++
			}
			if m.isActive {
				ts.ActiveTotal++
				if status == "connected" {
					ts.ActiveConnected++
				} else if status == "expired" || status == "error" {
					ts.ActiveExpired++
				}
			}
		}
	}

	sort.Slice(res.Members, func(i, j int) bool {
		ri, rj := adoptionStatusSortRank(res.Members[i]), adoptionStatusSortRank(res.Members[j])
		if ri != rj {
			return ri < rj
		}
		ti, tj := res.Members[i].LastActiveAt, res.Members[j].LastActiveAt
		if ti != nil && tj != nil && !ti.Equal(*tj) {
			return ti.After(*tj)
		}
		if (ti != nil) != (tj != nil) {
			return ti != nil
		}
		return res.Members[i].Email < res.Members[j].Email
	})

	sort.Slice(teamOrder, func(i, j int) bool {
		ti, tj := teamStats[teamOrder[i]], teamStats[teamOrder[j]]
		if ti.Required != tj.Required {
			return ti.Required
		}
		return ti.Team < tj.Team
	})
	for _, name := range teamOrder {
		res.Teams = append(res.Teams, *teamStats[name])
	}

	return res
}

// GetIntegrationAdoption computes connection compliance for one Integration across active and all members.
func (s *Store) GetIntegrationAdoption(ctx context.Context, orgID, slug string, activeDays int) (*IntegrationAdoptionResponse, error) {
	activeDays = clampDays(activeDays, 14, 90)
	it, err := s.GetIntegration(ctx, orgID, slug)
	if err != nil {
		return nil, err
	}
	if it == nil {
		return nil, fmt.Errorf("integration %q not found", slug)
	}

	members, err := s.loadOrgMembersWithActivity(ctx, orgID, activeDays)
	if err != nil {
		return nil, err
	}

	connByUser := map[string]memberConnInfo{}
	cRows, err := s.pool.Query(ctx, `
		SELECT user_id::text, status, COALESCE(last_error, ''), connected_at
		FROM member_integration_connections
		WHERE org_id = $1::uuid AND integration_name = $2
	`, orgID, slug)
	if err != nil {
		return nil, err
	}
	defer cRows.Close()
	for cRows.Next() {
		var uid string
		var ci memberConnInfo
		if cRows.Scan(&uid, &ci.status, &ci.lastError, &ci.connectedAt) == nil {
			connByUser[uid] = ci
		}
	}
	if err := cRows.Err(); err != nil {
		return nil, err
	}

	callsByUser := map[string]memberCallCounts{}
	since30d := time.Now().UTC().AddDate(0, 0, -29).Truncate(24 * time.Hour)
	aRows, err := s.pool.Query(ctx, `
		SELECT
			user_id::text,
			COUNT(*)::int,
			COUNT(*) FILTER (WHERE outcome <> 'ok' AND outcome <> 'approval_required')::int
		FROM integration_audit_events
		WHERE org_id = $1::uuid AND integration_name = $2 AND created_at >= $3 AND user_id IS NOT NULL
		GROUP BY user_id
	`, orgID, slug, since30d)
	if err != nil {
		return nil, err
	}
	defer aRows.Close()
	for aRows.Next() {
		var uid string
		var cc memberCallCounts
		if aRows.Scan(&uid, &cc.calls, &cc.failed) == nil {
			callsByUser[uid] = cc
		}
	}
	if err := aRows.Err(); err != nil {
		return nil, err
	}

	return buildIntegrationAdoption(orgID, it, activeDays, members, connByUser, callsByUser), nil
}

// GetOrgCompliance summarizes personal-connection compliance across all enabled Integrations
// with required teams, surfacing active non-compliant members first, and includes per-integration
// adoption snapshots for every personal-auth integration.
func (s *Store) GetOrgCompliance(ctx context.Context, orgID string, activeDays int) (*OrgComplianceResponse, error) {
	activeDays = clampDays(activeDays, 14, 90)
	integrations, err := s.ListIntegrations(ctx, orgID)
	if err != nil {
		return nil, err
	}
	members, err := s.loadOrgMembersWithActivity(ctx, orgID, activeDays)
	if err != nil {
		return nil, err
	}

	connByUser := map[string]map[string]memberConnInfo{}
	connByIntegration := map[string]map[string]memberConnInfo{}
	cRows, err := s.pool.Query(ctx, `
		SELECT user_id::text, integration_name, status, COALESCE(last_error, ''), connected_at
		FROM member_integration_connections
		WHERE org_id = $1::uuid
	`, orgID)
	if err != nil {
		return nil, err
	}
	defer cRows.Close()
	for cRows.Next() {
		var uid, iname string
		var ci memberConnInfo
		if cRows.Scan(&uid, &iname, &ci.status, &ci.lastError, &ci.connectedAt) == nil {
			if connByUser[uid] == nil {
				connByUser[uid] = map[string]memberConnInfo{}
			}
			connByUser[uid][iname] = ci
			if connByIntegration[iname] == nil {
				connByIntegration[iname] = map[string]memberConnInfo{}
			}
			connByIntegration[iname][uid] = ci
		}
	}
	if err := cRows.Err(); err != nil {
		return nil, err
	}

	callsByIntegration := map[string]map[string]memberCallCounts{}
	since30d := time.Now().UTC().AddDate(0, 0, -29).Truncate(24 * time.Hour)
	aRows, err := s.pool.Query(ctx, `
		SELECT
			integration_name,
			user_id::text,
			COUNT(*)::int,
			COUNT(*) FILTER (WHERE outcome <> 'ok' AND outcome <> 'approval_required')::int
		FROM integration_audit_events
		WHERE org_id = $1::uuid AND created_at >= $2 AND user_id IS NOT NULL
		GROUP BY integration_name, user_id
	`, orgID, since30d)
	if err != nil {
		return nil, err
	}
	defer aRows.Close()
	for aRows.Next() {
		var iname, uid string
		var cc memberCallCounts
		if aRows.Scan(&iname, &uid, &cc.calls, &cc.failed) == nil {
			if callsByIntegration[iname] == nil {
				callsByIntegration[iname] = map[string]memberCallCounts{}
			}
			callsByIntegration[iname][uid] = cc
		}
	}
	if err := aRows.Err(); err != nil {
		return nil, err
	}

	res := &OrgComplianceResponse{
		ActiveDays:   activeDays,
		Integrations: []OrgComplianceIntegrationSummary{},
		Members:      []OrgComplianceMemberRow{},
		Adoptions:    map[string]*IntegrationAdoptionResponse{},
	}

	// Collect all enabled personal integrations that have required teams, and build live
	// per-integration adoption snapshots for every personal-auth integration.
	var tracked []*IntegrationRow
	for i := range integrations {
		it := &integrations[i]
		if it.MemberAuth.Enabled {
			res.Adoptions[it.Name] = buildIntegrationAdoption(
				orgID,
				it,
				activeDays,
				members,
				connByIntegration[it.Name],
				callsByIntegration[it.Name],
			)
		}
		if !it.Enabled || !it.MemberAuth.Enabled || len(it.MemberAuth.RequiredTeams) == 0 {
			continue
		}
		tracked = append(tracked, it)
	}

	intSummaries := make([]OrgComplianceIntegrationSummary, len(tracked))
	for i, it := range tracked {
		intSummaries[i] = OrgComplianceIntegrationSummary{
			Slug:          it.Name,
			Label:         it.Label,
			Kind:          it.Kind,
			RequiredTeams: append([]string(nil), it.MemberAuth.RequiredTeams...),
		}
	}

	for _, m := range members {
		caller := &CallerIdentity{
			OrgID:  orgID,
			UserID: m.id,
			Email:  m.email,
			Role:   m.role,
			Teams:  m.teams,
		}
		var issues []OrgComplianceIssue
		for idx, it := range tracked {
			qual, _, _, _ := EvaluateMemberAuth(it, caller)
			req, _ := RequiredTeamsForMember(it, m.teams)
			if !qual || !req {
				continue
			}
			cs := connByUser[m.id][it.Name]
			status := "not_connected"
			if cs.status != "" && cs.status != "disconnected" {
				status = cs.status
			}

			intSummaries[idx].RequiredAllTotal++
			res.TotalRequiredAll++
			if status == "connected" {
				intSummaries[idx].RequiredAllConnected++
				res.ConnectedRequiredAll++
			} else if status == "expired" || status == "error" {
				intSummaries[idx].RequiredAllExpired++
			} else {
				intSummaries[idx].RequiredAllMissing++
			}

			if m.isActive {
				intSummaries[idx].RequiredActiveTotal++
				res.TotalRequiredActive++
				if status == "connected" {
					intSummaries[idx].RequiredActiveConnected++
					res.ConnectedRequiredActive++
				} else if status == "expired" || status == "error" {
					intSummaries[idx].RequiredActiveExpired++
				} else {
					intSummaries[idx].RequiredActiveMissing++
				}
			}

			if status != "connected" {
				issues = append(issues, OrgComplianceIssue{
					Integration:      it.Name,
					IntegrationLabel: it.Label,
					Status:           status,
					LastError:        cs.lastError,
				})
			}
		}

		if len(issues) > 0 {
			res.AllMembersNeeding++
			if m.isActive {
				res.ActiveMembersNeeding++
			}
			res.Members = append(res.Members, OrgComplianceMemberRow{
				UserID:       m.id,
				Email:        m.email,
				DisplayName:  m.displayName,
				AvatarURL:    m.avatarURL,
				Teams:        m.teams,
				LastActiveAt: m.lastActiveAt,
				IsActive:     m.isActive,
				Issues:       issues,
			})
		}
	}

	sort.Slice(res.Members, func(i, j int) bool {
		if res.Members[i].IsActive != res.Members[j].IsActive {
			return res.Members[i].IsActive
		}
		if len(res.Members[i].Issues) != len(res.Members[j].Issues) {
			return len(res.Members[i].Issues) > len(res.Members[j].Issues)
		}
		ti, tj := res.Members[i].LastActiveAt, res.Members[j].LastActiveAt
		if ti != nil && tj != nil && !ti.Equal(*tj) {
			return ti.After(*tj)
		}
		return res.Members[i].Email < res.Members[j].Email
	})

	res.Integrations = intSummaries
	return res, nil
}
