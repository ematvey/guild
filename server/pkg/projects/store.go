package projects

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

const (
	NotifyChannelProjects  = "guild_projects"
	NotifyChannelWorkspace = "guild_workspace"

	// MaxAgentsMDBytes caps the size of AGENTS.md fetched from a paired Machine.
	MaxAgentsMDBytes = 64 * 1024
)

// APIError is a structured HTTP error returned by projects store and handlers.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string     { return e.Message }
func (e *APIError) HTTPStatus() int   { return e.Status }
func (e *APIError) ErrorCode() string { return e.Code }

func errBadRequest(msg string) *APIError { return &APIError{http.StatusBadRequest, "bad_request", msg} }
func errForbidden(msg string) *APIError  { return &APIError{http.StatusForbidden, "forbidden", msg} }
func errNotFound(msg string) *APIError   { return &APIError{http.StatusNotFound, "not_found", msg} }
func errConflict(code, msg string) *APIError {
	return &APIError{http.StatusConflict, code, msg}
}
func errInternal(msg string) *APIError { return &APIError{http.StatusInternalServerError, "internal", msg} }

const (
	maxProjectDescriptionRunes  = 500
	maxProjectInstructionsRunes = 32000
)

// ProjectRow is a Project joined with its Machine's durable label, workspace Space ID,
// standing description/instructions, and caller-resolved sharing metadata.
type ProjectRow struct {
	ID           string  `json:"id"`
	OrgID        string  `json:"-"`
	UserID       string  `json:"-"`
	Name         string  `json:"name"`
	Description  string  `json:"description,omitempty"`
	Instructions string  `json:"instructions,omitempty"`
	Visibility   string  `json:"visibility,omitempty"`
	AccessLevel  string  `json:"access_level,omitempty"`
	CanManage    *bool   `json:"can_manage,omitempty"`
	Shared       bool    `json:"shared,omitempty"`
	ShareSummary string  `json:"share_summary,omitempty"`
	MemberCount      int     `json:"member_count,omitempty"`
	DocCount         int     `json:"doc_count,omitempty"`
	LinkedSpaceCount int     `json:"linked_space_count,omitempty"`
	ChatCount        int     `json:"chat_count,omitempty"`
	Folder           string  `json:"folder"`
	MachineID    string  `json:"machine_id"`
	MachineLabel *string `json:"machine_label"`
	SpaceID      *string `json:"space_id,omitempty"`
	CreatedAt    string  `json:"created_at"`
	ArchivedAt   *string `json:"archived_at,omitempty"`
	PinnedAt     *string `json:"pinned_at,omitempty"`
	PinRank      *int    `json:"pin_rank,omitempty"`
}

// CreateOptions holds fields for creating a Project.
type CreateOptions struct {
	Name         string
	Description  string
	Instructions string
	Folder       string
	MachineID    string
	SpaceIDs     []string
	IsAdmin      bool
}

// UpdatePatch holds optional fields for updating a Project.
type UpdatePatch struct {
	Name         *string
	Description  *string
	Instructions *string
	Folder       *string
	MachineID    *string
	Archived     *bool
	Pinned       *bool
}

// MachineFileReader reads a relative file from a paired Machine's bound Project folder.
type MachineFileReader interface {
	ReadProjectFile(ctx context.Context, machineID, orgID, workdir, relPath string) ([]byte, error)
}

// FolderBasename extracts the display name for a folder path (POSIX or Windows).
func FolderBasename(folder string) string {
	trimmed := strings.TrimRight(folder, `\/`)
	if trimmed == "" {
		return folder
	}
	parts := strings.FieldsFunc(trimmed, func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) == 0 {
		return trimmed
	}
	return parts[len(parts)-1]
}

// Store manages Member-owned Projects in PostgreSQL.
type Store struct {
	pool      *pgxpool.Pool
	purgeKeys func(ctx context.Context, keys []string)
}

// NewStore creates a projects Store.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// WithObjectPurger attaches a post-commit S3 object key purger invoked when deleting a Project
// removes its project-owned workspace Space and associated documents/assets.
func (s *Store) WithObjectPurger(fn func(ctx context.Context, keys []string)) {
	s.purgeKeys = fn
}

