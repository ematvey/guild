package skills

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/db"
)

// Owner identifies the user or team owning a Skill.
type Owner struct {
	Kind      string  `json:"kind"`
	ID        string  `json:"id"`
	Label     string  `json:"label"`
	AvatarURL *string `json:"avatar_url"`
}

// CatalogItem is one row returned by GET /api/v1/skills.
type CatalogItem struct {
	Slug            string  `json:"slug"`
	Description     string  `json:"description"`
	LatestVersion   *string `json:"latest_version"`
	Owner           *Owner  `json:"owner"`
	MaintainerGated bool    `json:"maintainer_gated"`
	Installs        int     `json:"installs"`
	InstallsLatest  int     `json:"installs_latest"`
	Tombstoned      bool    `json:"tombstoned"`
}

// RegistryItemRow is one row returned by GET /api/v1/registry/{kind}.
type RegistryItemRow struct {
	Slug          string  `json:"slug"`
	Description   string  `json:"description"`
	LatestVersion *string `json:"latest_version"`
	ReviewStatus  string  `json:"review_status"`
}

// SearchRow is one skill hit returned by skill_search.
type SearchRow struct {
	Slug          string  `json:"slug"`
	Description   string  `json:"description"`
	LatestVersion *string `json:"latest_version"`
	ReviewStatus  string  `json:"review_status"`
	Publisher     *string `json:"publisher"`
	PublishedAt   *string `json:"published_at"`
	OwnerKind     *string `json:"owner_kind"`
	OwnerLabel    *string `json:"owner_label"`
	ForkedFrom    *string `json:"forked_from"`
}

// VersionRow is one published version returned by GET /api/v1/skills/{slug} and GET /api/v1/registry/{kind}/{slug}.
type VersionRow struct {
	Version      string  `json:"version"`
	PublishedAt  string  `json:"published_at"`
	BundleSHA256 *string `json:"bundle_sha256"`
	Publisher    *string `json:"publisher"`
}

// FileMeta describes one file stored inside a Skill version bundle.
type FileMeta struct {
	Path   string `json:"path"`
	Size   int    `json:"size"`
	SHA256 string `json:"sha256"`
}

// SourceFile is a bundle file entry with optional inline UTF-8 content.
type SourceFile struct {
	Path    string  `json:"path"`
	Size    int     `json:"size"`
	SHA256  string  `json:"sha256"`
	Content *string `json:"content"`
}

// ItemControl carries item-level metadata, ownership, and governance flags.
type ItemControl struct {
	ID              string
	OwnerUserID     *string
	OwnerTeamID     *string
	OwnerLabel      *string
	MaintainerGated bool
	Tombstoned      bool
	LatestVersion   *string
	Description     string
	ForkedFrom      *string
	ReviewStatus    string
}

// VersionMeta carries full metadata for one published version.
type VersionMeta struct {
	Manifest       json.RawMessage
	ObjectKey      string
	BundleSHA256   *string
	Publisher      *string
	PublisherLabel *string
	PublishedAt    *string
	SkillMDText    *string
	Files          []FileMeta
}

// StoredVersion holds object storage metadata for bundle download.
type StoredVersion struct {
	Manifest     json.RawMessage
	ObjectKey    string
	BundleSHA256 *string
}

// InstallRow represents one user's installation of a Skill in skill_installs.
type InstallRow struct {
	Slug          string  `json:"slug"`
	PinnedVersion *string `json:"pinned_version"`
	InstalledAt   string  `json:"installed_at"`
}

// PinCount summarizes how many org members pin each version of a Skill.
type PinCount struct {
	Version string `json:"version"`
	Count   int    `json:"count"`
}

// ReadDayPoint is one daily bucket in ReadStats.Series.
type ReadDayPoint struct {
	Day   string `json:"day"`
	Reads int    `json:"reads"`
}

// ReadStats summarizes PostgreSQL skill_read_events analytics for a Skill.
// Total and UniqueReaders reflect the trailing 30-day window matching SkillDetail.
type ReadStats struct {
	Total         int            `json:"total"`
	UniqueReaders int            `json:"unique_readers"`
	Last7Days     int            `json:"last_7d"`
	Last30Days    int            `json:"last_30d"`
	Series        []ReadDayPoint `json:"series"`
}

// ActivityEvent is one row returned by GET /api/v1/skills/activity.
type ActivityEvent struct {
	TS      string          `json:"ts"`
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
}

