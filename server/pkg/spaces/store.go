package spaces

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

const (
	rrfK               = 60.0
	searchCandidateCap = 40
	maxHNSWVectorDims  = 2000
)

// Store manages Spaces, folders, versioned documents, indexed chunks,
// org settings, and authorized hybrid search in PostgreSQL.
type Store struct {
	pool   *pgxpool.Pool
	logger *slog.Logger

	vectorMu         sync.RWMutex
	vectorChecked    bool
	hasVector        bool
	hasIterativeScan bool

	trgmMu      sync.RWMutex
	trgmChecked bool
	hasTrgm     bool

	indexMu     sync.Mutex
	ensuredDims map[int]bool
}

// NewStore creates a Spaces Store backed by pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{
		pool:        pool,
		logger:      slog.Default(),
		ensuredDims: make(map[int]bool),
	}
}

// Pool returns the underlying PostgreSQL connection pool.
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// ResetVectorExtensionCache clears the cached pgvector availability flag (primarily for tests).
func (s *Store) ResetVectorExtensionCache() {
	s.vectorMu.Lock()
	s.vectorChecked = false
	s.hasVector = false
	s.hasIterativeScan = false
	s.vectorMu.Unlock()
}

// ResetTrgmExtensionCache clears the cached pg_trgm availability flag (primarily for tests).
func (s *Store) ResetTrgmExtensionCache() {
	s.trgmMu.Lock()
	s.trgmChecked = false
	s.hasTrgm = false
	s.trgmMu.Unlock()
}

// HasTrgmExtension reports whether the pg_trgm extension is installed in PostgreSQL.
// The result is cached after the first successful check.
func (s *Store) HasTrgmExtension(ctx context.Context) bool {
	if s == nil || s.pool == nil {
		return false
	}
	s.trgmMu.RLock()
	if s.trgmChecked {
		v := s.hasTrgm
		s.trgmMu.RUnlock()
		return v
	}
	s.trgmMu.RUnlock()

	var ok bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_trgm')`,
	).Scan(&ok)
	if err != nil {
		return false
	}

	s.trgmMu.Lock()
	s.trgmChecked = true
	s.hasTrgm = ok
	s.trgmMu.Unlock()
	return ok
}

// pgvectorSupportsIterativeScan reports whether a pgvector extension version string
// supports hnsw.iterative_scan (introduced in pgvector 0.8.0).
func pgvectorSupportsIterativeScan(version string) bool {
	parts := strings.SplitN(strings.TrimSpace(version), ".", 3)
	if len(parts) < 2 {
		return false
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return false
	}
	minorStr := parts[1]
	if idx := strings.IndexAny(minorStr, "-+"); idx >= 0 {
		minorStr = minorStr[:idx]
	}
	minor, err := strconv.Atoi(minorStr)
	if err != nil {
		return false
	}
	return major > 0 || (major == 0 && minor >= 8)
}

// HasVectorExtension reports whether pgvector is installed and space_chunks has an embedding column.
// The result (along with pgvector 0.8+ iterative_scan support) is cached after the first successful check.
func (s *Store) HasVectorExtension(ctx context.Context) bool {
	if s == nil || s.pool == nil {
		return false
	}
	s.vectorMu.RLock()
	if s.vectorChecked {
		v := s.hasVector
		s.vectorMu.RUnlock()
		return v
	}
	s.vectorMu.RUnlock()

	var extVersion string
	var hasCol bool
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE((SELECT extversion FROM pg_extension WHERE extname = 'vector' LIMIT 1), ''),
		       EXISTS (
		           SELECT 1 FROM information_schema.columns
		           WHERE table_schema = current_schema()
		             AND table_name = 'space_chunks'
		             AND column_name = 'embedding'
		       )`).Scan(&extVersion, &hasCol)
	if err != nil {
		return false
	}
	ok := extVersion != "" && hasCol
	iterative := ok && pgvectorSupportsIterativeScan(extVersion)

	s.vectorMu.Lock()
	s.vectorChecked = true
	s.hasVector = ok
	s.hasIterativeScan = iterative
	s.vectorMu.Unlock()
	return ok
}

func (s *Store) supportsHNSWIterativeScan(ctx context.Context) bool {
	if !s.HasVectorExtension(ctx) {
		return false
	}
	s.vectorMu.RLock()
	v := s.hasIterativeScan
	s.vectorMu.RUnlock()
	return v
}

// EnsureVectorIndex safely attempts to create a partial HNSW cosine index on
// (embedding::vector(dims)) for 1 <= dims <= maxHNSWVectorDims when pgvector is installed.
// Silently skips dims > maxHNSWVectorDims or when pgvector is absent.
func (s *Store) EnsureVectorIndex(ctx context.Context, dims int) error {
	if dims < 1 || dims > maxHNSWVectorDims {
		if dims > maxHNSWVectorDims && s.logger != nil {
			s.logger.Debug("skipping HNSW vector index for dimensions > 2000", "dims", dims)
		}
		return nil
	}
	if !s.HasVectorExtension(ctx) {
		return nil
	}

	s.indexMu.Lock()
	if s.ensuredDims[dims] {
		s.indexMu.Unlock()
		return nil
	}
	s.indexMu.Unlock()

	stmt := fmt.Sprintf(
		`CREATE INDEX IF NOT EXISTS space_chunks_embedding_hnsw_d%d_idx
		 ON space_chunks USING hnsw ((embedding::vector(%d)) vector_cosine_ops)
		 WHERE embedding IS NOT NULL AND embedding_dims = %d`,
		dims, dims, dims,
	)
	if _, err := s.pool.Exec(ctx, stmt); err != nil {
		if s.logger != nil {
			s.logger.Warn("failed to ensure HNSW vector index; continuing without it", "dims", dims, "err", err)
		}
		return nil
	}

	s.indexMu.Lock()
	s.ensuredDims[dims] = true
	s.indexMu.Unlock()
	return nil
}

// standaloneSharedSQL reports whether standalone space alias "s" is shared
// (either org-wide or granted to at least one Member or Team).
// Unshared private Spaces stay strictly invisible to non-owners, including Org admins.
const standaloneSharedSQL = `(
	s.visibility = 'org'
	OR EXISTS (SELECT 1 FROM space_access sa WHERE sa.space_id = s.id)
)`

// canEditSQL checks whether ($2::boolean isAdmin, $3::uuid userID) may edit space alias "s".
// Standalone Spaces evaluate space_access; Org admins have edit access only on Spaces they own or that are shared.
// Project Spaces inherit edit access from their owning Project.
const canEditSQL = `(
	s.owner_user_id = $3::uuid
	OR (s.kind = 'standalone' AND (
		($2::boolean AND ` + standaloneSharedSQL + `)
		OR EXISTS (
			SELECT 1 FROM space_access g
			WHERE g.space_id = s.id AND g.level = 'edit' AND (
				g.user_id = $3::uuid
				OR (g.team_id IS NOT NULL AND EXISTS (
					SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = $3::uuid
				))
			)
		)
	))
	OR (s.kind = 'project' AND EXISTS (
		SELECT 1 FROM projects p
		WHERE p.space_id = s.id AND p.org_id = s.org_id AND (
			p.user_id = $3::uuid
			OR EXISTS (
				SELECT 1 FROM project_access g
				WHERE g.project_id = p.id AND g.level = 'edit' AND (
					g.user_id = $3::uuid
					OR (g.team_id IS NOT NULL AND EXISTS (
						SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = $3::uuid
					))
				)
			)
		)
	))
)`

// canViewSQL checks whether ($2::boolean isAdmin, $3::uuid userID) may view space alias "s".
// Standalone Spaces evaluate space_access; unshared private Spaces are strictly invisible to non-owners, including Org admins.
// Project Spaces inherit view access from their owning Project.
const canViewSQL = `(
	s.owner_user_id = $3::uuid
	OR (s.kind = 'standalone' AND (
		($2::boolean AND ` + standaloneSharedSQL + `)
		OR s.visibility = 'org'
		OR EXISTS (
			SELECT 1 FROM space_access g
			WHERE g.space_id = s.id AND (
				g.user_id = $3::uuid
				OR (g.team_id IS NOT NULL AND EXISTS (
					SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = $3::uuid
				))
			)
		)
	))
	OR (s.kind = 'project' AND EXISTS (
		SELECT 1 FROM projects p
		WHERE p.space_id = s.id AND p.org_id = s.org_id AND (
			p.user_id = $3::uuid
			OR p.visibility = 'org'
			OR EXISTS (
				SELECT 1 FROM project_access g
				WHERE g.project_id = p.id AND (
					g.user_id = $3::uuid
					OR (g.team_id IS NOT NULL AND EXISTS (
						SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = $3::uuid
					))
				)
			)
		)
	))
)`

const spaceSummarySelect = `
	s.id::text,
	s.org_id::text,
	s.owner_user_id::text,
	COALESCE(NULLIF(u.display_name, ''), u.email) AS owner_label,
	s.name,
	s.description,
	s.kind,
	s.visibility,
	s.agent_writable,
	COALESCE(ac.team_count, 0) AS team_count,
	COALESCE(ac.user_count, 0) AS user_count,
	COALESCE(ds.document_count, 0) AS document_count,
	COALESCE(ds.indexing_count, 0) AS indexing_count,
	COALESCE(ds.failed_count, 0) AS failed_count,
	COALESCE(ds.deleted_document_count, 0) AS deleted_document_count,
	COALESCE(ds.total_size_bytes, 0) AS total_size_bytes,
	s.deleted_at,
	s.deleted_by::text AS deleted_by,
	COALESCE((SELECT COALESCE(NULLIF(du.display_name, ''), du.email) FROM users du WHERE du.id = s.deleted_by), '') AS deleted_by_name,
	to_char(s.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS created_at,
	to_char(s.updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS updated_at`

const spaceSummaryFrom = `
	FROM spaces s
	JOIN users u ON u.id = s.owner_user_id
	LEFT JOIN (
		SELECT
			space_id,
			COUNT(*) FILTER (WHERE team_id IS NOT NULL)::int AS team_count,
			COUNT(*) FILTER (WHERE user_id IS NOT NULL)::int AS user_count
		FROM space_access
		GROUP BY space_id
	) ac ON ac.space_id = s.id
	LEFT JOIN (
		SELECT
			space_id,
			COUNT(*) FILTER (WHERE deleted_at IS NULL)::int AS document_count,
			COUNT(*) FILTER (WHERE deleted_at IS NULL AND status IN ('pending', 'converting', 'embedding'))::int AS indexing_count,
			COUNT(*) FILTER (WHERE deleted_at IS NULL AND status = 'failed')::int AS failed_count,
			COUNT(*) FILTER (WHERE deleted_at IS NOT NULL)::int AS deleted_document_count,
			COALESCE(SUM(size_bytes) FILTER (WHERE deleted_at IS NULL), 0)::bigint AS total_size_bytes
		FROM space_documents
		GROUP BY space_id
	) ds ON ds.space_id = s.id`

func formatAccessSummary(vis Visibility, teamCount, userCount int) string {
	if vis == VisibilityOrg {
		return "Everyone in org"
	}
	if teamCount == 0 && userCount == 0 {
		return "Private"
	}
	var parts []string
	if teamCount == 1 {
		parts = append(parts, "1 team")
	} else if teamCount > 1 {
		parts = append(parts, fmt.Sprintf("%d teams", teamCount))
	}
	if userCount == 1 {
		parts = append(parts, "1 person")
	} else if userCount > 1 {
		parts = append(parts, fmt.Sprintf("%d people", userCount))
	}
	return strings.Join(parts, " · ")
}

func scanSpaceSummary(row pgx.Row, userID string, isAdmin bool) (SpaceSummary, error) {
	var r SpaceSummary
	var vis string
	var teamCount, userCount int
	var deletedAt *time.Time
	var canEdit bool
	err := row.Scan(
		&r.ID, &r.OrgID, &r.OwnerUserID, &r.OwnerLabel,
		&r.Name, &r.Description, &r.Kind, &vis, &r.AgentWritable, &teamCount, &userCount,
		&r.DocumentCount, &r.IndexingCount, &r.FailedCount, &r.DeletedDocumentCount, &r.TotalSizeBytes,
		&deletedAt, &r.DeletedBy, &r.DeletedByName,
		&r.CreatedAt, &r.UpdatedAt, &canEdit,
	)
	if err != nil {
		return SpaceSummary{}, err
	}
	if deletedAt != nil {
		utc := deletedAt.UTC()
		r.DeletedAt = &utc
	}
	r.Visibility = Visibility(vis)
	isShared := r.Visibility == VisibilityOrg || teamCount > 0 || userCount > 0
	isAdminOnSpace := r.Kind == KindStandalone && isAdmin && (r.OwnerUserID == userID || isShared)
	r.CanEdit = canEdit
	r.CanManage = r.OwnerUserID == userID || isAdminOnSpace
	r.CanPermanentlyDelete = isAdmin && (r.OwnerUserID == userID || (r.Kind == KindStandalone && isShared))
	r.AccessSummary = formatAccessSummary(r.Visibility, teamCount, userCount)
	switch {
	case r.OwnerUserID == userID:
		r.AccessLevel = "owner"
		r.CanEdit = true
		r.CanDelete = true
	case isAdminOnSpace:
		r.AccessLevel = "admin"
		r.CanEdit = true
		r.CanDelete = true
	case canEdit:
		r.AccessLevel = "edit"
		r.CanDelete = false
	default:
		r.AccessLevel = "read"
		r.CanDelete = false
	}
	return r, nil
}

// ListSpaces returns all standalone Spaces visible to (userID, isAdmin) within orgID, ordered by updated_at DESC.
// Project-owned workspace Spaces (kind = 'project') are intentionally excluded from the standalone index.
// Soft-deleted Spaces are excluded unless includeDeleted is true.
func (s *Store) ListSpaces(ctx context.Context, orgID, userID string, isAdmin bool, includeDeleted ...bool) ([]SpaceSummary, error) {
	incDel := len(includeDeleted) > 0 && includeDeleted[0]
	deletedFilter := " AND s.deleted_at IS NULL"
	if incDel {
		deletedFilter = ""
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+spaceSummarySelect+`, `+canEditSQL+` AS can_edit `+
			spaceSummaryFrom+`
		 WHERE s.org_id = $1::uuid AND s.kind = 'standalone'`+deletedFilter+` AND `+canViewSQL+`
		 ORDER BY s.updated_at DESC, s.id`,
		orgID, isAdmin, userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SpaceSummary, 0)
	for rows.Next() {
		r, err := scanSpaceSummary(rows, userID, isAdmin)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListVisible returns all standalone Spaces visible to (userID, isAdmin) within orgID.
func (s *Store) ListVisible(ctx context.Context, orgID, userID string, isAdmin bool, includeDeleted ...bool) ([]SpaceSummary, error) {
	return s.ListSpaces(ctx, orgID, userID, isAdmin, includeDeleted...)
}

// ListVisibleJSON returns visible active standalone Spaces marshaled as JSON for hub sync/live snapshot providers.
func (s *Store) ListVisibleJSON(ctx context.Context, orgID, userID string, isAdmin bool) (json.RawMessage, error) {
	rows, err := s.ListSpaces(ctx, orgID, userID, isAdmin, false)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(rows)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
}

// ListDeletedVisibleJSON returns a JSON array of soft-deleted standalone Spaces visible to userID.
func (s *Store) ListDeletedVisibleJSON(ctx context.Context, orgID, userID string, isAdmin bool) (json.RawMessage, error) {
	rows, err := s.ListSpaces(ctx, orgID, userID, isAdmin, true)
	if err != nil {
		return nil, err
	}
	deleted := make([]SpaceSummary, 0)
	for _, r := range rows {
		if r.DeletedAt != nil {
			deleted = append(deleted, r)
		}
	}
	raw, err := json.Marshal(deleted)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
}

// ListAllOrg returns every standalone Space in orgID visible to adminUserID
// (Spaces owned by adminUserID, plus all shared or org-wide Spaces).
// Unshared private Spaces owned by other Members are strictly excluded.
// Soft-deleted Spaces are excluded unless includeDeleted is true.
func (s *Store) ListAllOrg(ctx context.Context, orgID, adminUserID string, includeDeleted ...bool) ([]SpaceSummary, error) {
	incDel := len(includeDeleted) > 0 && includeDeleted[0]
	deletedFilter := " AND s.deleted_at IS NULL"
	if incDel {
		deletedFilter = ""
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+spaceSummarySelect+`, true AS can_edit `+
			spaceSummaryFrom+`
		 WHERE s.org_id = $1::uuid AND s.kind = 'standalone'`+deletedFilter+`
		   AND (s.owner_user_id = $2::uuid OR `+standaloneSharedSQL+`)
		 ORDER BY s.updated_at DESC, s.id`,
		orgID, adminUserID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SpaceSummary, 0)
	for rows.Next() {
		r, err := scanSpaceSummary(rows, adminUserID, true)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// CanViewSpace reports whether (userID, isAdmin) within orgID may view spaceID (standalone or project Space).
// Soft-deleted Spaces are excluded unless includeDeleted is true.
func (s *Store) CanViewSpace(ctx context.Context, orgID, userID string, isAdmin bool, spaceID string, includeDeleted ...bool) (bool, error) {
	if !crypto.IsUUID(orgID) || !crypto.IsUUID(userID) || !crypto.IsUUID(spaceID) {
		return false, nil
	}
	incDel := len(includeDeleted) > 0 && includeDeleted[0]
	deletedFilter := " AND s.deleted_at IS NULL"
	if incDel {
		deletedFilter = ""
	}
	var ok bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM spaces s
			WHERE s.org_id = $1::uuid AND s.id = $4::uuid`+deletedFilter+` AND `+canViewSQL+`
		)`,
		orgID, isAdmin, userID, spaceID,
	).Scan(&ok)
	return ok, err
}

// GetVisible returns one Space (standalone or project) visible to (userID, isAdmin), or 404 when missing, trashed (unless includeDeleted), or invisible.
func (s *Store) GetVisible(ctx context.Context, orgID, spaceID, userID string, isAdmin bool, includeDeleted ...bool) (*SpaceSummary, error) {
	incDel := len(includeDeleted) > 0 && includeDeleted[0]
	deletedFilter := " AND s.deleted_at IS NULL"
	if incDel {
		deletedFilter = ""
	}
	r, err := scanSpaceSummary(s.pool.QueryRow(ctx,
		`SELECT `+spaceSummarySelect+`, `+canEditSQL+` AS can_edit `+
			spaceSummaryFrom+`
		 WHERE s.org_id = $1::uuid AND s.id = $4::uuid`+deletedFilter+` AND `+canViewSQL,
		orgID, isAdmin, userID, spaceID,
	), userID, isAdmin)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such space")
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// Create inserts a new standalone Space and emits a guild_spaces notification.
func (s *Store) Create(ctx context.Context, orgID, ownerUserID, name, description string, visibility Visibility, isAdmin bool, agentWritable ...bool) (*SpaceSummary, error) {
	if visibility == "" {
		visibility = VisibilityPrivate
	}
	writable := len(agentWritable) > 0 && agentWritable[0]
	id := crypto.UUIDv7()
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`INSERT INTO spaces (id, org_id, owner_user_id, name, description, visibility, agent_writable, kind)
			 VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, $7, 'standalone')`,
			id, orgID, ownerUserID, name, description, string(visibility), writable,
		); err != nil {
			return err
		}
		return notifySpace(ctx, tx, SpaceNotifyEvent{
			OrgID:   orgID,
			SpaceID: id,
			Action:  "space_created",
		})
	})
	if err != nil {
		return nil, err
	}
	return s.GetVisible(ctx, orgID, id, ownerUserID, isAdmin)
}