const projectSelectColumns = `
	p.id::text, p.org_id::text, p.user_id::text, p.name,
	p.description, p.instructions, p.visibility,
	p.folder, p.machine_id,
	NULLIF(COALESCE(m.label, p.machine_id), '') AS machine_label,
	p.space_id::text,
	COALESCE((SELECT COUNT(*)::int FROM space_documents d WHERE d.space_id = p.space_id AND d.deleted_at IS NULL), 0) AS doc_count,
	p.created_at, p.archived_at, p.pinned_at, p.pin_rank
`

const projectSelectFrom = `projects p LEFT JOIN machines m ON m.machine_id = p.machine_id AND p.machine_id <> ''`

const projectAccessibleSQL = `(
	p.user_id = $2
	OR p.visibility = 'org'
	OR EXISTS (
		SELECT 1 FROM project_access g
		WHERE g.project_id = p.id AND (
			g.user_id = $2
			OR (g.team_id IS NOT NULL AND EXISTS (
				SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = $2
			))
		)
	)
)`

func scanProject(row pgx.Row) (*ProjectRow, error) {
	var p ProjectRow
	var createdAt time.Time
	var archivedAt *time.Time
	var pinnedAt *time.Time
	err := row.Scan(
		&p.ID, &p.OrgID, &p.UserID, &p.Name,
		&p.Description, &p.Instructions, &p.Visibility,
		&p.Folder, &p.MachineID,
		&p.MachineLabel, &p.SpaceID, &p.DocCount,
		&createdAt, &archivedAt, &pinnedAt, &p.PinRank,
	)
	if err != nil {
		return nil, err
	}
	p.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	if archivedAt != nil {
		s := archivedAt.UTC().Format(time.RFC3339Nano)
		p.ArchivedAt = &s
	}
	if pinnedAt != nil {
		s := pinnedAt.UTC().Format(time.RFC3339Nano)
		p.PinnedAt = &s
	}
	return &p, nil
}

