package projects

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

// LinkedSpace represents one standalone Space linked to a Project, visible to
// the calling Member under strict Space ACLs, plus awareness of whether any
// Project members still lack access to the Space.
type LinkedSpace struct {
	SpaceID             string `json:"space_id"`
	Name                string `json:"name"`
	Description         string `json:"description,omitempty"`
	Visibility          string `json:"visibility"`
	DocumentCount       int    `json:"document_count"`
	CanEdit             bool   `json:"can_edit"`
	AgentWritable       bool   `json:"agent_writable"`
	MissingMembersCount int    `json:"missing_members_count,omitempty"`
	MissingOrgWide      bool   `json:"missing_org_wide,omitempty"`
	CanShareSpace       bool   `json:"can_share_space,omitempty"`
	CreatedAt           string `json:"created_at"`
}

const spaceSharedSQL = `(
	s.visibility = 'org'
	OR EXISTS (SELECT 1 FROM space_access sa WHERE sa.space_id = s.id)
)`

const spaceVisibleToUserSQL = `(
	s.owner_user_id = $2
	OR s.visibility = 'org'
	OR EXISTS (
		SELECT 1 FROM space_access sa
		WHERE sa.space_id = s.id AND (
			sa.user_id = $2
			OR (sa.team_id IS NOT NULL AND EXISTS (
				SELECT 1 FROM team_members tm WHERE tm.team_id = sa.team_id AND tm.user_id = $2
			))
		)
	)
)`

const spaceEditableByUserSQL = `(
	s.owner_user_id = $2
	OR EXISTS (
		SELECT 1 FROM space_access sa
		WHERE sa.space_id = s.id AND sa.level = 'edit' AND (
			sa.user_id = $2
			OR (sa.team_id IS NOT NULL AND EXISTS (
				SELECT 1 FROM team_members tm WHERE tm.team_id = sa.team_id AND tm.user_id = $2
			))
		)
	)
)`

const projectEditableByUserSQL = `(
	p.user_id = $2
	OR EXISTS (
		SELECT 1 FROM project_access pa
		WHERE pa.project_id = p.id AND pa.level = 'edit' AND (
			pa.user_id = $2
			OR (pa.team_id IS NOT NULL AND EXISTS (
				SELECT 1 FROM team_members tm WHERE tm.team_id = pa.team_id AND tm.user_id = $2
			))
		)
	)
)`

func notifySpaceTx(ctx context.Context, tx pgx.Tx, orgID, spaceID, action string) error {
	payload, _ := json.Marshal(map[string]any{
		"org_id":   orgID,
		"space_id": spaceID,
		"action":   action,
	})
	return db.Notify(ctx, tx, "guild_spaces", string(payload))
}