// Update modifies a Space's metadata and governance fields.
// Name and description require edit access; visibility and agent_writable require owner or admin;
// owner_user_id transfer requires an organization admin and an active member of the same org.
func (s *Store) Update(
	ctx context.Context,
	orgID, spaceID, userID string,
	isAdmin bool,
	in UpdateSpaceInput,
) (*SpaceSummary, error) {
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var curName, curDesc, curVis, curOwnerID, curKind string
		var curAgentWritable, canEdit bool
		err := tx.QueryRow(ctx,
			`SELECT s.name, s.description, s.visibility, s.agent_writable, s.owner_user_id::text, s.kind, `+canEditSQL+` AS can_edit
			 FROM spaces s
			 WHERE s.org_id = $1::uuid AND s.id = $4::uuid AND s.deleted_at IS NULL AND `+canViewSQL+`
			 FOR UPDATE OF s`,
			orgID, isAdmin, userID, spaceID,
		).Scan(&curName, &curDesc, &curVis, &curAgentWritable, &curOwnerID, &curKind, &canEdit)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such space")
		}
		if err != nil {
			return err
		}
		if !canEdit {
			return errForbidden("you do not have permission to edit this space")
		}
		canManage := curOwnerID == userID || (curKind == KindStandalone && isAdmin)
		if in.AgentWritable != nil {
			if !canManage {
				return errForbidden("only the space owner or an organization admin can change agent write access")
			}
			curAgentWritable = *in.AgentWritable
		}
		if in.OwnerUserID != nil {
			if curKind == KindProject {
				return errForbidden("project workspace ownership cannot be transferred")
			}
			if !isAdmin {
				return errForbidden("only an organization admin can transfer space ownership")
			}
			targetOwner := strings.TrimSpace(*in.OwnerUserID)
			var active bool
			if err := tx.QueryRow(ctx,
				`SELECT active FROM users WHERE org_id = $1::uuid AND id = $2::uuid`,
				orgID, targetOwner,
			).Scan(&active); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return errBadRequest("target owner is not a member of this organization")
				}
				return err
			}
			if !active {
				return errBadRequest("target owner account is inactive")
			}
			curOwnerID = targetOwner
		}
		if in.Name != nil {
			curName = *in.Name
		}
		if in.Description != nil {
			curDesc = *in.Description
		}
		if in.Visibility != nil {
			if curKind == KindProject {
				return errForbidden("project workspace visibility cannot be changed; project spaces remain scoped to their project")
			}
			if !canManage {
				return errForbidden("only the space owner or an organization admin can change space visibility")
			}
			curVis = string(*in.Visibility)
		}
		if _, err := tx.Exec(ctx,
			`UPDATE spaces
			 SET name = $3, description = $4, visibility = $5, agent_writable = $6, owner_user_id = $7::uuid, updated_at = now()
			 WHERE org_id = $1::uuid AND id = $2::uuid`,
			orgID, spaceID, curName, curDesc, curVis, curAgentWritable, curOwnerID,
		); err != nil {
			return err
		}
		return notifySpace(ctx, tx, SpaceNotifyEvent{
			OrgID:   orgID,
			SpaceID: spaceID,
			Action:  "space_updated",
		})
	})
	if err != nil {
		return nil, err
	}
	sp, err := s.GetVisible(ctx, orgID, spaceID, userID, isAdmin)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
			// The caller's own authorized update revoked their visibility (for example, an admin
			// transferring their unshared private Space to another Member or changing an ungranted
			// org-wide Space to private). Return the updated summary cleanly.
			r, scanErr := scanSpaceSummary(s.pool.QueryRow(ctx,
				`SELECT `+spaceSummarySelect+`, `+canEditSQL+` AS can_edit `+
					spaceSummaryFrom+`
				 WHERE s.org_id = $1::uuid AND s.id = $4::uuid AND s.deleted_at IS NULL`,
				orgID, isAdmin, userID, spaceID,
			), userID, isAdmin)
			if scanErr != nil {
				if errors.Is(scanErr, pgx.ErrNoRows) {
					return nil, errNotFound("no such space")
				}
				return nil, scanErr
			}
			return &r, nil
		}
		return nil, err
	}
	return sp, nil
}

// SoftDeleteSpace moves a standalone Space to Trash (owner or org admin on a shared Space) without removing DB rows or S3 objects.
func (s *Store) SoftDeleteSpace(ctx context.Context, orgID, spaceID, userID string, isAdmin bool) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var ownerID, kind string
		var deletedAt *time.Time
		var isShared bool
		err := tx.QueryRow(ctx,
			`SELECT s.owner_user_id::text, s.kind, s.deleted_at, `+standaloneSharedSQL+` AS is_shared
			 FROM spaces s
			 WHERE s.org_id = $1::uuid AND s.id = $2::uuid
			 FOR UPDATE`,
			orgID, spaceID,
		).Scan(&ownerID, &kind, &deletedAt, &isShared)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such space")
		}
		if err != nil {
			return err
		}
		if ownerID != userID && kind == KindStandalone && !isShared {
			return errNotFound("no such space")
		}
		if ownerID != userID && !(kind == KindStandalone && isAdmin) {
			return errForbidden("only the space owner or an admin can delete this space")
		}
		if kind == KindProject {
			return errForbidden("project workspace spaces cannot be deleted directly; delete the project instead")
		}
		if deletedAt != nil {
			return errNotFound("no such space")
		}
		if _, err := tx.Exec(ctx,
			`UPDATE spaces
			 SET deleted_at = now(), deleted_by = NULLIF($3, '')::uuid, updated_at = now()
			 WHERE org_id = $1::uuid AND id = $2::uuid AND deleted_at IS NULL`,
			orgID, spaceID, userID,
		); err != nil {
			return err
		}
		return notifySpace(ctx, tx, SpaceNotifyEvent{
			OrgID:   orgID,
			SpaceID: spaceID,
			Action:  "space_deleted",
		})
	})
}

// RestoreSpace restores a soft-deleted standalone Space from Trash (owner or org admin on a shared Space).
func (s *Store) RestoreSpace(ctx context.Context, orgID, spaceID, userID string, isAdmin bool) (*SpaceSummary, error) {
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var ownerID, kind string
		var deletedAt *time.Time
		var isShared bool
		err := tx.QueryRow(ctx,
			`SELECT s.owner_user_id::text, s.kind, s.deleted_at, `+standaloneSharedSQL+` AS is_shared
			 FROM spaces s
			 WHERE s.org_id = $1::uuid AND s.id = $2::uuid
			 FOR UPDATE`,
			orgID, spaceID,
		).Scan(&ownerID, &kind, &deletedAt, &isShared)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such space")
		}
		if err != nil {
			return err
		}
		if ownerID != userID && kind == KindStandalone && !isShared {
			return errNotFound("no such space")
		}
		if ownerID != userID && !(kind == KindStandalone && isAdmin) {
			return errForbidden("only the space owner or an admin can restore this space")
		}
		if kind == KindProject {
			return errForbidden("project workspace spaces cannot be restored directly")
		}
		if deletedAt == nil {
			return errNotFound("space is not in trash")
		}
		if _, err := tx.Exec(ctx,
			`UPDATE spaces
			 SET deleted_at = NULL, deleted_by = NULL, updated_at = now()
			 WHERE org_id = $1::uuid AND id = $2::uuid AND deleted_at IS NOT NULL`,
			orgID, spaceID,
		); err != nil {
			return err
		}
		return notifySpace(ctx, tx, SpaceNotifyEvent{
			OrgID:   orgID,
			SpaceID: spaceID,
			Action:  "space_restored",
		})
	})
	if err != nil {
		return nil, err
	}
	return s.GetVisible(ctx, orgID, spaceID, userID, isAdmin)
}

