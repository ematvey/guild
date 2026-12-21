package libraries

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

const (
	rrfK               = 60.0
	searchCandidateCap = 40
)

// Store manages Libraries, folders, versioned documents, indexed chunks,
// org settings, and authorized hybrid search in PostgreSQL.
type Store struct {
	pool   *pgxpool.Pool
	logger *slog.Logger

	vectorMu      sync.RWMutex
	vectorChecked bool
	hasVector     bool

	trgmMu      sync.RWMutex
	trgmChecked bool
	hasTrgm     bool

	indexMu     sync.Mutex
	ensuredDims map[int]bool
}

// NewStore creates a Libraries Store backed by pool.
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

// HasVectorExtension reports whether pgvector is installed and library_chunks has an embedding column.
// The result is cached after the first successful check.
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

	var ok bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'vector')
		   AND EXISTS (
		       SELECT 1 FROM information_schema.columns
		       WHERE table_schema = current_schema()
		         AND table_name = 'library_chunks'
		         AND column_name = 'embedding'
		   )`).Scan(&ok)
	if err != nil {
		return false
	}

	s.vectorMu.Lock()
	s.vectorChecked = true
	s.hasVector = ok
	s.vectorMu.Unlock()
	return ok
}

// EnsureVectorIndex safely attempts to create a partial HNSW cosine index on
// (embedding::vector(dims)) for 1 <= dims <= 2000 when pgvector is installed.
// Silently skips dims > 2000 or when pgvector is absent.
func (s *Store) EnsureVectorIndex(ctx context.Context, dims int) error {
	if dims < 1 || dims > 2000 {
		if dims > 2000 && s.logger != nil {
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
		`CREATE INDEX IF NOT EXISTS library_chunks_embedding_hnsw_d%d_idx
		 ON library_chunks USING hnsw ((embedding::vector(%d)) vector_cosine_ops)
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

// canEditSQL checks whether ($2::boolean isAdmin, $3::uuid userID) may edit library alias "l".
const canEditSQL = `(
	$2::boolean
	OR l.owner_user_id = $3::uuid
	OR EXISTS (
		SELECT 1 FROM library_access g
		WHERE g.library_id = l.id AND g.level = 'edit' AND (
			g.user_id = $3::uuid
			OR (g.team_id IS NOT NULL AND EXISTS (
				SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = $3::uuid
			))
		)
	)
)`

// canViewSQL checks whether ($2::boolean isAdmin, $3::uuid userID) may view library alias "l".
const canViewSQL = `(
	$2::boolean
	OR l.owner_user_id = $3::uuid
	OR l.visibility = 'org'
	OR EXISTS (
		SELECT 1 FROM library_access g
		WHERE g.library_id = l.id AND (
			g.user_id = $3::uuid
			OR (g.team_id IS NOT NULL AND EXISTS (
				SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = $3::uuid
			))
		)
	)
)`

const librarySummarySelect = `
	l.id::text,
	l.org_id::text,
	l.owner_user_id::text,
	COALESCE(NULLIF(u.display_name, ''), u.email) AS owner_label,
	l.name,
	l.description,
	l.visibility,
	l.auto_search,
	l.agent_writable,
	COALESCE(ac.team_count, 0) AS team_count,
	COALESCE(ac.user_count, 0) AS user_count,
	COALESCE(ds.document_count, 0) AS document_count,
	COALESCE(ds.indexing_count, 0) AS indexing_count,
	COALESCE(ds.failed_count, 0) AS failed_count,
	COALESCE(ds.total_size_bytes, 0) AS total_size_bytes,
	to_char(l.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS created_at,
	to_char(l.updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS updated_at`

const librarySummaryFrom = `
	FROM libraries l
	JOIN users u ON u.id = l.owner_user_id
	LEFT JOIN (
		SELECT
			library_id,
			COUNT(*) FILTER (WHERE team_id IS NOT NULL)::int AS team_count,
			COUNT(*) FILTER (WHERE user_id IS NOT NULL)::int AS user_count
		FROM library_access
		GROUP BY library_id
	) ac ON ac.library_id = l.id
	LEFT JOIN (
		SELECT
			library_id,
			COUNT(*)::int AS document_count,
			COUNT(*) FILTER (WHERE status IN ('pending', 'converting', 'embedding'))::int AS indexing_count,
			COUNT(*) FILTER (WHERE status = 'failed')::int AS failed_count,
			COALESCE(SUM(size_bytes), 0)::bigint AS total_size_bytes
		FROM library_documents
		GROUP BY library_id
	) ds ON ds.library_id = l.id`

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

func scanLibrarySummary(row pgx.Row, userID string, isAdmin bool) (LibrarySummary, error) {
	var r LibrarySummary
	var vis string
	var teamCount, userCount int
	var canEdit bool
	err := row.Scan(
		&r.ID, &r.OrgID, &r.OwnerUserID, &r.OwnerLabel,
		&r.Name, &r.Description, &vis, &r.AutoSearch, &r.AgentWritable, &teamCount, &userCount,
		&r.DocumentCount, &r.IndexingCount, &r.FailedCount, &r.TotalSizeBytes,
		&r.CreatedAt, &r.UpdatedAt, &canEdit,
	)
	if err != nil {
		return LibrarySummary{}, err
	}
	r.Visibility = Visibility(vis)
	r.CanEdit = canEdit
	r.CanManage = isAdmin || r.OwnerUserID == userID
	r.AccessSummary = formatAccessSummary(r.Visibility, teamCount, userCount)
	switch {
	case r.OwnerUserID == userID:
		r.AccessLevel = "owner"
		r.CanEdit = true
		r.CanDelete = true
	case isAdmin:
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

// ListVisible returns all Libraries visible to (userID, isAdmin) within orgID, ordered by updated_at DESC.
func (s *Store) ListVisible(ctx context.Context, orgID, userID string, isAdmin bool) ([]LibrarySummary, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+librarySummarySelect+`, `+canEditSQL+` AS can_edit `+
			librarySummaryFrom+`
		 WHERE l.org_id = $1::uuid AND `+canViewSQL+`
		 ORDER BY l.updated_at DESC, l.id`,
		orgID, isAdmin, userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]LibrarySummary, 0)
	for rows.Next() {
		r, err := scanLibrarySummary(rows, userID, isAdmin)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListVisibleJSON returns visible Libraries marshaled as JSON for hub sync/live snapshot providers.
func (s *Store) ListVisibleJSON(ctx context.Context, orgID, userID string, isAdmin bool) (json.RawMessage, error) {
	rows, err := s.ListVisible(ctx, orgID, userID, isAdmin)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(rows)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
}

// ListAllOrg returns every Library in orgID for organization admin oversight.
func (s *Store) ListAllOrg(ctx context.Context, orgID, adminUserID string) ([]LibrarySummary, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+librarySummarySelect+`, true AS can_edit `+
			librarySummaryFrom+`
		 WHERE l.org_id = $1::uuid
		 ORDER BY l.updated_at DESC, l.id`,
		orgID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]LibrarySummary, 0)
	for rows.Next() {
		r, err := scanLibrarySummary(rows, adminUserID, true)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetVisible returns one Library visible to (userID, isAdmin), or 404 when missing or invisible.
func (s *Store) GetVisible(ctx context.Context, orgID, libraryID, userID string, isAdmin bool) (*LibrarySummary, error) {
	r, err := scanLibrarySummary(s.pool.QueryRow(ctx,
		`SELECT `+librarySummarySelect+`, `+canEditSQL+` AS can_edit `+
			librarySummaryFrom+`
		 WHERE l.org_id = $1::uuid AND l.id = $4::uuid AND `+canViewSQL,
		orgID, isAdmin, userID, libraryID,
	), userID, isAdmin)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such library")
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// Create inserts a new Library and emits a guild_libraries notification.
func (s *Store) Create(ctx context.Context, orgID, ownerUserID, name, description string, visibility Visibility, isAdmin bool) (*LibrarySummary, error) {
	if visibility == "" {
		visibility = VisibilityPrivate
	}
	id := crypto.UUIDv7()
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`INSERT INTO libraries (id, org_id, owner_user_id, name, description, visibility)
			 VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6)`,
			id, orgID, ownerUserID, name, description, string(visibility),
		); err != nil {
			return err
		}
		return notifyLibrary(ctx, tx, LibraryNotifyEvent{
			OrgID:     orgID,
			LibraryID: id,
			Action:    "library_created",
		})
	})
	if err != nil {
		return nil, err
	}
	return s.GetVisible(ctx, orgID, id, ownerUserID, isAdmin)
}