// TeamOption represents one team returned by GET /api/v1/skills/teams.
type TeamOption struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// SkillProjection carries extracted SKILL.md text and file metadata for upsertVersion.
type SkillProjection struct {
	MDText string
	Files  []FileMeta
}

// PublishGateCheck holds caller attributes verified under row lock during UpsertVersion.
type PublishGateCheck struct {
	UserID       string
	Role         string
	IsTeamMember bool
}

// APIError is a structured HTTP error for Skills and Registry endpoints.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string     { return e.Message }
func (e *APIError) HTTPStatus() int   { return e.Status }
func (e *APIError) ErrorCode() string { return e.Code }

func errBadRequest(msg string) *APIError   { return &APIError{http.StatusBadRequest, "bad_request", msg} }
func errUnauthorized(msg string) *APIError { return &APIError{http.StatusUnauthorized, "unauthorized", msg} }
func errForbidden(msg string) *APIError    { return &APIError{http.StatusForbidden, "forbidden", msg} }
func errNotFound(msg string) *APIError     { return &APIError{http.StatusNotFound, "not_found", msg} }
func errConflict(code, msg string) *APIError {
	return &APIError{http.StatusConflict, code, msg}
}
func errInternal(msg string) *APIError { return &APIError{http.StatusInternalServerError, "internal", msg} }