// HardDeleteSpace permanently removes a standalone Space (active or trashed) and returns all S3 object keys to purge.
// Callers must enforce Org admin authorization before invoking this method; unshared private Spaces owned by another Member return 404.
func (s *Store) HardDeleteSpace(ctx context.Context, orgID, spaceID, userID string) ([]string, error) {
	var s3Keys []string
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var ownerID, kind string
		var isShared bool
		err := tx.QueryRow(ctx,
			`SELECT s.owner_user_id::text, s.kind, `+standaloneSharedSQL+` AS is_shared
			 FROM spaces s
			 WHERE s.org_id = $1::uuid AND s.id = $2::uuid
			 FOR UPDATE`,
			orgID, spaceID,
		).Scan(&ownerID, &kind, &isShared)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such space")
		}
		if err != nil {
			return err
		}
		if kind == KindProject {
			return errForbidden("project workspace spaces cannot be deleted directly; delete the project instead")
		}
		if ownerID != userID && !isShared {
			return errNotFound("no such space")
		}

		keys, err := collectVersionS3Keys(ctx, tx,
			`SELECT original_s3_key, markdown_s3_key FROM space_document_versions WHERE org_id = $1::uuid AND space_id = $2::uuid`,
			orgID, spaceID,
		)
		if err != nil {
			return err
		}
		assetRows, err := tx.Query(ctx,
			`SELECT s3_key FROM space_assets WHERE org_id = $1::uuid AND space_id = $2::uuid`,
			orgID, spaceID,
		)
		if err != nil {
			return err
		}
		for assetRows.Next() {
			var k string
			if err := assetRows.Scan(&k); err != nil {
				assetRows.Close()
				return err
			}
			if k != "" {
				keys = append(keys, k)
			}
		}
		if err := assetRows.Err(); err != nil {
			assetRows.Close()
			return err
		}
		assetRows.Close()
		s3Keys = keys

		if _, err := tx.Exec(ctx,
			`UPDATE space_documents SET current_version_id = NULL WHERE org_id = $1::uuid AND space_id = $2::uuid`,
			orgID, spaceID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM spaces WHERE org_id = $1::uuid AND id = $2::uuid`,
			orgID, spaceID,
		); err != nil {
			return err
		}
		return notifySpace(ctx, tx, SpaceNotifyEvent{
			OrgID:   orgID,
			SpaceID: spaceID,
			Action:  "space_deleted",
		})
	})
	if err != nil {
		return nil, err
	}
	return s3Keys, nil
}

// OrgStorageUsageBytes returns total bytes stored across an organization's spaces,
// counting both document versions and inline image assets.
func (s *Store) OrgStorageUsageBytes(ctx context.Context, orgID string) (int64, error) {
	var total int64
	err := s.pool.QueryRow(ctx,
		`SELECT (
			COALESCE((SELECT SUM(size_bytes) FROM space_document_versions WHERE org_id = $1::uuid), 0)
			+ COALESCE((SELECT SUM(size_bytes) FROM space_assets WHERE org_id = $1::uuid), 0)
		)::bigint`,
		orgID,
	).Scan(&total)
	return total, err
}

// --- Folder CRUD ---

const folderSelectColumns = `
	id::text, org_id::text, space_id::text, parent_id::text, name, sort_order,
	COALESCE(created_by::text, '') AS created_by,
	to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS created_at,
	to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS updated_at`

func scanFolder(row pgx.Row) (SpaceFolder, error) {
	var f SpaceFolder
	err := row.Scan(&f.ID, &f.OrgID, &f.SpaceID, &f.ParentID, &f.Name, &f.SortOrder, &f.CreatedBy, &f.CreatedAt, &f.UpdatedAt)
	return f, err
}

// ListFolders returns all folders inside a Space ordered by manual sort_order then name.
func (s *Store) ListFolders(ctx context.Context, orgID, spaceID string) ([]SpaceFolder, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+folderSelectColumns+`
		 FROM space_folders
		 WHERE org_id = $1::uuid AND space_id = $2::uuid
		 ORDER BY sort_order ASC, lower(name) ASC, id ASC`,
		orgID, spaceID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SpaceFolder, 0)
	for rows.Next() {
		f, err := scanFolder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// GetFolder loads a single folder scoped to (orgID, spaceID).
func (s *Store) GetFolder(ctx context.Context, orgID, spaceID, folderID string) (*SpaceFolder, error) {
	f, err := scanFolder(s.pool.QueryRow(ctx,
		`SELECT `+folderSelectColumns+`
		 FROM space_folders
		 WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid`,
		orgID, spaceID, folderID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such folder")
	}
	if err != nil {
		return nil, err
	}
	return &f, nil
}

// GetFolderPath returns the slash-separated folder path from root to folderID (e.g. "runbooks/prod").
func (s *Store) GetFolderPath(ctx context.Context, orgID, spaceID, folderID string) (string, error) {
	if folderID == "" {
		return "", nil
	}
	rows, err := s.pool.Query(ctx,
		`WITH RECURSIVE chain AS (
			SELECT id, parent_id, name, 0 AS depth, ARRAY[id] AS path
			FROM space_folders
			WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid
			UNION ALL
			SELECT f.id, f.parent_id, f.name, c.depth + 1, c.path || f.id
			FROM space_folders f
			JOIN chain c ON f.id = c.parent_id
			WHERE f.org_id = $1::uuid AND f.space_id = $2::uuid AND c.depth < 32 AND NOT (f.id = ANY(c.path))
		)
		SELECT name FROM chain ORDER BY depth DESC`,
		orgID, spaceID, folderID,
	)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var segs []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return "", err
		}
		if strings.TrimSpace(name) != "" {
			segs = append(segs, strings.TrimSpace(name))
		}
	}
	return strings.Join(segs, "/"), rows.Err()
}

// FindFolderByParentAndName finds a folder case-insensitively by parent and name, or returns nil when absent.
func (s *Store) FindFolderByParentAndName(ctx context.Context, orgID, spaceID string, parentID *string, name string) (*SpaceFolder, error) {
	var row pgx.Row
	if parentID == nil || *parentID == "" {
		row = s.pool.QueryRow(ctx,
			`SELECT `+folderSelectColumns+`
			 FROM space_folders
			 WHERE org_id = $1::uuid AND space_id = $2::uuid AND parent_id IS NULL AND lower(name) = lower($3)`,
			orgID, spaceID, name,
		)
	} else {
		row = s.pool.QueryRow(ctx,
			`SELECT `+folderSelectColumns+`
			 FROM space_folders
			 WHERE org_id = $1::uuid AND space_id = $2::uuid AND parent_id = $3::uuid AND lower(name) = lower($4)`,
			orgID, spaceID, *parentID, name,
		)
	}
	f, err := scanFolder(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &f, nil
}

// CreateFolder inserts a new folder inside spaceID and emits a guild_spaces notify.
func (s *Store) CreateFolder(ctx context.Context, orgID, spaceID string, parentID *string, name, createdBy string) (*SpaceFolder, error) {
	id := crypto.UUIDv7()
	var out SpaceFolder
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var activeSpace int
		if err := tx.QueryRow(ctx,
			`SELECT 1 FROM spaces WHERE org_id = $1::uuid AND id = $2::uuid AND deleted_at IS NULL`,
			orgID, spaceID,
		).Scan(&activeSpace); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such space")
			}
			return err
		}
		if parentID != nil && *parentID != "" {
			var exists int
			if err := tx.QueryRow(ctx,
				`SELECT 1 FROM space_folders WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid`,
				orgID, spaceID, *parentID,
			).Scan(&exists); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return errNotFound("parent folder not found in space")
				}
				return err
			}
		}
		var nextOrder int
		if err := tx.QueryRow(ctx,
			`SELECT COALESCE(MAX(sort_order), 0) + 10 FROM space_folders
			 WHERE org_id = $1::uuid AND space_id = $2::uuid
			   AND (($3::uuid IS NULL AND parent_id IS NULL) OR parent_id = $3::uuid)`,
			orgID, spaceID, nullableUUID(parentID),
		).Scan(&nextOrder); err != nil {
			return err
		}
		f, err := scanFolder(tx.QueryRow(ctx,
			`INSERT INTO space_folders (id, org_id, space_id, parent_id, name, sort_order, created_by)
			 VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, $6, NULLIF($7, '')::uuid)
			 RETURNING `+folderSelectColumns,
			id, orgID, spaceID, nullableUUID(parentID), name, nextOrder, createdBy,
		))
		if err != nil {
			if isUniqueViolation(err) {
				return errConflict("folder_exists", "a folder with that name already exists here")
			}
			return err
		}
		out = f
		tag, err := tx.Exec(ctx, `UPDATE spaces SET updated_at = now() WHERE id = $1::uuid AND deleted_at IS NULL`, spaceID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound("no such space")
		}
		return notifySpace(ctx, tx, SpaceNotifyEvent{
			OrgID:   orgID,
			SpaceID: spaceID,
			Action:  "folder_created",
		})
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateFolder renames and/or moves a folder after verifying moving it does not introduce a cycle.
func (s *Store) UpdateFolder(
	ctx context.Context,
	orgID, spaceID, folderID string,
	name *string,
	parentID *string,
	setParent bool,
) (*SpaceFolder, error) {
	var out SpaceFolder
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		// Serialize folder tree mutations within the Space before checking ancestry.
		var lockedSpaceID string
		if err := tx.QueryRow(ctx,
			`SELECT id::text FROM spaces WHERE org_id = $1::uuid AND id = $2::uuid AND deleted_at IS NULL FOR UPDATE`,
			orgID, spaceID,
		).Scan(&lockedSpaceID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such space")
			}
			return err
		}

		cur, err := scanFolder(tx.QueryRow(ctx,
			`SELECT `+folderSelectColumns+`
			 FROM space_folders
			 WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid
			 FOR UPDATE`,
			orgID, spaceID, folderID,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such folder")
		}
		if err != nil {
			return err
		}

		newName := cur.Name
		if name != nil {
			newName = *name
		}
		newParent := cur.ParentID
		if setParent {
			newParent = nullableUUID(parentID)
			if newParent != nil {
				if *newParent == folderID {
					return errBadRequest("folder cannot be its own parent")
				}
				// Verify target parent exists in the same Space and is not a descendant of folderID.
				var targetExists bool
				if err := tx.QueryRow(ctx,
					`SELECT EXISTS (
						SELECT 1 FROM space_folders
						WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid
					)`,
					orgID, spaceID, *newParent,
				).Scan(&targetExists); err != nil {
					return err
				}
				if !targetExists {
					return errNotFound("target parent folder not found")
				}
				var createsCycle bool
				if err := tx.QueryRow(ctx,
					`WITH RECURSIVE ancestors AS (
						SELECT id, parent_id, ARRAY[id] AS path FROM space_folders
						WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid
						UNION ALL
						SELECT f.id, f.parent_id, a.path || f.id FROM space_folders f
						JOIN ancestors a ON f.id = a.parent_id
						WHERE f.org_id = $1::uuid AND f.space_id = $2::uuid AND NOT (f.id = ANY(a.path))
					)
					SELECT EXISTS (SELECT 1 FROM ancestors WHERE id = $4::uuid)`,
					orgID, spaceID, *newParent, folderID,
				).Scan(&createsCycle); err != nil {
					return err
				}
				if createsCycle {
					return errBadRequest("cannot move a folder inside one of its own descendants")
				}
			}
		}

		f, err := scanFolder(tx.QueryRow(ctx,
			`UPDATE space_folders
			 SET name = $4, parent_id = $5::uuid, updated_at = now()
			 WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid
			 RETURNING `+folderSelectColumns,
			orgID, spaceID, folderID, newName, newParent,
		))
		if err != nil {
			if isUniqueViolation(err) {
				return errConflict("folder_exists", "a folder with that name already exists in the destination")
			}
			return err
		}
		out = f
		_, _ = tx.Exec(ctx, `UPDATE spaces SET updated_at = now() WHERE id = $1::uuid`, spaceID)
		return notifySpace(ctx, tx, SpaceNotifyEvent{
			OrgID:   orgID,
			SpaceID: spaceID,
			Action:  "folder_updated",
		})
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteFolder removes a folder and its subfolders, moving any active documents inside the
// subtree to Trash (with folder_id cleared) so non-admins cannot bypass soft-delete.
func (s *Store) DeleteFolder(ctx context.Context, orgID, spaceID, folderID, deletedBy string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var lockedSpaceID string
		if err := tx.QueryRow(ctx,
			`SELECT id::text FROM spaces WHERE org_id = $1::uuid AND id = $2::uuid AND deleted_at IS NULL FOR UPDATE`,
			orgID, spaceID,
		).Scan(&lockedSpaceID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such space")
			}
			return err
		}
		var exists int
		if err := tx.QueryRow(ctx,
			`SELECT 1 FROM space_folders WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid FOR UPDATE`,
			orgID, spaceID, folderID,
		).Scan(&exists); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such folder")
			}
			return err
		}

		// Move active documents in the entire folder subtree to Trash before deleting the folder
		// (already-trashed documents keep their deleted_at/deleted_by and have folder_id cleared via ON DELETE SET NULL).
		if _, err := tx.Exec(ctx,
			`WITH RECURSIVE subtree AS (
				SELECT id, ARRAY[id] AS path FROM space_folders WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid
				UNION ALL
				SELECT f.id, s.path || f.id FROM space_folders f JOIN subtree s ON f.parent_id = s.id
				WHERE f.org_id = $1::uuid AND f.space_id = $2::uuid AND NOT (f.id = ANY(s.path))
			)
			UPDATE space_documents
			SET deleted_at = now(), deleted_by = NULLIF($4, '')::uuid, folder_id = NULL, updated_at = now()
			WHERE org_id = $1::uuid AND space_id = $2::uuid AND folder_id IN (SELECT id FROM subtree) AND deleted_at IS NULL`,
			orgID, spaceID, folderID, deletedBy,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM space_folders WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid`,
			orgID, spaceID, folderID,
		); err != nil {
			return err
		}
		_, _ = tx.Exec(ctx, `UPDATE spaces SET updated_at = now() WHERE id = $1::uuid`, spaceID)
		return notifySpace(ctx, tx, SpaceNotifyEvent{
			OrgID:   orgID,
			SpaceID: spaceID,
			Action:  "folder_deleted",
		})
	})
}

// --- Document & Version CRUD ---

const docSelectColumns = `
	d.id::text, d.org_id::text, d.space_id::text, d.folder_id::text,
	d.title, d.filename, d.content_type, d.file_ext, d.is_markdown,
	d.current_version_id::text, d.current_version_num,
	d.size_bytes, d.sha256, d.status, d.status_message,
	d.chunk_count, d.page_count, d.embedding_model, d.embedding_dims, d.sort_order,
	COALESCE(d.created_by::text, '') AS created_by,
	COALESCE((SELECT COALESCE(NULLIF(u.display_name, ''), u.email) FROM users u WHERE u.id = d.created_by), '') AS created_by_name,
	COALESCE(d.updated_by::text, '') AS updated_by,
	COALESCE((SELECT COALESCE(NULLIF(u.display_name, ''), u.email) FROM users u WHERE u.id = d.updated_by), '') AS updated_by_name,
	d.deleted_at,
	d.deleted_by::text AS deleted_by,
	COALESCE((SELECT COALESCE(NULLIF(du.display_name, ''), du.email) FROM users du WHERE du.id = d.deleted_by), '') AS deleted_by_name,
	to_char(d.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS created_at,
	to_char(d.updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS updated_at`

func scanDocument(row pgx.Row) (SpaceDocument, error) {
	var d SpaceDocument
	var status string
	var deletedAt *time.Time
	err := row.Scan(
		&d.ID, &d.OrgID, &d.SpaceID, &d.FolderID,
		&d.Title, &d.Filename, &d.ContentType, &d.FileExt, &d.IsMarkdown,
		&d.CurrentVersionID, &d.CurrentVersionNum,
		&d.SizeBytes, &d.SHA256, &status, &d.StatusMessage,
		&d.ChunkCount, &d.PageCount, &d.EmbeddingModel, &d.EmbeddingDims, &d.SortOrder,
		&d.CreatedBy, &d.CreatedByName, &d.UpdatedBy, &d.UpdatedByName,
		&deletedAt, &d.DeletedBy, &d.DeletedByName,
		&d.CreatedAt, &d.UpdatedAt,
	)
	if err != nil {
		return SpaceDocument{}, err
	}
	if deletedAt != nil {
		utc := deletedAt.UTC()
		d.DeletedAt = &utc
	}
	d.Status = DocumentStatus(status)
	return d, nil
}

const versionSelectColumns = `
	id::text, org_id::text, space_id::text, document_id::text, version_num,
	filename, content_type, size_bytes, sha256,
	original_s3_key, markdown_s3_key, note,
	COALESCE(created_by::text, '') AS created_by,
	COALESCE((SELECT COALESCE(NULLIF(u.display_name, ''), u.email) FROM users u WHERE u.id = created_by), '') AS created_by_name,
	to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS created_at`

func scanVersion(row pgx.Row) (SpaceDocumentVersion, error) {
	var v SpaceDocumentVersion
	err := row.Scan(
		&v.ID, &v.OrgID, &v.SpaceID, &v.DocumentID, &v.VersionNum,
		&v.Filename, &v.ContentType, &v.SizeBytes, &v.SHA256,
		&v.OriginalS3Key, &v.MarkdownS3Key, &v.Note, &v.CreatedBy, &v.CreatedByName, &v.CreatedAt,
	)
	return v, err
}

