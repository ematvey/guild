package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

const notifyWorkspaceSyncChannel = "guild_workspace_sync"

func notifyProfileMemorySync(ctx context.Context, exec db.Querier, orgID, profileID string) {
	if orgID == "" {
		return
	}
	payload := map[string]any{
		"org_id":   orgID,
		"resource": "profile_memory",
	}
	if profileID != "" {
		payload["entity_id"] = profileID
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_ = db.Notify(ctx, exec, notifyWorkspaceSyncChannel, string(raw))
}

const (
	MemoryIndexPath     = "MEMORY.md"
	MaxMemoryIndexBytes = 4096
	MaxMemoryFileBytes  = 16384
	MaxMemoryFiles      = 32
)

var validMemoryFileRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,59}\.md$`)

// AgentMemoryFile is one Markdown memory document belonging to a single Agent Profile.
type AgentMemoryFile struct {
	ID        string    `json:"id"`
	OrgID     string    `json:"org_id"`
	ProfileID string    `json:"profile_id"`
	Path      string    `json:"path"`
	Title     string    `json:"title"`
	Content   string    `json:"content"`
	Revision  string    `json:"revision,omitempty"`
	UpdatedBy string    `json:"updated_by"` // "dream" | "agent" | "user"
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// AgentDreamRun records one background or manual memory consolidation pass.
type AgentDreamRun struct {
	ID             string     `json:"id"`
	OrgID          string     `json:"org_id"`
	ProfileID      string     `json:"profile_id"`
	Status         string     `json:"status"` // "running" | "completed" | "skipped" | "failed"
	Trigger        string     `json:"trigger"`
	Summary        string     `json:"summary"`
	FilesChanged   []string   `json:"files_changed"`
	SourcesScanned int        `json:"sources_scanned"`
	Error          string     `json:"error,omitempty"`
	StartedAt      time.Time  `json:"started_at"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
}

// NormalizeMemoryPath validates and normalizes a memory filename (MEMORY.md or
// a flat lowercase topic file like environment.md).
func NormalizeMemoryPath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimPrefix(p, "/")
	if strings.EqualFold(p, MemoryIndexPath) {
		return MemoryIndexPath, nil
	}
	p = strings.ToLower(p)
	if !strings.HasSuffix(p, ".md") {
		p += ".md"
	}
	if strings.Contains(p, "/") || strings.Contains(p, "\\") || strings.Contains(p, "..") {
		return "", ErrBadRequest("memory path must be a flat markdown filename (e.g. MEMORY.md or environment.md)")
	}
	if !validMemoryFileRe.MatchString(p) {
		return "", ErrBadRequest("invalid memory filename: use lowercase letters, digits, hyphens, or underscores ending in .md")
	}
	return p, nil
}

