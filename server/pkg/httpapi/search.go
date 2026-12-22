package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/apps"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/projects"
	"guild.dev/server/pkg/routines"
	"guild.dev/server/pkg/skills"
	"guild.dev/server/pkg/spaces"
	"guild.dev/server/pkg/threads"
)

// GlobalSearchKind identifies the domain of one unified search hit.
type GlobalSearchKind string

const (
	SearchKindChat       GlobalSearchKind = "chat"
	SearchKindProject    GlobalSearchKind = "project"
	SearchKindSpace      GlobalSearchKind = "space"
	SearchKindSpaceDoc   GlobalSearchKind = "space_doc"
	SearchKindApp        GlobalSearchKind = "app"
	SearchKindRoutine    GlobalSearchKind = "routine"
	SearchKindSkill      GlobalSearchKind = "skill"
	SearchKindConnection GlobalSearchKind = "connection"
)

var allSearchKinds = []GlobalSearchKind{
	SearchKindChat,
	SearchKindProject,
	SearchKindSpace,
	SearchKindSpaceDoc,
	SearchKindApp,
	SearchKindRoutine,
	SearchKindSkill,
	SearchKindConnection,
}

var validSearchKinds = map[GlobalSearchKind]bool{
	SearchKindChat:       true,
	SearchKindProject:    true,
	SearchKindSpace:      true,
	SearchKindSpaceDoc:   true,
	SearchKindApp:        true,
	SearchKindRoutine:    true,
	SearchKindSkill:      true,
	SearchKindConnection: true,
}

const (
	defaultSearchLimitAll      = 6
	defaultSearchLimitFiltered = 20
	maxGlobalSearchLimit       = 50
	maxGlobalSearchQueryRunes  = 512
	globalSearchTimeout        = 5 * time.Second
)

// GlobalSearchHit is one normalized result returned by GET /api/v1/search.
type GlobalSearchHit struct {
	Kind     GlobalSearchKind `json:"kind"`
	ID       string           `json:"id"`
	Title    string           `json:"title"`
	Snippet  string           `json:"snippet,omitempty"`
	Preview  string           `json:"preview,omitempty"`
	Subtitle string           `json:"subtitle,omitempty"`
	TS       string           `json:"ts,omitempty"`
	Score    float64          `json:"score"`
	Meta     map[string]any   `json:"meta,omitempty"`
}

// GlobalSearchResponse is the wire payload returned by GET /api/v1/search.
type GlobalSearchResponse struct {
	Query     string            `json:"query"`
	Hits      []GlobalSearchHit `json:"hits"`
	Counts    map[string]int    `json:"counts"`
	Truncated bool              `json:"truncated"`
}

// SearchDeps groups the domain stores queried concurrently by GET /api/v1/search.
// Each collaborator enforces its own canonical ACL logic.
type SearchDeps struct {
	Pool        *pgxpool.Pool
	Threads     *threads.Store
	Projects    *projects.Store
	Spaces      *spaces.Service
	Apps        *apps.Service
	Routines    *routines.Store
	Skills      *skills.Store
	MCP         *mcp.Store
	Connections func(ctx context.Context, caller gateway.CallerIdentity) (*gateway.MemberConnectionsSummary, error)
	Logger      *slog.Logger
}

// SearchHandler serves federated global search across Guild domains.
type SearchHandler struct {
	deps SearchDeps
}

// NewSearchHandler constructs a federated SearchHandler.
func NewSearchHandler(deps SearchDeps) *SearchHandler {
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	return &SearchHandler{deps: deps}
}

// RegisterRoutes mounts GET /api/v1/search.
func (h *SearchHandler) RegisterRoutes(mux *http.ServeMux, requireUser func(http.Handler) http.Handler) {
	wrap := func(fn http.HandlerFunc) http.Handler {
		if requireUser != nil {
			return requireUser(fn)
		}
		return fn
	}
	mux.Handle("GET /api/v1/search", wrap(h.handleSearch))
}

func parseSearchKinds(raw string) (map[GlobalSearchKind]bool, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		out := make(map[GlobalSearchKind]bool, len(allSearchKinds))
		for _, k := range allSearchKinds {
			out[k] = true
		}
		return out, true
	}
	out := make(map[GlobalSearchKind]bool)
	for _, part := range strings.Split(raw, ",") {
		k := GlobalSearchKind(strings.TrimSpace(strings.ToLower(part)))
		if k == "" {
			continue
		}
		if !validSearchKinds[k] {
			return nil, false
		}
		out[k] = true
	}
	if len(out) == 0 {
		for _, k := range allSearchKinds {
			out[k] = true
		}
	}
	return out, true
}