func (s *Store) hydrateProjectsAccess(ctx context.Context, userID string, isAdmin bool, list []ProjectRow) error {
	if len(list) == 0 {
		return nil
	}
	ids := make([]string, 0, len(list))
	for i := range list {
		ids = append(ids, list[i].ID)
	}

	type grantInfo struct {
		label   string
		level   string
		matches bool
	}
	byProject := make(map[string][]grantInfo, len(ids))
	rows, err := s.pool.Query(ctx,
		`SELECT g.project_id::text,
		        g.level,
		        COALESCE(t.name, COALESCE(NULLIF(u.display_name, ''), u.email), '') AS label,
		        (
		          g.user_id = $2::uuid
		          OR (g.team_id IS NOT NULL AND EXISTS (
		            SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = $2::uuid
		          ))
		        ) AS matches_caller
		 FROM project_access g
		 LEFT JOIN users u ON u.id = g.user_id
		 LEFT JOIN teams t ON t.id = g.team_id
		 WHERE g.project_id = ANY($1::uuid[])
		 ORDER BY t.name NULLS LAST, u.display_name NULLS LAST, u.email`,
		ids, userID,
	)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var pid, level, label string
		var matches bool
		if err := rows.Scan(&pid, &level, &label, &matches); err != nil {
			return err
		}
		byProject[pid] = append(byProject[pid], grantInfo{label: label, level: level, matches: matches})
	}
	if err := rows.Err(); err != nil {
		return err
	}

	linkedCounts := make(map[string]int, len(ids))
	lrows, err := s.pool.Query(ctx,
		`SELECT ps.project_id::text, COUNT(*)::int
		 FROM project_spaces ps
		 JOIN spaces s ON s.id = ps.space_id AND s.kind = 'standalone'
		 WHERE ps.project_id = ANY($1::uuid[]) AND `+spaceVisibleToUserSQL+`
		 GROUP BY ps.project_id`,
		ids, userID,
	)
	if err != nil {
		return err
	}
	for lrows.Next() {
		var pid string
		var cnt int
		if err := lrows.Scan(&pid, &cnt); err != nil {
			lrows.Close()
			return err
		}
		linkedCounts[pid] = cnt
	}
	lrows.Close()
	if err := lrows.Err(); err != nil {
		return err
	}

	chatCounts := make(map[string]int, len(ids))
	crows, err := s.pool.Query(ctx,
		`SELECT c.project_id::text, COUNT(*)::int
		 FROM chats c
		 WHERE c.project_id = ANY($1::uuid[])
		   AND c.user_id = $2
		   AND c.deleted_at IS NULL
		   AND c.archived_at IS NULL
		   AND c.internal = FALSE
		   AND c.type = 'user'
		   AND c.parent_chat_id IS NULL
		   AND c.subagent_run_id IS NULL
		 GROUP BY c.project_id`,
		ids, userID,
	)
	if err != nil {
		return err
	}
	for crows.Next() {
		var pid string
		var cnt int
		if err := crows.Scan(&pid, &cnt); err != nil {
			crows.Close()
			return err
		}
		chatCounts[pid] = cnt
	}
	crows.Close()
	if err := crows.Err(); err != nil {
		return err
	}

	for i := range list {
		p := &list[i]
		p.LinkedSpaceCount = linkedCounts[p.ID]
		p.ChatCount = chatCounts[p.ID]
		grants := byProject[p.ID]
		isOwner := p.UserID == userID
		if isOwner {
			p.AccessLevel = "owner"
		} else {
			level := "read"
			for _, g := range grants {
				if g.matches && g.level == "edit" {
					level = "edit"
					break
				}
			}
			p.AccessLevel = level
			// Never leak the owner's local Machine or folder path to collaborators.
			p.Folder = ""
			p.MachineID = ""
			p.MachineLabel = nil
			p.PinnedAt = nil
			p.PinRank = nil
		}
		canManage := isOwner || isAdmin
		p.CanManage = &canManage

		if p.Visibility == "org" {
			p.Shared = true
			p.ShareSummary = "Everyone in org"
			p.MemberCount = 1 + len(grants)
		} else if len(grants) > 0 {
			p.Shared = true
			p.MemberCount = 1 + len(grants)
			labels := make([]string, 0, len(grants))
			for _, g := range grants {
				if g.label != "" {
					labels = append(labels, g.label)
				}
			}
			if len(labels) <= 3 {
				p.ShareSummary = strings.Join(labels, ", ")
			} else {
				p.ShareSummary = fmt.Sprintf("%s and %d more", strings.Join(labels[:2], ", "), len(labels)-2)
			}
		} else {
			p.Shared = false
			p.MemberCount = 1
			p.ShareSummary = ""
		}
	}
	return nil
}

func lockBindableMachine(ctx context.Context, tx pgx.Tx, machineID, userID, orgID string) error {
	var id string
	err := tx.QueryRow(ctx,
		`SELECT machine_id FROM machines WHERE machine_id = $1 AND user_id = $2 AND org_id = $3 FOR UPDATE`,
		machineID, userID, orgID,
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return errBadRequest("unknown machine")
	}
	return err
}