// Store manages registry_items, registry_versions, skill_installs, skill_read_events, and org events.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore creates a Skills Store.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// UpsertVersion atomically inserts or updates a registry item and version, enforcing
// maintainer gating, tombstone status, version immutability, and review-status invalidation.
// Emits guild_skills PG NOTIFY for skill items.
func (s *Store) UpsertVersion(
	ctx context.Context,
	orgID, kind, slug, version, description string,
	manifest any,
	objectKey, bundleSHA256, publisherID string,
	skill *SkillProjection,
	gate *PublishGateCheck,
) (created bool, err error) {
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		return false, errBadRequest("invalid manifest")
	}
	var filesJSON []byte
	var mdText *string
	if skill != nil {
		mdText = &skill.MDText
		fl := skill.Files
		if fl == nil {
			fl = []FileMeta{}
		}
		filesJSON, err = json.Marshal(fl)
		if err != nil {
			return false, errBadRequest("invalid files metadata")
		}
	}

	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var itemID string
		var latestVer, reviewStatus, reviewedVer, ownerUserID, ownerTeamID *string
		var maintainerGated bool
		var tombstonedAt *string

		rowErr := tx.QueryRow(ctx,
			`SELECT id::text, latest_version, review_status, reviewed_version,
			        owner_user_id::text, owner_team_id::text, maintainer_gated, tombstoned_at::text
			 FROM registry_items
			 WHERE org_id = $1 AND kind = $2 AND slug = $3
			 FOR UPDATE`,
			orgID, kind, slug,
		).Scan(&itemID, &latestVer, &reviewStatus, &reviewedVer, &ownerUserID, &ownerTeamID, &maintainerGated, &tombstonedAt)

		exists := true
		if errors.Is(rowErr, pgx.ErrNoRows) {
			exists = false
		} else if rowErr != nil {
			return rowErr
		}

		if gate != nil && exists {
			if tombstonedAt != nil {
				return errForbidden("this item was unpublished")
			}
			if maintainerGated && gate.Role != "admin" {
				isOwner := ownerUserID != nil && *ownerUserID == gate.UserID
				if !isOwner && !(ownerTeamID != nil && gate.IsTeamMember) {
					return errForbidden("only the item's maintainers can publish it")
				}
			}
		}

		if exists {
			if latestVer == nil || *latestVer != version {
				var dummy int
				vErr := tx.QueryRow(ctx,
					"SELECT 1 FROM registry_versions WHERE item_id = $1 AND version = $2",
					itemID, version,
				).Scan(&dummy)
				if vErr == nil {
					return errConflict(
						"version_superseded",
						"this version was already superseded by a newer release — publish a new version instead",
					)
				}
				if !errors.Is(vErr, pgx.ErrNoRows) {
					return vErr
				}
			}
			var prevManifest []byte
			var prevSHA *string
			pErr := tx.QueryRow(ctx,
				"SELECT manifest, bundle_sha256 FROM registry_versions WHERE item_id = $1 AND version = $2",
				itemID, version,
			).Scan(&prevManifest, &prevSHA)
			unchanged := pErr == nil &&
				prevSHA != nil && *prevSHA == bundleSHA256 &&
				canonicalJSONEqual(prevManifest, manifestJSON)
			curReview := "draft"
			if reviewStatus != nil {
				curReview = *reviewStatus
			}
			approvalBound := reviewedVer != nil && latestVer != nil && *reviewedVer == *latestVer
			nextStatus := "draft"
			if unchanged && latestVer != nil && *latestVer == version && (curReview != "approved" || approvalBound) {
				nextStatus = curReview
			}
			if _, err := tx.Exec(ctx,
				`UPDATE registry_items
				 SET latest_version = $2, description = $3, review_status = $4,
				     reviewed_version = CASE WHEN $4 = 'approved' THEN latest_version ELSE NULL END,
				     reviewed_bundle_sha256 = CASE WHEN $4 = 'approved' THEN $5 ELSE NULL END
				 WHERE id = $1`,
				itemID, version, description, nextStatus, bundleSHA256,
			); err != nil {
				return err
			}
		} else {
			created = true
			itemID = crypto.UUIDv7()
			if _, err := tx.Exec(ctx,
				`INSERT INTO registry_items (id, org_id, kind, slug, description, latest_version, owner_user_id)
				 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
				itemID, orgID, kind, slug, description, version, publisherID,
			); err != nil {
				return err
			}
		}

		if _, err := tx.Exec(ctx,
			`INSERT INTO registry_versions
			   (id, item_id, version, manifest, object_key, bundle_sha256, published_by, skill_md_text, files)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			 ON CONFLICT (item_id, version)
			 DO UPDATE SET manifest = EXCLUDED.manifest,
			               object_key = EXCLUDED.object_key,
			               bundle_sha256 = EXCLUDED.bundle_sha256,
			               published_by = EXCLUDED.published_by,
			               skill_md_text = EXCLUDED.skill_md_text,
			               files = EXCLUDED.files,
			               published_at = now()`,
			crypto.UUIDv7(), itemID, version, manifestJSON, objectKey, bundleSHA256, publisherID, mdText, filesJSON,
		); err != nil {
			return err
		}

		if kind == "skill" {
			payload, _ := json.Marshal(map[string]string{"org_id": orgID})
			return db.Notify(ctx, tx, "guild_skills", string(payload))
		}
		return nil
	})
	return created, err
}

// ItemControl returns ownership, gate, tombstone, and latest-version facts for one registry item.
func (s *Store) ItemControl(ctx context.Context, orgID, kind, slug string) (*ItemControl, error) {
	var c ItemControl
	var tombstoned *string
	err := s.pool.QueryRow(ctx,
		`SELECT i.id::text, i.owner_user_id::text, i.owner_team_id::text,
		        COALESCE(COALESCE(NULLIF(ou.display_name, ''), ou.email), t.name) AS owner_label,
		        i.maintainer_gated, i.tombstoned_at::text, i.latest_version,
		        i.description, i.forked_from, i.review_status
		 FROM registry_items i
		 LEFT JOIN users ou ON ou.id = i.owner_user_id
		 LEFT JOIN teams t ON t.id = i.owner_team_id
		 WHERE i.org_id = $1 AND i.kind = $2 AND i.slug = $3`,
		orgID, kind, slug,
	).Scan(
		&c.ID, &c.OwnerUserID, &c.OwnerTeamID, &c.OwnerLabel,
		&c.MaintainerGated, &tombstoned, &c.LatestVersion,
		&c.Description, &c.ForkedFrom, &c.ReviewStatus,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c.Tombstoned = tombstoned != nil
	return &c, nil
}

// ListItems lists live registry items of kind for orgID.
func (s *Store) ListItems(ctx context.Context, orgID, kind string) ([]RegistryItemRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT slug, description, latest_version, review_status
		 FROM registry_items
		 WHERE org_id = $1 AND kind = $2 AND tombstoned_at IS NULL
		 ORDER BY slug`,
		orgID, kind,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]RegistryItemRow, 0)
	for rows.Next() {
		var r RegistryItemRow
		if err := rows.Scan(&r.Slug, &r.Description, &r.LatestVersion, &r.ReviewStatus); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ItemVersions lists published versions of (orgID, kind, slug) newest-first.
func (s *Store) ItemVersions(ctx context.Context, orgID, kind, slug string) ([]VersionRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT v.version,
		        to_char(v.published_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS published_at,
		        v.bundle_sha256,
		        COALESCE(NULLIF(u.display_name, ''), u.email) AS publisher
		 FROM registry_versions v
		 JOIN registry_items i ON i.id = v.item_id
		 LEFT JOIN users u ON u.id = v.published_by
		 WHERE i.org_id = $1 AND i.kind = $2 AND i.slug = $3
		 ORDER BY v.published_at DESC, v.version DESC`,
		orgID, kind, slug,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]VersionRow, 0)
	for rows.Next() {
		var r VersionRow
		if err := rows.Scan(&r.Version, &r.PublishedAt, &r.BundleSHA256, &r.Publisher); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetVersion loads the stored bundle pointer for one version or returns 404.
func (s *Store) GetVersion(ctx context.Context, orgID, kind, slug, version string) (*StoredVersion, error) {
	var sv StoredVersion
	err := s.pool.QueryRow(ctx,
		`SELECT v.manifest, v.object_key, v.bundle_sha256
		 FROM registry_versions v
		 JOIN registry_items i ON i.id = v.item_id
		 WHERE i.org_id = $1 AND i.kind = $2 AND i.slug = $3 AND v.version = $4`,
		orgID, kind, slug, version,
	).Scan(&sv.Manifest, &sv.ObjectKey, &sv.BundleSHA256)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such registry version")
	}
	if err != nil {
		return nil, err
	}
	return &sv, nil
}

// GetVersionMeta returns full version metadata including SKILL.md projection and file manifest.
func (s *Store) GetVersionMeta(ctx context.Context, orgID, kind, slug, version string) (*VersionMeta, error) {
	var vm VersionMeta
	var filesRaw []byte
	err := s.pool.QueryRow(ctx,
		`SELECT v.manifest, v.object_key, v.bundle_sha256, v.published_by::text,
		        COALESCE(NULLIF(u.display_name, ''), u.email) AS publisher_label,
		        to_char(v.published_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS published_at,
		        v.skill_md_text, v.files
		 FROM registry_versions v
		 JOIN registry_items i ON i.id = v.item_id
		 LEFT JOIN users u ON u.id = v.published_by
		 WHERE i.org_id = $1 AND i.kind = $2 AND i.slug = $3 AND v.version = $4`,
		orgID, kind, slug, version,
	).Scan(
		&vm.Manifest, &vm.ObjectKey, &vm.BundleSHA256, &vm.Publisher,
		&vm.PublisherLabel, &vm.PublishedAt, &vm.SkillMDText, &filesRaw,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	vm.Files = []FileMeta{}
	if len(filesRaw) > 0 {
		_ = json.Unmarshal(filesRaw, &vm.Files)
	}
	return &vm, nil
}

// Catalog returns live org Skills matching optional q, with owner and install counts.
func (s *Store) Catalog(ctx context.Context, orgID string, q *string, limit int) ([]CatalogItem, error) {
	if limit <= 0 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := s.pool.Query(ctx,
		`SELECT i.slug, i.description, i.latest_version,
		        i.owner_user_id::text, i.owner_team_id::text, i.maintainer_gated,
		        COALESCE(NULLIF(u.display_name, ''), u.email) AS owner_label,
		        u.avatar_url AS owner_avatar_url,
		        t.name AS team_label,
		        (SELECT COUNT(*) FROM skill_installs si
		         WHERE si.org_id = i.org_id AND si.slug = i.slug) AS installs,
		        (SELECT COUNT(*) FROM skill_installs si
		         WHERE si.org_id = i.org_id AND si.slug = i.slug
		           AND (si.pinned_version = i.latest_version OR si.pinned_version IS NULL)) AS installs_latest
		 FROM registry_items i
		 LEFT JOIN users u ON u.id = i.owner_user_id AND u.org_id = i.org_id
		 LEFT JOIN teams t ON t.id = i.owner_team_id AND t.org_id = i.org_id
		 LEFT JOIN registry_versions v ON v.item_id = i.id AND v.version = i.latest_version
		 WHERE i.org_id = $1 AND i.kind = 'skill' AND i.tombstoned_at IS NULL
		   AND ($2::text IS NULL OR i.slug ILIKE '%' || $2 || '%' OR i.description ILIKE '%' || $2 || '%' OR v.skill_md_text ILIKE '%' || $2 || '%')
		 ORDER BY i.slug
		 LIMIT $3`,
		orgID, q, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]CatalogItem, 0)
	for rows.Next() {
		var item CatalogItem
		var ownerUserID, ownerTeamID, ownerLabel, ownerAvatar, teamLabel *string
		if err := rows.Scan(
			&item.Slug, &item.Description, &item.LatestVersion,
			&ownerUserID, &ownerTeamID, &item.MaintainerGated,
			&ownerLabel, &ownerAvatar, &teamLabel,
			&item.Installs, &item.InstallsLatest,
		); err != nil {
			return nil, err
		}
		if ownerUserID != nil && ownerLabel != nil {
			item.Owner = &Owner{Kind: "user", ID: *ownerUserID, Label: *ownerLabel, AvatarURL: ownerAvatar}
		} else if ownerTeamID != nil && teamLabel != nil {
			item.Owner = &Owner{Kind: "team", ID: *ownerTeamID, Label: *teamLabel}
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// SearchSkills searches live org Skills by slug, description, or latest SKILL.md text.
func (s *Store) SearchSkills(ctx context.Context, orgID, q string, limit int) ([]SearchRow, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := s.pool.Query(ctx,
		`SELECT i.slug, i.description, i.latest_version, i.review_status, i.forked_from,
		        i.owner_user_id::text, i.owner_team_id::text,
		        COALESCE(NULLIF(pu.display_name, ''), pu.email) AS publisher,
		        to_char(v.published_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS published_at,
		        COALESCE(NULLIF(ou.display_name, ''), ou.email) AS owner_user_label,
		        t.name AS owner_team_label
		 FROM registry_items i
		 LEFT JOIN registry_versions v ON v.item_id = i.id AND v.version = i.latest_version
		 LEFT JOIN users pu ON pu.id = v.published_by
		 LEFT JOIN users ou ON ou.id = i.owner_user_id
		 LEFT JOIN teams t ON t.id = i.owner_team_id
		 WHERE i.org_id = $1 AND i.kind = 'skill' AND i.tombstoned_at IS NULL
		   AND (i.slug ILIKE '%' || $2 || '%' OR i.description ILIKE '%' || $2 || '%' OR v.skill_md_text ILIKE '%' || $2 || '%')
		 ORDER BY v.published_at DESC NULLS LAST, i.slug
		 LIMIT $3`,
		orgID, q, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SearchRow, 0)
	for rows.Next() {
		var r SearchRow
		var ownerUserID, ownerTeamID, ownerUserLabel, ownerTeamLabel *string
		if err := rows.Scan(
			&r.Slug, &r.Description, &r.LatestVersion, &r.ReviewStatus, &r.ForkedFrom,
			&ownerUserID, &ownerTeamID, &r.Publisher, &r.PublishedAt,
			&ownerUserLabel, &ownerTeamLabel,
		); err != nil {
			return nil, err
		}
		if ownerUserID != nil {
			kind := "user"
			r.OwnerKind = &kind
			r.OwnerLabel = ownerUserLabel
		} else if ownerTeamID != nil {
			kind := "team"
			r.OwnerKind = &kind
			r.OwnerLabel = ownerTeamLabel
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// OwnerEntry resolves the Owner wire payload for (ownerUserID, ownerTeamID).
func (s *Store) OwnerEntry(ctx context.Context, orgID string, ownerUserID, ownerTeamID *string) (*Owner, error) {
	if ownerUserID != nil {
		var label string
		var avatar *string
		err := s.pool.QueryRow(ctx,
			"SELECT COALESCE(NULLIF(display_name, ''), email), avatar_url FROM users WHERE org_id = $1 AND id = $2",
			orgID, *ownerUserID,
		).Scan(&label, &avatar)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return &Owner{Kind: "user", ID: *ownerUserID, Label: label, AvatarURL: avatar}, nil
	}
	if ownerTeamID != nil {
		var label string
		err := s.pool.QueryRow(ctx,
			"SELECT name FROM teams WHERE org_id = $1 AND id = $2",
			orgID, *ownerTeamID,
		).Scan(&label)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return &Owner{Kind: "team", ID: *ownerTeamID, Label: label}, nil
	}
	return nil, nil
}

// SetGate toggles maintainer_gated on a registry item and notifies guild_skills.
func (s *Store) SetGate(ctx context.Context, orgID, kind, slug string, enabled bool) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			"UPDATE registry_items SET maintainer_gated = $4 WHERE org_id = $1 AND kind = $2 AND slug = $3",
			orgID, kind, slug, enabled,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound("no such registry item")
		}
		if kind == "skill" {
			payload, _ := json.Marshal(map[string]string{"org_id": orgID})
			return db.Notify(ctx, tx, "guild_skills", string(payload))
		}
		return nil
	})
}

// SetForkedFrom records fork provenance ("source@version").
func (s *Store) SetForkedFrom(ctx context.Context, orgID, kind, slug, forkedFrom string) error {
	_, err := s.pool.Exec(ctx,
		"UPDATE registry_items SET forked_from = $4 WHERE org_id = $1 AND kind = $2 AND slug = $3",
		orgID, kind, slug, forkedFrom,
	)
	return err
}

// SetOwnerTeam assigns item ownership to a team.
func (s *Store) SetOwnerTeam(ctx context.Context, orgID, kind, slug, teamID string) error {
	_, err := s.pool.Exec(ctx,
		"UPDATE registry_items SET owner_team_id = $4, owner_user_id = NULL WHERE org_id = $1 AND kind = $2 AND slug = $3",
		orgID, kind, slug, teamID,
	)
	return err
}

// MarkUnpublished tombstones an item so it leaves the catalog and notifies guild_skills.
func (s *Store) MarkUnpublished(ctx context.Context, orgID, kind, slug string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			"UPDATE registry_items SET tombstoned_at = now() WHERE org_id = $1 AND kind = $2 AND slug = $3 AND tombstoned_at IS NULL",
			orgID, kind, slug,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound("no such registry item")
		}
		if kind == "skill" {
			payload, _ := json.Marshal(map[string]string{"org_id": orgID})
			return db.Notify(ctx, tx, "guild_skills", string(payload))
		}
		return nil
	})
}

// ClearTombstone clears tombstoned_at so a tombstoned slug can be republished.
func (s *Store) ClearTombstone(ctx context.Context, orgID, kind, slug string) error {
	_, err := s.pool.Exec(ctx,
		"UPDATE registry_items SET tombstoned_at = NULL WHERE org_id = $1 AND kind = $2 AND slug = $3",
		orgID, kind, slug,
	)
	return err
}

// ApprovedBundle returns (latest_version, bundle_sha256) when the item's latest version is approved.
func (s *Store) ApprovedBundle(ctx context.Context, orgID, kind, slug string) (version, sha string, ok bool, err error) {
	err = s.pool.QueryRow(ctx,
		`SELECT i.latest_version, v.bundle_sha256
		 FROM registry_items i
		 JOIN registry_versions v ON v.item_id = i.id AND v.version = i.latest_version
		 WHERE i.org_id = $1 AND i.kind = $2 AND i.slug = $3
		   AND i.review_status = 'approved'
		   AND i.reviewed_version = i.latest_version
		   AND i.reviewed_bundle_sha256 IS NOT NULL
		   AND i.reviewed_bundle_sha256 = v.bundle_sha256`,
		orgID, kind, slug,
	).Scan(&version, &sha)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	return version, sha, true, nil
}

// SetReview updates an item's admin review status under a row lock, rejecting stale approvals.
func (s *Store) SetReview(ctx context.Context, orgID, kind, slug, status string, reviewedVersion, reviewedSHA *string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var itemID string
		var latestVer *string
		err := tx.QueryRow(ctx,
			"SELECT id::text, latest_version FROM registry_items WHERE org_id = $1 AND kind = $2 AND slug = $3 FOR UPDATE",
			orgID, kind, slug,
		).Scan(&itemID, &latestVer)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such registry item")
		}
		if err != nil {
			return err
		}
		var stampedVer, stampedSHA *string
		if status == "approved" {
			if reviewedVersion == nil || reviewedSHA == nil {
				return errBadRequest("approval requires reviewed_version and reviewed_bundle_sha256")
			}
			if latestVer == nil || *latestVer != *reviewedVersion {
				return errConflict("reviewed_version_stale", "the item's latest version changed since the review started — inspect it again")
			}
			var storedSHA *string
			if err := tx.QueryRow(ctx,
				"SELECT bundle_sha256 FROM registry_versions WHERE item_id = $1 AND version = $2",
				itemID, *reviewedVersion,
			).Scan(&storedSHA); err != nil {
				return err
			}
			if storedSHA == nil || *storedSHA != *reviewedSHA {
				return errConflict("reviewed_bundle_stale", "the bundle's content changed since the review started — inspect it again")
			}
			stampedVer = latestVer
			stampedSHA = reviewedSHA
		}
		_, err = tx.Exec(ctx,
			"UPDATE registry_items SET review_status = $2, reviewed_version = $3, reviewed_bundle_sha256 = $4 WHERE id = $1",
			itemID, status, stampedVer, stampedSHA,
		)
		return err
	})
}

// Install upserts a member's skill install row (pinnedVersion == nil follows latest) and notifies guild_skills.
func (s *Store) Install(ctx context.Context, orgID, userID, slug string, pinnedVersion *string) (*InstallRow, error) {
	var r InstallRow
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx,
			`INSERT INTO skill_installs (id, org_id, user_id, slug, pinned_version)
			 VALUES ($1, $2, $3, $4, $5)
			 ON CONFLICT (user_id, slug) DO UPDATE SET pinned_version = EXCLUDED.pinned_version
			 RETURNING slug, pinned_version,
			   to_char(installed_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')`,
			crypto.UUIDv7(), orgID, userID, slug, pinnedVersion,
		).Scan(&r.Slug, &r.PinnedVersion, &r.InstalledAt)
		if err != nil {
			return err
		}
		payload, _ := json.Marshal(map[string]string{"org_id": orgID})
		return db.Notify(ctx, tx, "guild_skills", string(payload))
	})
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// Uninstall removes a member's install row and notifies guild_skills.
func (s *Store) Uninstall(ctx context.Context, orgID, userID, slug string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			"DELETE FROM skill_installs WHERE org_id = $1 AND user_id = $2 AND slug = $3",
			orgID, userID, slug,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound("skill is not installed")
		}
		payload, _ := json.Marshal(map[string]string{"org_id": orgID})
		return db.Notify(ctx, tx, "guild_skills", string(payload))
	})
}