// ListAgentMemoryFiles returns all memory files for profileID, with MEMORY.md first.
func (s *Store) ListAgentMemoryFiles(ctx context.Context, profileID string) ([]AgentMemoryFile, error) {
	if !crypto.IsUUID(profileID) {
		return nil, ErrBadRequest("invalid profile id")
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, org_id::text, profile_id::text, path, title, content, revision, updated_by, created_at, updated_at
		FROM agent_memory_files
		WHERE profile_id = $1::uuid
		ORDER BY (CASE WHEN path = 'MEMORY.md' THEN 0 ELSE 1 END), updated_at DESC`,
		profileID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]AgentMemoryFile, 0, 8)
	for rows.Next() {
		var f AgentMemoryFile
		if err := rows.Scan(&f.ID, &f.OrgID, &f.ProfileID, &f.Path, &f.Title, &f.Content, &f.Revision, &f.UpdatedBy, &f.CreatedAt, &f.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// GetAgentMemoryFile loads a single memory file by profileID and path.
func (s *Store) GetAgentMemoryFile(ctx context.Context, profileID, rawPath string) (*AgentMemoryFile, error) {
	if !crypto.IsUUID(profileID) {
		return nil, ErrBadRequest("invalid profile id")
	}
	path, err := NormalizeMemoryPath(rawPath)
	if err != nil {
		return nil, err
	}
	var f AgentMemoryFile
	err = s.pool.QueryRow(ctx, `
		SELECT id::text, org_id::text, profile_id::text, path, title, content, revision, updated_by, created_at, updated_at
		FROM agent_memory_files
		WHERE profile_id = $1::uuid AND path = $2`,
		profileID, path,
	).Scan(&f.ID, &f.OrgID, &f.ProfileID, &f.Path, &f.Title, &f.Content, &f.Revision, &f.UpdatedBy, &f.CreatedAt, &f.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound("memory file not found")
		}
		return nil, err
	}
	return &f, nil
}

// UpsertAgentMemoryFile creates or updates a memory file for profileID.
func (s *Store) UpsertAgentMemoryFile(ctx context.Context, orgID, profileID, rawPath, title, content, updatedBy string) (*AgentMemoryFile, error) {
	if !crypto.IsUUID(orgID) || !crypto.IsUUID(profileID) {
		return nil, ErrBadRequest("invalid org or profile id")
	}
	path, err := NormalizeMemoryPath(rawPath)
	if err != nil {
		return nil, err
	}
	content = strings.TrimSpace(content)
	limit := MaxMemoryFileBytes
	if path == MemoryIndexPath {
		limit = MaxMemoryIndexBytes
	}
	if len(content) > limit {
		content = truncateUTF8Bytes(content, limit)
	}
	title = strings.TrimSpace(title)
	if title == "" {
		if path == MemoryIndexPath {
			title = "Memory Index"
		} else {
			title = strings.TrimSuffix(path, ".md")
		}
	}
	if updatedBy == "" {
		updatedBy = "agent"
	}

	var count int
	_ = s.pool.QueryRow(ctx, `SELECT count(*) FROM agent_memory_files WHERE profile_id = $1::uuid AND path <> $2`, profileID, path).Scan(&count)
	if count >= MaxMemoryFiles {
		return nil, ErrBadRequest(fmt.Sprintf("agent memory limit reached (%d files); consolidate or delete obsolete notes first", MaxMemoryFiles))
	}

	var f AgentMemoryFile
	err = s.pool.QueryRow(ctx, `
		INSERT INTO agent_memory_files (id, org_id, profile_id, path, title, content, updated_by)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, $7)
		ON CONFLICT (profile_id, path) DO UPDATE SET
			title = EXCLUDED.title,
			content = EXCLUDED.content,
			updated_by = EXCLUDED.updated_by,
			updated_at = now()
		RETURNING id::text, org_id::text, profile_id::text, path, title, content, revision, updated_by, created_at, updated_at`,
		crypto.UUIDv7(), orgID, profileID, path, title, content, updatedBy,
	).Scan(&f.ID, &f.OrgID, &f.ProfileID, &f.Path, &f.Title, &f.Content, &f.Revision, &f.UpdatedBy, &f.CreatedAt, &f.UpdatedAt)
	if err != nil {
		return nil, err
	}
	if rev := s.bestEffortCommitProfileMemoryGit(ctx, f.OrgID, f.ProfileID, f.UpdatedBy, "Update "+f.Path, map[string]string{f.Path: f.Content}, nil); rev != "" {
		f.Revision = rev
	}
	notifyProfileMemorySync(ctx, s.pool, f.OrgID, f.ProfileID)
	return &f, nil
}

// DeleteAgentMemoryFile removes a memory file by profileID and path.
func (s *Store) DeleteAgentMemoryFile(ctx context.Context, profileID, rawPath string) error {
	if !crypto.IsUUID(profileID) {
		return ErrBadRequest("invalid profile id")
	}
	path, err := NormalizeMemoryPath(rawPath)
	if err != nil {
		return err
	}
	var orgID string
	err = s.pool.QueryRow(ctx, `DELETE FROM agent_memory_files WHERE profile_id = $1::uuid AND path = $2 RETURNING org_id::text`, profileID, path).Scan(&orgID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound("memory file not found")
		}
		return err
	}
	s.bestEffortCommitProfileMemoryGit(ctx, orgID, profileID, "agent", "Delete "+path, nil, []string{path})
	notifyProfileMemorySync(ctx, s.pool, orgID, profileID)
	return nil
}

// BuildAgentMemoryPrompt formats the agent's compact MEMORY.md index and topic
// file directory for cache-stable injection into the system prompt.
func (s *Store) BuildAgentMemoryPrompt(ctx context.Context, profileID string) (string, error) {
	files, err := s.ListAgentMemoryFiles(ctx, profileID)
	if err != nil || len(files) == 0 {
		return "", err
	}
	var indexContent string
	var topics []string
	for _, f := range files {
		if f.Path == MemoryIndexPath {
			indexContent = strings.TrimSpace(f.Content)
		} else {
			topics = append(topics, fmt.Sprintf("- `%s` (%s)", f.Path, f.Title))
		}
	}
	if indexContent == "" && len(topics) == 0 {
		return "", nil
	}
	var b strings.Builder
	b.WriteString("## Agent Memory\n")
	b.WriteString("Your personal durable memory across sessions. Use `memory_read(path)` to load topic notes and `memory_write(path, content)` only for durable facts, preferences, or gotchas.\n")
	if indexContent != "" {
		b.WriteString("\n### MEMORY.md\n")
		b.WriteString(indexContent)
		b.WriteString("\n")
	}
	if len(topics) > 0 {
		b.WriteString("\n### Topic Notes (load on demand via `memory_read`)\n")
		b.WriteString(strings.Join(topics, "\n"))
		b.WriteString("\n")
	}
	return b.String(), nil
}

// ListAgentDreamRuns returns recent consolidation runs for a profile.
func (s *Store) ListAgentDreamRuns(ctx context.Context, profileID string, limit int) ([]AgentDreamRun, error) {
	if !crypto.IsUUID(profileID) {
		return nil, ErrBadRequest("invalid profile id")
	}
	if limit <= 0 || limit > 50 {
		limit = 10
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, org_id::text, profile_id::text, status, trigger, summary,
		       COALESCE(files_changed, '{}'), sources_scanned, COALESCE(error, ''), started_at, finished_at
		FROM agent_dream_runs
		WHERE profile_id = $1::uuid
		ORDER BY started_at DESC
		LIMIT $2`,
		profileID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]AgentDreamRun, 0, limit)
	for rows.Next() {
		var r AgentDreamRun
		if err := rows.Scan(&r.ID, &r.OrgID, &r.ProfileID, &r.Status, &r.Trigger, &r.Summary, &r.FilesChanged, &r.SourcesScanned, &r.Error, &r.StartedAt, &r.FinishedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// TryStartDreamRun atomically admits a running dream row iff no dream is currently
// running for profileID (within the last 15 minutes), serialized via advisory lock.
func (s *Store) TryStartDreamRun(ctx context.Context, orgID, profileID, trigger string) (*AgentDreamRun, error) {
	var out *AgentDreamRun
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('dream_admit:' || $1))`, profileID); err != nil {
			return err
		}
		var running int
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM agent_dream_runs
			WHERE profile_id = $1::uuid AND status = 'running' AND started_at > now() - interval '15 minutes'`,
			profileID,
		).Scan(&running); err != nil {
			return err
		}
		if running > 0 {
			return nil
		}
		var r AgentDreamRun
		if err := tx.QueryRow(ctx, `
			INSERT INTO agent_dream_runs (id, org_id, profile_id, status, trigger)
			VALUES ($1::uuid, $2::uuid, $3::uuid, 'running', $4)
			RETURNING id::text, org_id::text, profile_id::text, status, trigger, summary,
			          COALESCE(files_changed, '{}'), sources_scanned, COALESCE(error, ''), started_at, finished_at`,
			crypto.UUIDv7(), orgID, profileID, trigger,
		).Scan(&r.ID, &r.OrgID, &r.ProfileID, &r.Status, &r.Trigger, &r.Summary, &r.FilesChanged, &r.SourcesScanned, &r.Error, &r.StartedAt, &r.FinishedAt); err != nil {
			return err
		}
		out = &r
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// FinishDreamRun marks a dream run finished and updates profile watermarks on completion.
func (s *Store) FinishDreamRun(ctx context.Context, runID, profileID, status, summary string, filesChanged []string, sourcesScanned int, errMsg string, cursor time.Time) (*AgentDreamRun, error) {
	if filesChanged == nil {
		filesChanged = []string{}
	}
	var r AgentDreamRun
	err := s.pool.QueryRow(ctx, `
		UPDATE agent_dream_runs
		SET status = $2, summary = $3, files_changed = $4, sources_scanned = $5, error = $6, finished_at = now()
		WHERE id = $1::uuid
		RETURNING id::text, org_id::text, profile_id::text, status, trigger, summary,
		          COALESCE(files_changed, '{}'), sources_scanned, COALESCE(error, ''), started_at, finished_at`,
		runID, status, summary, filesChanged, sourcesScanned, errMsg,
	).Scan(&r.ID, &r.OrgID, &r.ProfileID, &r.Status, &r.Trigger, &r.Summary, &r.FilesChanged, &r.SourcesScanned, &r.Error, &r.StartedAt, &r.FinishedAt)
	if err != nil {
		return nil, err
	}
	if status == "completed" || status == "skipped" {
		_, _ = s.pool.Exec(ctx, `
			UPDATE profiles
			SET last_dream_at = now(),
			    last_dream_cursor = GREATEST(COALESCE(last_dream_cursor, to_timestamp(0)), $2)
			WHERE id = $1::uuid`,
			profileID, cursor,
		)
	}
	notifyProfileMemorySync(ctx, s.pool, r.OrgID, r.ProfileID)
	return &r, nil
}

// IsChatEligibleForSharedMemory reports whether chatID (or an ancestor
// execution chat) belongs to an explicitly shared org-visible execution context
// permitted to mutate profile-wide shared memory (mirroring GatherDreamEvidence).
func (s *Store) IsChatEligibleForSharedMemory(ctx context.Context, orgID, profileID, chatID string) bool {
	if s == nil || s.pool == nil || !crypto.IsUUID(orgID) || !crypto.IsUUID(profileID) || !crypto.IsUUID(chatID) {
		return false
	}
	var eligible bool
	err := s.pool.QueryRow(ctx, `
		WITH RECURSIVE ancestry AS (
			SELECT id, parent_chat_id, internal, 0 AS depth
			FROM chats
			WHERE id = $3::uuid AND org_id = $1::uuid
			UNION ALL
			SELECT c.id, c.parent_chat_id, c.internal, a.depth + 1
			FROM chats c
			JOIN ancestry a ON c.id = a.parent_chat_id
			WHERE c.org_id = $1::uuid AND a.depth < 16
		)
		SELECT EXISTS (
			SELECT 1
			FROM ancestry a
			LEFT JOIN profiles p ON p.id = $2::uuid
			WHERE a.internal = TRUE
			  AND (
			    (
			      a.id = p.singleton_chat_id
			      AND NOT EXISTS (
			        SELECT 1
			        FROM thread_subscriptions ts
			        JOIN channels ch
			          ON ts.source = 'channel_thread'
			         AND split_part(ts.external_id, ':', 1) ~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$'
			         AND ch.id = split_part(ts.external_id, ':', 1)::uuid
			         AND ch.org_id = $1::uuid
			        WHERE ts.org_id = $1::uuid
			          AND ts.chat_id = a.id
			          AND (ch.deleted_at IS NOT NULL OR ch.visibility <> 'org')
			      )
			    )
			    OR EXISTS (
			      SELECT 1
			      FROM channel_tasks ct
			      WHERE ct.org_id = $1::uuid
			        AND ct.deleted_at IS NULL
			        AND (
			          ct.chat_id = a.id
			          OR EXISTS (
			            SELECT 1 FROM swarm_peers sp
			            WHERE sp.instance_id = ct.swarm_instance_id AND sp.chat_id = a.id
			          )
			        )
			        AND (
			          CASE
			            WHEN ct.channel_id IS NOT NULL THEN EXISTS (
			              SELECT 1 FROM channels ch
			              WHERE ch.id = ct.channel_id AND ch.org_id = $1::uuid AND ch.deleted_at IS NULL AND ch.visibility = 'org'
			            )
			            WHEN ct.project_id IS NOT NULL THEN EXISTS (
			              SELECT 1 FROM projects pr
			              WHERE pr.id = ct.project_id AND pr.org_id = $1::uuid AND pr.archived_at IS NULL AND pr.visibility = 'org'
			            )
			            WHEN ct.board_id IS NOT NULL THEN EXISTS (
			              SELECT 1 FROM boards b WHERE b.id = ct.board_id AND b.org_id = $1::uuid
			            )
			            ELSE FALSE
			          END
			        )
			    )
			    OR EXISTS (
			      SELECT 1
			      FROM thread_subscriptions ts
			      JOIN channels ch
			        ON ts.source = 'channel_thread'
			       AND split_part(ts.external_id, ':', 1) ~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$'
			       AND ch.id = split_part(ts.external_id, ':', 1)::uuid
			       AND ch.org_id = $1::uuid
			       AND ch.deleted_at IS NULL
			       AND ch.visibility = 'org'
			      WHERE ts.org_id = $1::uuid
			        AND ts.chat_id = a.id
			    )
			  )
		)`,
		orgID, profileID, chatID,
	).Scan(&eligible)
	return err == nil && eligible
}

// DreamEvidenceItem is one compact historical turn or task outcome fed to the Dreamer.
type DreamEvidenceItem struct {
	Kind      string
	Timestamp time.Time
	Snippet   string
}

// GatherDreamEvidence loads compact recent activity for profileID since cursor
// strictly from explicitly shared org-visible execution contexts (the profile's
// shared singleton thread, org-visible board/channel/project tasks & swarms,
// and org-visible channel thread subscriptions). Private member conversations
// and private channel/project threads are never included in shared profile memory.
func (s *Store) GatherDreamEvidence(ctx context.Context, orgID, profileID string, since time.Time, limit int) ([]DreamEvidenceItem, error) {
	items, _, err := s.GatherDreamEvidenceWithTotal(ctx, orgID, profileID, since, limit)
	return items, err
}

// GatherDreamEvidenceWithTotal loads up to limit compact evidence items for the
// Dreamer prompt AND returns the total count of eligible activity events since
// cursor so dream_min_events thresholds above limit are evaluated accurately.
func (s *Store) GatherDreamEvidenceWithTotal(ctx context.Context, orgID, profileID string, since time.Time, limit int) ([]DreamEvidenceItem, int, error) {
	if limit <= 0 || limit > 40 {
		limit = 30
	}
	if since.IsZero() {
		since = time.Now().Add(-7 * 24 * time.Hour)
	}
	rows, err := s.pool.Query(ctx, `
		WITH target_chats AS (
			SELECT DISTINCT c.id
			FROM chats c
			LEFT JOIN turn_commands tc ON tc.chat_id = c.id
			LEFT JOIN profiles p ON p.id = $2::uuid
			WHERE c.org_id = $1::uuid
			  AND c.internal = TRUE
			  AND (
			    (
			      c.id = p.singleton_chat_id
			      AND NOT EXISTS (
			        SELECT 1
			        FROM thread_subscriptions ts
			        JOIN channels ch
			          ON ts.source = 'channel_thread'
			         AND split_part(ts.external_id, ':', 1) ~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$'
			         AND ch.id = split_part(ts.external_id, ':', 1)::uuid
			         AND ch.org_id = $1::uuid
			        WHERE ts.org_id = $1::uuid
			          AND ts.chat_id = c.id
			          AND (ch.deleted_at IS NOT NULL OR ch.visibility <> 'org')
			      )
			    )
			    OR (
			      tc.profile_id = $2::uuid
			      AND (
			        EXISTS (
			          SELECT 1
			          FROM channel_tasks ct
			          WHERE ct.org_id = $1::uuid
			            AND ct.deleted_at IS NULL
			            AND (
			              ct.chat_id = c.id
			              OR EXISTS (
			                SELECT 1 FROM swarm_peers sp
			                WHERE sp.instance_id = ct.swarm_instance_id AND sp.chat_id = c.id
			              )
			            )
			            AND (
			              CASE
			                WHEN ct.channel_id IS NOT NULL THEN EXISTS (
			                  SELECT 1 FROM channels ch
			                  WHERE ch.id = ct.channel_id AND ch.org_id = $1::uuid AND ch.deleted_at IS NULL AND ch.visibility = 'org'
			                )
			                WHEN ct.project_id IS NOT NULL THEN EXISTS (
			                  SELECT 1 FROM projects pr
			                  WHERE pr.id = ct.project_id AND pr.org_id = $1::uuid AND pr.archived_at IS NULL AND pr.visibility = 'org'
			                )
			                WHEN ct.board_id IS NOT NULL THEN EXISTS (
			                  SELECT 1 FROM boards b WHERE b.id = ct.board_id AND b.org_id = $1::uuid
			                )
			                ELSE FALSE
			              END
			            )
			        )
			        OR EXISTS (
			          SELECT 1
			          FROM thread_subscriptions ts
			          JOIN channels ch
			            ON ts.source = 'channel_thread'
			           AND split_part(ts.external_id, ':', 1) ~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$'
			           AND ch.id = split_part(ts.external_id, ':', 1)::uuid
			           AND ch.org_id = $1::uuid
			           AND ch.deleted_at IS NULL
			           AND ch.visibility = 'org'
			          WHERE ts.org_id = $1::uuid
			            AND ts.chat_id = c.id
			            AND ts.profile_id = $2::uuid
			        )
			      )
			    )
			  )
		)
		SELECT e.type, e.created_at,
		       left(regexp_replace(trim(guild_thread_event_text(e.type, e.payload)), '\s+', ' ', 'g'), 700) AS snippet,
		       COUNT(*) OVER()::int AS total_count
		FROM thread_events e
		JOIN target_chats tc ON tc.id = e.chat_id
		WHERE e.type IN ('user_message', 'assistant_message')
		  AND e.created_at > $3
		  AND trim(guild_thread_event_text(e.type, e.payload)) <> ''
		ORDER BY e.created_at ASC
		FETCH FIRST $4 ROWS WITH TIES`,
		orgID, profileID, since, limit,
	)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	out := make([]DreamEvidenceItem, 0, limit)
	totalCount := 0
	for rows.Next() {
		var item DreamEvidenceItem
		var rowTotal int
		if err := rows.Scan(&item.Kind, &item.Timestamp, &item.Snippet, &rowTotal); err != nil {
			return nil, 0, err
		}
		if rowTotal > totalCount {
			totalCount = rowTotal
		}
		out = append(out, item)
	}
	return out, totalCount, rows.Err()
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && (s[cut]&0xc0) == 0x80 {
		cut--
	}
	return s[:cut]
}

// ListProfilesDueForAutoDream returns profiles where dream_enabled=true and
// last_dream_at is older than dream_interval_hours.
func (s *Store) ListProfilesDueForAutoDream(ctx context.Context) ([]ProfileRow, error) {
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT %s
		FROM profiles
		WHERE dream_enabled = TRUE
          AND swarm_instance_id IS NULL
          AND (swarm_id IS NULL OR EXISTS (SELECT FROM agent_swarms sw
               WHERE sw.id=profiles.swarm_id AND profiles.id=ANY(sw.participant_profile_ids)))
		  AND (last_dream_at IS NULL OR last_dream_at < now() - make_interval(hours => GREATEST(1, dream_interval_hours)))
		ORDER BY COALESCE(last_dream_at, to_timestamp(0)) ASC
		LIMIT 20`, profileSelectCols))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ProfileRow
	for rows.Next() {
		p, err := scanProfileRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// GetProfileMemorySnapshotForUser builds the authorized profile memory snapshot
// (matching GET /api/v1/profiles/{id}/memory) for userID/userRole. Returns
// (nil, false, nil) when the member is not authorized to view profileID.
func (s *Store) GetProfileMemorySnapshotForUser(ctx context.Context, orgID, userID, userRole, profileID string) (json.RawMessage, bool, error) {
	if s == nil || orgID == "" || profileID == "" {
		return nil, false, nil
	}
	profile, err := s.GetProfile(ctx, orgID, profileID)
	if err != nil {
		return nil, false, err
	}
	if userRole != "admin" {
		if !profile.AvailableInWork {
			return nil, false, nil
		}
		var userTeams []string
		if resolved, rErr := s.ResolvePrincipal(ctx, orgID, userID); rErr == nil && resolved != nil {
			userTeams = resolved.Teams
		}
		if !userAllowedForProfile(userRole, userTeams, profile.AllowedTeams) {
			return nil, false, nil
		}
	}
	files, err := s.ListAgentMemoryFiles(ctx, profile.ID)
	if err != nil {
		return nil, false, err
	}
	runs, err := s.ListAgentDreamRuns(ctx, profile.ID, 10)
	if err != nil {
		return nil, false, err
	}
	raw, err := json.Marshal(map[string]any{
		"profile_id":           profile.ID,
		"dream_enabled":        profile.DreamEnabled,
		"dream_interval_hours": profile.DreamIntervalHours,
		"dream_min_events":     profile.DreamMinEvents,
		"last_dream_at":        profile.LastDreamAt,
		"files":                files,
		"dream_runs":           runs,
	})
	if err != nil {
		return nil, false, err
	}
	return raw, true, nil
}

// DreamMemoryUpsert is one file upsert inside an atomic Dreaming memory patch.
type DreamMemoryUpsert struct {
	Path    string
	Title   string
	Content string
}

// ErrDreamMemoryConflict is returned by ApplyDreamMemoryPatch when one or more
// memory files were modified, added, or deleted concurrently while Dreaming ran.
var ErrDreamMemoryConflict = errors.New("agent memory files changed concurrently during consolidation")

// ApplyDreamMemoryPatch atomically validates and applies all deletes and upserts
// from one Dreaming pass inside a single transaction. If expectedSnapshot is
// non-nil, the transaction locks the profile's memory rows and verifies that no
// concurrent edits occurred since the snapshot was read, returning
// ErrDreamMemoryConflict if anything changed.
func (s *Store) ApplyDreamMemoryPatch(ctx context.Context, orgID, profileID string, expectedSnapshot map[string]time.Time, deletes []string, upserts []DreamMemoryUpsert) ([]string, error) {
	if !crypto.IsUUID(orgID) || !crypto.IsUUID(profileID) {
		return nil, ErrBadRequest("invalid org or profile id")
	}
	var changed []string
	gitUpserts := make(map[string]string, len(upserts))
	gitDeletes := make([]string, 0, len(deletes))
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if expectedSnapshot != nil {
			rows, qErr := tx.Query(ctx,
				`SELECT path, updated_at FROM agent_memory_files WHERE profile_id = $1::uuid FOR UPDATE`,
				profileID,
			)
			if qErr != nil {
				return qErr
			}
			current := make(map[string]time.Time, len(expectedSnapshot))
			for rows.Next() {
				var p string
				var ts time.Time
				if sErr := rows.Scan(&p, &ts); sErr != nil {
					rows.Close()
					return sErr
				}
				current[p] = ts.UTC()
			}
			rows.Close()
			if rErr := rows.Err(); rErr != nil {
				return rErr
			}
			if len(current) != len(expectedSnapshot) {
				return ErrDreamMemoryConflict
			}
			for p, expectedTS := range expectedSnapshot {
				curTS, ok := current[p]
				if !ok || !curTS.Equal(expectedTS.UTC()) {
					return ErrDreamMemoryConflict
				}
			}
		}
		for _, delPath := range deletes {
			norm, err := NormalizeMemoryPath(delPath)
			if err != nil {
				return fmt.Errorf("invalid delete path %q: %w", delPath, err)
			}
			tag, err := tx.Exec(ctx, `DELETE FROM agent_memory_files WHERE profile_id = $1::uuid AND path = $2`, profileID, norm)
			if err != nil {
				return err
			}
			if tag.RowsAffected() > 0 {
				changed = append(changed, "-"+norm)
				gitDeletes = append(gitDeletes, norm)
			}
		}
		writtenInPatch := make(map[string]bool, len(upserts))
		for _, up := range upserts {
			content := strings.TrimSpace(up.Content)
			if content == "" {
				continue
			}
			path, err := NormalizeMemoryPath(up.Path)
			if err != nil {
				return fmt.Errorf("invalid upsert path %q: %w", up.Path, err)
			}
			limit := MaxMemoryFileBytes
			if path == MemoryIndexPath {
				limit = MaxMemoryIndexBytes
			}
			if len(content) > limit {
				content = truncateUTF8Bytes(content, limit)
			}
			title := strings.TrimSpace(up.Title)
			if title == "" {
				if path == MemoryIndexPath {
					title = "Memory Index"
				} else {
					title = strings.TrimSuffix(path, ".md")
				}
			}
			var count int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM agent_memory_files WHERE profile_id = $1::uuid AND path <> $2`, profileID, path).Scan(&count); err != nil {
				return err
			}
			if count >= MaxMemoryFiles {
				return ErrBadRequest(fmt.Sprintf("agent memory limit reached (%d files); consolidate or delete obsolete notes first", MaxMemoryFiles))
			}
			_, existedInSnapshot := expectedSnapshot[path]
			if expectedSnapshot != nil && !existedInSnapshot && !writtenInPatch[path] {
				tag, err := tx.Exec(ctx, `
					INSERT INTO agent_memory_files (id, org_id, profile_id, path, title, content, updated_by)
					VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, 'dream')
					ON CONFLICT (profile_id, path) DO NOTHING`,
					crypto.UUIDv7(), orgID, profileID, path, title, content,
				)
				if err != nil {
					return err
				}
				if tag.RowsAffected() == 0 {
					return ErrDreamMemoryConflict
				}
			} else {
				if _, err := tx.Exec(ctx, `
					INSERT INTO agent_memory_files (id, org_id, profile_id, path, title, content, updated_by)
					VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, 'dream')
					ON CONFLICT (profile_id, path) DO UPDATE SET
						title = EXCLUDED.title,
						content = EXCLUDED.content,
						updated_by = EXCLUDED.updated_by,
						updated_at = now()`,
					crypto.UUIDv7(), orgID, profileID, path, title, content,
				); err != nil {
					return err
				}
			}
			writtenInPatch[path] = true
			gitUpserts[path] = content
			changed = append(changed, path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(changed) > 0 {
		s.bestEffortCommitProfileMemoryGit(ctx, orgID, profileID, "dream", "Consolidate profile memory", gitUpserts, gitDeletes)
		notifyProfileMemorySync(ctx, s.pool, orgID, profileID)
	}
	return changed, nil
}

// TouchLastDreamAt records that the background Dreaming scheduler checked
// profileID without advancing last_dream_cursor, so inactive profiles do not
// starve active ones at the front of the due queue.
func (s *Store) TouchLastDreamAt(ctx context.Context, profileID string) error {
	if s == nil || s.pool == nil || !crypto.IsUUID(profileID) {
		return nil
	}
	_, err := s.pool.Exec(ctx, `UPDATE profiles SET last_dream_at = now() WHERE id = $1::uuid`, profileID)
	return err
}