// ListDocuments lists documents in spaceID. When allFolders is true, all documents are returned;
// otherwise documents matching folderID (or root when folderID is nil) are returned.
// Soft-deleted documents are excluded unless includeDeleted is true.
func (s *Store) ListDocuments(ctx context.Context, orgID, spaceID string, folderID *string, allFolders bool, includeDeleted ...bool) ([]SpaceDocument, error) {
	incDel := len(includeDeleted) > 0 && includeDeleted[0]
	deletedFilter := " AND d.deleted_at IS NULL"
	if incDel {
		deletedFilter = ""
	}
	var (
		rows pgx.Rows
		err  error
	)
	switch {
	case allFolders:
		rows, err = s.pool.Query(ctx,
			`SELECT `+docSelectColumns+`
			 FROM space_documents d
			 WHERE d.org_id = $1::uuid AND d.space_id = $2::uuid`+deletedFilter+`
			 ORDER BY d.sort_order ASC, d.created_at ASC, d.id ASC`,
			orgID, spaceID,
		)
	case folderID == nil || *folderID == "":
		rows, err = s.pool.Query(ctx,
			`SELECT `+docSelectColumns+`
			 FROM space_documents d
			 WHERE d.org_id = $1::uuid AND d.space_id = $2::uuid AND d.folder_id IS NULL`+deletedFilter+`
			 ORDER BY d.sort_order ASC, d.created_at ASC, d.id ASC`,
			orgID, spaceID,
		)
	default:
		rows, err = s.pool.Query(ctx,
			`SELECT `+docSelectColumns+`
			 FROM space_documents d
			 WHERE d.org_id = $1::uuid AND d.space_id = $2::uuid AND d.folder_id = $3::uuid`+deletedFilter+`
			 ORDER BY d.sort_order ASC, d.created_at ASC, d.id ASC`,
			orgID, spaceID, *folderID,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SpaceDocument, 0)
	for rows.Next() {
		d, err := scanDocument(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// GetDocument loads one document scoped to (orgID, spaceID).
// Soft-deleted documents are excluded unless includeDeleted is true.
func (s *Store) GetDocument(ctx context.Context, orgID, spaceID, docID string, includeDeleted ...bool) (*SpaceDocument, error) {
	incDel := len(includeDeleted) > 0 && includeDeleted[0]
	deletedFilter := " AND d.deleted_at IS NULL"
	if incDel {
		deletedFilter = ""
	}
	d, err := scanDocument(s.pool.QueryRow(ctx,
		`SELECT `+docSelectColumns+`
		 FROM space_documents d
		 WHERE d.org_id = $1::uuid AND d.space_id = $2::uuid AND d.id = $3::uuid`+deletedFilter,
		orgID, spaceID, docID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such document")
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// GetDocumentByID loads a document by ID only if its parent Space is visible to (userID, isAdmin).
// Returns both the document and its parent SpaceSummary.
// Soft-deleted documents and Spaces are excluded unless includeDeleted is true.
func (s *Store) GetDocumentByID(ctx context.Context, orgID, docID, userID string, isAdmin bool, includeDeleted ...bool) (*SpaceDocument, *SpaceSummary, error) {
	incDel := len(includeDeleted) > 0 && includeDeleted[0]
	deletedFilter := " AND d.deleted_at IS NULL AND s.deleted_at IS NULL"
	if incDel {
		deletedFilter = ""
	}
	var spaceID string
	err := s.pool.QueryRow(ctx,
		`SELECT d.space_id::text
		 FROM space_documents d
		 JOIN spaces s ON s.id = d.space_id
		 WHERE d.org_id = $1::uuid AND d.id = $4::uuid`+deletedFilter+` AND `+canViewSQL,
		orgID, isAdmin, userID, docID,
	).Scan(&spaceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, errNotFound("no such document")
	}
	if err != nil {
		return nil, nil, err
	}
	lib, err := s.GetVisible(ctx, orgID, spaceID, userID, isAdmin, incDel)
	if err != nil {
		return nil, nil, err
	}
	doc, err := s.GetDocument(ctx, orgID, spaceID, docID, incDel)
	if err != nil {
		return nil, nil, err
	}
	return doc, lib, nil
}

// GetDocumentByIDUnchecked loads a document by ID alone (used only after preview token verification).
// Soft-deleted documents and Spaces are excluded unless includeDeleted is true.
func (s *Store) GetDocumentByIDUnchecked(ctx context.Context, docID string, includeDeleted ...bool) (*SpaceDocument, error) {
	incDel := len(includeDeleted) > 0 && includeDeleted[0]
	deletedFilter := " AND d.deleted_at IS NULL AND s.deleted_at IS NULL"
	if incDel {
		deletedFilter = ""
	}
	d, err := scanDocument(s.pool.QueryRow(ctx,
		`SELECT `+docSelectColumns+`
		 FROM space_documents d
		 JOIN spaces s ON s.id = d.space_id
		 WHERE d.id = $1::uuid`+deletedFilter,
		docID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such document")
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// FindDocumentByFolderAndFilename returns an existing active document matching (spaceID, folderID, lower(filename)), or nil.
func (s *Store) FindDocumentByFolderAndFilename(
	ctx context.Context,
	orgID, spaceID string,
	folderID *string,
	filename string,
) (*SpaceDocument, error) {
	var row pgx.Row
	if folderID == nil || *folderID == "" {
		row = s.pool.QueryRow(ctx,
			`SELECT `+docSelectColumns+`
			 FROM space_documents d
			 WHERE d.org_id = $1::uuid AND d.space_id = $2::uuid AND d.folder_id IS NULL AND d.deleted_at IS NULL AND lower(d.filename) = lower($3)
			 LIMIT 1`,
			orgID, spaceID, filename,
		)
	} else {
		row = s.pool.QueryRow(ctx,
			`SELECT `+docSelectColumns+`
			 FROM space_documents d
			 WHERE d.org_id = $1::uuid AND d.space_id = $2::uuid AND d.folder_id = $3::uuid AND d.deleted_at IS NULL AND lower(d.filename) = lower($4)
			 LIMIT 1`,
			orgID, spaceID, *folderID, filename,
		)
	}
	d, err := scanDocument(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// CreateDocumentVersionInput carries fields for atomically creating a new document or adding a version.
type CreateDocumentVersionInput struct {
	DocumentID         string // If non-empty and exists, appends next version_num; otherwise creates new document with this ID (or new UUIDv7).
	VersionID          string // Optional pre-generated UUIDv7 for the version row.
	OrgID              string
	SpaceID            string
	FolderID           *string
	Title              string
	Filename           string
	ContentType        string
	FileExt            string
	IsMarkdown         bool
	SizeBytes          int64
	SHA256             string
	OriginalS3Key      string
	MarkdownS3Key      string
	Note               string
	UserID             string
	InitialStatus      DocumentStatus
	ExpectedVersionNum *int    // Optional optimistic concurrency guard checked under FOR UPDATE.
	ExpectedUpdatedAt  *string // Optional optimistic concurrency timestamp checked under FOR UPDATE.
}

// NextDocumentVersionNum returns the next version number for docID (or 1 if creating a new document).
func (s *Store) NextDocumentVersionNum(ctx context.Context, orgID, spaceID, docID string) (int, error) {
	if docID == "" {
		return 1, nil
	}
	var cur int
	err := s.pool.QueryRow(ctx,
		`SELECT current_version_num FROM space_documents WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid AND deleted_at IS NULL`,
		orgID, spaceID, docID,
	).Scan(&cur)
	if errors.Is(err, pgx.ErrNoRows) {
		return 1, nil
	}
	if err != nil {
		return 0, err
	}
	return cur + 1, nil
}

// CreateDocumentVersion atomically creates or updates a document and inserts its new immutable version row.
func (s *Store) CreateDocumentVersion(ctx context.Context, in CreateDocumentVersionInput) (*SpaceDocument, *SpaceDocumentVersion, error) {
	status := in.InitialStatus
	if status == "" {
		status = StatusPending
	}
	verID := in.VersionID
	if verID == "" {
		verID = crypto.UUIDv7()
	}

	var doc SpaceDocument
	var ver SpaceDocumentVersion

	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var activeSpace int
		if err := tx.QueryRow(ctx,
			`SELECT 1 FROM spaces WHERE org_id = $1::uuid AND id = $2::uuid AND deleted_at IS NULL`,
			in.OrgID, in.SpaceID,
		).Scan(&activeSpace); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such space")
			}
			return err
		}

		creating := true
		docID := in.DocumentID
		nextVersion := 1

		if docID != "" {
			var curVer int
			var curUpdatedAt string
			var deletedAt *time.Time
			err := tx.QueryRow(ctx,
				`SELECT current_version_num,
				        to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
				        deleted_at
				 FROM space_documents
				 WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid
				 FOR UPDATE`,
				in.OrgID, in.SpaceID, docID,
			).Scan(&curVer, &curUpdatedAt, &deletedAt)
			if err == nil {
				if deletedAt != nil {
					return errNotFound("no such document")
				}
				if in.ExpectedVersionNum != nil && *in.ExpectedVersionNum > 0 && curVer != *in.ExpectedVersionNum {
					return errConflict("conflict", "document was modified by another session; reload to review latest changes")
				}
				if in.ExpectedUpdatedAt != nil {
					if expected := strings.TrimSpace(*in.ExpectedUpdatedAt); expected != "" && curUpdatedAt != expected {
						return errConflict("conflict", "document was modified by another session; reload to review latest changes")
					}
				}
				creating = false
				nextVersion = curVer + 1
			} else if errors.Is(err, pgx.ErrNoRows) {
				if (in.ExpectedVersionNum != nil && *in.ExpectedVersionNum > 0) ||
					(in.ExpectedUpdatedAt != nil && strings.TrimSpace(*in.ExpectedUpdatedAt) != "") {
					return errNotFound("no such document")
				}
			} else {
				return err
			}
		} else {
			docID = crypto.UUIDv7()
		}

		if creating {
			var nextOrder int
			if err := tx.QueryRow(ctx,
				`SELECT COALESCE(MAX(sort_order), 0) + 10 FROM space_documents
				 WHERE org_id = $1::uuid AND space_id = $2::uuid AND deleted_at IS NULL
				   AND (($3::uuid IS NULL AND folder_id IS NULL) OR folder_id = $3::uuid)`,
				in.OrgID, in.SpaceID, nullableUUID(in.FolderID),
			).Scan(&nextOrder); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO space_documents (
					id, org_id, space_id, folder_id, title, filename, content_type, file_ext,
					is_markdown, current_version_id, current_version_num, size_bytes, sha256,
					status, status_message, sort_order, created_by, updated_by
				) VALUES (
					$1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, $6, $7, $8,
					$9, NULL, 1, $10, $11,
					$12, '', $13, NULLIF($14, '')::uuid, NULLIF($14, '')::uuid
				)`,
				docID, in.OrgID, in.SpaceID, nullableUUID(in.FolderID), in.Title, in.Filename, in.ContentType, in.FileExt,
				in.IsMarkdown, in.SizeBytes, in.SHA256, string(status), nextOrder, in.UserID,
			); err != nil {
				return err
			}
		}

		v, err := scanVersion(tx.QueryRow(ctx,
			`INSERT INTO space_document_versions (
				id, org_id, space_id, document_id, version_num,
				filename, content_type, size_bytes, sha256,
				original_s3_key, markdown_s3_key, note, created_by
			) VALUES (
				$1::uuid, $2::uuid, $3::uuid, $4::uuid, $5,
				$6, $7, $8, $9,
				$10, $11, $12, NULLIF($13, '')::uuid
			) RETURNING `+versionSelectColumns,
			verID, in.OrgID, in.SpaceID, docID, nextVersion,
			in.Filename, in.ContentType, in.SizeBytes, in.SHA256,
			in.OriginalS3Key, in.MarkdownS3Key, in.Note, in.UserID,
		))
		if err != nil {
			return err
		}
		ver = v

		d, err := scanDocument(tx.QueryRow(ctx,
			`UPDATE space_documents d
			 SET filename = $4,
			     content_type = $5,
			     file_ext = $6,
			     is_markdown = $7,
			     current_version_id = $8::uuid,
			     current_version_num = $9,
			     size_bytes = $10,
			     sha256 = $11,
			     status = $12,
			     status_message = '',
			     chunk_count = 0,
			     page_count = 0,
			     updated_by = NULLIF($13, '')::uuid,
			     updated_at = now()
			 WHERE d.org_id = $1::uuid AND d.space_id = $2::uuid AND d.id = $3::uuid
			 RETURNING `+docSelectColumns,
			in.OrgID, in.SpaceID, docID,
			in.Filename, in.ContentType, in.FileExt, in.IsMarkdown,
			verID, nextVersion, in.SizeBytes, in.SHA256, string(status), in.UserID,
		))
		if err != nil {
			return err
		}
		doc = d

		tag, err := tx.Exec(ctx, `UPDATE spaces SET updated_at = now() WHERE id = $1::uuid AND deleted_at IS NULL`, in.SpaceID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound("no such space")
		}
		action := "document_version_created"
		if creating {
			action = "document_created"
		}
		return notifySpace(ctx, tx, SpaceNotifyEvent{
			OrgID:      in.OrgID,
			SpaceID:    in.SpaceID,
			DocumentID: doc.ID,
			Action:     action,
			Status:     string(doc.Status),
		})
	})
	if err != nil {
		return nil, nil, err
	}
	return &doc, &ver, nil
}

// CoalesceLatestMarkdownVersion updates the latest Markdown version and document rows in-place
// for 10-minute autosave coalescing, preserving version_num, atomically swapping S3 object keys,
// and returning any superseded S3 keys for post-commit cleanup.
// Returns ErrStaleVersion if current_version_id has moved past versionID.
func (s *Store) CoalesceLatestMarkdownVersion(
	ctx context.Context,
	orgID, spaceID, docID, versionID, title, filename, contentType string,
	sizeBytes int64,
	sha256, originalS3Key, markdownS3Key, updatedBy string,
	expectedVersionNum *int,
	expectedUpdatedAt *string,
) (*SpaceDocument, *SpaceDocumentVersion, []string, error) {
	var doc SpaceDocument
	var ver SpaceDocumentVersion
	var oldKeys []string

	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var curVersionID *string
		var curVersionNum int
		var curUpdatedAt string
		err := tx.QueryRow(ctx,
			`SELECT current_version_id::text,
			        current_version_num,
			        to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')
			 FROM space_documents
			 WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid AND deleted_at IS NULL
			 FOR UPDATE`,
			orgID, spaceID, docID,
		).Scan(&curVersionID, &curVersionNum, &curUpdatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such document")
		}
		if err != nil {
			return err
		}
		if expectedVersionNum != nil && *expectedVersionNum > 0 && curVersionNum != *expectedVersionNum {
			return errConflict("conflict", "document was modified by another session; reload to review latest changes")
		}
		if expectedUpdatedAt != nil {
			if expected := strings.TrimSpace(*expectedUpdatedAt); expected != "" && curUpdatedAt != expected {
				return errConflict("conflict", "document was modified by another session; reload to review latest changes")
			}
		}
		if curVersionID == nil || *curVersionID != versionID {
			return ErrStaleVersion
		}

		var prevOrigKey, prevMDKey string
		if err := tx.QueryRow(ctx,
			`SELECT original_s3_key, markdown_s3_key FROM space_document_versions
			 WHERE org_id = $1::uuid AND space_id = $2::uuid AND document_id = $3::uuid AND id = $4::uuid
			 FOR UPDATE`,
			orgID, spaceID, docID, versionID,
		).Scan(&prevOrigKey, &prevMDKey); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such document version")
			}
			return err
		}

		v, err := scanVersion(tx.QueryRow(ctx,
			`UPDATE space_document_versions
			 SET filename = $5,
			     content_type = $6,
			     size_bytes = $7,
			     sha256 = $8,
			     original_s3_key = $9,
			     markdown_s3_key = $10
			 WHERE org_id = $1::uuid AND space_id = $2::uuid AND document_id = $3::uuid AND id = $4::uuid
			 RETURNING `+versionSelectColumns,
			orgID, spaceID, docID, versionID, filename, contentType, sizeBytes, sha256, originalS3Key, markdownS3Key,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such document version")
		}
		if err != nil {
			return err
		}
		ver = v

		seen := make(map[string]struct{}, 2)
		for _, k := range []string{prevOrigKey, prevMDKey} {
			if k == "" || k == originalS3Key || k == markdownS3Key {
				continue
			}
			if _, dup := seen[k]; !dup {
				seen[k] = struct{}{}
				oldKeys = append(oldKeys, k)
			}
		}

		d, err := scanDocument(tx.QueryRow(ctx,
			`UPDATE space_documents d
			 SET title = $4,
			     filename = $5,
			     content_type = $6,
			     size_bytes = $7,
			     sha256 = $8,
			     status = 'embedding',
			     status_message = '',
			     updated_by = NULLIF($9, '')::uuid,
			     updated_at = GREATEST(clock_timestamp(), updated_at + interval '1 millisecond')
			 WHERE d.org_id = $1::uuid AND d.space_id = $2::uuid AND d.id = $3::uuid
			 RETURNING `+docSelectColumns,
			orgID, spaceID, docID, title, filename, contentType, sizeBytes, sha256, updatedBy,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such document")
		}
		if err != nil {
			return err
		}
		doc = d

		_, _ = tx.Exec(ctx, `UPDATE spaces SET updated_at = now() WHERE id = $1::uuid`, spaceID)
		return notifySpace(ctx, tx, SpaceNotifyEvent{
			OrgID:      orgID,
			SpaceID:    spaceID,
			DocumentID: doc.ID,
			Action:     "document_updated",
			Status:     string(doc.Status),
		})
	})
	if err != nil {
		return nil, nil, nil, err
	}
	return &doc, &ver, oldKeys, nil
}

// --- Inline Image Assets ---

const assetSelectColumns = `
	id::text, org_id::text, space_id::text, document_id::text,
	filename, content_type, size_bytes, sha256, s3_key,
	to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS created_at`

func scanAsset(row pgx.Row) (SpaceAsset, error) {
	var a SpaceAsset
	err := row.Scan(
		&a.ID, &a.OrgID, &a.SpaceID, &a.DocumentID,
		&a.Filename, &a.ContentType, &a.SizeBytes, &a.SHA256, &a.S3Key, &a.CreatedAt,
	)
	if err != nil {
		return SpaceAsset{}, err
	}
	a.URL = fmt.Sprintf("/api/v1/spaces/%s/assets/%s", a.SpaceID, a.ID)
	return a, nil
}

// CreateAsset inserts a new inline image asset record in space_assets.
func (s *Store) CreateAsset(
	ctx context.Context,
	assetID, orgID, spaceID string,
	docID *string,
	filename, contentType string,
	sizeBytes int64,
	sha256, s3Key, createdBy string,
) (*SpaceAsset, error) {
	if assetID == "" {
		assetID = crypto.UUIDv7()
	}
	a, err := scanAsset(s.pool.QueryRow(ctx,
		`INSERT INTO space_assets (
			id, org_id, space_id, document_id, filename, content_type,
			size_bytes, sha256, s3_key, created_by
		) VALUES (
			$1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, $6,
			$7, $8, $9, NULLIF($10, '')::uuid
		) RETURNING `+assetSelectColumns,
		assetID, orgID, spaceID, nullableUUID(docID), filename, contentType,
		sizeBytes, sha256, s3Key, createdBy,
	))
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// GetAsset loads one asset scoped to (orgID, spaceID).
func (s *Store) GetAsset(ctx context.Context, orgID, spaceID, assetID string) (*SpaceAsset, error) {
	a, err := scanAsset(s.pool.QueryRow(ctx,
		`SELECT `+assetSelectColumns+`
		 FROM space_assets
		 WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid`,
		orgID, spaceID, assetID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such asset")
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// ListSpaceAssetKeys returns all S3 object keys belonging to assets inside spaceID.
func (s *Store) ListSpaceAssetKeys(ctx context.Context, orgID, spaceID string) ([]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT s3_key FROM space_assets WHERE org_id = $1::uuid AND space_id = $2::uuid`,
		orgID, spaceID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := make([]string, 0)
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		if k != "" {
			keys = append(keys, k)
		}
	}
	return keys, rows.Err()
}

// --- Wiki-Links & Backlinks ---

// ReplaceDocumentLinks atomically replaces outbound document links from sourceDocID,
// keeping only target documents that exist in the same organization and space.
func (s *Store) ReplaceDocumentLinks(ctx context.Context, orgID, spaceID, sourceDocID string, targetDocIDs []string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`DELETE FROM space_doc_links
			 WHERE org_id = $1::uuid AND space_id = $2::uuid AND source_doc_id = $3::uuid`,
			orgID, spaceID, sourceDocID,
		); err != nil {
			return err
		}
		validTargets := make([]string, 0, len(targetDocIDs))
		for _, id := range targetDocIDs {
			id = strings.TrimSpace(id)
			if crypto.IsUUID(id) && !strings.EqualFold(id, sourceDocID) {
				validTargets = append(validTargets, id)
			}
		}
		if len(validTargets) == 0 {
			return nil
		}
		// Preserve outbound links to existing targets in the same Space even while a target
		// is temporarily in trash; ListBacklinks filters visibility on active sources, and
		// permanent deletion removes edges via ON DELETE CASCADE.
		_, err := tx.Exec(ctx,
			`INSERT INTO space_doc_links (org_id, space_id, source_doc_id, target_doc_id)
			 SELECT $1::uuid, $2::uuid, $3::uuid, d.id
			 FROM space_documents d
			 WHERE d.org_id = $1::uuid
			   AND d.space_id = $2::uuid
			   AND d.id = ANY($4::uuid[])
			   AND d.id <> $3::uuid
			 ON CONFLICT (source_doc_id, target_doc_id) DO NOTHING`,
			orgID, spaceID, sourceDocID, validTargets,
		)
		return err
	})
}

// ListBacklinks returns all active documents in the same Space that link to targetDocID.
func (s *Store) ListBacklinks(ctx context.Context, orgID, spaceID, targetDocID string) ([]DocumentBacklink, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT d.id::text, d.title, d.filename, d.folder_id::text,
		        to_char(d.updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS updated_at
		 FROM space_doc_links l
		 JOIN space_documents d ON d.id = l.source_doc_id
		 WHERE l.org_id = $1::uuid AND l.space_id = $2::uuid AND l.target_doc_id = $3::uuid AND d.deleted_at IS NULL
		 ORDER BY d.updated_at DESC, d.id`,
		orgID, spaceID, targetDocID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]DocumentBacklink, 0)
	for rows.Next() {
		var b DocumentBacklink
		if err := rows.Scan(&b.ID, &b.Title, &b.Filename, &b.FolderID, &b.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// UpdateDocumentMeta renames a document and/or moves it to another folder in the same Space.
func (s *Store) UpdateDocumentMeta(
	ctx context.Context,
	orgID, spaceID, docID, updatedBy string,
	title *string,
	folderID *string,
	setFolder bool,
) (*SpaceDocument, error) {
	var out SpaceDocument
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		cur, err := scanDocument(tx.QueryRow(ctx,
			`SELECT `+docSelectColumns+`
			 FROM space_documents d
			 WHERE d.org_id = $1::uuid AND d.space_id = $2::uuid AND d.id = $3::uuid AND d.deleted_at IS NULL
			 FOR UPDATE`,
			orgID, spaceID, docID,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such document")
		}
		if err != nil {
			return err
		}

		newTitle := cur.Title
		if title != nil {
			newTitle = *title
		}
		newFolder := cur.FolderID
		if setFolder {
			newFolder = nullableUUID(folderID)
			if newFolder != nil {
				var exists int
				if err := tx.QueryRow(ctx,
					`SELECT 1 FROM space_folders WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid`,
					orgID, spaceID, *newFolder,
				).Scan(&exists); err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						return errNotFound("destination folder not found")
					}
					return err
				}
			}
		}

		d, err := scanDocument(tx.QueryRow(ctx,
			`UPDATE space_documents d
			 SET title = $4, folder_id = $5::uuid, updated_by = NULLIF($6, '')::uuid, updated_at = now()
			 WHERE d.org_id = $1::uuid AND d.space_id = $2::uuid AND d.id = $3::uuid
			 RETURNING `+docSelectColumns,
			orgID, spaceID, docID, newTitle, newFolder, updatedBy,
		))
		if err != nil {
			return err
		}
		out = d
		_, _ = tx.Exec(ctx, `UPDATE spaces SET updated_at = now() WHERE id = $1::uuid`, spaceID)
		return notifySpace(ctx, tx, SpaceNotifyEvent{
			OrgID:      orgID,
			SpaceID:    spaceID,
			DocumentID: docID,
			Action:     "document_updated",
			Status:     string(d.Status),
		})
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// GetDocumentDraft returns viewer userID's unpublished draft for docID, or (nil, nil) if none exists.
func (s *Store) GetDocumentDraft(ctx context.Context, orgID, spaceID, docID, userID string) (*DocumentDraft, error) {
	if !crypto.IsUUID(userID) {
		return nil, nil
	}
	var d DocumentDraft
	err := s.pool.QueryRow(ctx,
		`SELECT document_id::text, user_id::text, title, content, base_version_num, base_updated_at,
		        to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS updated_at
		 FROM space_document_drafts
		 WHERE org_id = $1::uuid AND space_id = $2::uuid AND document_id = $3::uuid AND user_id = $4::uuid`,
		orgID, spaceID, docID, userID,
	).Scan(&d.DocumentID, &d.UserID, &d.Title, &d.Content, &d.BaseVersionNum, &d.BaseUpdatedAt, &d.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// UpsertDocumentDraft saves or updates userID's unpublished draft for docID without touching the live document version.
func (s *Store) UpsertDocumentDraft(
	ctx context.Context,
	orgID, spaceID, docID, userID, title, content string,
	baseVersionNum int,
	baseUpdatedAt string,
) (*DocumentDraft, error) {
	if baseVersionNum < 1 {
		baseVersionNum = 1
	}
	baseUpdatedAt = strings.TrimSpace(baseUpdatedAt)
	var d DocumentDraft
	err := s.pool.QueryRow(ctx,
		`INSERT INTO space_document_drafts (
			org_id, space_id, document_id, user_id, title, content, base_version_num, base_updated_at, updated_at
		) VALUES (
			$1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, $6, $7, $8, now()
		)
		ON CONFLICT (document_id, user_id) DO UPDATE SET
			title = EXCLUDED.title,
			content = EXCLUDED.content,
			base_version_num = EXCLUDED.base_version_num,
			base_updated_at = CASE WHEN EXCLUDED.base_updated_at <> '' THEN EXCLUDED.base_updated_at ELSE space_document_drafts.base_updated_at END,
			updated_at = now()
		RETURNING document_id::text, user_id::text, title, content, base_version_num, base_updated_at,
		          to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS updated_at`,
		orgID, spaceID, docID, userID, title, content, baseVersionNum, baseUpdatedAt,
	).Scan(&d.DocumentID, &d.UserID, &d.Title, &d.Content, &d.BaseVersionNum, &d.BaseUpdatedAt, &d.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// DeleteDocumentDraft removes userID's unpublished draft for docID if one exists.
func (s *Store) DeleteDocumentDraft(ctx context.Context, orgID, spaceID, docID, userID string) error {
	if !crypto.IsUUID(userID) {
		return nil
	}
	_, err := s.pool.Exec(ctx,
		`DELETE FROM space_document_drafts
		 WHERE org_id = $1::uuid AND space_id = $2::uuid AND document_id = $3::uuid AND user_id = $4::uuid`,
		orgID, spaceID, docID, userID,
	)
	return err
}

// ReorderTreeItem atomically moves a folder or document to targetParentID (nil = space root)
// and updates sort_order across orderedIDs in that target parent.
func (s *Store) ReorderTreeItem(
	ctx context.Context,
	orgID, spaceID, userID, kind, itemID string,
	targetParentID *string,
	orderedIDs []string,
) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		// Serialize folder/document tree mutations within the Space before checking ancestry.
		var lockedSpaceID string
		if err := tx.QueryRow(ctx,
			`SELECT id::text FROM spaces WHERE org_id = $1::uuid AND id = $2::uuid AND deleted_at IS NULL FOR UPDATE`,
			orgID, spaceID,
		).Scan(&lockedSpaceID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such space")
			}
			return err
		}

		var targetPtr *string
		if targetParentID != nil && strings.TrimSpace(*targetParentID) != "" {
			tid := strings.TrimSpace(*targetParentID)
			var exists int
			if err := tx.QueryRow(ctx,
				`SELECT 1 FROM space_folders WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid`,
				orgID, spaceID, tid,
			).Scan(&exists); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return errNotFound("destination folder not found")
				}
				return err
			}
			targetPtr = &tid
		}

		switch kind {
		case "folder":
			var exists int
			if err := tx.QueryRow(ctx,
				`SELECT 1 FROM space_folders WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid FOR UPDATE`,
				orgID, spaceID, itemID,
			).Scan(&exists); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return errNotFound("no such folder")
				}
				return err
			}
			if targetPtr != nil {
				if *targetPtr == itemID {
					return errBadRequest("cannot move a folder into itself")
				}
				// Prevent moving a folder into one of its own descendants.
				var isCycle bool
				if err := tx.QueryRow(ctx,
					`WITH RECURSIVE ancestors AS (
						SELECT id, parent_id, ARRAY[id] AS path FROM space_folders WHERE id = $1::uuid AND space_id = $2::uuid
						UNION ALL
						SELECT f.id, f.parent_id, a.path || f.id FROM space_folders f
						JOIN ancestors a ON f.id = a.parent_id
						WHERE f.space_id = $2::uuid AND NOT (f.id = ANY(a.path))
					)
					SELECT EXISTS(SELECT 1 FROM ancestors WHERE id = $3::uuid)`,
					*targetPtr, spaceID, itemID,
				).Scan(&isCycle); err != nil {
					return err
				}
				if isCycle {
					return errBadRequest("cannot move a folder into its own descendant")
				}
			}
			if _, err := tx.Exec(ctx,
				`UPDATE space_folders
				 SET parent_id = $4::uuid, updated_at = now()
				 WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid`,
				orgID, spaceID, itemID, nullableUUID(targetPtr),
			); err != nil {
				if isUniqueViolation(err) {
					return errConflict("folder_exists", "a folder with that name already exists in the destination")
				}
				return err
			}
			for i, sid := range orderedIDs {
				if !crypto.IsUUID(sid) {
					continue
				}
				if _, err := tx.Exec(ctx,
					`UPDATE space_folders
					 SET sort_order = $4
					 WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid
					   AND (($5::uuid IS NULL AND parent_id IS NULL) OR parent_id = $5::uuid)`,
					orgID, spaceID, sid, (i+1)*10, nullableUUID(targetPtr),
				); err != nil {
					return err
				}
			}

		case "document":
			var exists int
			if err := tx.QueryRow(ctx,
				`SELECT 1 FROM space_documents WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid AND deleted_at IS NULL FOR UPDATE`,
				orgID, spaceID, itemID,
			).Scan(&exists); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return errNotFound("no such document")
				}
				return err
			}
			if _, err := tx.Exec(ctx,
				`UPDATE space_documents
				 SET folder_id = $4::uuid, updated_by = COALESCE(NULLIF($5, '')::uuid, updated_by)
				 WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid AND deleted_at IS NULL`,
				orgID, spaceID, itemID, nullableUUID(targetPtr), userID,
			); err != nil {
				return err
			}
			for i, sid := range orderedIDs {
				if !crypto.IsUUID(sid) {
					continue
				}
				if _, err := tx.Exec(ctx,
					`UPDATE space_documents
					 SET sort_order = $4
					 WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid AND deleted_at IS NULL
					   AND (($5::uuid IS NULL AND folder_id IS NULL) OR folder_id = $5::uuid)`,
					orgID, spaceID, sid, (i+1)*10, nullableUUID(targetPtr),
				); err != nil {
					return err
				}
			}

		default:
			return errBadRequest("kind must be 'folder' or 'document'")
		}

		_, _ = tx.Exec(ctx, `UPDATE spaces SET updated_at = now() WHERE id = $1::uuid`, spaceID)
		return notifySpace(ctx, tx, SpaceNotifyEvent{
			OrgID:   orgID,
			SpaceID: spaceID,
			Action:  "tree_reordered",
		})
	})
}

// SetDocumentStatus updates a document's ingestion status (and optionally page_count and version markdown_s3_key).
// Locks space_documents FOR UPDATE and returns ErrStaleVersion if current_version_id is NULL or != versionID.
func (s *Store) SetDocumentStatus(
	ctx context.Context,
	orgID, spaceID, docID string,
	status DocumentStatus,
	statusMessage string,
	pageCount *int,
	markdownS3Key *string,
	versionID string,
) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var curVersionID *string
		err := tx.QueryRow(ctx,
			`SELECT d.current_version_id::text
			 FROM space_documents d
			 JOIN spaces s ON s.id = d.space_id
			 WHERE d.org_id = $1::uuid AND d.space_id = $2::uuid AND d.id = $3::uuid
			   AND d.deleted_at IS NULL AND s.deleted_at IS NULL
			 FOR UPDATE OF d`,
			orgID, spaceID, docID,
		).Scan(&curVersionID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrStaleVersion
		}
		if err != nil {
			return err
		}
		if curVersionID == nil || *curVersionID != versionID {
			return ErrStaleVersion
		}

		if markdownS3Key != nil && versionID != "" {
			if _, err := tx.Exec(ctx,
				`UPDATE space_document_versions
				 SET markdown_s3_key = $3
				 WHERE org_id = $1::uuid AND id = $2::uuid`,
				orgID, versionID, *markdownS3Key,
			); err != nil {
				return err
			}
		}
		if pageCount != nil {
			if _, err := tx.Exec(ctx,
				`UPDATE space_documents
				 SET status = $4, status_message = $5, page_count = $6
				 WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid`,
				orgID, spaceID, docID, string(status), statusMessage, *pageCount,
			); err != nil {
				return err
			}
		} else {
			if _, err := tx.Exec(ctx,
				`UPDATE space_documents
				 SET status = $4, status_message = $5
				 WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid`,
				orgID, spaceID, docID, string(status), statusMessage,
			); err != nil {
				return err
			}
		}
		return notifySpace(ctx, tx, SpaceNotifyEvent{
			OrgID:      orgID,
			SpaceID:    spaceID,
			DocumentID: docID,
			Action:     "document_status",
			Status:     string(status),
		})
	})
}

// ReplaceDocumentChunks replaces all indexed chunks for docID with the provided drafts,
// populating search_tsv via guild_fts_tsv(...) and embedding vector when pgvector is available.
// Locks space_documents FOR UPDATE and returns ErrStaleVersion without modifying chunks or status
// if current_version_id is NULL or != versionID, or if expectedSHA256 is non-empty and differs
// from the locked document's current sha256 (e.g. a concurrent coalesced Markdown edit).
func (s *Store) ReplaceDocumentChunks(
	ctx context.Context,
	orgID, spaceID, docID, versionID, expectedSHA256 string,
	chunks []ChunkDraft,
	pageCount int,
	embeddingModel string,
	embeddingDims int,
) error {
	hasVec := s.HasVectorExtension(ctx)

	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var curVersionID *string
		var curSHA256 string
		err := tx.QueryRow(ctx,
			`SELECT d.current_version_id::text, d.sha256
			 FROM space_documents d
			 JOIN spaces s ON s.id = d.space_id
			 WHERE d.org_id = $1::uuid AND d.space_id = $2::uuid AND d.id = $3::uuid
			   AND d.deleted_at IS NULL AND s.deleted_at IS NULL
			 FOR UPDATE OF d`,
			orgID, spaceID, docID,
		).Scan(&curVersionID, &curSHA256)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrStaleVersion
		}
		if err != nil {
			return err
		}
		if curVersionID == nil || *curVersionID != versionID {
			return ErrStaleVersion
		}
		if expectedSHA256 != "" && curSHA256 != expectedSHA256 {
			return ErrStaleVersion
		}

		if _, err := tx.Exec(ctx,
			`DELETE FROM space_chunks WHERE org_id = $1::uuid AND document_id = $2::uuid`,
			orgID, docID,
		); err != nil {
			return err
		}

		for i, c := range chunks {
			chunkID := crypto.UUIDv7()
			pageNum := 0
			if c.PageNumber != nil && *c.PageNumber > 0 {
				pageNum = *c.PageNumber
			}
			ftsContext := c.ContextPrefix
			if ftsContext == "" {
				ftsContext = c.HeadingPath
			}
			bboxesJSON := "[]"
			if len(c.BBoxes) > 0 {
				if raw, merr := json.Marshal(c.BBoxes); merr == nil {
					bboxesJSON = string(raw)
				}
			}
			chunkDims := 0
			chunkModel := ""
			if len(c.Embedding) > 0 {
				chunkDims = len(c.Embedding)
				chunkModel = embeddingModel
			}

			if hasVec && len(c.Embedding) > 0 {
				vecLit := FormatVectorLiteral(c.Embedding)
				if _, err := tx.Exec(ctx,
					`INSERT INTO space_chunks (
						id, org_id, space_id, document_id, version_id,
						chunk_index, parent_index, parent_content, context_prefix, bboxes,
						heading_path, page_number, char_start, char_end, token_count,
						content, search_tsv, embedding_model, embedding_dims, embedding
					) VALUES (
						$1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid,
						$6, $7, $8, $9, $10::jsonb,
						$11, $12, $13, $14, $15,
						$16,
						setweight(COALESCE(guild_fts_tsv($17), ''::tsvector), 'A') || setweight(COALESCE(guild_fts_tsv($16), ''::tsvector), 'B'),
						$18, $19, $20::vector
					)`,
					chunkID, orgID, spaceID, docID, versionID,
					i, c.ParentIndex, c.ParentContent, c.ContextPrefix, bboxesJSON,
					c.HeadingPath, pageNum, c.CharStart, c.CharEnd, c.TokenCount,
					c.Content, ftsContext, chunkModel, chunkDims, vecLit,
				); err != nil {
					return err
				}
			} else {
				if _, err := tx.Exec(ctx,
					`INSERT INTO space_chunks (
						id, org_id, space_id, document_id, version_id,
						chunk_index, parent_index, parent_content, context_prefix, bboxes,
						heading_path, page_number, char_start, char_end, token_count,
						content, search_tsv, embedding_model, embedding_dims
					) VALUES (
						$1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid,
						$6, $7, $8, $9, $10::jsonb,
						$11, $12, $13, $14, $15,
						$16,
						setweight(COALESCE(guild_fts_tsv($17), ''::tsvector), 'A') || setweight(COALESCE(guild_fts_tsv($16), ''::tsvector), 'B'),
						$18, $19
					)`,
					chunkID, orgID, spaceID, docID, versionID,
					i, c.ParentIndex, c.ParentContent, c.ContextPrefix, bboxesJSON,
					c.HeadingPath, pageNum, c.CharStart, c.CharEnd, c.TokenCount,
					c.Content, ftsContext, chunkModel, chunkDims,
				); err != nil {
					return err
				}
			}
		}

		if _, err := tx.Exec(ctx,
			`UPDATE space_documents
			 SET status = 'ready',
			     status_message = '',
			     chunk_count = $4,
			     page_count = $5,
			     embedding_model = $6,
			     embedding_dims = $7
			 WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid`,
			orgID, spaceID, docID, len(chunks), pageCount, embeddingModel, embeddingDims,
		); err != nil {
			return err
		}

		_, _ = tx.Exec(ctx, `UPDATE spaces SET updated_at = now() WHERE id = $1::uuid`, spaceID)
		return notifySpace(ctx, tx, SpaceNotifyEvent{
			OrgID:      orgID,
			SpaceID:    spaceID,
			DocumentID: docID,
			Action:     "document_ready",
			Status:     string(StatusReady),
		})
	})
	if err != nil {
		return err
	}

	if hasVec && embeddingDims > 0 {
		_ = s.EnsureVectorIndex(ctx, embeddingDims)
	}
	return nil
}

// ListVersions returns all immutable versions of docID ordered newest-first.
func (s *Store) ListVersions(ctx context.Context, orgID, spaceID, docID string) ([]SpaceDocumentVersion, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+versionSelectColumns+`
		 FROM space_document_versions
		 WHERE org_id = $1::uuid AND space_id = $2::uuid AND document_id = $3::uuid
		 ORDER BY version_num DESC`,
		orgID, spaceID, docID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SpaceDocumentVersion, 0)
	for rows.Next() {
		v, err := scanVersion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// GetVersion loads one version by versionID scoped to (orgID, spaceID, docID).
func (s *Store) GetVersion(ctx context.Context, orgID, spaceID, docID, versionID string) (*SpaceDocumentVersion, error) {
	v, err := scanVersion(s.pool.QueryRow(ctx,
		`SELECT `+versionSelectColumns+`
		 FROM space_document_versions
		 WHERE org_id = $1::uuid AND space_id = $2::uuid AND document_id = $3::uuid AND id = $4::uuid`,
		orgID, spaceID, docID, versionID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such document version")
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// GetVersionByNum loads one version by version_num scoped to (orgID, spaceID, docID).
func (s *Store) GetVersionByNum(ctx context.Context, orgID, spaceID, docID string, versionNum int) (*SpaceDocumentVersion, error) {
	v, err := scanVersion(s.pool.QueryRow(ctx,
		`SELECT `+versionSelectColumns+`
		 FROM space_document_versions
		 WHERE org_id = $1::uuid AND space_id = $2::uuid AND document_id = $3::uuid AND version_num = $4`,
		orgID, spaceID, docID, versionNum,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such document version")
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

const chunkSelectColumns = `
	c.id::text, c.org_id::text, c.space_id::text, c.document_id::text, c.version_id::text,
	c.chunk_index, c.parent_index, c.parent_content, c.context_prefix, COALESCE(c.bboxes::text, '[]'),
	c.heading_path, c.page_number, c.char_start, c.char_end, c.token_count,
	c.content, c.embedding_model, c.embedding_dims,
	to_char(c.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS created_at`

func scanChunkRows(rows pgx.Rows) ([]SpaceChunk, error) {
	out := make([]SpaceChunk, 0)
	for rows.Next() {
		var c SpaceChunk
		var pageNum int
		var bboxesRaw string
		if err := rows.Scan(
			&c.ID, &c.OrgID, &c.SpaceID, &c.DocumentID, &c.VersionID,
			&c.ChunkIndex, &c.ParentIndex, &c.ParentContent, &c.ContextPrefix, &bboxesRaw,
			&c.HeadingPath, &pageNum, &c.CharStart, &c.CharEnd, &c.TokenCount,
			&c.Content, &c.EmbeddingModel, &c.EmbeddingDims, &c.CreatedAt,
		); err != nil {
			return nil, err
		}
		if pageNum > 0 {
			p := pageNum
			c.PageNumber = &p
		}
		c.BBoxes = parseBBoxesJSON(bboxesRaw)
		out = append(out, c)
	}
	return out, rows.Err()
}

func parseBBoxesJSON(raw string) []ChunkBBox {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" || trimmed == "null" {
		return nil
	}
	var boxes []ChunkBBox
	if err := json.Unmarshal([]byte(trimmed), &boxes); err != nil || len(boxes) == 0 {
		return nil
	}
	return boxes
}

// ListChunks loads chunks of docID's current version, optionally bounded by chunk index range and limit.
func (s *Store) ListChunks(ctx context.Context, orgID, docID string, startChunk, endChunk *int, limit int) ([]SpaceChunk, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	minChunk := 0
	if startChunk != nil && *startChunk > 0 {
		minChunk = *startChunk
	}
	var (
		rows pgx.Rows
		err  error
	)
	if endChunk != nil {
		if *endChunk < minChunk {
			return []SpaceChunk{}, nil
		}
		rows, err = s.pool.Query(ctx,
			`SELECT `+chunkSelectColumns+`
			 FROM space_chunks c
			 JOIN space_documents d ON d.id = c.document_id AND d.current_version_id = c.version_id
			 WHERE c.org_id = $1::uuid AND c.document_id = $2::uuid
			   AND c.chunk_index >= $3 AND c.chunk_index <= $4
			 ORDER BY c.chunk_index ASC
			 LIMIT $5`,
			orgID, docID, minChunk, *endChunk, limit,
		)
	} else {
		rows, err = s.pool.Query(ctx,
			`SELECT `+chunkSelectColumns+`
			 FROM space_chunks c
			 JOIN space_documents d ON d.id = c.document_id AND d.current_version_id = c.version_id
			 WHERE c.org_id = $1::uuid AND c.document_id = $2::uuid
			   AND c.chunk_index >= $3
			 ORDER BY c.chunk_index ASC
			 LIMIT $4`,
			orgID, docID, minChunk, limit,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanChunkRows(rows)
}

// ListChunksPaged returns a paginated slice of chunks for docID's current version along with total count.
func (s *Store) ListChunksPaged(ctx context.Context, orgID, docID string, offset, limit int) (*ChunksPageResponse, error) {
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}

	var total int
	if err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*)::int
		 FROM space_chunks c
		 JOIN space_documents d ON d.id = c.document_id AND d.current_version_id = c.version_id
		 WHERE c.org_id = $1::uuid AND c.document_id = $2::uuid`,
		orgID, docID,
	).Scan(&total); err != nil {
		return nil, err
	}

	rows, err := s.pool.Query(ctx,
		`SELECT `+chunkSelectColumns+`
		 FROM space_chunks c
		 JOIN space_documents d ON d.id = c.document_id AND d.current_version_id = c.version_id
		 WHERE c.org_id = $1::uuid AND c.document_id = $2::uuid
		 ORDER BY c.chunk_index ASC
		 OFFSET $3 LIMIT $4`,
		orgID, docID, offset, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	chunks, err := scanChunkRows(rows)
	if err != nil {
		return nil, err
	}
	return &ChunksPageResponse{
		Chunks: chunks,
		Total:  total,
		Offset: offset,
		Limit:  limit,
	}, nil
}

// SoftDeleteDocument moves an active document to Trash without removing DB rows or S3 objects.
func (s *Store) SoftDeleteDocument(ctx context.Context, orgID, spaceID, docID, userID string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var deletedAt *time.Time
		if err := tx.QueryRow(ctx,
			`SELECT d.deleted_at
			 FROM space_documents d
			 JOIN spaces s ON s.id = d.space_id
			 WHERE d.org_id = $1::uuid AND d.space_id = $2::uuid AND d.id = $3::uuid AND s.deleted_at IS NULL
			 FOR UPDATE OF d`,
			orgID, spaceID, docID,
		).Scan(&deletedAt); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such document")
			}
			return err
		}
		if deletedAt != nil {
			return errNotFound("no such document")
		}
		if _, err := tx.Exec(ctx,
			`UPDATE space_documents
			 SET deleted_at = now(), deleted_by = NULLIF($4, '')::uuid, updated_at = now()
			 WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid AND deleted_at IS NULL`,
			orgID, spaceID, docID, userID,
		); err != nil {
			return err
		}
		_, _ = tx.Exec(ctx, `UPDATE spaces SET updated_at = now() WHERE id = $1::uuid`, spaceID)
		return notifySpace(ctx, tx, SpaceNotifyEvent{
			OrgID:      orgID,
			SpaceID:    spaceID,
			DocumentID: docID,
			Action:     "document_deleted",
		})
	})
}

// RestoreDocument restores a soft-deleted document from Trash inside an active Space.
func (s *Store) RestoreDocument(ctx context.Context, orgID, spaceID, docID string) (*SpaceDocument, error) {
	var out SpaceDocument
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var deletedAt *time.Time
		if err := tx.QueryRow(ctx,
			`SELECT d.deleted_at
			 FROM space_documents d
			 JOIN spaces s ON s.id = d.space_id
			 WHERE d.org_id = $1::uuid AND d.space_id = $2::uuid AND d.id = $3::uuid AND s.deleted_at IS NULL
			 FOR UPDATE OF d`,
			orgID, spaceID, docID,
		).Scan(&deletedAt); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such document")
			}
			return err
		}
		if deletedAt == nil {
			return errNotFound("document is not in trash")
		}
		d, err := scanDocument(tx.QueryRow(ctx,
			`UPDATE space_documents d
			 SET deleted_at = NULL, deleted_by = NULL, updated_at = now()
			 WHERE d.org_id = $1::uuid AND d.space_id = $2::uuid AND d.id = $3::uuid AND d.deleted_at IS NOT NULL
			 RETURNING `+docSelectColumns,
			orgID, spaceID, docID,
		))
		if err != nil {
			return err
		}
		out = d
		_, _ = tx.Exec(ctx, `UPDATE spaces SET updated_at = now() WHERE id = $1::uuid`, spaceID)
		return notifySpace(ctx, tx, SpaceNotifyEvent{
			OrgID:      orgID,
			SpaceID:    spaceID,
			DocumentID: docID,
			Action:     "document_restored",
			Status:     string(d.Status),
		})
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// HardDeleteDocument permanently removes a document (active or trashed), its versions, and its chunks,
// returning all S3 keys to purge. Callers must enforce Org admin authorization before invoking this method.
func (s *Store) HardDeleteDocument(ctx context.Context, orgID, spaceID, docID string) ([]string, error) {
	var s3Keys []string
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var exists int
		if err := tx.QueryRow(ctx,
			`SELECT 1 FROM space_documents WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid FOR UPDATE`,
			orgID, spaceID, docID,
		).Scan(&exists); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such document")
			}
			return err
		}

		keys, err := collectVersionS3Keys(ctx, tx,
			`SELECT original_s3_key, markdown_s3_key FROM space_document_versions WHERE org_id = $1::uuid AND document_id = $2::uuid`,
			orgID, docID,
		)
		if err != nil {
			return err
		}
		s3Keys = keys

		if _, err := tx.Exec(ctx,
			`UPDATE space_documents SET current_version_id = NULL WHERE org_id = $1::uuid AND id = $2::uuid`,
			orgID, docID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM space_documents WHERE org_id = $1::uuid AND space_id = $2::uuid AND id = $3::uuid`,
			orgID, spaceID, docID,
		); err != nil {
			return err
		}
		_, _ = tx.Exec(ctx, `UPDATE spaces SET updated_at = now() WHERE id = $1::uuid`, spaceID)
		return notifySpace(ctx, tx, SpaceNotifyEvent{
			OrgID:      orgID,
			SpaceID:    spaceID,
			DocumentID: docID,
			Action:     "document_deleted",
		})
	})
	if err != nil {
		return nil, err
	}
	return s3Keys, nil
}

// --- Org Settings & Reindex ---

// GetOrgSettings loads org_space_settings for orgID, returning default settings when no row exists.
func (s *Store) GetOrgSettings(ctx context.Context, orgID string) (*OrgSpaceSettings, error) {
	var st OrgSpaceSettings
	var reindexStatus string
	err := s.pool.QueryRow(ctx,
		`SELECT org_id::text, embedding_model_route, embedding_dimensions, vision_model_route,
		        rerank_model_route, context_model_route, min_relevance_score, ocr_mode, caption_embedded_images,
		        max_file_size_bytes, storage_quota_bytes, creation_policy,
		        reindex_status, reindex_total, reindex_completed, reindex_error,
		        to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS updated_at
		 FROM org_space_settings
		 WHERE org_id = $1::uuid`,
		orgID,
	).Scan(
		&st.OrgID, &st.EmbeddingModelRoute, &st.EmbeddingDimensions, &st.VisionModelRoute,
		&st.RerankModelRoute, &st.ContextModelRoute, &st.MinRelevanceScore, &st.OCRMode, &st.CaptionEmbeddedImages,
		&st.MaxFileSizeBytes, &st.StorageQuotaBytes, &st.CreationPolicy,
		&reindexStatus, &st.ReindexTotal, &st.ReindexCompleted, &st.ReindexError, &st.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return &OrgSpaceSettings{
			OrgID:            orgID,
			OCRMode:          OCRModeAuto,
			MaxFileSizeBytes: DefaultMaxFileSizeBytes,
			CreationPolicy:   CreationPolicyAdmins,
			ReindexStatus:    ReindexIdle,
		}, nil
	}
	if err != nil {
		return nil, err
	}
	st.ReindexStatus = ReindexStatus(reindexStatus)
	if st.MaxFileSizeBytes <= 0 {
		st.MaxFileSizeBytes = DefaultMaxFileSizeBytes
	}
	if st.CreationPolicy == "" {
		st.CreationPolicy = CreationPolicyAdmins
	}
	if st.OCRMode == "" {
		st.OCRMode = OCRModeAuto
	}
	return &st, nil
}

// UpsertOrgSettings creates or updates org_space_settings for orgID.
func (s *Store) UpsertOrgSettings(ctx context.Context, orgID string, in UpdateOrgSettingsInput) (*OrgSpaceSettings, error) {
	cur, err := s.GetOrgSettings(ctx, orgID)
	if err != nil {
		return nil, err
	}
	if in.EmbeddingModelRoute != nil {
		cur.EmbeddingModelRoute = strings.TrimSpace(*in.EmbeddingModelRoute)
	}
	if in.EmbeddingDimensions != nil {
		if *in.EmbeddingDimensions < 0 || *in.EmbeddingDimensions > 8192 {
			return nil, errBadRequest("embedding_dimensions must be between 0 and 8192")
		}
		cur.EmbeddingDimensions = *in.EmbeddingDimensions
	}
	if in.VisionModelRoute != nil {
		cur.VisionModelRoute = strings.TrimSpace(*in.VisionModelRoute)
	}
	if in.RerankModelRoute != nil {
		cur.RerankModelRoute = strings.TrimSpace(*in.RerankModelRoute)
	}
	if in.ContextModelRoute != nil {
		cur.ContextModelRoute = strings.TrimSpace(*in.ContextModelRoute)
	}
	if in.MinRelevanceScore != nil {
		if math.IsNaN(*in.MinRelevanceScore) || math.IsInf(*in.MinRelevanceScore, 0) || *in.MinRelevanceScore < 0 || *in.MinRelevanceScore > 1 {
			return nil, errBadRequest("min_relevance_score must be between 0 and 1")
		}
		cur.MinRelevanceScore = *in.MinRelevanceScore
	}
	if in.OCRMode != nil {
		mode := strings.ToLower(strings.TrimSpace(*in.OCRMode))
		if mode != OCRModeAuto && mode != OCRModeAlways && mode != OCRModeOff {
			return nil, errBadRequest("ocr_mode must be auto, always, or off")
		}
		cur.OCRMode = mode
	}
	if in.CaptionEmbeddedImages != nil {
		cur.CaptionEmbeddedImages = *in.CaptionEmbeddedImages
	}
	if in.MaxFileSizeBytes != nil {
		if *in.MaxFileSizeBytes <= 0 || *in.MaxFileSizeBytes > 512*1024*1024 {
			return nil, errBadRequest("max_file_size_bytes must be between 1 byte and 512 MiB")
		}
		cur.MaxFileSizeBytes = *in.MaxFileSizeBytes
	}
	if in.StorageQuotaBytes != nil {
		if *in.StorageQuotaBytes < 0 {
			return nil, errBadRequest("storage_quota_bytes cannot be negative")
		}
		cur.StorageQuotaBytes = *in.StorageQuotaBytes
	}
	if in.CreationPolicy != nil {
		policy := strings.ToLower(strings.TrimSpace(*in.CreationPolicy))
		if policy != CreationPolicyAdmins && policy != CreationPolicyMembers {
			return nil, errBadRequest("creation_policy must be admins or members")
		}
		cur.CreationPolicy = policy
	}
	if cur.CreationPolicy == "" {
		cur.CreationPolicy = CreationPolicyAdmins
	}
	if cur.OCRMode == "" {
		cur.OCRMode = OCRModeAuto
	}

	var out OrgSpaceSettings
	var reindexStatus string
	err = s.pool.QueryRow(ctx,
		`INSERT INTO org_space_settings (
			org_id, embedding_model_route, embedding_dimensions, vision_model_route,
			rerank_model_route, context_model_route, min_relevance_score, ocr_mode, caption_embedded_images,
			max_file_size_bytes, storage_quota_bytes, creation_policy, updated_at
		) VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, now())
		ON CONFLICT (org_id) DO UPDATE SET
			embedding_model_route   = EXCLUDED.embedding_model_route,
			embedding_dimensions    = EXCLUDED.embedding_dimensions,
			vision_model_route      = EXCLUDED.vision_model_route,
			rerank_model_route      = EXCLUDED.rerank_model_route,
			context_model_route     = EXCLUDED.context_model_route,
			min_relevance_score     = EXCLUDED.min_relevance_score,
			ocr_mode                = EXCLUDED.ocr_mode,
			caption_embedded_images = EXCLUDED.caption_embedded_images,
			max_file_size_bytes     = EXCLUDED.max_file_size_bytes,
			storage_quota_bytes     = EXCLUDED.storage_quota_bytes,
			creation_policy         = EXCLUDED.creation_policy,
			updated_at              = now()
		RETURNING org_id::text, embedding_model_route, embedding_dimensions, vision_model_route,
		          rerank_model_route, context_model_route, min_relevance_score, ocr_mode, caption_embedded_images,
		          max_file_size_bytes, storage_quota_bytes, creation_policy,
		          reindex_status, reindex_total, reindex_completed, reindex_error,
		          to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS updated_at`,
		orgID, cur.EmbeddingModelRoute, cur.EmbeddingDimensions, cur.VisionModelRoute,
		cur.RerankModelRoute, cur.ContextModelRoute, cur.MinRelevanceScore, cur.OCRMode, cur.CaptionEmbeddedImages,
		cur.MaxFileSizeBytes, cur.StorageQuotaBytes, cur.CreationPolicy,
	).Scan(
		&out.OrgID, &out.EmbeddingModelRoute, &out.EmbeddingDimensions, &out.VisionModelRoute,
		&out.RerankModelRoute, &out.ContextModelRoute, &out.MinRelevanceScore, &out.OCRMode, &out.CaptionEmbeddedImages,
		&out.MaxFileSizeBytes, &out.StorageQuotaBytes, &out.CreationPolicy,
		&reindexStatus, &out.ReindexTotal, &out.ReindexCompleted, &out.ReindexError, &out.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	out.ReindexStatus = ReindexStatus(reindexStatus)
	if out.CreationPolicy == "" {
		out.CreationPolicy = CreationPolicyAdmins
	}
	if out.OCRMode == "" {
		out.OCRMode = OCRModeAuto
	}
	_ = notifySpace(ctx, s.pool, SpaceNotifyEvent{
		OrgID:  orgID,
		Action: "settings_updated",
		Status: string(out.ReindexStatus),
	})
	return &out, nil
}

// UpdateReindexProgress updates org_space_settings reindex status and progress counters.
func (s *Store) UpdateReindexProgress(ctx context.Context, orgID string, status ReindexStatus, total, completed int, errMsg string) error {
	if status != ReindexIdle && status != ReindexRunning && status != ReindexFailed {
		status = ReindexIdle
	}
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`INSERT INTO org_space_settings (org_id, reindex_status, reindex_total, reindex_completed, reindex_error, updated_at)
			 VALUES ($1::uuid, $2, $3, $4, $5, now())
			 ON CONFLICT (org_id) DO UPDATE SET
			   reindex_status = EXCLUDED.reindex_status,
			   reindex_total = EXCLUDED.reindex_total,
			   reindex_completed = EXCLUDED.reindex_completed,
			   reindex_error = EXCLUDED.reindex_error,
			   updated_at = now()`,
			orgID, string(status), total, completed, errMsg,
		); err != nil {
			return err
		}
		return notifySpace(ctx, tx, SpaceNotifyEvent{
			OrgID:  orgID,
			Action: "reindex_progress",
			Status: string(status),
		})
	})
}

// ListInterruptedSpaceDocuments returns IngestJobs for active documents inside spaceID whose
// ingestion was interrupted in pending, converting, or embedding status (e.g. when the Space was trashed).
func (s *Store) ListInterruptedSpaceDocuments(ctx context.Context, orgID, spaceID, userID string) ([]IngestJob, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT d.org_id::text, d.space_id::text, d.id::text, d.current_version_id::text, d.current_version_num,
		        (v.markdown_s3_key <> '') AS has_md
		 FROM space_documents d
		 JOIN spaces s ON s.id = d.space_id
		 JOIN space_document_versions v ON v.id = d.current_version_id
		 WHERE d.org_id = $1::uuid
		   AND d.space_id = $2::uuid
		   AND d.deleted_at IS NULL
		   AND s.deleted_at IS NULL
		   AND d.status IN ('pending', 'converting', 'embedding')
		 ORDER BY d.created_at ASC, d.id ASC`,
		orgID, spaceID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]IngestJob, 0)
	for rows.Next() {
		var job IngestJob
		var hasMD bool
		if err := rows.Scan(&job.OrgID, &job.SpaceID, &job.DocumentID, &job.VersionID, &job.VersionNum, &hasMD); err != nil {
			return nil, err
		}
		job.UserID = userID
		job.SkipConvert = hasMD
		out = append(out, job)
	}
	return out, rows.Err()
}