// SetPin updates an existing install's pinned version (nil unpins to follow latest) and notifies guild_skills.
func (s *Store) SetPin(ctx context.Context, orgID, userID, slug string, version *string) (*InstallRow, error) {
	var r InstallRow
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx,
			`UPDATE skill_installs SET pinned_version = $4
			 WHERE org_id = $1 AND user_id = $2 AND slug = $3
			 RETURNING slug, pinned_version,
			   to_char(installed_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')`,
			orgID, userID, slug, version,
		).Scan(&r.Slug, &r.PinnedVersion, &r.InstalledAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("skill is not installed")
		}
		if err != nil {
			return err
		}
		payload, _ := json.Marshal(map[string]string{"org_id": orgID})
		return db.Notify(ctx, tx, "guild_skills", string(payload))
	})
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// ListInstallsForUser returns all installed skills for (orgID, userID).
func (s *Store) ListInstallsForUser(ctx context.Context, orgID, userID string) ([]InstallRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT slug, pinned_version,
		        to_char(installed_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')
		 FROM skill_installs
		 WHERE org_id = $1 AND user_id = $2
		 ORDER BY slug`,
		orgID, userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]InstallRow, 0)
	for rows.Next() {
		var r InstallRow
		if err := rows.Scan(&r.Slug, &r.PinnedVersion, &r.InstalledAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ByUserAndSlug returns the member's install row for slug, or nil if not installed.
func (s *Store) ByUserAndSlug(ctx context.Context, orgID, userID, slug string) (*InstallRow, error) {
	var r InstallRow
	err := s.pool.QueryRow(ctx,
		`SELECT slug, pinned_version,
		        to_char(installed_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')
		 FROM skill_installs
		 WHERE org_id = $1 AND user_id = $2 AND slug = $3`,
		orgID, userID, slug,
	).Scan(&r.Slug, &r.PinnedVersion, &r.InstalledAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// InstallCount returns the number of org members who installed slug.
func (s *Store) InstallCount(ctx context.Context, orgID, slug string) (int, error) {
	var count int
	err := s.pool.QueryRow(ctx,
		"SELECT COUNT(*) FROM skill_installs WHERE org_id = $1 AND slug = $2",
		orgID, slug,
	).Scan(&count)
	return count, err
}

// PinCounts returns per-version install distribution for slug.
func (s *Store) PinCounts(ctx context.Context, orgID, slug string) ([]PinCount, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT COALESCE(pinned_version, 'latest') AS ver, COUNT(*) AS n
		 FROM skill_installs
		 WHERE org_id = $1 AND slug = $2
		 GROUP BY 1
		 ORDER BY n DESC, ver ASC`,
		orgID, slug,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PinCount, 0)
	for rows.Next() {
		var pc PinCount
		if err := rows.Scan(&pc.Version, &pc.Count); err != nil {
			return nil, err
		}
		out = append(out, pc)
	}
	return out, rows.Err()
}

// RecordRead records one Skill read event in PostgreSQL skill_read_events.
func (s *Store) RecordRead(ctx context.Context, orgID, skillID, userID string) error {
	var uid *string
	if userID != "" {
		uid = &userID
	}
	_, err := s.pool.Exec(ctx,
		`INSERT INTO skill_read_events (id, org_id, skill_id, user_id)
		 VALUES ($1, $2, $3, $4)`,
		crypto.UUIDv7(), orgID, skillID, uid,
	)
	return err
}

// ReadStats computes PostgreSQL read analytics from skill_read_events.
// Total and UniqueReaders reflect the trailing 30-day window matching SkillDetail,
// alongside Last7Days, Last30Days (equal to Total), and the 14-day daily Series.
func (s *Store) ReadStats(ctx context.Context, orgID, skillID string) (*ReadStats, error) {
	stats := &ReadStats{Series: []ReadDayPoint{}}
	err := s.pool.QueryRow(ctx,
		`SELECT
		   COUNT(*) AS total,
		   COUNT(DISTINCT user_id) AS unique_readers,
		   COUNT(*) FILTER (WHERE created_at >= now() - interval '7 days') AS last_7d,
		   COUNT(*) AS last_30d
		 FROM skill_read_events
		 WHERE org_id = $1 AND skill_id = $2
		   AND created_at >= now() - interval '30 days'`,
		orgID, skillID,
	).Scan(&stats.Total, &stats.UniqueReaders, &stats.Last7Days, &stats.Last30Days)
	if err != nil {
		return nil, err
	}

	rows, err := s.pool.Query(ctx,
		`SELECT to_char(date_trunc('day', created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS day,
		        COUNT(*) AS reads
		 FROM skill_read_events
		 WHERE org_id = $1 AND skill_id = $2
		   AND created_at >= now() - interval '14 days'
		 GROUP BY 1
		 ORDER BY 1 ASC`,
		orgID, skillID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var pt ReadDayPoint
		if err := rows.Scan(&pt.Day, &pt.Reads); err != nil {
			return nil, err
		}
		stats.Series = append(stats.Series, pt)
	}
	return stats, rows.Err()
}

// IsTeamMember reports whether userID belongs to teamID in orgID.
func (s *Store) IsTeamMember(ctx context.Context, orgID, teamID, userID string) (bool, error) {
	var exists bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (
		   SELECT 1 FROM team_members tm
		   JOIN teams t ON t.id = tm.team_id
		   WHERE t.org_id = $1 AND tm.team_id = $2 AND tm.user_id = $3
		 )`,
		orgID, teamID, userID,
	).Scan(&exists)
	return exists, err
}

// ListTeamsForUser lists Keycloak-synced teams that userID belongs to within orgID.
func (s *Store) ListTeamsForUser(ctx context.Context, orgID, userID string) ([]TeamOption, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT t.id::text, t.name
		 FROM teams t
		 JOIN team_members tm ON tm.team_id = t.id
		 WHERE t.org_id = $1 AND tm.user_id = $2
		 ORDER BY t.name`,
		orgID, userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]TeamOption, 0)
	for rows.Next() {
		var t TeamOption
		if err := rows.Scan(&t.ID, &t.Name); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// EmitEvent writes an org audit/activity event into events and notifies guild_events.
func (s *Store) EmitEvent(ctx context.Context, orgID, kind string, payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx,
		"INSERT INTO events (id, org_id, kind, payload) VALUES ($1, $2, $3, $4)",
		crypto.UUIDv7(), orgID, kind, b,
	); err != nil {
		return err
	}
	notifyPayload, _ := json.Marshal(map[string]string{"org_id": orgID, "kind": kind})
	_ = db.Notify(ctx, s.pool, "guild_events", string(notifyPayload))
	return nil
}