func (h *SearchHandler) handleSearch(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	if u == nil {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if utf8.RuneCountInString(q) > maxGlobalSearchQueryRunes {
		WriteError(w, http.StatusBadRequest, "bad_request", "query is too long")
		return
	}

	kinds, ok := parseSearchKinds(r.URL.Query().Get("types"))
	if !ok {
		WriteError(w, http.StatusBadRequest, "bad_request", "unknown search type filter")
		return
	}

	limit := defaultSearchLimitAll
	if len(kinds) <= 2 {
		limit = defaultSearchLimitFiltered
	}
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil || n < 1 {
			WriteError(w, http.StatusBadRequest, "bad_request", "limit must be a positive integer")
			return
		}
		if n > maxGlobalSearchLimit {
			n = maxGlobalSearchLimit
		}
		limit = n
	}

	if q == "" {
		WriteJSON(w, http.StatusOK, GlobalSearchResponse{
			Query:     "",
			Hits:      []GlobalSearchHit{},
			Counts:    map[string]int{},
			Truncated: false,
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), globalSearchTimeout)
	defer cancel()

	// Load caller's projects first when either project or space_doc search is requested,
	// so project-owned workspace Spaces can be included in Space document search and
	// mapped back to their owning Project route.
	var (
		allProjects     []projects.ProjectRow
		projectSpaceIDs []string
		projectBySpace  = map[string]projects.ProjectRow{}
	)
	if (kinds[SearchKindProject] || kinds[SearchKindSpaceDoc]) && h.deps.Projects != nil {
		active, err := h.deps.Projects.List(ctx, u.OrgID, u.ID, false)
		if err != nil {
			h.warnIfReal(ctx, "global search: projects list failed", err)
		} else {
			allProjects = append(allProjects, active...)
		}
		archived, err := h.deps.Projects.List(ctx, u.OrgID, u.ID, true)
		if err != nil {
			h.warnIfReal(ctx, "global search: archived projects list failed", err)
		} else {
			allProjects = append(allProjects, archived...)
		}
		for _, p := range allProjects {
			if p.SpaceID != nil && *p.SpaceID != "" && p.ArchivedAt == nil {
				projectSpaceIDs = append(projectSpaceIDs, *p.SpaceID)
				projectBySpace[*p.SpaceID] = p
			}
		}
	}

	type domainResult struct {
		kind      GlobalSearchKind
		hits      []GlobalSearchHit
		count     int
		truncated bool
	}

	results := make(map[GlobalSearchKind]domainResult, len(kinds))
	var mu sync.Mutex
	var wg sync.WaitGroup

	record := func(res domainResult) {
		mu.Lock()
		results[res.kind] = res
		mu.Unlock()
	}

	run := func(fn func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn()
		}()
	}

	// 1. Chats & messages (PostgreSQL FTS on chats.title + thread_events.search_tsv).
	if kinds[SearchKindChat] && h.deps.Threads != nil {
		run(func() {
			if utf8.RuneCountInString(q) < 2 {
				return
			}
			res, err := h.deps.Threads.ThreadSearch(ctx, u.OrgID, u.ID, "", q, threads.SearchOptions{Limit: limit})
			if err != nil {
				h.warnIfReal(ctx, "global search: threads search failed", err)
				return
			}
			hits := make([]GlobalSearchHit, 0, len(res.Hits))
			for idx, hit := range res.Hits {
				title := ""
				if hit.ChatTitle != nil {
					title = *hit.ChatTitle
				}
				snippet := ""
				preview := ""
				if hit.Type != "title" {
					snippet = hit.Snippet
					preview = hit.Preview
					if preview == "" {
						preview = hit.Snippet
					}
				}
				// Preserve store relevance order with a descending score.
				score := 3.0 - float64(idx)*0.02
				hits = append(hits, GlobalSearchHit{
					Kind:    SearchKindChat,
					ID:      hit.ChatID,
					Title:   title,
					Snippet: snippet,
					Preview: preview,
					TS:      hit.TS,
					Score:   score,
					Meta: map[string]any{
						"seq":        hit.Seq,
						"match_type": hit.Type,
						"archived":   hit.Archived,
						"project_id": hit.ProjectID,
					},
				})
			}
			record(domainResult{
				kind:      SearchKindChat,
				hits:      hits,
				count:     len(hits),
				truncated: res.Truncated,
			})
		})
	}

	// 2. Projects (member-owned, active + archived).
	if kinds[SearchKindProject] && len(allProjects) > 0 {
		run(func() {
			matched := make([]GlobalSearchHit, 0)
			for _, p := range allProjects {
				machine := ""
				if p.MachineLabel != nil {
					machine = *p.MachineLabel
				}
				score := matchScore(q, p.Name, p.Folder, machine)
				if score <= 0 {
					continue
				}
				if p.ArchivedAt != nil {
					score *= 0.85
				}
				subtitle := machine
				if subtitle == "" {
					subtitle = p.Folder
				}
				snippet := ""
				if p.Folder != "" && p.Folder != subtitle {
					snippet = p.Folder
				}
				matched = append(matched, GlobalSearchHit{
					Kind:     SearchKindProject,
					ID:       p.ID,
					Title:    p.Name,
					Subtitle: subtitle,
					Snippet:  snippet,
					TS:       p.CreatedAt,
					Score:    score,
					Meta: map[string]any{
						"folder":        p.Folder,
						"machine_label": p.MachineLabel,
						"archived":      p.ArchivedAt != nil,
						"space_id":      p.SpaceID,
					},
				})
			}
			hits, total, truncated := finalizeHits(matched, limit)
			record(domainResult{kind: SearchKindProject, hits: hits, count: total, truncated: truncated})
		})
	}

	// 3. Standalone Spaces (visible to caller via spaces.Service ACL).
	if kinds[SearchKindSpace] && h.deps.Spaces != nil {
		run(func() {
			viewer := spaces.Viewer{OrgID: u.OrgID, UserID: u.ID, Email: u.Email, Role: u.Role}
			list, err := h.deps.Spaces.ListSpaces(ctx, viewer)
			if err != nil {
				h.warnIfReal(ctx, "global search: spaces list failed", err)
				return
			}
			matched := make([]GlobalSearchHit, 0)
			for _, sp := range list {
				score := matchScore(q, sp.Name, sp.Description, sp.OwnerLabel)
				if score <= 0 {
					continue
				}
				matched = append(matched, GlobalSearchHit{
					Kind:     SearchKindSpace,
					ID:       sp.ID,
					Title:    sp.Name,
					Subtitle: sp.AccessSummary,
					Snippet:  truncateSnippet(sp.Description, 180),
					Preview:  truncatePreview(sp.Description, 720),
					TS:       sp.UpdatedAt,
					Score:    score,
					Meta: map[string]any{
						"visibility":     string(sp.Visibility),
						"document_count": sp.DocumentCount,
					},
				})
			}
			hits, total, truncated := finalizeHits(matched, limit)
			record(domainResult{kind: SearchKindSpace, hits: hits, count: total, truncated: truncated})
		})
	}

	// 4. Space documents & chunks (fast PG FTS + title prefix across visible standalone & project Spaces).
	if kinds[SearchKindSpaceDoc] && h.deps.Spaces != nil {
		run(func() {
			viewer := spaces.Viewer{OrgID: u.OrgID, UserID: u.ID, Email: u.Email, Role: u.Role}
			// Request limit+1 to detect truncation cleanly.
			fetchLimit := min(limit+1, spaces.MaxSearchLimit)
			rawHits, err := h.deps.Spaces.SearchFast(ctx, viewer, q, projectSpaceIDs, fetchLimit)
			if err != nil {
				h.warnIfReal(ctx, "global search: space documents search failed", err)
				return
			}
			truncated := len(rawHits) > limit
			if truncated {
				rawHits = rawHits[:limit]
			}
			hits := make([]GlobalSearchHit, 0, len(rawHits))
			for _, sh := range rawHits {
				meta := map[string]any{
					"space_id":   sh.SpaceID,
					"space_name": sh.SpaceName,
					"filename":   sh.Filename,
				}
				if sh.ChunkIndex >= 0 {
					meta["chunk_index"] = sh.ChunkIndex
				}
				if sh.PageNumber != nil && *sh.PageNumber > 0 {
					meta["page_number"] = *sh.PageNumber
				}
				subtitle := sh.SpaceName
				if proj, isProjectSpace := projectBySpace[sh.SpaceID]; isProjectSpace {
					meta["project_id"] = proj.ID
					subtitle = proj.Name
				}
				if sh.HeadingPath != "" {
					if subtitle != "" {
						subtitle = subtitle + " / " + sh.HeadingPath
					} else {
						subtitle = sh.HeadingPath
					}
				}
				snippet := strings.TrimSpace(sh.Snippet)
				if snippet == "" && sh.Content != "" {
					snippet = truncateSnippet(sh.Content, 180)
				}
				previewSrc := strings.TrimSpace(sh.Content)
				if previewSrc == "" {
					previewSrc = snippet
				}
				hits = append(hits, GlobalSearchHit{
					Kind:     SearchKindSpaceDoc,
					ID:       sh.DocumentID,
					Title:    sh.Title,
					Subtitle: subtitle,
					Snippet:  truncateSnippet(snippet, 220),
					Preview:  truncatePreview(previewSrc, 760),
					Score:    sh.Score,
					Meta:     meta,
				})
			}
			record(domainResult{kind: SearchKindSpaceDoc, hits: hits, count: len(hits), truncated: truncated})
		})
	}

	// 5. Apps (visible to caller via apps.Service ACL).
	if kinds[SearchKindApp] && h.deps.Apps != nil {
		run(func() {
			list, err := h.deps.Apps.ListVisible(ctx, apps.Viewer{OrgID: u.OrgID, UserID: u.ID, Role: u.Role})
			if err != nil {
				h.warnIfReal(ctx, "global search: apps list failed", err)
				return
			}
			matched := make([]GlobalSearchHit, 0)
			for _, a := range list {
				score := matchScore(q, a.Name, a.Description, a.OwnerLabel)
				if score <= 0 {
					continue
				}
				matched = append(matched, GlobalSearchHit{
					Kind:     SearchKindApp,
					ID:       a.ID,
					Title:    a.Name,
					Subtitle: a.OwnerLabel,
					Snippet:  truncateSnippet(a.Description, 180),
					Preview:  truncatePreview(a.Description, 720),
					TS:       a.UpdatedAt,
					Score:    score,
					Meta: map[string]any{
						"visibility": string(a.Visibility),
						"version":    a.Version,
					},
				})
			}
			hits, total, truncated := finalizeHits(matched, limit)
			record(domainResult{kind: SearchKindApp, hits: hits, count: total, truncated: truncated})
		})
	}

	// 6. Scheduled tasks / Routines (member-owned).
	if kinds[SearchKindRoutine] && h.deps.Routines != nil {
		run(func() {
			list, err := h.deps.Routines.List(ctx, u.OrgID, u.ID)
			if err != nil {
				h.warnIfReal(ctx, "global search: routines list failed", err)
				return
			}
			matched := make([]GlobalSearchHit, 0)
			for _, rt := range list {
				score := matchScore(q, rt.Name, rt.Prompt, rt.Schedule)
				if score <= 0 {
					continue
				}
				subtitle := rt.Schedule
				if rt.Paused || !rt.Enabled {
					if subtitle != "" {
						subtitle += " · Paused"
					} else {
						subtitle = "Paused"
					}
				}
				matched = append(matched, GlobalSearchHit{
					Kind:     SearchKindRoutine,
					ID:       rt.ID,
					Title:    rt.Name,
					Subtitle: subtitle,
					Snippet:  truncateSnippet(firstLine(rt.Prompt), 180),
					Preview:  truncatePreview(rt.Prompt, 760),
					TS:       rt.UpdatedAt,
					Score:    score,
					Meta: map[string]any{
						"schedule":         rt.Schedule,
						"timezone":         rt.Timezone,
						"enabled":          rt.Enabled,
						"paused":           rt.Paused,
						"delivery_chat_id": rt.DeliveryChatID,
					},
				})
			}
			hits, total, truncated := finalizeHits(matched, limit)
			record(domainResult{kind: SearchKindRoutine, hits: hits, count: total, truncated: truncated})
		})
	}

	// 7. Skills (org-scoped live catalog).
	if kinds[SearchKindSkill] && h.deps.Skills != nil {
		run(func() {
			list, err := h.deps.Skills.ListItems(ctx, u.OrgID, "skill")
			if err != nil {
				h.warnIfReal(ctx, "global search: skills list failed", err)
				return
			}
			matched := make([]GlobalSearchHit, 0)
			for _, sk := range list {
				score := matchScore(q, sk.Slug, sk.Description)
				if score <= 0 {
					continue
				}
				version := ""
				if sk.LatestVersion != nil {
					version = *sk.LatestVersion
				}
				matched = append(matched, GlobalSearchHit{
					Kind:     SearchKindSkill,
					ID:       sk.Slug,
					Title:    sk.Slug,
					Subtitle: version,
					Snippet:  truncateSnippet(sk.Description, 180),
					Preview:  truncatePreview(sk.Description, 720),
					Score:    score,
					Meta: map[string]any{
						"slug":          sk.Slug,
						"version":       version,
						"review_status": sk.ReviewStatus,
					},
				})
			}
			hits, total, truncated := finalizeHits(matched, limit)
			record(domainResult{kind: SearchKindSkill, hits: hits, count: total, truncated: truncated})
		})
	}

	// 8. Connections (org integrations visible via Gateway ACL + member's custom MCP servers).
	if kinds[SearchKindConnection] {
		run(func() {
			matched := make([]GlobalSearchHit, 0)
			if h.deps.Connections != nil {
				if caller := callerFromContext(ctx, h.deps.Pool); caller != nil {
					sum, err := h.deps.Connections(ctx, *caller)
					if err != nil {
						h.warnIfReal(ctx, "global search: gateway connections failed", err)
					} else if sum != nil {
						for _, c := range sum.Connections {
							title := strings.TrimSpace(c.Label)
							if title == "" {
								title = c.Integration
							}
							if c.ConnectionLabel != "" && c.Mode == "shared" && !strings.EqualFold(c.ConnectionLabel, title) {
								title = title + " (" + c.ConnectionLabel + ")"
							}
							score := matchScore(q, title, c.Integration, c.Description, c.ConnectionLabel, c.AccountLabel)
							if score <= 0 {
								continue
							}
							scope := ""
							if c.Mode == "shared" {
								if c.ConnectionName != "" {
									scope = "shared:" + c.ConnectionName
								} else {
									scope = "shared"
								}
							}
							hitID := c.Integration
							if scope != "" {
								hitID = c.Integration + ":" + scope
							}
							subtitle := formatConnectionSubtitle(c)
							meta := map[string]any{
								"connection_kind": "integration",
								"slug":            c.Integration,
								"status":          c.Status,
								"mode":            c.Mode,
							}
							if scope != "" {
								meta["scope"] = scope
							}
							if c.IconURL != "" {
								meta["icon_url"] = c.IconURL
							}
							ts := ""
							if c.ConnectedAt != nil {
								ts = c.ConnectedAt.UTC().Format(time.RFC3339)
							}
							matched = append(matched, GlobalSearchHit{
								Kind:     SearchKindConnection,
								ID:       hitID,
								Title:    title,
								Subtitle: subtitle,
								Snippet:  truncateSnippet(c.Description, 180),
								Preview:  truncatePreview(c.Description, 600),
								TS:       ts,
								Score:    score,
								Meta:     meta,
							})
						}
					}
				}
			}
			if h.deps.MCP != nil {
				servers, err := h.deps.MCP.List(ctx, u.OrgID, u.ID)
				if err != nil {
					h.warnIfReal(ctx, "global search: custom mcp list failed", err)
				} else {
					for _, srv := range servers {
						score := matchScore(q, srv.Name, srv.URL)
						if score <= 0 {
							continue
						}
						subtitle := "Custom MCP"
						if !srv.Enabled {
							subtitle = "Custom MCP · Disabled"
						}
						matched = append(matched, GlobalSearchHit{
							Kind:     SearchKindConnection,
							ID:       srv.ID,
							Title:    srv.Name,
							Subtitle: subtitle,
							Snippet:  truncateSnippet(srv.URL, 180),
							TS:       srv.UpdatedAt,
							Score:    score,
							Meta: map[string]any{
								"connection_kind": "custom",
								"server_id":       srv.ID,
								"enabled":         srv.Enabled,
							},
						})
					}
				}
			}
			hits, total, truncated := finalizeHits(matched, limit)
			record(domainResult{kind: SearchKindConnection, hits: hits, count: total, truncated: truncated})
		})
	}

	wg.Wait()

	allHits := make([]GlobalSearchHit, 0)
	counts := make(map[string]int, len(allSearchKinds))
	truncated := false
	for _, kind := range allSearchKinds {
		if res, ok := results[kind]; ok {
			if res.count > 0 {
				counts[string(kind)] = res.count
			}
			if res.truncated {
				truncated = true
			}
			allHits = append(allHits, res.hits...)
		}
	}

	WriteJSON(w, http.StatusOK, GlobalSearchResponse{
		Query:     q,
		Hits:      allHits,
		Counts:    counts,
		Truncated: truncated,
	})
}