func notifyProjectsTx(ctx context.Context, tx pgx.Tx, orgID, userID, projectID, action string) error {
	payload, _ := json.Marshal(map[string]string{
		"org_id":     orgID,
		"user_id":    userID,
		"project_id": projectID,
		"action":     action,
	})
	if err := db.Notify(ctx, tx, NotifyChannelProjects, string(payload)); err != nil {
		return err
	}
	if userID != "" {
		wsPayload, _ := json.Marshal(map[string]any{
			"org_id":  orgID,
			"user_id": userID,
			"parts":   []string{"projects"},
		})
		return db.Notify(ctx, tx, NotifyChannelWorkspace, string(wsPayload))
	}
	return nil
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// Create creates a new Member-owned Project (either cloud-only or bound to a paired Machine).
func (s *Store) Create(ctx context.Context, orgID, userID, name, folder, machineID string) (*ProjectRow, error) {
	return s.CreateWithOptions(ctx, orgID, userID, CreateOptions{
		Name:      name,
		Folder:    folder,
		MachineID: machineID,
	})
}

// CreateWithOptions creates a new Project with optional description, instructions, Machine binding,
// and initial linked standalone Spaces.
func (s *Store) CreateWithOptions(ctx context.Context, orgID, userID string, opts CreateOptions) (*ProjectRow, error) {
	folder := strings.TrimSpace(opts.Folder)
	machineID := strings.TrimSpace(opts.MachineID)
	name := strings.TrimSpace(opts.Name)
	description := strings.TrimSpace(opts.Description)
	instructions := strings.TrimSpace(opts.Instructions)

	if utf8.RuneCountInString(description) > maxProjectDescriptionRunes {
		return nil, errBadRequest("description is too long")
	}
	if utf8.RuneCountInString(instructions) > maxProjectInstructionsRunes {
		return nil, errBadRequest("instructions are too long")
	}

	if (folder == "") != (machineID == "") {
		return nil, errBadRequest("folder and machine_id must both be provided")
	}
	isMachineProject := folder != "" && machineID != ""
	if isMachineProject {
		if name == "" {
			name = FolderBasename(folder)
		}
	} else {
		if name == "" {
			return nil, errBadRequest("name is required")
		}
	}

	seenSpaces := make(map[string]struct{}, len(opts.SpaceIDs))
	spaceIDs := make([]string, 0, len(opts.SpaceIDs))
	for _, raw := range opts.SpaceIDs {
		sid := strings.TrimSpace(raw)
		if sid == "" {
			continue
		}
		if !crypto.IsUUID(sid) {
			return nil, errBadRequest("invalid space_id")
		}
		if _, dup := seenSpaces[sid]; dup {
			continue
		}
		seenSpaces[sid] = struct{}{}
		spaceIDs = append(spaceIDs, sid)
	}

	id := crypto.UUIDv7()
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if isMachineProject {
			if err := lockBindableMachine(ctx, tx, machineID, userID, orgID); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO projects (id, org_id, user_id, name, description, instructions, folder, machine_id)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			id, orgID, userID, name, description, instructions, folder, machineID,
		)
		if err != nil {
			if isUniqueViolation(err) {
				return errConflict("folder_taken", "a project for this folder already exists on this machine")
			}
			return err
		}
		for _, sid := range spaceIDs {
			var allowed bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (
				   SELECT 1 FROM spaces s
				   WHERE s.id = $1::uuid AND s.org_id = $3 AND s.kind = 'standalone' AND s.deleted_at IS NULL
				     AND ($4 OR `+spaceVisibleToUserSQL+`)
				 )`,
				sid, userID, orgID, opts.IsAdmin,
			).Scan(&allowed); err != nil {
				return err
			}
			if !allowed {
				return errNotFound("no such space")
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO project_spaces (project_id, space_id, added_by_user_id)
				 VALUES ($1::uuid, $2::uuid, $3::uuid)
				 ON CONFLICT (project_id, space_id) DO NOTHING`,
				id, sid, userID,
			); err != nil {
				return err
			}
		}
		if isMachineProject {
			if _, err := tx.Exec(ctx,
				`INSERT INTO machine_roots (org_id, user_id, machine_id, label, folder)
				 VALUES ($1, $2, $3, $4, $5)
				 ON CONFLICT (org_id, user_id, machine_id, folder) DO NOTHING`,
				orgID, userID, machineID, name, folder,
			); err != nil {
				return err
			}
		}
		return notifyProjectsTx(ctx, tx, orgID, userID, id, "created")
	})
	if err != nil {
		return nil, err
	}
	return s.GetForCaller(ctx, orgID, id, userID, opts.IsAdmin)
}