// ListLinkedSpaces returns all standalone Spaces linked to projectID that the
// caller is permitted to view (strict ACL: Spaces the caller cannot access are
// omitted). For shared Projects, each item reports whether any Project members
// still lack access to that Space and whether the caller can share the Space.
func (s *Store) ListLinkedSpaces(ctx context.Context, orgID, projectID, userID string, isAdmin bool) ([]LinkedSpace, error) {
	if !crypto.IsUUID(projectID) {
		return nil, errBadRequest("invalid project id")
	}
	var projVis, projOwner string
	err := s.pool.QueryRow(ctx,
		`SELECT p.visibility, p.user_id::text
		 FROM projects p
		 WHERE p.org_id = $1 AND p.id = $3 AND `+projectAccessibleSQL,
		orgID, userID, projectID,
	).Scan(&projVis, &projOwner)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("project not found")
	}
	if err != nil {
		return nil, err
	}

	// Collect distinct user IDs who have explicit access to this Project
	// (owner + direct user grants + members of granted teams).
	projMembers, err := s.projectExplicitMemberIDs(ctx, projectID, projOwner)
	if err != nil {
		return nil, err
	}

	rows, err := s.pool.Query(ctx,
		`SELECT s.id::text, s.name, s.description, s.visibility, s.owner_user_id::text,
		        s.agent_writable,
		        COALESCE((SELECT COUNT(*)::int FROM space_documents d WHERE d.space_id = s.id AND d.deleted_at IS NULL), 0) AS doc_count,
		        (`+spaceEditableByUserSQL+` OR ($4::boolean AND `+spaceSharedSQL+`)) AS can_edit,
		        ps.created_at
		 FROM project_spaces ps
		 JOIN spaces s ON s.id = ps.space_id AND s.org_id = $1 AND s.kind = 'standalone' AND s.deleted_at IS NULL
		 WHERE ps.project_id = $3 AND (`+spaceVisibleToUserSQL+` OR ($4::boolean AND `+spaceSharedSQL+`))
		 ORDER BY lower(s.name) ASC, ps.created_at ASC`,
		orgID, userID, projectID, isAdmin,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type scannedSpace struct {
		item       LinkedSpace
		spaceOwner string
	}
	scanned := make([]scannedSpace, 0)
	for rows.Next() {
		var item LinkedSpace
		var spaceOwner string
		var createdAt time.Time
		if err := rows.Scan(
			&item.SpaceID, &item.Name, &item.Description, &item.Visibility, &spaceOwner,
			&item.AgentWritable, &item.DocumentCount, &item.CanEdit, &createdAt,
		); err != nil {
			rows.Close()
			return nil, err
		}
		item.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
		item.CanShareSpace = isAdmin || spaceOwner == userID
		scanned = append(scanned, scannedSpace{item: item, spaceOwner: spaceOwner})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]LinkedSpace, 0, len(scanned))
	for _, row := range scanned {
		item := row.item
		if item.Visibility != "org" {
			if projVis == "org" {
				item.MissingOrgWide = true
			} else if len(projMembers) > 1 {
				missing, merr := s.countMembersMissingSpaceAccess(ctx, item.SpaceID, row.spaceOwner, projMembers)
				if merr != nil {
					return nil, merr
				}
				item.MissingMembersCount = missing
			}
		}
		out = append(out, item)
	}
	return out, nil
}

func (s *Store) projectExplicitMemberIDs(ctx context.Context, projectID, projOwner string) ([]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT DISTINCT uid::text FROM (
			SELECT $2::uuid AS uid
			UNION
			SELECT pa.user_id AS uid FROM project_access pa WHERE pa.project_id = $1 AND pa.user_id IS NOT NULL
			UNION
			SELECT tm.user_id AS uid FROM project_access pa
			JOIN team_members tm ON tm.team_id = pa.team_id
			WHERE pa.project_id = $1 AND pa.team_id IS NOT NULL
		) members`,
		projectID, projOwner,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		ids = append(ids, uid)
	}
	return ids, rows.Err()
}

func (s *Store) countMembersMissingSpaceAccess(ctx context.Context, spaceID, spaceOwner string, memberIDs []string) (int, error) {
	if len(memberIDs) == 0 {
		return 0, nil
	}
	var missing int
	err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*)::int
		 FROM unnest($3::uuid[]) AS m(uid)
		 WHERE m.uid <> $2::uuid
		   AND NOT EXISTS (
		     SELECT 1 FROM space_access sa
		     WHERE sa.space_id = $1::uuid AND (
		       sa.user_id = m.uid
		       OR (sa.team_id IS NOT NULL AND EXISTS (
		         SELECT 1 FROM team_members tm WHERE tm.team_id = sa.team_id AND tm.user_id = m.uid
		       ))
		     )
		   )`,
		spaceID, spaceOwner, memberIDs,
	).Scan(&missing)
	return missing, err
}