func formatConnectionSubtitle(c gateway.MemberConnectionView) string {
	switch c.Status {
	case "connected":
		if c.AccountLabel != "" {
			return "Connected · " + c.AccountLabel
		}
		return "Connected"
	case "org_managed":
		return "Shared"
	case "expired":
		return "Reconnect needed"
	case "error":
		return "Connection error"
	default:
		if c.Required {
			return "Required"
		}
		return "Not connected"
	}
}

func finalizeHits(hits []GlobalSearchHit, limit int) ([]GlobalSearchHit, int, bool) {
	if len(hits) == 0 {
		return nil, 0, false
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		if hits[i].TS != hits[j].TS {
			return hits[i].TS > hits[j].TS
		}
		return strings.ToLower(hits[i].Title) < strings.ToLower(hits[j].Title)
	})
	total := len(hits)
	truncated := total > limit
	if truncated {
		hits = hits[:limit]
	}
	return hits, total, truncated
}

// matchScore computes a relevance score for query against a primary label and optional secondary fields.
// Every whitespace-separated token in query must match at least one field; returns 0 when any token misses.
func matchScore(query, primary string, secondary ...string) float64 {
	qLower := strings.ToLower(strings.TrimSpace(query))
	if qLower == "" {
		return 0
	}
	tokens := strings.Fields(qLower)
	if len(tokens) == 0 {
		return 0
	}

	pLower := strings.ToLower(primary)
	secLower := make([]string, 0, len(secondary))
	for _, s := range secondary {
		if trimmed := strings.ToLower(strings.TrimSpace(s)); trimmed != "" {
			secLower = append(secLower, trimmed)
		}
	}

	var total float64
	// Whole-phrase bonus on primary label.
	if pLower == qLower {
		total += 5.0
	} else if strings.HasPrefix(pLower, qLower) {
		total += 3.5
	} else if hasWordPrefix(pLower, qLower) {
		total += 2.6
	} else if strings.Contains(pLower, qLower) {
		total += 1.8
	}

	for _, tok := range tokens {
		tokScore := scoreTokenInField(pLower, tok, 2.4, 1.8, 1.2)
		if tokScore == 0 {
			for _, sec := range secLower {
				if s := scoreTokenInField(sec, tok, 1.1, 0.85, 0.55); s > tokScore {
					tokScore = s
				}
			}
		}
		if tokScore == 0 {
			return 0
		}
		total += tokScore
	}
	return total
}