// Update modifies a Library's metadata and governance fields.
// Name/description/visibility require edit access; auto_search and agent_writable require owner or admin;
// owner_user_id transfer requires an organization admin and an active member of the same org.
func (s *Store) Update(
	ctx context.Context,
	orgID, libraryID, userID string,
	isAdmin bool,
	in UpdateLibraryInput,
) (*LibrarySummary, error) {
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var curName, curDesc, curVis, curOwnerID string
		var curAutoSearch, curAgentWritable, canEdit bool
		err := tx.QueryRow(ctx,
			`SELECT l.name, l.description, l.visibility, l.auto_search, l.agent_writable, l.owner_user_id::text, `+canEditSQL+` AS can_edit
			 FROM libraries l
			 WHERE l.org_id = $1::uuid AND l.id = $4::uuid AND `+canViewSQL+`
			 FOR UPDATE OF l`,
			orgID, isAdmin, userID, libraryID,
		).Scan(&curName, &curDesc, &curVis, &curAutoSearch, &curAgentWritable, &curOwnerID, &canEdit)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such library")
		}
		if err != nil {
			return err
		}
		if !canEdit {
			return errForbidden("you do not have permission to edit this library")
		}
		canManage := isAdmin || curOwnerID == userID
		if in.AutoSearch != nil {
			if !canManage {
				return errForbidden("only the library owner or an organization admin can change auto-search")
			}
			curAutoSearch = *in.AutoSearch
		}
		if in.AgentWritable != nil {
			if !canManage {
				return errForbidden("only the library owner or an organization admin can change agent write access")
			}
			curAgentWritable = *in.AgentWritable
		}
		if in.OwnerUserID != nil {
			if !isAdmin {
				return errForbidden("only an organization admin can transfer library ownership")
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
			curVis = string(*in.Visibility)
		}
		if _, err := tx.Exec(ctx,
			`UPDATE libraries
			 SET name = $3, description = $4, visibility = $5, auto_search = $6, agent_writable = $7, owner_user_id = $8::uuid, updated_at = now()
			 WHERE org_id = $1::uuid AND id = $2::uuid`,
			orgID, libraryID, curName, curDesc, curVis, curAutoSearch, curAgentWritable, curOwnerID,
		); err != nil {
			return err
		}
		return notifyLibrary(ctx, tx, LibraryNotifyEvent{
			OrgID:     orgID,
			LibraryID: libraryID,
			Action:    "library_updated",
		})
	})
	if err != nil {
		return nil, err
	}
	return s.GetVisible(ctx, orgID, libraryID, userID, isAdmin)
}

// Delete removes a Library (owner or admin only) and returns all S3 object keys to purge.
func (s *Store) Delete(ctx context.Context, orgID, libraryID, userID string, isAdmin bool) ([]string, error) {
	var s3Keys []string
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var ownerID string
		err := tx.QueryRow(ctx,
			`SELECT owner_user_id::text FROM libraries WHERE org_id = $1::uuid AND id = $2::uuid FOR UPDATE`,
			orgID, libraryID,
		).Scan(&ownerID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such library")
		}
		if err != nil {
			return err
		}
		if ownerID != userID && !isAdmin {
			return errForbidden("only the library owner or an admin can delete this library")
		}

		keys, err := collectVersionS3Keys(ctx, tx,
			`SELECT original_s3_key, markdown_s3_key FROM library_document_versions WHERE org_id = $1::uuid AND library_id = $2::uuid`,
			orgID, libraryID,
		)
		if err != nil {
			return err
		}
		assetRows, err := tx.Query(ctx,
			`SELECT s3_key FROM library_assets WHERE org_id = $1::uuid AND library_id = $2::uuid`,
			orgID, libraryID,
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
			`UPDATE library_documents SET current_version_id = NULL WHERE org_id = $1::uuid AND library_id = $2::uuid`,
			orgID, libraryID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM libraries WHERE org_id = $1::uuid AND id = $2::uuid`,
			orgID, libraryID,
		); err != nil {
			return err
		}
		return notifyLibrary(ctx, tx, LibraryNotifyEvent{
			OrgID:     orgID,
			LibraryID: libraryID,
			Action:    "library_deleted",
		})
	})
	if err != nil {
		return nil, err
	}
	return s3Keys, nil
}

// OrgStorageUsageBytes returns total current-document bytes stored across an organization's libraries.
func (s *Store) OrgStorageUsageBytes(ctx context.Context, orgID string) (int64, error) {
	var total int64
	err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(SUM(size_bytes), 0)::bigint FROM library_document_versions WHERE org_id = $1::uuid`,
		orgID,
	).Scan(&total)
	return total, err
}

// --- Folder CRUD ---

const folderSelectColumns = `
	id::text, org_id::text, library_id::text, parent_id::text, name, sort_order,
	COALESCE(created_by::text, '') AS created_by,
	to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS created_at,
	to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS updated_at`

func scanFolder(row pgx.Row) (LibraryFolder, error) {
	var f LibraryFolder
	err := row.Scan(&f.ID, &f.OrgID, &f.LibraryID, &f.ParentID, &f.Name, &f.SortOrder, &f.CreatedBy, &f.CreatedAt, &f.UpdatedAt)
	return f, err
}

