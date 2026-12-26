package projects

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

// LocalFolderLink is one approved local folder on a Member-owned Machine
// linked to a Project. Project members see the link, but only the root owner's
// Turns can act in the folder; non-owners receive no path or Machine details.
type LocalFolderLink struct {
	RootID      string `json:"root_id"`
	OwnerUserID string `json:"owner_user_id"`
	OwnerLabel  string `json:"owner_label"`
	Label       string `json:"label"`
	Mine        bool   `json:"mine"`
	Folder      string `json:"folder,omitempty"`
	MachineID   string `json:"machine_id,omitempty"`
	MachineName string `json:"machine_name,omitempty"`
	CreatedAt   string `json:"created_at"`
}

func (s *Store) queryLocalFolders(ctx context.Context, projectIDs []string, userID string) (map[string][]LocalFolderLink, error) {
	out := make(map[string][]LocalFolderLink, len(projectIDs))
	if len(projectIDs) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT pmr.project_id::text, r.id::text, r.user_id::text,
		        COALESCE(NULLIF(u.display_name, ''), u.email, '') AS owner_label,
		        r.label, r.folder, r.machine_id,
		        COALESCE(NULLIF(btrim(m.label), ''), NULLIF(btrim(m.device_name), ''), r.machine_id) AS machine_name,
		        (r.user_id = $2::uuid) AS mine,
		        pmr.created_at
		 FROM project_machine_roots pmr
		 JOIN machine_roots r ON r.id = pmr.root_id
		 JOIN users u ON u.id = r.user_id
		 LEFT JOIN machines m
		   ON m.machine_id = r.machine_id AND m.org_id = r.org_id AND m.user_id = r.user_id
		 WHERE pmr.project_id = ANY($1::uuid[])
		 ORDER BY lower(COALESCE(NULLIF(r.label, ''), r.folder)) ASC, pmr.created_at ASC`,
		projectIDs, userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var pid string
		var item LocalFolderLink
		var rawLabel string
		var createdAt time.Time
		if err := rows.Scan(
			&pid, &item.RootID, &item.OwnerUserID, &item.OwnerLabel,
			&rawLabel, &item.Folder, &item.MachineID, &item.MachineName,
			&item.Mine, &createdAt,
		); err != nil {
			return nil, err
		}
		item.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
		if item.Mine {
			item.Label = rawLabel
			if item.Label == "" {
				item.Label = FolderBasename(item.Folder)
			}
		} else {
			item.Label = rawLabel
			if item.Label == "" {
				item.Label = "Local folder"
			}
			item.Folder = ""
			item.MachineID = ""
			item.MachineName = ""
		}
		out[pid] = append(out[pid], item)
	}
	return out, rows.Err()
}

func (s *Store) hydrateLocalFolders(ctx context.Context, projectIDs []string, userID string, list []ProjectRow) error {
	byProject, err := s.queryLocalFolders(ctx, projectIDs, userID)
	if err != nil {
		return err
	}
	for i := range list {
		links := byProject[list[i].ID]
		list[i].LocalFolderCount = len(links)
		if len(links) > 0 {
			list[i].LocalFolders = links
		}
	}
	return nil
}

// LookupOwnedLocalFolder resolves the display label and folder path of one
// Member-owned approved machine root (strictly scoped to orgID and userID).
func (s *Store) LookupOwnedLocalFolder(ctx context.Context, orgID, userID, rootID string) (label, folder string, found bool, err error) {
	if !crypto.IsUUID(rootID) {
		return "", "", false, nil
	}
	var rawLabel, rawFolder string
	err = s.pool.QueryRow(ctx,
		`SELECT label, folder FROM machine_roots
		 WHERE id = $1::uuid AND org_id = $2 AND user_id = $3`,
		rootID, orgID, userID,
	).Scan(&rawLabel, &rawFolder)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	label = strings.TrimSpace(rawLabel)
	if label == "" {
		label = FolderBasename(rawFolder)
	}
	return label, rawFolder, true, nil
}

// ListLocalFolders returns the local folder links of an accessible Project.
func (s *Store) ListLocalFolders(ctx context.Context, orgID, projectID, userID string, isAdmin bool) ([]LocalFolderLink, error) {
	if !crypto.IsUUID(projectID) {
		return nil, errBadRequest("invalid project id")
	}
	var exists bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (
		   SELECT 1 FROM projects p
		   WHERE p.org_id = $1 AND p.id = $3 AND `+projectAccessibleSQL+`
		 )`,
		orgID, userID, projectID,
	).Scan(&exists)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, errNotFound("project not found")
	}
	byProject, err := s.queryLocalFolders(ctx, []string{projectID}, userID)
	if err != nil {
		return nil, err
	}
	links := byProject[projectID]
	if links == nil {
		links = []LocalFolderLink{}
	}
	return links, nil
}