func scoreTokenInField(field, tok string, prefixScore, boundaryScore, containsScore float64) float64 {
	if field == "" {
		return 0
	}
	if strings.HasPrefix(field, tok) {
		return prefixScore
	}
	if hasWordPrefix(field, tok) {
		return boundaryScore
	}
	if strings.Contains(field, tok) {
		return containsScore
	}
	return 0
}

func hasWordPrefix(text, prefix string) bool {
	if prefix == "" || len(text) < len(prefix) {
		return false
	}
	start := 0
	for start < len(text) {
		idx := strings.Index(text[start:], prefix)
		if idx < 0 {
			return false
		}
		pos := start + idx
		if pos == 0 {
			return true
		}
		prev, _ := utf8.DecodeLastRuneInString(text[:pos])
		if !unicode.IsLetter(prev) && !unicode.IsDigit(prev) {
			return true
		}
		start = pos + 1
	}
	return false
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		return strings.TrimSpace(s[:idx])
	}
	return s
}

func (h *SearchHandler) warnIfReal(ctx context.Context, msg string, err error) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	h.deps.Logger.Warn(msg, "err", err)
}

func truncatePreview(s string, maxRunes int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	if s == "" || maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return strings.TrimSpace(string(runes[:maxRunes])) + "…"
}

func truncateSnippet(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if s == "" || maxRunes <= 0 {
		return ""
	}
	// Collapse newlines and repeated whitespace for clean single/two-line previews.
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return strings.TrimSpace(string(runes[:maxRunes]))
}