// EnsureSpace resolves a linked standalone Space for the project (or a legacy space_id if present).
// Projects no longer auto-create hidden project-owned Spaces.
func (s *Store) EnsureSpace(ctx context.Context, orgID, projectID, userID string) (string, error) {
	var existingSpaceID *string
	err := s.pool.QueryRow(ctx,
		`SELECT p.space_id::text
		 FROM projects p
		 WHERE p.org_id = $1 AND p.id = $3 AND `+projectAccessibleSQL,
		orgID, userID, projectID,
	).Scan(&existingSpaceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errNotFound("no such project")
	}
	if err != nil {
		return "", err
	}
	if existingSpaceID != nil && *existingSpaceID != "" {
		return *existingSpaceID, nil
	}
	var linkedSpaceID string
	err = s.pool.QueryRow(ctx,
		`SELECT ps.space_id::text
		 FROM project_spaces ps
		 JOIN spaces s ON s.id = ps.space_id AND s.org_id = $1 AND s.kind = 'standalone' AND s.deleted_at IS NULL
		 WHERE ps.project_id = $3::uuid AND `+spaceVisibleToUserSQL+`
		 ORDER BY ps.created_at ASC
		 LIMIT 1`,
		orgID, userID, projectID,
	).Scan(&linkedSpaceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errNotFound("no space linked to project")
	}
	if err != nil {
		return "", err
	}
	return linkedSpaceID, nil
}

// List returns the Member's owned and shared active Projects (or owned archived Projects).
func (s *Store) List(ctx context.Context, orgID, userID string, archived bool) ([]ProjectRow, error) {
	return s.ListForCaller(ctx, orgID, userID, false, archived)
}

// ListForCaller returns Projects visible to (userID, isAdmin), with access metadata hydrated.
func (s *Store) ListForCaller(ctx context.Context, orgID, userID string, isAdmin, archived bool) ([]ProjectRow, error) {
	var query string
	if archived {
		query = fmt.Sprintf(
			`SELECT %s FROM %s WHERE p.org_id = $1 AND p.user_id = $2 AND p.archived_at IS NOT NULL ORDER BY p.archived_at DESC`,
			projectSelectColumns, projectSelectFrom,
		)
	} else {
		query = fmt.Sprintf(
			`SELECT %s FROM %s WHERE p.org_id = $1 AND p.archived_at IS NULL AND %s ORDER BY p.created_at DESC`,
			projectSelectColumns, projectSelectFrom, projectAccessibleSQL,
		)
	}
	rows, err := s.pool.Query(ctx, query, orgID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ProjectRow, 0)
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.hydrateProjectsAccess(ctx, userID, isAdmin, out); err != nil {
		return nil, err
	}
	return out, nil
}

// Get fetches one Project accessible to the Member (owned or shared).
func (s *Store) Get(ctx context.Context, orgID, projectID, userID string) (*ProjectRow, error) {
	return s.GetForCaller(ctx, orgID, projectID, userID, false)
}

// GetForCaller fetches one Project accessible to (userID, isAdmin) with sharing metadata hydrated.
// Private unshared Projects stay strictly owner-scoped (no admin bypass).
func (s *Store) GetForCaller(ctx context.Context, orgID, projectID, userID string, isAdmin bool) (*ProjectRow, error) {
	row := s.pool.QueryRow(ctx,
		fmt.Sprintf(`SELECT %s FROM %s WHERE p.org_id = $1 AND p.id = $3 AND %s`,
			projectSelectColumns, projectSelectFrom, projectAccessibleSQL),
		orgID, userID, projectID,
	)
	p, err := scanProject(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such project")
	}
	if err != nil {
		return nil, err
	}
	slice := []ProjectRow{*p}
	if err := s.hydrateProjectsAccess(ctx, userID, isAdmin, slice); err != nil {
		return nil, err
	}
	return &slice[0], nil
}

// GetByID fetches a Project by its UUID without an owner filter (for internal lookups).
func (s *Store) GetByID(ctx context.Context, projectID string) (*ProjectRow, error) {
	row := s.pool.QueryRow(ctx,
		fmt.Sprintf(`SELECT %s FROM %s WHERE p.id = $1`, projectSelectColumns, projectSelectFrom),
		projectID,
	)
	p, err := scanProject(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such project")
	}
	return p, err
}