// LinkSpace links an accessible standalone Space to a Project the caller can edit.
// Strict ACL: linking never widens the Space's own permissions.
func (s *Store) LinkSpace(ctx context.Context, orgID, projectID, spaceID, userID string, isAdmin bool) (*LinkedSpace, error) {
	if !crypto.IsUUID(projectID) || !crypto.IsUUID(spaceID) {
		return nil, errBadRequest("invalid project_id or space_id")
	}
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var projOwner, projVis string
		var projEditable, hasAnyGrant bool
		err := tx.QueryRow(ctx,
			`SELECT p.user_id::text, p.visibility, (`+projectEditableByUserSQL+` OR $4::boolean),
			        EXISTS (SELECT 1 FROM project_access g WHERE g.project_id = p.id)
			 FROM projects p
			 WHERE p.org_id = $1 AND p.id = $3 AND p.archived_at IS NULL AND `+projectAccessibleSQL,
			orgID, userID, projectID, isAdmin,
		).Scan(&projOwner, &projVis, &projEditable, &hasAnyGrant)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("project not found")
		}
		if err != nil {
			return err
		}
		if !projEditable {
			return errForbidden("you do not have permission to edit this project")
		}

		var kind string
		err = tx.QueryRow(ctx,
			`SELECT s.kind FROM spaces s
			 WHERE s.org_id = $1 AND s.id = $3 AND s.deleted_at IS NULL AND (`+spaceVisibleToUserSQL+` OR ($4::boolean AND `+spaceSharedSQL+`))`,
			orgID, userID, spaceID, isAdmin,
		).Scan(&kind)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("space not found")
		}
		if err != nil {
			return err
		}
		if kind != "standalone" {
			return errBadRequest("only standalone spaces can be linked to a project")
		}

		if _, err := tx.Exec(ctx,
			`INSERT INTO project_spaces (project_id, space_id, added_by_user_id)
			 VALUES ($1::uuid, $2::uuid, $3::uuid)
			 ON CONFLICT (project_id, space_id) DO NOTHING`,
			projectID, spaceID, userID,
		); err != nil {
			return err
		}
		notifyTarget := projOwner
		if projVis == "org" || hasAnyGrant {
			notifyTarget = ""
		}
		return notifyProjectsTx(ctx, tx, orgID, notifyTarget, projectID, "updated")
	})
	if err != nil {
		return nil, err
	}
	linked, err := s.ListLinkedSpaces(ctx, orgID, projectID, userID, isAdmin)
	if err != nil {
		return nil, err
	}
	for i := range linked {
		if linked[i].SpaceID == spaceID {
			return &linked[i], nil
		}
	}
	return nil, errNotFound("linked space not found")
}

