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
func errNotFound(msg string) *APIError   { return &APIError{http.StatusNotFound, "not_found", msg} }
func errConflict(code, msg string) *APIError {
	return &APIError{http.StatusConflict, code, msg}
}
func errInternal(msg string) *APIError { return &APIError{http.StatusInternalServerError, "internal", msg} }

// ProjectRow is a Member-owned Project joined with its Machine's durable label and workspace Space ID.
type ProjectRow struct {
	ID           string  `json:"id"`
	OrgID        string  `json:"-"`
	UserID       string  `json:"-"`
	Name         string  `json:"name"`
	Folder       string  `json:"folder"`
	MachineID    string  `json:"machine_id"`
	MachineLabel *string `json:"machine_label"`
	SpaceID      *string `json:"space_id,omitempty"`
	CreatedAt    string  `json:"created_at"`
	ArchivedAt   *string `json:"archived_at,omitempty"`
	PinnedAt     *string `json:"pinned_at,omitempty"`
	PinRank      *int    `json:"pin_rank,omitempty"`
}

// UpdatePatch holds optional fields for updating a Project.
type UpdatePatch struct {
	Name      *string
	Folder    *string
	MachineID *string
	Archived  *bool
	Pinned    *bool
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
	p.id::text, p.org_id::text, p.user_id::text, p.name, p.folder, p.machine_id,
	NULLIF(COALESCE(m.label, p.machine_id), '') AS machine_label,
	p.space_id::text,
	p.created_at, p.archived_at, p.pinned_at, p.pin_rank
`

const projectSelectFrom = `projects p LEFT JOIN machines m ON m.machine_id = p.machine_id AND p.machine_id <> ''`

func scanProject(row pgx.Row) (*ProjectRow, error) {
	var p ProjectRow
	var createdAt time.Time
	var archivedAt *time.Time
	var pinnedAt *time.Time
	err := row.Scan(
		&p.ID, &p.OrgID, &p.UserID, &p.Name, &p.Folder, &p.MachineID,
		&p.MachineLabel, &p.SpaceID, &createdAt, &archivedAt, &pinnedAt, &p.PinRank,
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
	wsPayload, _ := json.Marshal(map[string]any{
		"org_id":  orgID,
		"user_id": userID,
		"parts":   []string{"projects"},
	})
	return db.Notify(ctx, tx, NotifyChannelWorkspace, string(wsPayload))
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// Create creates a new Member-owned Project (either cloud-only or bound to a paired Machine)
// together with its dedicated project-owned workspace Space in a single transaction.
func (s *Store) Create(ctx context.Context, orgID, userID, name, folder, machineID string) (*ProjectRow, error) {
	folder = strings.TrimSpace(folder)
	machineID = strings.TrimSpace(machineID)
	name = strings.TrimSpace(name)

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

	id := crypto.UUIDv7()
	spaceID := crypto.UUIDv7()
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if isMachineProject {
			if err := lockBindableMachine(ctx, tx, machineID, userID, orgID); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO spaces (id, org_id, owner_user_id, name, description, visibility, auto_search, agent_writable, kind)
			 VALUES ($1::uuid, $2::uuid, $3::uuid, $4, '', 'private', false, true, 'project')`,
			spaceID, orgID, userID, name,
		); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO projects (id, org_id, user_id, name, folder, machine_id, space_id)
			 VALUES ($1, $2, $3, $4, $5, $6, $7::uuid)`,
			id, orgID, userID, name, folder, machineID, spaceID,
		)
		if err != nil {
			if isUniqueViolation(err) {
				return errConflict("folder_taken", "a project for this folder already exists on this machine")
			}
			return err
		}
		return notifyProjectsTx(ctx, tx, orgID, userID, id, "created")
	})
	if err != nil {
		return nil, err
	}
	return s.GetByID(ctx, id)
}

// EnsureSpace returns the project's workspace space_id, lazily creating and attaching a
// project-owned Space if the project does not yet have one.
func (s *Store) EnsureSpace(ctx context.Context, orgID, projectID, userID string) (string, error) {
	var resolvedSpaceID string
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var projName string
		var existingSpaceID *string
		err := tx.QueryRow(ctx,
			`SELECT name, space_id::text FROM projects
			 WHERE org_id = $1 AND id = $2 AND user_id = $3
			 FOR UPDATE`,
			orgID, projectID, userID,
		).Scan(&projName, &existingSpaceID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such project")
		}
		if err != nil {
			return err
		}
		if existingSpaceID != nil && *existingSpaceID != "" {
			resolvedSpaceID = *existingSpaceID
			return nil
		}

		spaceID := crypto.UUIDv7()
		if _, err := tx.Exec(ctx,
			`INSERT INTO spaces (id, org_id, owner_user_id, name, description, visibility, auto_search, agent_writable, kind)
			 VALUES ($1::uuid, $2::uuid, $3::uuid, $4, '', 'private', false, true, 'project')`,
			spaceID, orgID, userID, projName,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE projects SET space_id = $1::uuid WHERE org_id = $2 AND id = $3 AND user_id = $4`,
			spaceID, orgID, projectID, userID,
		); err != nil {
			return err
		}
		resolvedSpaceID = spaceID
		return notifyProjectsTx(ctx, tx, orgID, userID, projectID, "updated")
	})
	if err != nil {
		return "", err
	}
	return resolvedSpaceID, nil
}