// LinkLocalFolder links one of the caller's own approved machine roots to an
// accessible Project. Project read access suffices: the link is the caller's own.
func (s *Store) LinkLocalFolder(ctx context.Context, orgID, projectID, rootID, userID string, isAdmin bool) (*LocalFolderLink, error) {
	if !crypto.IsUUID(projectID) || !crypto.IsUUID(rootID) {
		return nil, errBadRequest("invalid project_id or root_id")
	}
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var projOwner, projVis string
		var hasAnyGrant bool
		err := tx.QueryRow(ctx,
			`SELECT p.user_id::text, p.visibility,
			        EXISTS (SELECT 1 FROM project_access g WHERE g.project_id = p.id)
			 FROM projects p
			 WHERE p.org_id = $1 AND p.id = $3 AND p.archived_at IS NULL AND `+projectAccessibleSQL,
			orgID, userID, projectID,
		).Scan(&projOwner, &projVis, &hasAnyGrant)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("project not found")
		}
		if err != nil {
			return err
		}

		var owned string
		err = tx.QueryRow(ctx,
			`SELECT id::text FROM machine_roots
			 WHERE id = $1::uuid AND org_id = $2 AND user_id = $3`,
			rootID, orgID, userID,
		).Scan(&owned)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such local folder")
		}
		if err != nil {
			return err
		}

		if _, err := tx.Exec(ctx,
			`INSERT INTO project_machine_roots (project_id, root_id)
			 VALUES ($1::uuid, $2::uuid)
			 ON CONFLICT (project_id, root_id) DO NOTHING`,
			projectID, rootID,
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
	links, err := s.ListLocalFolders(ctx, orgID, projectID, userID, isAdmin)
	if err != nil {
		return nil, err
	}
	for i := range links {
		if links[i].RootID == rootID {
			return &links[i], nil
		}
	}
	return nil, errNotFound("linked local folder not found")
}

// UnlinkLocalFolder detaches a local folder from a Project. A Member can unlink
// their own folder; the Project owner or an Org admin can unlink any folder.
func (s *Store) UnlinkLocalFolder(ctx context.Context, orgID, projectID, rootID, userID string, isAdmin bool) error {
	if !crypto.IsUUID(projectID) || !crypto.IsUUID(rootID) {
		return errBadRequest("invalid project_id or root_id")
	}
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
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

		var rootOwner string
		err = tx.QueryRow(ctx,
			`SELECT r.user_id::text
			 FROM project_machine_roots pmr
			 JOIN machine_roots r ON r.id = pmr.root_id AND r.org_id = $1
			 WHERE pmr.project_id = $2::uuid AND pmr.root_id = $3::uuid`,
			orgID, projectID, rootID,
		).Scan(&rootOwner)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("linked local folder not found")
		}
		if err != nil {
			return err
		}
		canManage := projOwner == userID || isAdmin
		if rootOwner != userID && !canManage {
			return errForbidden("only the folder owner or a project manager can unlink this local folder")
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM project_machine_roots WHERE project_id = $1::uuid AND root_id = $2::uuid`,
			projectID, rootID,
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