// UnlinkSpace detaches a Space from a Project without deleting the Space.
func (s *Store) UnlinkSpace(ctx context.Context, orgID, projectID, spaceID, userID string, isAdmin bool) error {
	if !crypto.IsUUID(projectID) || !crypto.IsUUID(spaceID) {
		return errBadRequest("invalid project_id or space_id")
	}
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var projOwner, projVis string
		var projEditable, hasAnyGrant bool
		err := tx.QueryRow(ctx,
			`SELECT p.user_id::text, p.visibility, (`+projectEditableByUserSQL+` OR $4::boolean),
			        EXISTS (SELECT 1 FROM project_access g WHERE g.project_id = p.id)
			 FROM projects p
			 WHERE p.org_id = $1 AND p.id = $3 AND `+projectAccessibleSQL,
			orgID, userID, projectID, isAdmin,
		).Scan(&projOwner, &projVis, &projEditable, &hasAnyGrant)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("project not found")
		}
		if err != nil {
			return err
		}
		if !projEditable {
			return errForbidden("you do not have permission to edit this project")
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM project_spaces WHERE project_id = $1::uuid AND space_id = $2::uuid`,
			projectID, spaceID,
		); err != nil {
			return err
		}
		notifyTarget := projOwner
		if projVis == "org" || hasAnyGrant {
			notifyTarget = ""
		}
		return notifyProjectsTx(ctx, tx, orgID, notifyTarget, projectID, "updated")
	})
}

// ShareSpaceWithProject additively shares a linked Space with every member/team
// who has access to the Project (or org-wide if the Project is org-visible).
// Existing Space grants are preserved and never downgraded.
// Requires the caller to own the Space or be an org admin.
func (s *Store) ShareSpaceWithProject(ctx context.Context, orgID, projectID, spaceID, userID string, isAdmin bool) (*LinkedSpace, error) {
	if !crypto.IsUUID(projectID) || !crypto.IsUUID(spaceID) {
		return nil, errBadRequest("invalid project_id or space_id")
	}
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var projOwner, projVis string
		var hasAnyGrant bool
		err := tx.QueryRow(ctx,
			`SELECT p.user_id::text, p.visibility,
			        EXISTS (SELECT 1 FROM project_access g WHERE g.project_id = p.id)
			 FROM projects p
			 WHERE p.org_id = $1 AND p.id = $3 AND `+projectAccessibleSQL,
			orgID, userID, projectID,
		).Scan(&projOwner, &projVis, &hasAnyGrant)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("project not found")
		}
		if err != nil {
			return err
		}

		var spaceOwner, spaceKind string
		var spaceShared bool
		err = tx.QueryRow(ctx,
			`SELECT s.owner_user_id::text, s.kind, `+spaceSharedSQL+` AS is_shared
			 FROM project_spaces ps
			 JOIN spaces s ON s.id = ps.space_id AND s.org_id = $1 AND s.deleted_at IS NULL
			 WHERE ps.project_id = $2::uuid AND ps.space_id = $3::uuid`,
			orgID, projectID, spaceID,
		).Scan(&spaceOwner, &spaceKind, &spaceShared)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("linked space not found")
		}
		if err != nil {
			return err
		}
		if spaceKind != "standalone" {
			return errBadRequest("only standalone spaces can be shared")
		}
		if spaceOwner != userID && !spaceShared {
			return errNotFound("linked space not found")
		}
		if !isAdmin && spaceOwner != userID {
			return errForbidden("only the space owner or an organization admin can share this space")
		}

		if projVis == "org" {
			if _, err := tx.Exec(ctx,
				`UPDATE spaces SET visibility = 'org', updated_at = now() WHERE id = $1::uuid AND org_id = $2::uuid`,
				spaceID, orgID,
			); err != nil {
				return err
			}
		}
		// Grant the Project owner edit access to the Space if different from Space owner.
		if projOwner != spaceOwner {
			if _, err := tx.Exec(ctx,
				`INSERT INTO space_access (space_id, user_id, level)
				 VALUES ($1::uuid, $2::uuid, 'edit')
				 ON CONFLICT (space_id, user_id) WHERE user_id IS NOT NULL
				 DO UPDATE SET level = CASE WHEN space_access.level = 'edit' THEN 'edit' ELSE EXCLUDED.level END`,
				spaceID, projOwner,
			); err != nil {
				return err
			}
		}
		// Copy direct user grants from project_access (strictly additive, never downgrades).
		if _, err := tx.Exec(ctx,
			`INSERT INTO space_access (space_id, user_id, level)
			 SELECT $1::uuid, pa.user_id, pa.level
			 FROM project_access pa
			 WHERE pa.project_id = $2::uuid AND pa.user_id IS NOT NULL AND pa.user_id <> $3::uuid
			 ON CONFLICT (space_id, user_id) WHERE user_id IS NOT NULL
			 DO UPDATE SET level = CASE WHEN space_access.level = 'edit' THEN 'edit' ELSE EXCLUDED.level END`,
			spaceID, projectID, spaceOwner,
		); err != nil {
			return err
		}
		// Copy team grants from project_access (strictly additive, never downgrades).
		if _, err := tx.Exec(ctx,
			`INSERT INTO space_access (space_id, team_id, level)
			 SELECT $1::uuid, pa.team_id, pa.level
			 FROM project_access pa
			 WHERE pa.project_id = $2::uuid AND pa.team_id IS NOT NULL
			 ON CONFLICT (space_id, team_id) WHERE team_id IS NOT NULL
			 DO UPDATE SET level = CASE WHEN space_access.level = 'edit' THEN 'edit' ELSE EXCLUDED.level END`,
			spaceID, projectID,
		); err != nil {
			return err
		}

		if err := notifySpaceTx(ctx, tx, orgID, spaceID, "updated"); err != nil {
			return err
		}
		notifyTarget := projOwner
		if projVis == "org" || hasAnyGrant {
			notifyTarget = ""
		}
		return notifyProjectsTx(ctx, tx, orgID, notifyTarget, projectID, "updated")
	})
	if err != nil {
		return nil, err
	}
	linked, err := s.ListLinkedSpaces(ctx, orgID, projectID, userID, isAdmin)
	if err != nil {
		return nil, err
	}
	for i := range linked {
		if linked[i].SpaceID == spaceID {
			return &linked[i], nil
		}
	}
	return nil, errNotFound("linked space not found")
}