// ListOrgDocumentsForReindex returns IngestJobs for every active current document version matching the scope.
func (s *Store) ListOrgDocumentsForReindex(ctx context.Context, orgID, spaceID, docID, userID string) ([]IngestJob, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT d.org_id::text, d.space_id::text, d.id::text, d.current_version_id::text, d.current_version_num,
		        (v.markdown_s3_key <> '') AS has_md
		 FROM space_documents d
		 JOIN spaces s ON s.id = d.space_id
		 JOIN space_document_versions v ON v.id = d.current_version_id
		 WHERE d.org_id = $1::uuid
		   AND d.deleted_at IS NULL
		   AND s.deleted_at IS NULL
		   AND ($2 = '' OR d.space_id = NULLIF($2, '')::uuid)
		   AND ($3 = '' OR d.id = NULLIF($3, '')::uuid)
		 ORDER BY d.created_at ASC, d.id ASC`,
		orgID, spaceID, docID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]IngestJob, 0)
	for rows.Next() {
		var job IngestJob
		var hasMD bool
		if err := rows.Scan(&job.OrgID, &job.SpaceID, &job.DocumentID, &job.VersionID, &job.VersionNum, &hasMD); err != nil {
			return nil, err
		}
		job.UserID = userID
		job.SkipConvert = hasMD
		out = append(out, job)
	}
	return out, rows.Err()
}

// --- Hybrid Search (Postgres FTS + pgvector Cosine + RRF) ---

// Search runs authorized hybrid search (Postgres FTS + optional pgvector cosine similarity fused via RRF)
// across all Spaces visible to (orgID, userID, isAdmin).
func (s *Store) Search(
	ctx context.Context,
	orgID, userID string,
	isAdmin bool,
	req SearchRequest,
	queryEmbedding []float32,
	embeddingModel string,
) (*SearchResponse, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = DefaultSearchLimit
	}
	if limit > MaxSearchLimit {
		limit = MaxSearchLimit
	}
	return s.SearchCandidates(ctx, orgID, userID, isAdmin, req, queryEmbedding, embeddingModel, limit)
}

// SearchChunks is an alias for Search.
func (s *Store) SearchChunks(
	ctx context.Context,
	orgID, userID string,
	isAdmin bool,
	req SearchRequest,
	queryEmbedding []float32,
	embeddingModel string,
) (*SearchResponse, error) {
	return s.Search(ctx, orgID, userID, isAdmin, req, queryEmbedding, embeddingModel)
}

// SearchCandidates executes authorized hybrid search and returns up to fuseLimit RRF-fused candidates
// (pulling up to max(limit*4, 30) candidates from each retrieval channel for high recall before reranking).
func (s *Store) SearchCandidates(
	ctx context.Context,
	orgID, userID string,
	isAdmin bool,
	req SearchRequest,
	queryEmbedding []float32,
	embeddingModel string,
	fuseLimit int,
) (*SearchResponse, error) {
	query := strings.TrimSpace(req.Query)
	limit := req.Limit
	if limit <= 0 {
		limit = DefaultSearchLimit
	}
	if limit > MaxSearchLimit {
		limit = MaxSearchLimit
	}
	if fuseLimit <= 0 {
		fuseLimit = limit
	}
	if fuseLimit > searchCandidateCap {
		fuseLimit = searchCandidateCap
	}

	if query == "" {
		return &SearchResponse{Query: "", Mode: "fts", Hits: []SearchHit{}, Total: 0}, nil
	}

	if err := validateUUIDList(req.SpaceIDs, "space_ids"); err != nil {
		return nil, err
	}
	if err := validateUUIDList(req.IncludeSpaceIDs, "include_space_ids"); err != nil {
		return nil, err
	}
	projectSpaceID := strings.TrimSpace(req.ProjectSpaceID)
	if projectSpaceID != "" && !crypto.IsUUID(projectSpaceID) {
		return nil, errBadRequest("invalid uuid in project_space_id")
	}
	if err := validateUUIDList(req.FolderIDs, "folder_ids"); err != nil {
		return nil, err
	}
	if err := validateUUIDList(req.DocumentIDs, "document_ids"); err != nil {
		return nil, err
	}

	includeSpaceIDs := collectIncludeSpaceIDs(req.IncludeSpaceIDs, projectSpaceID)

	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "hybrid"
	}
	if mode != "hybrid" && mode != "fts" && mode != "vector" {
		return nil, errBadRequest("mode must be hybrid, fts, or vector")
	}

	fetchCap := max(limit*4, 30)
	if fetchCap < fuseLimit {
		fetchCap = fuseLimit
	}
	if fetchCap > 120 {
		fetchCap = 120
	}

	var ftsHits []SearchHit
	var vecHits []SearchHit
	var err error

	runFTS := mode != "vector"
	runVec := mode != "fts" && len(queryEmbedding) > 0 && s.HasVectorExtension(ctx)

	if runFTS {
		ftsHits, err = s.searchFTS(ctx, orgID, userID, isAdmin, query, req.SpaceIDs, includeSpaceIDs, req.FolderIDs, req.DocumentIDs, fetchCap)
		if err != nil {
			return nil, err
		}
	}

	if runVec {
		vecHits, err = s.searchVector(ctx, orgID, userID, isAdmin, query, queryEmbedding, embeddingModel, req.SpaceIDs, includeSpaceIDs, req.FolderIDs, req.DocumentIDs, fetchCap)
		if err != nil {
			if s.logger != nil {
				s.logger.Warn("vector search failed; degrading to FTS", "err", err)
			}
			runVec = false
		}
	}

	effectiveMode := "fts"
	switch {
	case runFTS && runVec:
		effectiveMode = "hybrid"
	case runVec:
		effectiveMode = "vector"
	}

	fused := FuseRRF(ftsHits, vecHits, fuseLimit)
	return &SearchResponse{
		Query: query,
		Mode:  effectiveMode,
		Hits:  fused,
		Total: len(fused),
	}, nil
}

func collectIncludeSpaceIDs(extra []string, projectSpaceID string) []string {
	seen := make(map[string]struct{}, len(extra)+1)
	out := make([]string, 0, len(extra)+1)
	for _, id := range extra {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if projectSpaceID != "" {
		if _, dup := seen[projectSpaceID]; !dup {
			out = append(out, projectSpaceID)
		}
	}
	return out
}

func spaceScopePredicate(spaceIDsParam, docIDsParam, includeIDsParam string) string {
	return fmt.Sprintf(`(
		CASE
			WHEN cardinality(%s::uuid[]) > 0 THEN s.id = ANY(%s::uuid[])
			WHEN cardinality(%s::uuid[]) > 0 THEN true
			ELSE (
				s.kind = 'standalone'
				OR (cardinality(%s::uuid[]) > 0 AND s.id = ANY(%s::uuid[]))
			)
		END
	)`, spaceIDsParam, spaceIDsParam, docIDsParam, includeIDsParam, includeIDsParam)
}

func (s *Store) searchFTS(
	ctx context.Context,
	orgID, userID string,
	isAdmin bool,
	query string,
	spaceIDs, includeSpaceIDs, folderIDs, documentIDs []string,
	limit int,
) ([]SearchHit, error) {
	hasTrgm := s.HasTrgmExtension(ctx)
	scopePred := spaceScopePredicate("$5", "$7", "$9")

	var sqlQuery string
	if hasTrgm {
		sqlQuery = `WITH RECURSIVE
		 tsq AS (
			SELECT websearch_to_tsquery('public.guild_fts'::regconfig, $4) AS q
		 ),
		 scope_folders AS (
			SELECT id, ARRAY[id] AS path FROM space_folders
			WHERE org_id = $1::uuid AND cardinality($6::uuid[]) > 0 AND id = ANY($6::uuid[])
			UNION ALL
			SELECT f.id, sf.path || f.id FROM space_folders f
			JOIN scope_folders sf ON f.parent_id = sf.id
			WHERE f.org_id = $1::uuid AND NOT (f.id = ANY(sf.path))
		 )
		 SELECT
			c.id::text,
			c.document_id::text,
			c.space_id::text,
			s.name AS space_name,
			d.title,
			d.filename,
			c.heading_path,
			c.page_number,
			c.chunk_index,
			c.parent_index,
			c.parent_content,
			c.context_prefix,
			COALESCE(c.bboxes::text, '[]'),
			c.content,
			CASE WHEN numnode(tsq.q) > 0 THEN
				ts_headline(
					'public.guild_fts'::regconfig,
					c.content,
					tsq.q,
					'MaxWords=45, MinWords=15, ShortWord=3, MaxFragments=2, FragmentDelimiter= … , StartSel="", StopSel=""'
				)
			ELSE '' END AS snippet,
			(
				CASE WHEN numnode(tsq.q) > 0 THEN ts_rank_cd(c.search_tsv, tsq.q, 33) ELSE 0.0 END
				+ CASE WHEN numnode(tsq.q) > 0 AND guild_fts_tsv(d.title) @@ tsq.q THEN 0.25 ELSE 0.0 END
				+ CASE WHEN numnode(tsq.q) > 0 AND guild_fts_tsv(d.filename) @@ tsq.q THEN 0.15 ELSE 0.0 END
				+ 0.30 * GREATEST(word_similarity($4, d.title), similarity(d.title, $4))
				+ 0.20 * GREATEST(word_similarity($4, c.heading_path), similarity(c.heading_path, $4))
			)::double precision AS score
		 FROM space_chunks c
		 JOIN space_documents d ON d.id = c.document_id AND d.current_version_id = c.version_id
		 JOIN spaces s ON s.id = d.space_id
		 CROSS JOIN tsq
		 WHERE s.org_id = $1::uuid
		   AND s.deleted_at IS NULL
		   AND d.deleted_at IS NULL
		   AND ` + canViewSQL + `
		   AND ` + scopePred + `
		   AND (cardinality($6::uuid[]) = 0 OR d.folder_id IN (SELECT id FROM scope_folders))
		   AND (cardinality($7::uuid[]) = 0 OR d.id = ANY($7::uuid[]))
		   AND (
				(numnode(tsq.q) > 0 AND (
					(c.search_tsv IS NOT NULL AND c.search_tsv @@ tsq.q)
					OR guild_fts_tsv(d.title) @@ tsq.q
				))
				OR (length($4) >= 3 AND (
					word_similarity($4, d.title) >= 0.45
					OR word_similarity($4, c.heading_path) >= 0.50
				))
		   )
		 ORDER BY score DESC, d.updated_at DESC, c.chunk_index ASC
		 LIMIT $8`
	} else {
		sqlQuery = `WITH RECURSIVE
		 tsq AS (
			SELECT websearch_to_tsquery('public.guild_fts'::regconfig, $4) AS q
		 ),
		 scope_folders AS (
			SELECT id, ARRAY[id] AS path FROM space_folders
			WHERE org_id = $1::uuid AND cardinality($6::uuid[]) > 0 AND id = ANY($6::uuid[])
			UNION ALL
			SELECT f.id, sf.path || f.id FROM space_folders f
			JOIN scope_folders sf ON f.parent_id = sf.id
			WHERE f.org_id = $1::uuid AND NOT (f.id = ANY(sf.path))
		 )
		 SELECT
			c.id::text,
			c.document_id::text,
			c.space_id::text,
			s.name AS space_name,
			d.title,
			d.filename,
			c.heading_path,
			c.page_number,
			c.chunk_index,
			c.parent_index,
			c.parent_content,
			c.context_prefix,
			COALESCE(c.bboxes::text, '[]'),
			c.content,
			ts_headline(
				'public.guild_fts'::regconfig,
				c.content,
				tsq.q,
				'MaxWords=45, MinWords=15, ShortWord=3, MaxFragments=2, FragmentDelimiter= … , StartSel="", StopSel=""'
			) AS snippet,
			(
				ts_rank_cd(c.search_tsv, tsq.q, 33)
				+ CASE WHEN guild_fts_tsv(d.title) @@ tsq.q THEN 0.25 ELSE 0.0 END
				+ CASE WHEN guild_fts_tsv(d.filename) @@ tsq.q THEN 0.15 ELSE 0.0 END
			)::double precision AS score
		 FROM space_chunks c
		 JOIN space_documents d ON d.id = c.document_id AND d.current_version_id = c.version_id
		 JOIN spaces s ON s.id = d.space_id
		 CROSS JOIN tsq
		 WHERE numnode(tsq.q) > 0
		   AND s.org_id = $1::uuid
		   AND s.deleted_at IS NULL
		   AND d.deleted_at IS NULL
		   AND ` + canViewSQL + `
		   AND ` + scopePred + `
		   AND (cardinality($6::uuid[]) = 0 OR d.folder_id IN (SELECT id FROM scope_folders))
		   AND (cardinality($7::uuid[]) = 0 OR d.id = ANY($7::uuid[]))
		   AND (
				(c.search_tsv IS NOT NULL AND c.search_tsv @@ tsq.q)
				OR guild_fts_tsv(d.title) @@ tsq.q
		   )
		 ORDER BY score DESC, d.updated_at DESC, c.chunk_index ASC
		 LIMIT $8`
	}

	rows, err := s.pool.Query(ctx,
		sqlQuery,
		orgID, isAdmin, userID, query,
		uuidSliceArg(spaceIDs), uuidSliceArg(folderIDs), uuidSliceArg(documentIDs), limit, uuidSliceArg(includeSpaceIDs),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	hits, err := scanSearchHits(rows, "fts")
	if err != nil {
		return nil, err
	}
	if len(hits) > 0 {
		for i := range hits {
			if strings.TrimSpace(hits[i].Snippet) == "" {
				hits[i].Snippet = buildExcerpt(hits[i].Content, query, 240)
			}
		}
		return hits, nil
	}

	// Fallback to bounded ILIKE if websearch_to_tsquery stripped the query (e.g. code punctuation).
	var hasFTS bool
	if qerr := s.pool.QueryRow(ctx,
		`SELECT numnode(websearch_to_tsquery('public.guild_fts'::regconfig, $1)) > 0`,
		query,
	).Scan(&hasFTS); qerr == nil && !hasFTS {
		return s.searchLikeFallback(ctx, orgID, userID, isAdmin, query, spaceIDs, includeSpaceIDs, folderIDs, documentIDs, limit)
	}
	return hits, nil
}

// SearchDocumentTitles searches visible SpaceDocument titles and filenames via prefix/substring ILIKE
// using the same Space visibility ACLs as Search. Designed for instant command-palette lookups,
// including documents whose titles match short prefixes or are still ingesting.
func (s *Store) SearchDocumentTitles(
	ctx context.Context,
	orgID, userID string,
	isAdmin bool,
	query string,
	includeSpaceIDs []string,
	limit int,
) ([]SearchHit, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = DefaultSearchLimit
	}
	if limit > MaxSearchLimit {
		limit = MaxSearchLimit
	}
	pattern := "%" + escapeLike(q) + "%"
	prefix := escapeLike(q) + "%"
	rows, err := s.pool.Query(ctx,
		`SELECT
			d.id::text,
			d.space_id::text,
			s.name AS space_name,
			d.title,
			d.filename,
			(
				CASE WHEN lower(d.title) = lower($4) THEN 4.0
				     WHEN d.title ILIKE $6 ESCAPE '\' THEN 3.0
				     WHEN d.title ILIKE $5 ESCAPE '\' THEN 2.0
				     WHEN d.filename ILIKE $6 ESCAPE '\' THEN 1.5
				     ELSE 1.0 END
			)::double precision AS score
		 FROM space_documents d
		 JOIN spaces s ON s.id = d.space_id
		 WHERE s.org_id = $1::uuid
		   AND s.deleted_at IS NULL
		   AND d.deleted_at IS NULL
		   AND `+canViewSQL+`
		   AND (s.kind = 'standalone' OR (cardinality($7::uuid[]) > 0 AND s.id = ANY($7::uuid[])))
		   AND (d.title ILIKE $5 ESCAPE '\' OR d.filename ILIKE $5 ESCAPE '\')
		 ORDER BY score DESC, d.updated_at DESC, d.id
		 LIMIT $8`,
		orgID, isAdmin, userID, q, pattern, prefix, uuidSliceArg(includeSpaceIDs), limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]SearchHit, 0)
	for rows.Next() {
		var h SearchHit
		if err := rows.Scan(&h.DocumentID, &h.SpaceID, &h.SpaceName, &h.Title, &h.Filename, &h.Score); err != nil {
			return nil, err
		}
		h.ChunkIndex = -1
		h.ParentIndex = -1
		h.MatchMode = "title"
		out = append(out, h)
	}
	return out, rows.Err()
}

func (s *Store) searchLikeFallback(
	ctx context.Context,
	orgID, userID string,
	isAdmin bool,
	query string,
	spaceIDs, includeSpaceIDs, folderIDs, documentIDs []string,
	limit int,
) ([]SearchHit, error) {
	pattern := "%" + escapeLike(query) + "%"
	scopePred := spaceScopePredicate("$5", "$7", "$9")
	rows, err := s.pool.Query(ctx,
		`WITH RECURSIVE scope_folders AS (
			SELECT id, ARRAY[id] AS path FROM space_folders
			WHERE org_id = $1::uuid AND cardinality($6::uuid[]) > 0 AND id = ANY($6::uuid[])
			UNION ALL
			SELECT f.id, sf.path || f.id FROM space_folders f
			JOIN scope_folders sf ON f.parent_id = sf.id
			WHERE f.org_id = $1::uuid AND NOT (f.id = ANY(sf.path))
		 )
		 SELECT
			c.id::text,
			c.document_id::text,
			c.space_id::text,
			s.name AS space_name,
			d.title,
			d.filename,
			c.heading_path,
			c.page_number,
			c.chunk_index,
			c.parent_index,
			c.parent_content,
			c.context_prefix,
			COALESCE(c.bboxes::text, '[]'),
			c.content,
			'' AS snippet,
			(
				CASE WHEN d.title ILIKE $4 ESCAPE '\' THEN 1.0 ELSE 0.0 END
				+ CASE WHEN d.filename ILIKE $4 ESCAPE '\' THEN 0.8 ELSE 0.0 END
				+ CASE WHEN c.heading_path ILIKE $4 ESCAPE '\' THEN 0.5 ELSE 0.0 END
				+ CASE WHEN c.content ILIKE $4 ESCAPE '\' THEN 0.4 ELSE 0.0 END
			)::double precision AS score
		 FROM space_chunks c
		 JOIN space_documents d ON d.id = c.document_id AND d.current_version_id = c.version_id
		 JOIN spaces s ON s.id = d.space_id
		 WHERE s.org_id = $1::uuid
		   AND s.deleted_at IS NULL
		   AND d.deleted_at IS NULL
		   AND `+canViewSQL+`
		   AND `+scopePred+`
		   AND (cardinality($6::uuid[]) = 0 OR d.folder_id IN (SELECT id FROM scope_folders))
		   AND (cardinality($7::uuid[]) = 0 OR d.id = ANY($7::uuid[]))
		   AND (
				d.title ILIKE $4 ESCAPE '\'
				OR d.filename ILIKE $4 ESCAPE '\'
				OR c.heading_path ILIKE $4 ESCAPE '\'
				OR c.content ILIKE $4 ESCAPE '\'
		   )
		 ORDER BY score DESC, d.updated_at DESC, c.chunk_index ASC
		 LIMIT $8`,
		orgID, isAdmin, userID, pattern,
		uuidSliceArg(spaceIDs), uuidSliceArg(folderIDs), uuidSliceArg(documentIDs), limit, uuidSliceArg(includeSpaceIDs),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	hits, err := scanSearchHits(rows, "fts")
	if err != nil {
		return nil, err
	}
	for i := range hits {
		hits[i].Snippet = buildExcerpt(hits[i].Content, query, 240)
	}
	return hits, nil
}

func searchVectorQuery(scopePred string, dims int, useHNSWIndex bool) string {
	// Match the partial expression HNSW index created by EnsureVectorIndex:
	//   ON space_chunks USING hnsw ((embedding::vector(D)) vector_cosine_ops)
	//   WHERE embedding IS NOT NULL AND embedding_dims = D
	// Only emit the index-matching cast when pgvector 0.8+ iterative scanning is enabled;
	// on older pgvector versions without iterative_scan, keep the uncast exact scan so
	// post-filtering (org/access/space/document scope) cannot drop matching results.
	distExpr := "c.embedding <=> $4::vector"
	if useHNSWIndex && dims >= 1 && dims <= maxHNSWVectorDims {
		distExpr = fmt.Sprintf("(c.embedding::vector(%d)) <=> $4::vector(%d)", dims, dims)
	}
	return fmt.Sprintf(`WITH RECURSIVE scope_folders AS (
			SELECT id, ARRAY[id] AS path FROM space_folders
			WHERE org_id = $1::uuid AND cardinality($6::uuid[]) > 0 AND id = ANY($6::uuid[])
			UNION ALL
			SELECT f.id, sf.path || f.id FROM space_folders f
			JOIN scope_folders sf ON f.parent_id = sf.id
			WHERE f.org_id = $1::uuid AND NOT (f.id = ANY(sf.path))
		 )
		 SELECT
			c.id::text,
			c.document_id::text,
			c.space_id::text,
			s.name AS space_name,
			d.title,
			d.filename,
			c.heading_path,
			c.page_number,
			c.chunk_index,
			c.parent_index,
			c.parent_content,
			c.context_prefix,
			COALESCE(c.bboxes::text, '[]'),
			c.content,
			'' AS snippet,
			(1.0 - (%s))::double precision AS score
		 FROM space_chunks c
		 JOIN space_documents d ON d.id = c.document_id AND d.current_version_id = c.version_id
		 JOIN spaces s ON s.id = d.space_id
		 WHERE s.org_id = $1::uuid
		   AND s.deleted_at IS NULL
		   AND d.deleted_at IS NULL
		   AND %s
		   AND %s
		   AND c.embedding IS NOT NULL
		   AND c.embedding_dims = %d
		   AND ($10::text = '' OR c.embedding_model = $10::text)
		   AND (cardinality($6::uuid[]) = 0 OR d.folder_id IN (SELECT id FROM scope_folders))
		   AND (cardinality($7::uuid[]) = 0 OR d.id = ANY($7::uuid[]))
		 ORDER BY %s ASC
		 LIMIT $8`, distExpr, canViewSQL, scopePred, dims, distExpr)
}

func (s *Store) searchVector(
	ctx context.Context,
	orgID, userID string,
	isAdmin bool,
	query string,
	queryEmbedding []float32,
	embeddingModel string,
	spaceIDs, includeSpaceIDs, folderIDs, documentIDs []string,
	limit int,
) ([]SearchHit, error) {
	vecLit := FormatVectorLiteral(queryEmbedding)
	dims := len(queryEmbedding)
	model := strings.TrimSpace(embeddingModel)
	scopePred := spaceScopePredicate("$5", "$7", "$9")
	useIterative := dims >= 1 && dims <= maxHNSWVectorDims && s.supportsHNSWIterativeScan(ctx)
	sqlQuery := searchVectorQuery(scopePred, dims, useIterative)
	args := []any{
		orgID, isAdmin, userID, vecLit,
		uuidSliceArg(spaceIDs), uuidSliceArg(folderIDs), uuidSliceArg(documentIDs), limit, uuidSliceArg(includeSpaceIDs), model,
	}

	var hits []SearchHit
	if useIterative {
		tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			return nil, err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		// Enable pgvector 0.8+ iterative HNSW scanning so filtered queries (org/access/space scope)
		// continue traversing the graph until LIMIT matching chunks are found.
		if _, err := tx.Exec(ctx, `SET LOCAL hnsw.iterative_scan = relaxed_order`); err != nil {
			return nil, err
		}
		rows, err := tx.Query(ctx, sqlQuery, args...)
		if err != nil {
			return nil, err
		}
		hits, err = scanSearchHits(rows, "vector")
		rows.Close()
		if err != nil {
			return nil, err
		}
		// Iterative HNSW scans are bounded by hnsw.max_scan_tuples (default 20,000) and scan
		// memory, so highly selective org/space/document/model filters can underfill. Retry
		// with the exact uncast query (which can use relational B-tree filters) whenever the
		// ANN pass returns fewer than the requested candidate count.
		if len(hits) < limit {
			exactRows, exactErr := tx.Query(ctx, searchVectorQuery(scopePred, dims, false), args...)
			if exactErr != nil {
				return nil, exactErr
			}
			exactHits, scanErr := scanSearchHits(exactRows, "vector")
			exactRows.Close()
			if scanErr != nil {
				return nil, scanErr
			}
			hits = exactHits
		} else {
			// relaxed_order may emit rows slightly out of exact cosine order; re-sort
			// deterministically before RRF fusion.
			sort.SliceStable(hits, func(i, j int) bool {
				if hits[i].Score != hits[j].Score {
					return hits[i].Score > hits[j].Score
				}
				return hits[i].ChunkID < hits[j].ChunkID
			})
		}
	} else {
		rows, err := s.pool.Query(ctx, sqlQuery, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		hits, err = scanSearchHits(rows, "vector")
		if err != nil {
			return nil, err
		}
	}
	for i := range hits {
		hits[i].Snippet = buildExcerpt(hits[i].Content, query, 240)
	}
	return hits, nil
}

func scanSearchHits(rows pgx.Rows, mode string) ([]SearchHit, error) {
	out := make([]SearchHit, 0)
	for rows.Next() {
		var h SearchHit
		var pageNum int
		var bboxesRaw string
		if err := rows.Scan(
			&h.ChunkID, &h.DocumentID, &h.SpaceID, &h.SpaceName,
			&h.Title, &h.Filename, &h.HeadingPath, &pageNum, &h.ChunkIndex,
			&h.ParentIndex, &h.ParentContent, &h.ContextPrefix, &bboxesRaw,
			&h.Content, &h.Snippet, &h.Score,
		); err != nil {
			return nil, err
		}
		if pageNum > 0 {
			p := pageNum
			h.PageNumber = &p
		}
		h.BBoxes = parseBBoxesJSON(bboxesRaw)
		h.MatchMode = mode
		out = append(out, h)
	}
	return out, rows.Err()
}

// FuseRRF combines FTS and vector ranked candidate lists using Reciprocal Rank Fusion
// (score = 1/(60+r_fts) + 1/(60+r_vec)), deduplicates by ChunkID, and returns top limit hits.
func FuseRRF(ftsHits, vecHits []SearchHit, limit int) []SearchHit {
	if limit <= 0 {
		limit = DefaultSearchLimit
	}
	type fusedEntry struct {
		hit   SearchHit
		inFTS bool
		inVec bool
		score float64
	}
	byID := make(map[string]*fusedEntry, len(ftsHits)+len(vecHits))

	for i, h := range ftsHits {
		rank := float64(i + 1)
		entry, ok := byID[h.ChunkID]
		if !ok {
			cp := h
			entry = &fusedEntry{hit: cp}
			byID[h.ChunkID] = entry
		}
		if !entry.inFTS {
			entry.inFTS = true
			entry.score += 1.0 / (rrfK + rank)
		}
		if h.Snippet != "" {
			entry.hit.Snippet = h.Snippet
		}
	}

	for i, h := range vecHits {
		rank := float64(i + 1)
		entry, ok := byID[h.ChunkID]
		if !ok {
			cp := h
			entry = &fusedEntry{hit: cp}
			byID[h.ChunkID] = entry
		}
		if !entry.inVec {
			entry.inVec = true
			entry.score += 1.0 / (rrfK + rank)
		}
		if entry.hit.Snippet == "" && h.Snippet != "" {
			entry.hit.Snippet = h.Snippet
		}
	}

	merged := make([]SearchHit, 0, len(byID))
	for _, entry := range byID {
		h := entry.hit
		h.Score = entry.score
		switch {
		case entry.inFTS && entry.inVec:
			h.MatchMode = "hybrid"
		case entry.inVec:
			h.MatchMode = "vector"
		default:
			h.MatchMode = "fts"
		}
		merged = append(merged, h)
	}

	sort.Slice(merged, func(i, j int) bool {
		if merged[i].Score != merged[j].Score {
			return merged[i].Score > merged[j].Score
		}
		if merged[i].DocumentID != merged[j].DocumentID {
			return merged[i].DocumentID < merged[j].DocumentID
		}
		return merged[i].ChunkIndex < merged[j].ChunkIndex
	})

	if len(merged) > limit {
		merged = merged[:limit]
	}
	return merged
}

// FormatVectorLiteral converts a float32 embedding slice into a pgvector literal "[0.1,0.2,...]".
func FormatVectorLiteral(vec []float32) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, v := range vec {
		if i > 0 {
			b.WriteByte(',')
		}
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			f = 0
		}
		b.WriteString(strconv.FormatFloat(f, 'f', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}

// --- Internal helpers ---

func notifySpace(ctx context.Context, exec db.Querier, ev SpaceNotifyEvent) error {
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	return db.Notify(ctx, exec, NotifyChannelSpaces, string(raw))
}

func collectVersionS3Keys(ctx context.Context, q db.Querier, query string, args ...any) ([]string, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := make(map[string]struct{})
	var keys []string
	for rows.Next() {
		var origKey, mdKey string
		if err := rows.Scan(&origKey, &mdKey); err != nil {
			return nil, err
		}
		for _, k := range []string{origKey, mdKey} {
			if k == "" {
				continue
			}
			if _, ok := seen[k]; !ok {
				seen[k] = struct{}{}
				keys = append(keys, k)
			}
		}
		if strings.HasSuffix(mdKey, "/converted.md") {
			spKey := strings.TrimSuffix(mdKey, "/converted.md") + "/spans.json"
			if _, ok := seen[spKey]; !ok {
				seen[spKey] = struct{}{}
				keys = append(keys, spKey)
			}
		}
	}
	return keys, rows.Err()
}

func nullableUUID(p *string) *string {
	if p == nil || strings.TrimSpace(*p) == "" {
		return nil
	}
	v := strings.TrimSpace(*p)
	return &v
}

func uuidSliceArg(ids []string) []string {
	if len(ids) == 0 {
		return []string{}
	}
	return ids
}

func validateUUIDList(ids []string, field string) error {
	for _, id := range ids {
		if !crypto.IsUUID(id) {
			return errBadRequest(fmt.Sprintf("invalid uuid in %s", field))
		}
	}
	return nil
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

func buildExcerpt(content, query string, maxLen int) string {
	clean := strings.Join(strings.Fields(content), " ")
	if len(clean) <= maxLen {
		return clean
	}
	lowerClean := strings.ToLower(clean)
	lowerQuery := strings.ToLower(strings.TrimSpace(query))
	pos := -1
	if lowerQuery != "" {
		pos = strings.Index(lowerClean, lowerQuery)
		if pos < 0 {
			for _, tok := range strings.Fields(lowerQuery) {
				if len(tok) >= 3 {
					if idx := strings.Index(lowerClean, tok); idx >= 0 {
						pos = idx
						break
					}
				}
			}
		}
	}
	start := 0
	if pos > maxLen/3 {
		start = pos - maxLen/3
		for start < len(clean) && (clean[start]&0xC0) == 0x80 {
			start++
		}
	}
	end := min(len(clean), start+maxLen)
	end = snapUTF8Boundary(clean, start, end)
	snippet := strings.TrimSpace(clean[start:end])
	if start > 0 {
		snippet = "… " + snippet
	}
	if end < len(clean) {
		snippet += " …"
	}
	return snippet
}