// ListActivity lists recent skill/registry activity events for orgID.
func (s *Store) ListActivity(ctx context.Context, orgID, filter string, limit int) ([]ActivityEvent, error) {
	if limit <= 0 {
		limit = 200
	}
	var query string
	if filter == "changes" {
		query = `SELECT to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'), kind, payload
		         FROM events
		         WHERE org_id = $1 AND kind IN ('registry.published', 'registry.updated', 'registry.forked')
		         ORDER BY created_at DESC LIMIT $2`
	} else {
		query = `SELECT to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'), kind, payload
		         FROM events
		         WHERE org_id = $1 AND (kind LIKE 'registry.%' OR kind LIKE 'skill.%')
		         ORDER BY created_at DESC LIMIT $2`
	}
	rows, err := s.pool.Query(ctx, query, orgID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ActivityEvent, 0)
	for rows.Next() {
		var ev ActivityEvent
		if err := rows.Scan(&ev.TS, &ev.Kind, &ev.Payload); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

func canonicalJSONEqual(a, b []byte) bool {
	var va, vb any
	if err := json.Unmarshal(a, &va); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &vb); err != nil {
		return false
	}
	ca, err1 := json.Marshal(va)
	cb, err2 := json.Marshal(vb)
	return err1 == nil && err2 == nil && string(ca) == string(cb)
}