// Update modifies editable fields on an owned or edit-shared Project and keeps bound chats synced.
func (s *Store) Update(ctx context.Context, orgID, projectID, userID string, patch UpdatePatch) (*ProjectRow, error) {
	if patch.Name != nil {
		trimmed := strings.TrimSpace(*patch.Name)
		if trimmed == "" {
			patch.Name = nil
		} else {
			patch.Name = &trimmed
		}
	}
	if patch.Description != nil {
		trimmed := strings.TrimSpace(*patch.Description)
		if utf8.RuneCountInString(trimmed) > maxProjectDescriptionRunes {
			return nil, errBadRequest("description is too long")
		}
		patch.Description = &trimmed
	}
	if patch.Instructions != nil {
		trimmed := strings.TrimSpace(*patch.Instructions)
		if utf8.RuneCountInString(trimmed) > maxProjectInstructionsRunes {
			return nil, errBadRequest("instructions are too long")
		}
		patch.Instructions = &trimmed
	}
	if patch.Folder != nil {
		trimmed := strings.TrimSpace(*patch.Folder)
		if trimmed == "" {
			patch.Folder = nil
		} else {
			patch.Folder = &trimmed
		}
	}
	if patch.MachineID != nil {
		trimmed := strings.TrimSpace(*patch.MachineID)
		if trimmed == "" {
			return nil, errBadRequest("unknown machine")
		}
		patch.MachineID = &trimmed
	}

	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var ownerID, curMachineID, curFolder, curVis string
		var hasEditGrant, hasAnyGrant bool
		err := tx.QueryRow(ctx,
			`SELECT p.user_id::text, p.machine_id, p.folder, p.visibility,
			        EXISTS (
			          SELECT 1 FROM project_access g
			          WHERE g.project_id = p.id AND g.level = 'edit' AND (
			            g.user_id = $2
			            OR (g.team_id IS NOT NULL AND EXISTS (
			              SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = $2
			            ))
			          )
			        ) AS has_edit,
			        EXISTS (SELECT 1 FROM project_access g WHERE g.project_id = p.id) AS has_any_grant
			 FROM projects p
			 WHERE p.org_id = $1 AND p.id = $3 AND `+projectAccessibleSQL+`
			 FOR UPDATE`,
			orgID, userID, projectID,
		).Scan(&ownerID, &curMachineID, &curFolder, &curVis, &hasEditGrant, &hasAnyGrant)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such project")
		}
		if err != nil {
			return err
		}
		isOwner := ownerID == userID
		if !isOwner && !hasEditGrant {
			return errForbidden("you do not have permission to edit this project")
		}
		if !isOwner && (patch.Folder != nil || patch.MachineID != nil || patch.Archived != nil || patch.Pinned != nil) {
			return errForbidden("only the project owner can change machine binding, archive, or pin settings")
		}
		if patch.MachineID != nil {
			if err := lockBindableMachine(ctx, tx, *patch.MachineID, userID, orgID); err != nil {
				return err
			}
		}
		nextMachineID := curMachineID
		if patch.MachineID != nil {
			nextMachineID = *patch.MachineID
		}
		nextFolder := curFolder
		if patch.Folder != nil {
			nextFolder = *patch.Folder
		}
		if (nextFolder == "") != (nextMachineID == "") {
			return errBadRequest("folder and machine_id must both be provided")
		}
		changingTarget := (patch.MachineID != nil && *patch.MachineID != curMachineID) ||
			(patch.Folder != nil && *patch.Folder != curFolder)
		if changingTarget {
			// Lock bound chats in deterministic order to serialize with Turn admission.
			if _, err := tx.Exec(ctx,
				`SELECT id FROM chats WHERE project_id = $1 ORDER BY id FOR UPDATE`,
				projectID,
			); err != nil {
				return err
			}
			var activeTurn bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (
				   SELECT 1 FROM chats c
				   JOIN turn_commands tc ON tc.chat_id = c.id
				   WHERE c.project_id = $1 AND tc.status IN ('running', 'submitted')
				 )`,
				projectID,
			).Scan(&activeTurn); err != nil {
				return err
			}
			if activeTurn {
				return errConflict("turn_in_progress", "cannot change project machine or folder while a turn is active")
			}
		}
		var updatedID string
		err = tx.QueryRow(ctx,
			`UPDATE projects SET
			   name = COALESCE($3, name),
			   description = COALESCE($4, description),
			   instructions = COALESCE($5, instructions),
			   folder = COALESCE($6, folder),
			   machine_id = COALESCE($7, machine_id),
			   archived_at = CASE
			     WHEN $8::bool IS NULL THEN archived_at
			     WHEN $8::bool THEN now()
			     ELSE NULL END,
			   pinned_at = CASE
			     WHEN $9::bool IS NULL THEN pinned_at
			     WHEN $9::bool THEN COALESCE(pinned_at, clock_timestamp())
			     ELSE NULL END,
			   pin_rank = CASE WHEN $9::bool = false THEN NULL ELSE pin_rank END,
			   updated_at = now()
			 WHERE org_id = $1 AND id = $2
			 RETURNING id::text`,
			orgID, projectID, patch.Name, patch.Description, patch.Instructions, patch.Folder, patch.MachineID, patch.Archived, patch.Pinned,
		).Scan(&updatedID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such project")
		}
		if err != nil {
			if isUniqueViolation(err) {
				return errConflict("folder_taken", "a project for this folder already exists on this machine")
			}
			return err
		}
		if patch.Name != nil {
			if _, err := tx.Exec(ctx,
				`UPDATE spaces SET name = $1, updated_at = now()
				 WHERE id = (SELECT space_id FROM projects WHERE id = $2) AND kind = 'project'`,
				*patch.Name, updatedID,
			); err != nil {
				return err
			}
		}
		if patch.MachineID != nil {
			if _, err := tx.Exec(ctx,
				`UPDATE chats SET machine_id = NULLIF(p.machine_id, ''), machine_label = NULLIF(COALESCE(m.label, p.machine_id), '')
				 FROM projects p LEFT JOIN machines m ON m.machine_id = p.machine_id AND p.machine_id <> ''
				 WHERE p.id = $1 AND chats.project_id = p.id AND chats.user_id = p.user_id`,
				updatedID,
			); err != nil {
				return err
			}
		}
		notifyTarget := userID
		if curVis == "org" || hasAnyGrant {
			notifyTarget = ""
		}
		return notifyProjectsTx(ctx, tx, orgID, notifyTarget, updatedID, "updated")
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, orgID, projectID, userID)
}

// Delete removes a Member-owned Project, its project-owned workspace Space, and unlinks referencing chats in one transaction.
// Any S3 objects belonging to the deleted Project Space are purged after the transaction commits.
func (s *Store) Delete(ctx context.Context, orgID, projectID, userID string) error {
	var s3Keys []string
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var wasShared bool
		_ = tx.QueryRow(ctx,
			`SELECT (visibility = 'org' OR EXISTS (SELECT 1 FROM project_access g WHERE g.project_id = projects.id))
			 FROM projects WHERE org_id = $1 AND id = $2 AND user_id = $3`,
			orgID, projectID, userID,
		).Scan(&wasShared)
		var spaceID *string
		err := tx.QueryRow(ctx,
			`DELETE FROM projects WHERE org_id = $1 AND id = $2 AND user_id = $3 RETURNING space_id::text`,
			orgID, projectID, userID,
		).Scan(&spaceID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such project")
		}
		if err != nil {
			return err
		}
		if spaceID != nil && *spaceID != "" {
			keys, err := collectProjectSpaceS3Keys(ctx, tx, orgID, *spaceID)
			if err != nil {
				return err
			}
			s3Keys = keys
			if _, err := tx.Exec(ctx,
				`UPDATE space_documents SET current_version_id = NULL WHERE org_id = $1::uuid AND space_id = $2::uuid`,
				orgID, *spaceID,
			); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`DELETE FROM spaces WHERE org_id = $1 AND id = $2::uuid AND kind = 'project'`,
				orgID, *spaceID,
			); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx,
			`UPDATE chats SET project_id = NULL, machine_id = NULL, machine_label = NULL WHERE project_id = $1`,
			projectID,
		); err != nil {
			return err
		}
		notifyTarget := userID
		if wasShared {
			notifyTarget = ""
		}
		return notifyProjectsTx(ctx, tx, orgID, notifyTarget, projectID, "deleted")
	})
	if err != nil {
		return err
	}
	if len(s3Keys) > 0 && s.purgeKeys != nil {
		s.purgeKeys(ctx, s3Keys)
	}
	return nil
}

func collectProjectSpaceS3Keys(ctx context.Context, tx pgx.Tx, orgID, spaceID string) ([]string, error) {
	seen := make(map[string]struct{})
	var keys []string
	addKey := func(k string) {
		if k == "" {
			return
		}
		if _, dup := seen[k]; dup {
			return
		}
		seen[k] = struct{}{}
		keys = append(keys, k)
	}

	verRows, err := tx.Query(ctx,
		`SELECT v.original_s3_key, v.markdown_s3_key
		 FROM space_document_versions v
		 JOIN spaces s ON s.id = v.space_id
		 WHERE s.org_id = $1::uuid AND s.id = $2::uuid AND s.kind = 'project'`,
		orgID, spaceID,
	)
	if err != nil {
		return nil, err
	}
	for verRows.Next() {
		var origKey, mdKey string
		if err := verRows.Scan(&origKey, &mdKey); err != nil {
			verRows.Close()
			return nil, err
		}
		addKey(origKey)
		addKey(mdKey)
		if strings.HasSuffix(mdKey, "/converted.md") {
			addKey(strings.TrimSuffix(mdKey, "/converted.md") + "/spans.json")
		}
	}
	if err := verRows.Err(); err != nil {
		verRows.Close()
		return nil, err
	}
	verRows.Close()

	assetRows, err := tx.Query(ctx,
		`SELECT a.s3_key
		 FROM space_assets a
		 JOIN spaces s ON s.id = a.space_id
		 WHERE s.org_id = $1::uuid AND s.id = $2::uuid AND s.kind = 'project'`,
		orgID, spaceID,
	)
	if err != nil {
		return nil, err
	}
	for assetRows.Next() {
		var k string
		if err := assetRows.Scan(&k); err != nil {
			assetRows.Close()
			return nil, err
		}
		addKey(k)
	}
	if err := assetRows.Err(); err != nil {
		assetRows.Close()
		return nil, err
	}
	assetRows.Close()
	return keys, nil
}

// ReadProjectAgentsMD fetches AGENTS.md from the paired Machine's bound Project folder
// for per-Turn system instructions. Returns "" gracefully if the Project is absent,
// archived, unreadable, non-UTF8, oversized, or if the paired Machine is offline.
func (s *Store) ReadProjectAgentsMD(ctx context.Context, projectID string, machineClient MachineFileReader) string {
	return ReadProjectAgentsMD(ctx, s, projectID, machineClient)
}

// ReadProjectAgentsMD fetches AGENTS.md from the paired Machine's bound Project folder
// for per-Turn system instructions, returning "" gracefully on any absence or offline condition.
func ReadProjectAgentsMD(ctx context.Context, store *Store, projectID string, machineClient MachineFileReader) string {
	if store == nil || machineClient == nil || !crypto.IsUUID(projectID) {
		return ""
	}
	proj, err := store.GetByID(ctx, projectID)
	if err != nil || proj == nil || proj.ArchivedAt != nil || proj.MachineID == "" || proj.Folder == "" {
		return ""
	}
	data, err := machineClient.ReadProjectFile(ctx, proj.MachineID, proj.OrgID, proj.Folder, "AGENTS.md")
	if err != nil || len(data) == 0 || len(data) > MaxAgentsMDBytes {
		return ""
	}
	for _, b := range data {
		if b == 0 {
			return ""
		}
	}
	if !utf8.Valid(data) {
		return ""
	}
	return strings.TrimSpace(string(data))
}