// List returns the Member's live (or archived) Projects. Strictly owner-scoped.
func (s *Store) List(ctx context.Context, orgID, userID string, archived bool) ([]ProjectRow, error) {
	var query string
	if archived {
		query = fmt.Sprintf(
			`SELECT %s FROM %s WHERE p.org_id = $1 AND p.user_id = $2 AND p.archived_at IS NOT NULL ORDER BY p.archived_at DESC`,
			projectSelectColumns, projectSelectFrom,
		)
	} else {
		query = fmt.Sprintf(
			`SELECT %s FROM %s WHERE p.org_id = $1 AND p.user_id = $2 AND p.archived_at IS NULL ORDER BY p.created_at DESC`,
			projectSelectColumns, projectSelectFrom,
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
	return out, rows.Err()
}

// Get fetches one Project owned by the Member. Strictly owner-scoped (no admin bypass).
func (s *Store) Get(ctx context.Context, orgID, projectID, userID string) (*ProjectRow, error) {
	row := s.pool.QueryRow(ctx,
		fmt.Sprintf(`SELECT %s FROM %s WHERE p.org_id = $1 AND p.id = $2 AND p.user_id = $3`,
			projectSelectColumns, projectSelectFrom),
		orgID, projectID, userID,
	)
	p, err := scanProject(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such project")
	}
	return p, err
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

// Update modifies editable fields on an owned Project and keeps bound chats synced.
func (s *Store) Update(ctx context.Context, orgID, projectID, userID string, patch UpdatePatch) (*ProjectRow, error) {
	if patch.Name != nil {
		trimmed := strings.TrimSpace(*patch.Name)
		if trimmed == "" {
			patch.Name = nil
		} else {
			patch.Name = &trimmed
		}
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
		if patch.MachineID != nil {
			if err := lockBindableMachine(ctx, tx, *patch.MachineID, userID, orgID); err != nil {
				return err
			}
		}
		var curMachineID, curFolder string
		err := tx.QueryRow(ctx,
			`SELECT machine_id, folder FROM projects
			 WHERE org_id = $1 AND id = $2 AND user_id = $3
			 FOR UPDATE`,
			orgID, projectID, userID,
		).Scan(&curMachineID, &curFolder)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such project")
		}
		if err != nil {
			return err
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
			   folder = COALESCE($4, folder),
			   machine_id = COALESCE($5, machine_id),
			   archived_at = CASE
			     WHEN $6::bool IS NULL THEN archived_at
			     WHEN $6::bool THEN now()
			     ELSE NULL END,
			   pinned_at = CASE
			     WHEN $8::bool IS NULL THEN pinned_at
			     WHEN $8::bool THEN COALESCE(pinned_at, clock_timestamp())
			     ELSE NULL END,
			   pin_rank = CASE WHEN $8::bool = false THEN NULL ELSE pin_rank END
			 WHERE org_id = $1 AND id = $2 AND user_id = $7
			 RETURNING id::text`,
			orgID, projectID, patch.Name, patch.Folder, patch.MachineID, patch.Archived, userID, patch.Pinned,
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
				 WHERE p.id = $1 AND chats.project_id = p.id`,
				updatedID,
			); err != nil {
				return err
			}
		}
		return notifyProjectsTx(ctx, tx, orgID, userID, updatedID, "updated")
	})
	if err != nil {
		return nil, err
	}
	return s.GetByID(ctx, projectID)
}

// Delete removes a Member-owned Project, its project-owned workspace Space, and unlinks referencing chats in one transaction.
// Any S3 objects belonging to the deleted Project Space are purged after the transaction commits.
func (s *Store) Delete(ctx context.Context, orgID, projectID, userID string) error {
	var s3Keys []string
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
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
		return notifyProjectsTx(ctx, tx, orgID, userID, projectID, "deleted")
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