// ListFolders returns all folders inside a Library ordered by manual sort_order then name.
func (s *Store) ListFolders(ctx context.Context, orgID, libraryID string) ([]LibraryFolder, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+folderSelectColumns+`
		 FROM library_folders
		 WHERE org_id = $1::uuid AND library_id = $2::uuid
		 ORDER BY sort_order ASC, lower(name) ASC, id ASC`,
		orgID, libraryID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]LibraryFolder, 0)
	for rows.Next() {
		f, err := scanFolder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// GetFolder loads a single folder scoped to (orgID, libraryID).
func (s *Store) GetFolder(ctx context.Context, orgID, libraryID, folderID string) (*LibraryFolder, error) {
	f, err := scanFolder(s.pool.QueryRow(ctx,
		`SELECT `+folderSelectColumns+`
		 FROM library_folders
		 WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid`,
		orgID, libraryID, folderID,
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
func (s *Store) GetFolderPath(ctx context.Context, orgID, libraryID, folderID string) (string, error) {
	if folderID == "" {
		return "", nil
	}
	rows, err := s.pool.Query(ctx,
		`WITH RECURSIVE chain AS (
			SELECT id, parent_id, name, 0 AS depth
			FROM library_folders
			WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid
			UNION ALL
			SELECT f.id, f.parent_id, f.name, c.depth + 1
			FROM library_folders f
			JOIN chain c ON f.id = c.parent_id
			WHERE c.depth < 32
		)
		SELECT name FROM chain ORDER BY depth DESC`,
		orgID, libraryID, folderID,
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
func (s *Store) FindFolderByParentAndName(ctx context.Context, orgID, libraryID string, parentID *string, name string) (*LibraryFolder, error) {
	var row pgx.Row
	if parentID == nil || *parentID == "" {
		row = s.pool.QueryRow(ctx,
			`SELECT `+folderSelectColumns+`
			 FROM library_folders
			 WHERE org_id = $1::uuid AND library_id = $2::uuid AND parent_id IS NULL AND lower(name) = lower($3)`,
			orgID, libraryID, name,
		)
	} else {
		row = s.pool.QueryRow(ctx,
			`SELECT `+folderSelectColumns+`
			 FROM library_folders
			 WHERE org_id = $1::uuid AND library_id = $2::uuid AND parent_id = $3::uuid AND lower(name) = lower($4)`,
			orgID, libraryID, *parentID, name,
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

// CreateFolder inserts a new folder inside libraryID and emits a guild_libraries notify.
func (s *Store) CreateFolder(ctx context.Context, orgID, libraryID string, parentID *string, name, createdBy string) (*LibraryFolder, error) {
	id := crypto.UUIDv7()
	var out LibraryFolder
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if parentID != nil && *parentID != "" {
			var exists int
			if err := tx.QueryRow(ctx,
				`SELECT 1 FROM library_folders WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid`,
				orgID, libraryID, *parentID,
			).Scan(&exists); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return errNotFound("parent folder not found in library")
				}
				return err
			}
		}
		var nextOrder int
		if err := tx.QueryRow(ctx,
			`SELECT COALESCE(MAX(sort_order), 0) + 10 FROM library_folders
			 WHERE org_id = $1::uuid AND library_id = $2::uuid
			   AND (($3::uuid IS NULL AND parent_id IS NULL) OR parent_id = $3::uuid)`,
			orgID, libraryID, nullableUUID(parentID),
		).Scan(&nextOrder); err != nil {
			return err
		}
		f, err := scanFolder(tx.QueryRow(ctx,
			`INSERT INTO library_folders (id, org_id, library_id, parent_id, name, sort_order, created_by)
			 VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, $6, NULLIF($7, '')::uuid)
			 RETURNING `+folderSelectColumns,
			id, orgID, libraryID, nullableUUID(parentID), name, nextOrder, createdBy,
		))
		if err != nil {
			if isUniqueViolation(err) {
				return errConflict("folder_exists", "a folder with that name already exists here")
			}
			return err
		}
		out = f
		_, _ = tx.Exec(ctx, `UPDATE libraries SET updated_at = now() WHERE id = $1::uuid`, libraryID)
		return notifyLibrary(ctx, tx, LibraryNotifyEvent{
			OrgID:     orgID,
			LibraryID: libraryID,
			Action:    "folder_created",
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
	orgID, libraryID, folderID string,
	name *string,
	parentID *string,
	setParent bool,
) (*LibraryFolder, error) {
	var out LibraryFolder
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		cur, err := scanFolder(tx.QueryRow(ctx,
			`SELECT `+folderSelectColumns+`
			 FROM library_folders
			 WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid
			 FOR UPDATE`,
			orgID, libraryID, folderID,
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
				// Verify target parent exists in the same library and is not a descendant of folderID.
				var targetExists bool
				if err := tx.QueryRow(ctx,
					`SELECT EXISTS (
						SELECT 1 FROM library_folders
						WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid
					)`,
					orgID, libraryID, *newParent,
				).Scan(&targetExists); err != nil {
					return err
				}
				if !targetExists {
					return errNotFound("target parent folder not found")
				}
				var createsCycle bool
				if err := tx.QueryRow(ctx,
					`WITH RECURSIVE ancestors AS (
						SELECT id, parent_id FROM library_folders
						WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid
						UNION ALL
						SELECT f.id, f.parent_id FROM library_folders f
						JOIN ancestors a ON f.id = a.parent_id
					)
					SELECT EXISTS (SELECT 1 FROM ancestors WHERE id = $4::uuid)`,
					orgID, libraryID, *newParent, folderID,
				).Scan(&createsCycle); err != nil {
					return err
				}
				if createsCycle {
					return errBadRequest("cannot move a folder inside one of its own descendants")
				}
			}
		}

		f, err := scanFolder(tx.QueryRow(ctx,
			`UPDATE library_folders
			 SET name = $4, parent_id = $5::uuid, updated_at = now()
			 WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid
			 RETURNING `+folderSelectColumns,
			orgID, libraryID, folderID, newName, newParent,
		))
		if err != nil {
			if isUniqueViolation(err) {
				return errConflict("folder_exists", "a folder with that name already exists in the destination")
			}
			return err
		}
		out = f
		_, _ = tx.Exec(ctx, `UPDATE libraries SET updated_at = now() WHERE id = $1::uuid`, libraryID)
		return notifyLibrary(ctx, tx, LibraryNotifyEvent{
			OrgID:     orgID,
			LibraryID: libraryID,
			Action:    "folder_updated",
		})
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteFolder recursively removes a folder, its subfolders, and all contained documents,
// returning all S3 object keys to purge.
func (s *Store) DeleteFolder(ctx context.Context, orgID, libraryID, folderID string) ([]string, error) {
	var s3Keys []string
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var exists int
		if err := tx.QueryRow(ctx,
			`SELECT 1 FROM library_folders WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid FOR UPDATE`,
			orgID, libraryID, folderID,
		).Scan(&exists); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such folder")
			}
			return err
		}

		keys, err := collectVersionS3Keys(ctx, tx,
			`WITH RECURSIVE subtree AS (
				SELECT id FROM library_folders WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid
				UNION ALL
				SELECT f.id FROM library_folders f JOIN subtree s ON f.parent_id = s.id
			)
			SELECT v.original_s3_key, v.markdown_s3_key
			FROM library_document_versions v
			JOIN library_documents d ON d.id = v.document_id
			WHERE d.org_id = $1::uuid AND d.library_id = $2::uuid AND d.folder_id IN (SELECT id FROM subtree)`,
			orgID, libraryID, folderID,
		)
		if err != nil {
			return err
		}
		s3Keys = keys

		// Delete documents in the entire folder subtree explicitly (library_documents.folder_id is ON DELETE SET NULL).
		if _, err := tx.Exec(ctx,
			`WITH RECURSIVE subtree AS (
				SELECT id FROM library_folders WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid
				UNION ALL
				SELECT f.id FROM library_folders f JOIN subtree s ON f.parent_id = s.id
			)
			UPDATE library_documents SET current_version_id = NULL
			WHERE org_id = $1::uuid AND library_id = $2::uuid AND folder_id IN (SELECT id FROM subtree)`,
			orgID, libraryID, folderID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`WITH RECURSIVE subtree AS (
				SELECT id FROM library_folders WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid
				UNION ALL
				SELECT f.id FROM library_folders f JOIN subtree s ON f.parent_id = s.id
			)
			DELETE FROM library_documents
			WHERE org_id = $1::uuid AND library_id = $2::uuid AND folder_id IN (SELECT id FROM subtree)`,
			orgID, libraryID, folderID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM library_folders WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid`,
			orgID, libraryID, folderID,
		); err != nil {
			return err
		}
		_, _ = tx.Exec(ctx, `UPDATE libraries SET updated_at = now() WHERE id = $1::uuid`, libraryID)
		return notifyLibrary(ctx, tx, LibraryNotifyEvent{
			OrgID:     orgID,
			LibraryID: libraryID,
			Action:    "folder_deleted",
		})
	})
	if err != nil {
		return nil, err
	}
	return s3Keys, nil
}

// --- Document & Version CRUD ---

const docSelectColumns = `
	d.id::text, d.org_id::text, d.library_id::text, d.folder_id::text,
	d.title, d.filename, d.content_type, d.file_ext, d.is_markdown,
	d.current_version_id::text, d.current_version_num,
	d.size_bytes, d.sha256, d.status, d.status_message,
	d.chunk_count, d.page_count, d.embedding_model, d.embedding_dims, d.sort_order,
	COALESCE(d.created_by::text, '') AS created_by,
	COALESCE((SELECT COALESCE(NULLIF(u.display_name, ''), u.email) FROM users u WHERE u.id = d.created_by), '') AS created_by_name,
	COALESCE(d.updated_by::text, '') AS updated_by,
	COALESCE((SELECT COALESCE(NULLIF(u.display_name, ''), u.email) FROM users u WHERE u.id = d.updated_by), '') AS updated_by_name,
	to_char(d.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS created_at,
	to_char(d.updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS updated_at`

func scanDocument(row pgx.Row) (LibraryDocument, error) {
	var d LibraryDocument
	var status string
	err := row.Scan(
		&d.ID, &d.OrgID, &d.LibraryID, &d.FolderID,
		&d.Title, &d.Filename, &d.ContentType, &d.FileExt, &d.IsMarkdown,
		&d.CurrentVersionID, &d.CurrentVersionNum,
		&d.SizeBytes, &d.SHA256, &status, &d.StatusMessage,
		&d.ChunkCount, &d.PageCount, &d.EmbeddingModel, &d.EmbeddingDims, &d.SortOrder,
		&d.CreatedBy, &d.CreatedByName, &d.UpdatedBy, &d.UpdatedByName, &d.CreatedAt, &d.UpdatedAt,
	)
	if err != nil {
		return LibraryDocument{}, err
	}
	d.Status = DocumentStatus(status)
	return d, nil
}

const versionSelectColumns = `
	id::text, org_id::text, library_id::text, document_id::text, version_num,
	filename, content_type, size_bytes, sha256,
	original_s3_key, markdown_s3_key, note,
	COALESCE(created_by::text, '') AS created_by,
	COALESCE((SELECT COALESCE(NULLIF(u.display_name, ''), u.email) FROM users u WHERE u.id = created_by), '') AS created_by_name,
	to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS created_at`

func scanVersion(row pgx.Row) (LibraryDocumentVersion, error) {
	var v LibraryDocumentVersion
	err := row.Scan(
		&v.ID, &v.OrgID, &v.LibraryID, &v.DocumentID, &v.VersionNum,
		&v.Filename, &v.ContentType, &v.SizeBytes, &v.SHA256,
		&v.OriginalS3Key, &v.MarkdownS3Key, &v.Note, &v.CreatedBy, &v.CreatedByName, &v.CreatedAt,
	)
	return v, err
}

// ListDocuments lists documents in libraryID. When allFolders is true, all documents are returned;
// otherwise documents matching folderID (or root when folderID is nil) are returned.
func (s *Store) ListDocuments(ctx context.Context, orgID, libraryID string, folderID *string, allFolders bool) ([]LibraryDocument, error) {
	var (
		rows pgx.Rows
		err  error
	)
	switch {
	case allFolders:
		rows, err = s.pool.Query(ctx,
			`SELECT `+docSelectColumns+`
			 FROM library_documents d
			 WHERE d.org_id = $1::uuid AND d.library_id = $2::uuid
			 ORDER BY d.sort_order ASC, d.created_at ASC, d.id ASC`,
			orgID, libraryID,
		)
	case folderID == nil || *folderID == "":
		rows, err = s.pool.Query(ctx,
			`SELECT `+docSelectColumns+`
			 FROM library_documents d
			 WHERE d.org_id = $1::uuid AND d.library_id = $2::uuid AND d.folder_id IS NULL
			 ORDER BY d.sort_order ASC, d.created_at ASC, d.id ASC`,
			orgID, libraryID,
		)
	default:
		rows, err = s.pool.Query(ctx,
			`SELECT `+docSelectColumns+`
			 FROM library_documents d
			 WHERE d.org_id = $1::uuid AND d.library_id = $2::uuid AND d.folder_id = $3::uuid
			 ORDER BY d.sort_order ASC, d.created_at ASC, d.id ASC`,
			orgID, libraryID, *folderID,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]LibraryDocument, 0)
	for rows.Next() {
		d, err := scanDocument(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// GetDocument loads one document scoped to (orgID, libraryID).
func (s *Store) GetDocument(ctx context.Context, orgID, libraryID, docID string) (*LibraryDocument, error) {
	d, err := scanDocument(s.pool.QueryRow(ctx,
		`SELECT `+docSelectColumns+`
		 FROM library_documents d
		 WHERE d.org_id = $1::uuid AND d.library_id = $2::uuid AND d.id = $3::uuid`,
		orgID, libraryID, docID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such document")
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// GetDocumentByID loads a document by ID only if its parent Library is visible to (userID, isAdmin).
// Returns both the document and its parent LibrarySummary.
func (s *Store) GetDocumentByID(ctx context.Context, orgID, docID, userID string, isAdmin bool) (*LibraryDocument, *LibrarySummary, error) {
	var libraryID string
	err := s.pool.QueryRow(ctx,
		`SELECT d.library_id::text
		 FROM library_documents d
		 JOIN libraries l ON l.id = d.library_id
		 WHERE d.org_id = $1::uuid AND d.id = $4::uuid AND `+canViewSQL,
		orgID, isAdmin, userID, docID,
	).Scan(&libraryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, errNotFound("no such document")
	}
	if err != nil {
		return nil, nil, err
	}
	lib, err := s.GetVisible(ctx, orgID, libraryID, userID, isAdmin)
	if err != nil {
		return nil, nil, err
	}
	doc, err := s.GetDocument(ctx, orgID, libraryID, docID)
	if err != nil {
		return nil, nil, err
	}
	return doc, lib, nil
}

// GetDocumentByIDUnchecked loads a document by ID alone (used only after preview token verification).
func (s *Store) GetDocumentByIDUnchecked(ctx context.Context, docID string) (*LibraryDocument, error) {
	d, err := scanDocument(s.pool.QueryRow(ctx,
		`SELECT `+docSelectColumns+` FROM library_documents d WHERE d.id = $1::uuid`,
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

// FindDocumentByFolderAndFilename returns an existing document matching (libraryID, folderID, lower(filename)), or nil.
func (s *Store) FindDocumentByFolderAndFilename(
	ctx context.Context,
	orgID, libraryID string,
	folderID *string,
	filename string,
) (*LibraryDocument, error) {
	var row pgx.Row
	if folderID == nil || *folderID == "" {
		row = s.pool.QueryRow(ctx,
			`SELECT `+docSelectColumns+`
			 FROM library_documents d
			 WHERE d.org_id = $1::uuid AND d.library_id = $2::uuid AND d.folder_id IS NULL AND lower(d.filename) = lower($3)
			 LIMIT 1`,
			orgID, libraryID, filename,
		)
	} else {
		row = s.pool.QueryRow(ctx,
			`SELECT `+docSelectColumns+`
			 FROM library_documents d
			 WHERE d.org_id = $1::uuid AND d.library_id = $2::uuid AND d.folder_id = $3::uuid AND lower(d.filename) = lower($4)
			 LIMIT 1`,
			orgID, libraryID, *folderID, filename,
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
	DocumentID    string // If non-empty and exists, appends next version_num; otherwise creates new document with this ID (or new UUIDv7).
	VersionID     string // Optional pre-generated UUIDv7 for the version row.
	OrgID         string
	LibraryID     string
	FolderID      *string
	Title         string
	Filename      string
	ContentType   string
	FileExt       string
	IsMarkdown    bool
	SizeBytes     int64
	SHA256        string
	OriginalS3Key string
	MarkdownS3Key string
	Note          string
	UserID        string
	InitialStatus DocumentStatus
}

// NextDocumentVersionNum returns the next version number for docID (or 1 if creating a new document).
func (s *Store) NextDocumentVersionNum(ctx context.Context, orgID, libraryID, docID string) (int, error) {
	if docID == "" {
		return 1, nil
	}
	var cur int
	err := s.pool.QueryRow(ctx,
		`SELECT current_version_num FROM library_documents WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid`,
		orgID, libraryID, docID,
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
func (s *Store) CreateDocumentVersion(ctx context.Context, in CreateDocumentVersionInput) (*LibraryDocument, *LibraryDocumentVersion, error) {
	status := in.InitialStatus
	if status == "" {
		status = StatusPending
	}
	verID := in.VersionID
	if verID == "" {
		verID = crypto.UUIDv7()
	}

	var doc LibraryDocument
	var ver LibraryDocumentVersion

	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		creating := true
		docID := in.DocumentID
		nextVersion := 1

		if docID != "" {
			var curVer int
			err := tx.QueryRow(ctx,
				`SELECT current_version_num FROM library_documents
				 WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid
				 FOR UPDATE`,
				in.OrgID, in.LibraryID, docID,
			).Scan(&curVer)
			if err == nil {
				creating = false
				nextVersion = curVer + 1
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		} else {
			docID = crypto.UUIDv7()
		}

		if creating {
			var nextOrder int
			if err := tx.QueryRow(ctx,
				`SELECT COALESCE(MAX(sort_order), 0) + 10 FROM library_documents
				 WHERE org_id = $1::uuid AND library_id = $2::uuid
				   AND (($3::uuid IS NULL AND folder_id IS NULL) OR folder_id = $3::uuid)`,
				in.OrgID, in.LibraryID, nullableUUID(in.FolderID),
			).Scan(&nextOrder); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO library_documents (
					id, org_id, library_id, folder_id, title, filename, content_type, file_ext,
					is_markdown, current_version_id, current_version_num, size_bytes, sha256,
					status, status_message, sort_order, created_by, updated_by
				) VALUES (
					$1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, $6, $7, $8,
					$9, NULL, 1, $10, $11,
					$12, '', $13, NULLIF($14, '')::uuid, NULLIF($14, '')::uuid
				)`,
				docID, in.OrgID, in.LibraryID, nullableUUID(in.FolderID), in.Title, in.Filename, in.ContentType, in.FileExt,
				in.IsMarkdown, in.SizeBytes, in.SHA256, string(status), nextOrder, in.UserID,
			); err != nil {
				return err
			}
		}

		v, err := scanVersion(tx.QueryRow(ctx,
			`INSERT INTO library_document_versions (
				id, org_id, library_id, document_id, version_num,
				filename, content_type, size_bytes, sha256,
				original_s3_key, markdown_s3_key, note, created_by
			) VALUES (
				$1::uuid, $2::uuid, $3::uuid, $4::uuid, $5,
				$6, $7, $8, $9,
				$10, $11, $12, NULLIF($13, '')::uuid
			) RETURNING `+versionSelectColumns,
			verID, in.OrgID, in.LibraryID, docID, nextVersion,
			in.Filename, in.ContentType, in.SizeBytes, in.SHA256,
			in.OriginalS3Key, in.MarkdownS3Key, in.Note, in.UserID,
		))
		if err != nil {
			return err
		}
		ver = v

		d, err := scanDocument(tx.QueryRow(ctx,
			`UPDATE library_documents d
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
			 WHERE d.org_id = $1::uuid AND d.library_id = $2::uuid AND d.id = $3::uuid
			 RETURNING `+docSelectColumns,
			in.OrgID, in.LibraryID, docID,
			in.Filename, in.ContentType, in.FileExt, in.IsMarkdown,
			verID, nextVersion, in.SizeBytes, in.SHA256, string(status), in.UserID,
		))
		if err != nil {
			return err
		}
		doc = d

		_, _ = tx.Exec(ctx, `UPDATE libraries SET updated_at = now() WHERE id = $1::uuid`, in.LibraryID)
		action := "document_version_created"
		if creating {
			action = "document_created"
		}
		return notifyLibrary(ctx, tx, LibraryNotifyEvent{
			OrgID:      in.OrgID,
			LibraryID:  in.LibraryID,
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
// for 10-minute autosave coalescing, preserving version_num and emitting a guild_libraries notify.
func (s *Store) CoalesceLatestMarkdownVersion(
	ctx context.Context,
	orgID, libraryID, docID, versionID, title, filename, contentType string,
	sizeBytes int64,
	sha256, updatedBy string,
) (*LibraryDocument, *LibraryDocumentVersion, error) {
	var doc LibraryDocument
	var ver LibraryDocumentVersion

	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		v, err := scanVersion(tx.QueryRow(ctx,
			`UPDATE library_document_versions
			 SET filename = $5,
			     content_type = $6,
			     size_bytes = $7,
			     sha256 = $8
			 WHERE org_id = $1::uuid AND library_id = $2::uuid AND document_id = $3::uuid AND id = $4::uuid
			 RETURNING `+versionSelectColumns,
			orgID, libraryID, docID, versionID, filename, contentType, sizeBytes, sha256,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such document version")
		}
		if err != nil {
			return err
		}
		ver = v

		d, err := scanDocument(tx.QueryRow(ctx,
			`UPDATE library_documents d
			 SET title = $4,
			     filename = $5,
			     content_type = $6,
			     size_bytes = $7,
			     sha256 = $8,
			     status = 'embedding',
			     status_message = '',
			     updated_by = NULLIF($9, '')::uuid,
			     updated_at = now()
			 WHERE d.org_id = $1::uuid AND d.library_id = $2::uuid AND d.id = $3::uuid
			 RETURNING `+docSelectColumns,
			orgID, libraryID, docID, title, filename, contentType, sizeBytes, sha256, updatedBy,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such document")
		}
		if err != nil {
			return err
		}
		doc = d

		_, _ = tx.Exec(ctx, `UPDATE libraries SET updated_at = now() WHERE id = $1::uuid`, libraryID)
		return notifyLibrary(ctx, tx, LibraryNotifyEvent{
			OrgID:      orgID,
			LibraryID:  libraryID,
			DocumentID: doc.ID,
			Action:     "document_updated",
			Status:     string(doc.Status),
		})
	})
	if err != nil {
		return nil, nil, err
	}
	return &doc, &ver, nil
}

// --- Inline Image Assets ---

const assetSelectColumns = `
	id::text, org_id::text, library_id::text, document_id::text,
	filename, content_type, size_bytes, sha256, s3_key,
	to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS created_at`

func scanAsset(row pgx.Row) (LibraryAsset, error) {
	var a LibraryAsset
	err := row.Scan(
		&a.ID, &a.OrgID, &a.LibraryID, &a.DocumentID,
		&a.Filename, &a.ContentType, &a.SizeBytes, &a.SHA256, &a.S3Key, &a.CreatedAt,
	)
	if err != nil {
		return LibraryAsset{}, err
	}
	a.URL = fmt.Sprintf("/api/v1/libraries/%s/assets/%s", a.LibraryID, a.ID)
	return a, nil
}

// CreateAsset inserts a new inline image asset record in library_assets.
func (s *Store) CreateAsset(
	ctx context.Context,
	assetID, orgID, libraryID string,
	docID *string,
	filename, contentType string,
	sizeBytes int64,
	sha256, s3Key, createdBy string,
) (*LibraryAsset, error) {
	if assetID == "" {
		assetID = crypto.UUIDv7()
	}
	a, err := scanAsset(s.pool.QueryRow(ctx,
		`INSERT INTO library_assets (
			id, org_id, library_id, document_id, filename, content_type,
			size_bytes, sha256, s3_key, created_by
		) VALUES (
			$1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, $6,
			$7, $8, $9, NULLIF($10, '')::uuid
		) RETURNING `+assetSelectColumns,
		assetID, orgID, libraryID, nullableUUID(docID), filename, contentType,
		sizeBytes, sha256, s3Key, createdBy,
	))
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// GetAsset loads one asset scoped to (orgID, libraryID).
func (s *Store) GetAsset(ctx context.Context, orgID, libraryID, assetID string) (*LibraryAsset, error) {
	a, err := scanAsset(s.pool.QueryRow(ctx,
		`SELECT `+assetSelectColumns+`
		 FROM library_assets
		 WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid`,
		orgID, libraryID, assetID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such asset")
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// ListLibraryAssetKeys returns all S3 object keys belonging to assets inside libraryID.
func (s *Store) ListLibraryAssetKeys(ctx context.Context, orgID, libraryID string) ([]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT s3_key FROM library_assets WHERE org_id = $1::uuid AND library_id = $2::uuid`,
		orgID, libraryID,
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

// ReplaceDocumentLinks atomically replaces outbound guild-doc:// links from sourceDocID,
// keeping only target documents that exist in the same organization and library.
func (s *Store) ReplaceDocumentLinks(ctx context.Context, orgID, libraryID, sourceDocID string, targetDocIDs []string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`DELETE FROM library_doc_links
			 WHERE org_id = $1::uuid AND library_id = $2::uuid AND source_doc_id = $3::uuid`,
			orgID, libraryID, sourceDocID,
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
		_, err := tx.Exec(ctx,
			`INSERT INTO library_doc_links (org_id, library_id, source_doc_id, target_doc_id)
			 SELECT $1::uuid, $2::uuid, $3::uuid, d.id
			 FROM library_documents d
			 WHERE d.org_id = $1::uuid
			   AND d.library_id = $2::uuid
			   AND d.id = ANY($4::uuid[])
			   AND d.id <> $3::uuid
			 ON CONFLICT (source_doc_id, target_doc_id) DO NOTHING`,
			orgID, libraryID, sourceDocID, validTargets,
		)
		return err
	})
}

// ListBacklinks returns all documents in the same Library that link to targetDocID via guild-doc://.
func (s *Store) ListBacklinks(ctx context.Context, orgID, libraryID, targetDocID string) ([]DocumentBacklink, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT d.id::text, d.title, d.filename, d.folder_id::text,
		        to_char(d.updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS updated_at
		 FROM library_doc_links l
		 JOIN library_documents d ON d.id = l.source_doc_id
		 WHERE l.org_id = $1::uuid AND l.library_id = $2::uuid AND l.target_doc_id = $3::uuid
		 ORDER BY d.updated_at DESC, d.id`,
		orgID, libraryID, targetDocID,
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

// UpdateDocumentMeta renames a document and/or moves it to another folder in the same library.
func (s *Store) UpdateDocumentMeta(
	ctx context.Context,
	orgID, libraryID, docID, updatedBy string,
	title *string,
	folderID *string,
	setFolder bool,
) (*LibraryDocument, error) {
	var out LibraryDocument
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		cur, err := scanDocument(tx.QueryRow(ctx,
			`SELECT `+docSelectColumns+`
			 FROM library_documents d
			 WHERE d.org_id = $1::uuid AND d.library_id = $2::uuid AND d.id = $3::uuid
			 FOR UPDATE`,
			orgID, libraryID, docID,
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
					`SELECT 1 FROM library_folders WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid`,
					orgID, libraryID, *newFolder,
				).Scan(&exists); err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						return errNotFound("destination folder not found")
					}
					return err
				}
			}
		}

		d, err := scanDocument(tx.QueryRow(ctx,
			`UPDATE library_documents d
			 SET title = $4, folder_id = $5::uuid, updated_by = NULLIF($6, '')::uuid, updated_at = now()
			 WHERE d.org_id = $1::uuid AND d.library_id = $2::uuid AND d.id = $3::uuid
			 RETURNING `+docSelectColumns,
			orgID, libraryID, docID, newTitle, newFolder, updatedBy,
		))
		if err != nil {
			return err
		}
		out = d
		_, _ = tx.Exec(ctx, `UPDATE libraries SET updated_at = now() WHERE id = $1::uuid`, libraryID)
		return notifyLibrary(ctx, tx, LibraryNotifyEvent{
			OrgID:      orgID,
			LibraryID:  libraryID,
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
func (s *Store) GetDocumentDraft(ctx context.Context, orgID, libraryID, docID, userID string) (*DocumentDraft, error) {
	if !crypto.IsUUID(userID) {
		return nil, nil
	}
	var d DocumentDraft
	err := s.pool.QueryRow(ctx,
		`SELECT document_id::text, user_id::text, title, content, base_version_num,
		        to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS updated_at
		 FROM library_document_drafts
		 WHERE org_id = $1::uuid AND library_id = $2::uuid AND document_id = $3::uuid AND user_id = $4::uuid`,
		orgID, libraryID, docID, userID,
	).Scan(&d.DocumentID, &d.UserID, &d.Title, &d.Content, &d.BaseVersionNum, &d.UpdatedAt)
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
	orgID, libraryID, docID, userID, title, content string,
	baseVersionNum int,
) (*DocumentDraft, error) {
	if baseVersionNum < 1 {
		baseVersionNum = 1
	}
	var d DocumentDraft
	err := s.pool.QueryRow(ctx,
		`INSERT INTO library_document_drafts (
			org_id, library_id, document_id, user_id, title, content, base_version_num, updated_at
		) VALUES (
			$1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, $6, $7, now()
		)
		ON CONFLICT (document_id, user_id) DO UPDATE SET
			title = EXCLUDED.title,
			content = EXCLUDED.content,
			base_version_num = EXCLUDED.base_version_num,
			updated_at = now()
		RETURNING document_id::text, user_id::text, title, content, base_version_num,
		          to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS updated_at`,
		orgID, libraryID, docID, userID, title, content, baseVersionNum,
	).Scan(&d.DocumentID, &d.UserID, &d.Title, &d.Content, &d.BaseVersionNum, &d.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// DeleteDocumentDraft removes userID's unpublished draft for docID if one exists.
func (s *Store) DeleteDocumentDraft(ctx context.Context, orgID, libraryID, docID, userID string) error {
	if !crypto.IsUUID(userID) {
		return nil
	}
	_, err := s.pool.Exec(ctx,
		`DELETE FROM library_document_drafts
		 WHERE org_id = $1::uuid AND library_id = $2::uuid AND document_id = $3::uuid AND user_id = $4::uuid`,
		orgID, libraryID, docID, userID,
	)
	return err
}

// ReorderTreeItem atomically moves a folder or document to targetParentID (nil = library root)
// and updates sort_order across orderedIDs in that target parent.
func (s *Store) ReorderTreeItem(
	ctx context.Context,
	orgID, libraryID, userID, kind, itemID string,
	targetParentID *string,
	orderedIDs []string,
) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var targetPtr *string
		if targetParentID != nil && strings.TrimSpace(*targetParentID) != "" {
			tid := strings.TrimSpace(*targetParentID)
			var exists int
			if err := tx.QueryRow(ctx,
				`SELECT 1 FROM library_folders WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid`,
				orgID, libraryID, tid,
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
				`SELECT 1 FROM library_folders WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid FOR UPDATE`,
				orgID, libraryID, itemID,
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
						SELECT id, parent_id FROM library_folders WHERE id = $1::uuid AND library_id = $2::uuid
						UNION ALL
						SELECT f.id, f.parent_id FROM library_folders f
						JOIN ancestors a ON f.id = a.parent_id
						WHERE f.library_id = $2::uuid
					)
					SELECT EXISTS(SELECT 1 FROM ancestors WHERE id = $3::uuid)`,
					*targetPtr, libraryID, itemID,
				).Scan(&isCycle); err != nil {
					return err
				}
				if isCycle {
					return errBadRequest("cannot move a folder into its own descendant")
				}
			}
			if _, err := tx.Exec(ctx,
				`UPDATE library_folders
				 SET parent_id = $4::uuid, updated_at = now()
				 WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid`,
				orgID, libraryID, itemID, nullableUUID(targetPtr),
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
					`UPDATE library_folders
					 SET sort_order = $4
					 WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid
					   AND (($5::uuid IS NULL AND parent_id IS NULL) OR parent_id = $5::uuid)`,
					orgID, libraryID, sid, (i+1)*10, nullableUUID(targetPtr),
				); err != nil {
					return err
				}
			}

		case "document":
			var exists int
			if err := tx.QueryRow(ctx,
				`SELECT 1 FROM library_documents WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid FOR UPDATE`,
				orgID, libraryID, itemID,
			).Scan(&exists); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return errNotFound("no such document")
				}
				return err
			}
			if _, err := tx.Exec(ctx,
				`UPDATE library_documents
				 SET folder_id = $4::uuid, updated_by = COALESCE(NULLIF($5, '')::uuid, updated_by)
				 WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid`,
				orgID, libraryID, itemID, nullableUUID(targetPtr), userID,
			); err != nil {
				return err
			}
			for i, sid := range orderedIDs {
				if !crypto.IsUUID(sid) {
					continue
				}
				if _, err := tx.Exec(ctx,
					`UPDATE library_documents
					 SET sort_order = $4
					 WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid
					   AND (($5::uuid IS NULL AND folder_id IS NULL) OR folder_id = $5::uuid)`,
					orgID, libraryID, sid, (i+1)*10, nullableUUID(targetPtr),
				); err != nil {
					return err
				}
			}

		default:
			return errBadRequest("kind must be 'folder' or 'document'")
		}

		_, _ = tx.Exec(ctx, `UPDATE libraries SET updated_at = now() WHERE id = $1::uuid`, libraryID)
		return notifyLibrary(ctx, tx, LibraryNotifyEvent{
			OrgID:     orgID,
			LibraryID: libraryID,
			Action:    "tree_reordered",
		})
	})
}

// SetDocumentStatus updates a document's ingestion status (and optionally page_count and version markdown_s3_key).
func (s *Store) SetDocumentStatus(
	ctx context.Context,
	orgID, libraryID, docID string,
	status DocumentStatus,
	statusMessage string,
	pageCount *int,
	markdownS3Key *string,
	versionID string,
) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if markdownS3Key != nil && versionID != "" {
			if _, err := tx.Exec(ctx,
				`UPDATE library_document_versions
				 SET markdown_s3_key = $3
				 WHERE org_id = $1::uuid AND id = $2::uuid`,
				orgID, versionID, *markdownS3Key,
			); err != nil {
				return err
			}
		}
		if pageCount != nil {
			if _, err := tx.Exec(ctx,
				`UPDATE library_documents
				 SET status = $4, status_message = $5, page_count = $6, updated_at = now()
				 WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid`,
				orgID, libraryID, docID, string(status), statusMessage, *pageCount,
			); err != nil {
				return err
			}
		} else {
			if _, err := tx.Exec(ctx,
				`UPDATE library_documents
				 SET status = $4, status_message = $5, updated_at = now()
				 WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid`,
				orgID, libraryID, docID, string(status), statusMessage,
			); err != nil {
				return err
			}
		}
		return notifyLibrary(ctx, tx, LibraryNotifyEvent{
			OrgID:      orgID,
			LibraryID:  libraryID,
			DocumentID: docID,
			Action:     "document_status",
			Status:     string(status),
		})
	})
}

// ReplaceDocumentChunks replaces all indexed chunks for docID with the provided drafts,
// populating search_tsv via guild_fts_tsv(...) and embedding vector when pgvector is available.
func (s *Store) ReplaceDocumentChunks(
	ctx context.Context,
	orgID, libraryID, docID, versionID string,
	chunks []ChunkDraft,
	pageCount int,
	embeddingModel string,
	embeddingDims int,
) error {
	hasVec := s.HasVectorExtension(ctx)

	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`DELETE FROM library_chunks WHERE org_id = $1::uuid AND document_id = $2::uuid`,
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
					`INSERT INTO library_chunks (
						id, org_id, library_id, document_id, version_id,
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
					chunkID, orgID, libraryID, docID, versionID,
					i, c.ParentIndex, c.ParentContent, c.ContextPrefix, bboxesJSON,
					c.HeadingPath, pageNum, c.CharStart, c.CharEnd, c.TokenCount,
					c.Content, ftsContext, chunkModel, chunkDims, vecLit,
				); err != nil {
					return err
				}
			} else {
				if _, err := tx.Exec(ctx,
					`INSERT INTO library_chunks (
						id, org_id, library_id, document_id, version_id,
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
					chunkID, orgID, libraryID, docID, versionID,
					i, c.ParentIndex, c.ParentContent, c.ContextPrefix, bboxesJSON,
					c.HeadingPath, pageNum, c.CharStart, c.CharEnd, c.TokenCount,
					c.Content, ftsContext, chunkModel, chunkDims,
				); err != nil {
					return err
				}
			}
		}

		if _, err := tx.Exec(ctx,
			`UPDATE library_documents
			 SET status = 'ready',
			     status_message = '',
			     chunk_count = $4,
			     page_count = $5,
			     embedding_model = $6,
			     embedding_dims = $7,
			     updated_at = now()
			 WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid`,
			orgID, libraryID, docID, len(chunks), pageCount, embeddingModel, embeddingDims,
		); err != nil {
			return err
		}

		_, _ = tx.Exec(ctx, `UPDATE libraries SET updated_at = now() WHERE id = $1::uuid`, libraryID)
		return notifyLibrary(ctx, tx, LibraryNotifyEvent{
			OrgID:      orgID,
			LibraryID:  libraryID,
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
func (s *Store) ListVersions(ctx context.Context, orgID, libraryID, docID string) ([]LibraryDocumentVersion, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+versionSelectColumns+`
		 FROM library_document_versions
		 WHERE org_id = $1::uuid AND library_id = $2::uuid AND document_id = $3::uuid
		 ORDER BY version_num DESC`,
		orgID, libraryID, docID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]LibraryDocumentVersion, 0)
	for rows.Next() {
		v, err := scanVersion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// GetVersion loads one version by versionID scoped to (orgID, libraryID, docID).
func (s *Store) GetVersion(ctx context.Context, orgID, libraryID, docID, versionID string) (*LibraryDocumentVersion, error) {
	v, err := scanVersion(s.pool.QueryRow(ctx,
		`SELECT `+versionSelectColumns+`
		 FROM library_document_versions
		 WHERE org_id = $1::uuid AND library_id = $2::uuid AND document_id = $3::uuid AND id = $4::uuid`,
		orgID, libraryID, docID, versionID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such document version")
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// GetVersionByNum loads one version by version_num scoped to (orgID, libraryID, docID).
func (s *Store) GetVersionByNum(ctx context.Context, orgID, libraryID, docID string, versionNum int) (*LibraryDocumentVersion, error) {
	v, err := scanVersion(s.pool.QueryRow(ctx,
		`SELECT `+versionSelectColumns+`
		 FROM library_document_versions
		 WHERE org_id = $1::uuid AND library_id = $2::uuid AND document_id = $3::uuid AND version_num = $4`,
		orgID, libraryID, docID, versionNum,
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
	c.id::text, c.org_id::text, c.library_id::text, c.document_id::text, c.version_id::text,
	c.chunk_index, c.parent_index, c.parent_content, c.context_prefix, COALESCE(c.bboxes::text, '[]'),
	c.heading_path, c.page_number, c.char_start, c.char_end, c.token_count,
	c.content, c.embedding_model, c.embedding_dims,
	to_char(c.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS created_at`

func scanChunkRows(rows pgx.Rows) ([]LibraryChunk, error) {
	out := make([]LibraryChunk, 0)
	for rows.Next() {
		var c LibraryChunk
		var pageNum int
		var bboxesRaw string
		if err := rows.Scan(
			&c.ID, &c.OrgID, &c.LibraryID, &c.DocumentID, &c.VersionID,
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
func (s *Store) ListChunks(ctx context.Context, orgID, docID string, startChunk, endChunk, limit int) ([]LibraryChunk, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	var (
		rows pgx.Rows
		err  error
	)
	if endChunk >= startChunk && endChunk > 0 {
		rows, err = s.pool.Query(ctx,
			`SELECT `+chunkSelectColumns+`
			 FROM library_chunks c
			 JOIN library_documents d ON d.id = c.document_id AND d.current_version_id = c.version_id
			 WHERE c.org_id = $1::uuid AND c.document_id = $2::uuid
			   AND c.chunk_index >= $3 AND c.chunk_index <= $4
			 ORDER BY c.chunk_index ASC
			 LIMIT $5`,
			orgID, docID, max(0, startChunk), endChunk, limit,
		)
	} else {
		rows, err = s.pool.Query(ctx,
			`SELECT `+chunkSelectColumns+`
			 FROM library_chunks c
			 JOIN library_documents d ON d.id = c.document_id AND d.current_version_id = c.version_id
			 WHERE c.org_id = $1::uuid AND c.document_id = $2::uuid
			   AND c.chunk_index >= $3
			 ORDER BY c.chunk_index ASC
			 LIMIT $4`,
			orgID, docID, max(0, startChunk), limit,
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
		 FROM library_chunks c
		 JOIN library_documents d ON d.id = c.document_id AND d.current_version_id = c.version_id
		 WHERE c.org_id = $1::uuid AND c.document_id = $2::uuid`,
		orgID, docID,
	).Scan(&total); err != nil {
		return nil, err
	}

	rows, err := s.pool.Query(ctx,
		`SELECT `+chunkSelectColumns+`
		 FROM library_chunks c
		 JOIN library_documents d ON d.id = c.document_id AND d.current_version_id = c.version_id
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

// DeleteDocument removes a document, its versions, and its chunks, returning all S3 keys to purge.
func (s *Store) DeleteDocument(ctx context.Context, orgID, libraryID, docID string) ([]string, error) {
	var s3Keys []string
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var exists int
		if err := tx.QueryRow(ctx,
			`SELECT 1 FROM library_documents WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid FOR UPDATE`,
			orgID, libraryID, docID,
		).Scan(&exists); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such document")
			}
			return err
		}

		keys, err := collectVersionS3Keys(ctx, tx,
			`SELECT original_s3_key, markdown_s3_key FROM library_document_versions WHERE org_id = $1::uuid AND document_id = $2::uuid`,
			orgID, docID,
		)
		if err != nil {
			return err
		}
		s3Keys = keys

		if _, err := tx.Exec(ctx,
			`UPDATE library_documents SET current_version_id = NULL WHERE org_id = $1::uuid AND id = $2::uuid`,
			orgID, docID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM library_documents WHERE org_id = $1::uuid AND library_id = $2::uuid AND id = $3::uuid`,
			orgID, libraryID, docID,
		); err != nil {
			return err
		}
		_, _ = tx.Exec(ctx, `UPDATE libraries SET updated_at = now() WHERE id = $1::uuid`, libraryID)
		return notifyLibrary(ctx, tx, LibraryNotifyEvent{
			OrgID:      orgID,
			LibraryID:  libraryID,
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

// GetOrgSettings loads org_library_settings for orgID, returning default settings when no row exists.
func (s *Store) GetOrgSettings(ctx context.Context, orgID string) (*OrgLibrarySettings, error) {
	var st OrgLibrarySettings
	var reindexStatus string
	err := s.pool.QueryRow(ctx,
		`SELECT org_id::text, embedding_model_route, embedding_dimensions, vision_model_route,
		        rerank_model_route, context_model_route, min_relevance_score, ocr_mode, caption_embedded_images,
		        max_file_size_bytes, storage_quota_bytes, creation_policy,
		        reindex_status, reindex_total, reindex_completed, reindex_error,
		        to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS updated_at
		 FROM org_library_settings
		 WHERE org_id = $1::uuid`,
		orgID,
	).Scan(
		&st.OrgID, &st.EmbeddingModelRoute, &st.EmbeddingDimensions, &st.VisionModelRoute,
		&st.RerankModelRoute, &st.ContextModelRoute, &st.MinRelevanceScore, &st.OCRMode, &st.CaptionEmbeddedImages,
		&st.MaxFileSizeBytes, &st.StorageQuotaBytes, &st.CreationPolicy,
		&reindexStatus, &st.ReindexTotal, &st.ReindexCompleted, &st.ReindexError, &st.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return &OrgLibrarySettings{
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

// UpsertOrgSettings creates or updates org_library_settings for orgID.
func (s *Store) UpsertOrgSettings(ctx context.Context, orgID string, in UpdateOrgSettingsInput) (*OrgLibrarySettings, error) {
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

	var out OrgLibrarySettings
	var reindexStatus string
	err = s.pool.QueryRow(ctx,
		`INSERT INTO org_library_settings (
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
	_ = notifyLibrary(ctx, s.pool, LibraryNotifyEvent{
		OrgID:  orgID,
		Action: "settings_updated",
		Status: string(out.ReindexStatus),
	})
	return &out, nil
}

// UpdateReindexProgress updates org_library_settings reindex status and progress counters.
func (s *Store) UpdateReindexProgress(ctx context.Context, orgID string, status ReindexStatus, total, completed int, errMsg string) error {
	if status != ReindexIdle && status != ReindexRunning && status != ReindexFailed {
		status = ReindexIdle
	}
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`INSERT INTO org_library_settings (org_id, reindex_status, reindex_total, reindex_completed, reindex_error, updated_at)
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
		return notifyLibrary(ctx, tx, LibraryNotifyEvent{
			OrgID:  orgID,
			Action: "reindex_progress",
			Status: string(status),
		})
	})
}

// ListOrgDocumentsForReindex returns IngestJobs for every current document version matching the scope.
func (s *Store) ListOrgDocumentsForReindex(ctx context.Context, orgID, libraryID, docID, userID string) ([]IngestJob, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT d.org_id::text, d.library_id::text, d.id::text, d.current_version_id::text, d.current_version_num,
		        (v.markdown_s3_key <> '') AS has_md
		 FROM library_documents d
		 JOIN library_document_versions v ON v.id = d.current_version_id
		 WHERE d.org_id = $1::uuid
		   AND ($2 = '' OR d.library_id = NULLIF($2, '')::uuid)
		   AND ($3 = '' OR d.id = NULLIF($3, '')::uuid)
		 ORDER BY d.created_at ASC, d.id ASC`,
		orgID, libraryID, docID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]IngestJob, 0)
	for rows.Next() {
		var job IngestJob
		var hasMD bool
		if err := rows.Scan(&job.OrgID, &job.LibraryID, &job.DocumentID, &job.VersionID, &job.VersionNum, &hasMD); err != nil {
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
// across all libraries visible to (orgID, userID, isAdmin).
func (s *Store) Search(
	ctx context.Context,
	orgID, userID string,
	isAdmin bool,
	req SearchRequest,
	queryEmbedding []float32,
) (*SearchResponse, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = DefaultSearchLimit
	}
	if limit > MaxSearchLimit {
		limit = MaxSearchLimit
	}
	return s.SearchCandidates(ctx, orgID, userID, isAdmin, req, queryEmbedding, limit)
}

// SearchCandidates executes authorized hybrid search and returns up to fuseLimit RRF-fused candidates
// (pulling up to max(limit*4, 30) candidates from each retrieval channel for high recall before reranking).
func (s *Store) SearchCandidates(
	ctx context.Context,
	orgID, userID string,
	isAdmin bool,
	req SearchRequest,
	queryEmbedding []float32,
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

	if err := validateUUIDList(req.LibraryIDs, "library_ids"); err != nil {
		return nil, err
	}
	if err := validateUUIDList(req.FolderIDs, "folder_ids"); err != nil {
		return nil, err
	}
	if err := validateUUIDList(req.DocumentIDs, "document_ids"); err != nil {
		return nil, err
	}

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
	autoSearchOnly := req.AutoSearchOnly && len(req.LibraryIDs) == 0 && len(req.DocumentIDs) == 0

	if runFTS {
		ftsHits, err = s.searchFTS(ctx, orgID, userID, isAdmin, query, req.LibraryIDs, req.FolderIDs, req.DocumentIDs, fetchCap, autoSearchOnly)
		if err != nil {
			return nil, err
		}
	}

	if runVec {
		vecHits, err = s.searchVector(ctx, orgID, userID, isAdmin, query, queryEmbedding, req.LibraryIDs, req.FolderIDs, req.DocumentIDs, fetchCap, autoSearchOnly)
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

func (s *Store) searchFTS(
	ctx context.Context,
	orgID, userID string,
	isAdmin bool,
	query string,
	libraryIDs, folderIDs, documentIDs []string,
	limit int,
	autoSearchOnly bool,
) ([]SearchHit, error) {
	hasTrgm := s.HasTrgmExtension(ctx)

	var sqlQuery string
	if hasTrgm {
		sqlQuery = `WITH RECURSIVE
		 tsq AS (
			SELECT websearch_to_tsquery('public.guild_fts'::regconfig, $4) AS q
		 ),
		 scope_folders AS (
			SELECT id FROM library_folders
			WHERE org_id = $1::uuid AND cardinality($6::uuid[]) > 0 AND id = ANY($6::uuid[])
			UNION ALL
			SELECT f.id FROM library_folders f
			JOIN scope_folders sf ON f.parent_id = sf.id
		 )
		 SELECT
			c.id::text,
			c.document_id::text,
			c.library_id::text,
			l.name AS library_name,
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
		 FROM library_chunks c
		 JOIN library_documents d ON d.id = c.document_id AND d.current_version_id = c.version_id
		 JOIN libraries l ON l.id = d.library_id
		 CROSS JOIN tsq
		 WHERE l.org_id = $1::uuid
		   AND ` + canViewSQL + `
		   AND (NOT $9::boolean OR l.auto_search = true)
		   AND (cardinality($5::uuid[]) = 0 OR l.id = ANY($5::uuid[]))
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
			SELECT id FROM library_folders
			WHERE org_id = $1::uuid AND cardinality($6::uuid[]) > 0 AND id = ANY($6::uuid[])
			UNION ALL
			SELECT f.id FROM library_folders f
			JOIN scope_folders sf ON f.parent_id = sf.id
		 )
		 SELECT
			c.id::text,
			c.document_id::text,
			c.library_id::text,
			l.name AS library_name,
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
		 FROM library_chunks c
		 JOIN library_documents d ON d.id = c.document_id AND d.current_version_id = c.version_id
		 JOIN libraries l ON l.id = d.library_id
		 CROSS JOIN tsq
		 WHERE numnode(tsq.q) > 0
		   AND l.org_id = $1::uuid
		   AND ` + canViewSQL + `
		   AND (NOT $9::boolean OR l.auto_search = true)
		   AND (cardinality($5::uuid[]) = 0 OR l.id = ANY($5::uuid[]))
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
		uuidSliceArg(libraryIDs), uuidSliceArg(folderIDs), uuidSliceArg(documentIDs), limit, autoSearchOnly,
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
		return s.searchLikeFallback(ctx, orgID, userID, isAdmin, query, libraryIDs, folderIDs, documentIDs, limit, autoSearchOnly)
	}
	return hits, nil
}

func (s *Store) searchLikeFallback(
	ctx context.Context,
	orgID, userID string,
	isAdmin bool,
	query string,
	libraryIDs, folderIDs, documentIDs []string,
	limit int,
	autoSearchOnly bool,
) ([]SearchHit, error) {
	pattern := "%" + escapeLike(query) + "%"
	rows, err := s.pool.Query(ctx,
		`WITH RECURSIVE scope_folders AS (
			SELECT id FROM library_folders
			WHERE org_id = $1::uuid AND cardinality($6::uuid[]) > 0 AND id = ANY($6::uuid[])
			UNION ALL
			SELECT f.id FROM library_folders f
			JOIN scope_folders sf ON f.parent_id = sf.id
		 )
		 SELECT
			c.id::text,
			c.document_id::text,
			c.library_id::text,
			l.name AS library_name,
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
		 FROM library_chunks c
		 JOIN library_documents d ON d.id = c.document_id AND d.current_version_id = c.version_id
		 JOIN libraries l ON l.id = d.library_id
		 WHERE l.org_id = $1::uuid
		   AND `+canViewSQL+`
		   AND (NOT $9::boolean OR l.auto_search = true)
		   AND (cardinality($5::uuid[]) = 0 OR l.id = ANY($5::uuid[]))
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
		uuidSliceArg(libraryIDs), uuidSliceArg(folderIDs), uuidSliceArg(documentIDs), limit, autoSearchOnly,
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

func (s *Store) searchVector(
	ctx context.Context,
	orgID, userID string,
	isAdmin bool,
	query string,
	queryEmbedding []float32,
	libraryIDs, folderIDs, documentIDs []string,
	limit int,
	autoSearchOnly bool,
) ([]SearchHit, error) {
	vecLit := FormatVectorLiteral(queryEmbedding)
	dims := len(queryEmbedding)
	rows, err := s.pool.Query(ctx,
		`WITH RECURSIVE scope_folders AS (
			SELECT id FROM library_folders
			WHERE org_id = $1::uuid AND cardinality($7::uuid[]) > 0 AND id = ANY($7::uuid[])
			UNION ALL
			SELECT f.id FROM library_folders f
			JOIN scope_folders sf ON f.parent_id = sf.id
		 )
		 SELECT
			c.id::text,
			c.document_id::text,
			c.library_id::text,
			l.name AS library_name,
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
			(1.0 - (c.embedding <=> $4::vector))::double precision AS score
		 FROM library_chunks c
		 JOIN library_documents d ON d.id = c.document_id AND d.current_version_id = c.version_id
		 JOIN libraries l ON l.id = d.library_id
		 WHERE l.org_id = $1::uuid
		   AND `+canViewSQL+`
		   AND (NOT $10::boolean OR l.auto_search = true)
		   AND c.embedding IS NOT NULL
		   AND c.embedding_dims = $5
		   AND (cardinality($6::uuid[]) = 0 OR l.id = ANY($6::uuid[]))
		   AND (cardinality($7::uuid[]) = 0 OR d.folder_id IN (SELECT id FROM scope_folders))
		   AND (cardinality($8::uuid[]) = 0 OR d.id = ANY($8::uuid[]))
		 ORDER BY c.embedding <=> $4::vector ASC
		 LIMIT $9`,
		orgID, isAdmin, userID, vecLit, dims,
		uuidSliceArg(libraryIDs), uuidSliceArg(folderIDs), uuidSliceArg(documentIDs), limit, autoSearchOnly,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	hits, err := scanSearchHits(rows, "vector")
	if err != nil {
		return nil, err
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
			&h.ChunkID, &h.DocumentID, &h.LibraryID, &h.LibraryName,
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

func notifyLibrary(ctx context.Context, exec db.Querier, ev LibraryNotifyEvent) error {
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	return db.Notify(ctx, exec, NotifyChannel, string(raw))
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
