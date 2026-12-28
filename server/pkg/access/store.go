package access

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

// Kind identifies the shareable resource type ("app", "agent", "space", "project", or "channel").
type Kind string

const (
	KindApp     Kind = "app"
	KindAgent   Kind = "agent"
	KindSpace   Kind = "space"
	KindProject Kind = "project"
	KindChannel Kind = "channel"
)

// Level is the granted permission level ("read" or "edit").
type Level string

const (
	LevelRead Level = "read"
	LevelEdit Level = "edit"
)

// SubjectKind is the grant target type ("org", "team", or "user").
type SubjectKind string

const (
	SubjectOrg  SubjectKind = "org"
	SubjectTeam SubjectKind = "team"
	SubjectUser SubjectKind = "user"
)

// Entry is one access grant as serialized on the wire.
type Entry struct {
	SubjectKind      SubjectKind `json:"subject_kind"`
	SubjectID        *string     `json:"subject_id"`
	SubjectLabel     string      `json:"subject_label"`
	SubjectEmail     *string     `json:"subject_email,omitempty"`
	SubjectAvatarURL *string     `json:"subject_avatar_url,omitempty"`
	Level            Level       `json:"level"`
}

// Input is one access grant submitted in PUT /api/v1/access/{kind}/{id}.
type Input struct {
	SubjectKind SubjectKind `json:"subject_kind"`
	SubjectID   *string     `json:"subject_id"`
	Level       Level       `json:"level"`
}

// Person is a member entry returned for sharing pickers.
type Person struct {
	ID        string  `json:"id"`
	Label     string  `json:"label"`
	Email     string  `json:"email,omitempty"`
	AvatarURL *string `json:"avatar_url"`
}

// Team is a Keycloak-synced team entry returned for sharing pickers.
type Team struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// APIError is a structured HTTP error for access routes.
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
func errInternal(msg string) *APIError {
	return &APIError{http.StatusInternalServerError, "internal", msg}
}

type itemTable struct {
	table         string
	ownerColumn   string
	grants        string
	grantsColumn  string
	notifyChannel string
}

var itemTables = map[Kind]itemTable{
	KindAgent:   {table: "agents", ownerColumn: "owner_user_id", grants: "agent_access", grantsColumn: "agent_id", notifyChannel: "guild_agents"},
	KindApp:     {table: "apps", ownerColumn: "owner_user_id", grants: "app_access", grantsColumn: "app_id", notifyChannel: "guild_apps"},
	KindSpace:   {table: "spaces", ownerColumn: "owner_user_id", grants: "space_access", grantsColumn: "space_id", notifyChannel: "guild_spaces"},
	KindProject: {table: "projects", ownerColumn: "user_id", grants: "project_access", grantsColumn: "project_id", notifyChannel: "guild_projects"},
	KindChannel: {table: "channels", ownerColumn: "owner_user_id", grants: "channel_access", grantsColumn: "channel_id", notifyChannel: "guild_channels"},
}

// ParseKind validates "app", "agent", "space", "project", or "channel".
func ParseKind(raw string) (Kind, error) {
	switch Kind(raw) {
	case KindApp:
		return KindApp, nil
	case KindAgent:
		return KindAgent, nil
	case KindSpace:
		return KindSpace, nil
	case KindProject:
		return KindProject, nil
	case KindChannel:
		return KindChannel, nil
	default:
		return "", errBadRequest("kind must be agent, app, space, project, or channel")
	}
}

// ValidateInputs validates the entries array submitted to PUT /api/v1/access/{kind}/{id}.
func ValidateInputs(inputs []Input) error {
	seenUsers := make(map[string]struct{})
	seenTeams := make(map[string]struct{})
	seenOrg := false
	for _, in := range inputs {
		if in.Level != LevelRead && in.Level != LevelEdit {
			return errBadRequest("level must be read or edit")
		}
		switch in.SubjectKind {
		case SubjectOrg:
			if in.Level != LevelRead {
				return errBadRequest("everyone in the org may read, not edit")
			}
			if seenOrg {
				return errBadRequest("an entry appears twice")
			}
			seenOrg = true
		case SubjectUser:
			if in.SubjectID == nil || !crypto.IsUUID(*in.SubjectID) {
				return errBadRequest("user entries need a subject_id")
			}
			if _, dup := seenUsers[*in.SubjectID]; dup {
				return errBadRequest("an entry appears twice")
			}
			seenUsers[*in.SubjectID] = struct{}{}
		case SubjectTeam:
			if in.SubjectID == nil || !crypto.IsUUID(*in.SubjectID) {
				return errBadRequest("team entries need a subject_id")
			}
			if _, dup := seenTeams[*in.SubjectID]; dup {
				return errBadRequest("an entry appears twice")
			}
			seenTeams[*in.SubjectID] = struct{}{}
		default:
			return errBadRequest("subject_kind must be org, team or user")
		}
	}
	return nil
}

// Store manages sharing grants in app_access, agent_access, and space_access.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore creates an access Store.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// Level returns the caller's effective access level on (kind, itemID), or "" if invisible.
func (s *Store) Level(ctx context.Context, orgID string, kind Kind, itemID, userID string, isAdmin bool) (Level, error) {
	meta, ok := itemTables[kind]
	if !ok {
		return "", errBadRequest("kind must be agent, app, space, project, or channel")
	}
	var visibility, ownerID, spaceKind string
	var isShared bool
	var levels []string
	var err error
	if kind == KindSpace {
		err = s.pool.QueryRow(ctx,
			`SELECT a.visibility, a.owner_user_id::text, a.kind,
			        (a.visibility = 'org' OR EXISTS (SELECT 1 FROM space_access sa WHERE sa.space_id = a.id)) AS is_shared,
			        COALESCE((SELECT array_agg(g.level) FROM space_access g
			          WHERE g.space_id = a.id AND (
			            g.user_id = $3
			            OR (g.team_id IS NOT NULL AND EXISTS (
			              SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = $3
			            ))
			          )), '{}') AS levels
			 FROM spaces a WHERE a.org_id = $1 AND a.id = $2 AND a.deleted_at IS NULL`,
			orgID, itemID, userID,
		).Scan(&visibility, &ownerID, &spaceKind, &isShared, &levels)
	} else if kind == KindChannel {
		err = s.pool.QueryRow(ctx,
			`SELECT a.visibility, a.owner_user_id::text,
			        (a.visibility = 'org' OR EXISTS (SELECT 1 FROM channel_access ca WHERE ca.channel_id = a.id)) AS is_shared,
			        COALESCE((SELECT array_agg(g.level) FROM channel_access g
			          WHERE g.channel_id = a.id AND (
			            g.user_id = $3
			            OR (g.team_id IS NOT NULL AND EXISTS (
			              SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = $3
			            ))
			          )), '{}') AS levels
			 FROM channels a WHERE a.org_id = $1 AND a.id = $2 AND a.deleted_at IS NULL`,
			orgID, itemID, userID,
		).Scan(&visibility, &ownerID, &isShared, &levels)
	} else {
		err = s.pool.QueryRow(ctx,
			fmt.Sprintf(`SELECT a.visibility, a.%s::text,
			                    COALESCE((SELECT array_agg(g.level) FROM %s g
			                      WHERE g.%s = a.id AND (
			                        g.user_id = $3
			                        OR (g.team_id IS NOT NULL AND EXISTS (
			                          SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = $3
			                        ))
			                      )), '{}') AS levels
			             FROM %s a WHERE a.org_id = $1 AND a.id = $2`,
				meta.ownerColumn, meta.grants, meta.grantsColumn, meta.table),
			orgID, itemID, userID,
		).Scan(&visibility, &ownerID, &levels)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if kind == KindSpace && spaceKind == "project" {
		if ownerID == userID {
			return LevelEdit, nil
		}
		return "", nil
	}
	if ownerID == userID {
		return LevelEdit, nil
	}
	// Private unshared Projects stay strictly owner-scoped (no admin read bypass);
	// once shared, admins can manage them like any shared org resource.
	if kind == KindProject {
		hasRead := false
		for _, lv := range levels {
			if lv == string(LevelEdit) {
				return LevelEdit, nil
			}
			if lv == string(LevelRead) {
				hasRead = true
			}
		}
		if hasRead || visibility == "org" {
			if isAdmin {
				return LevelEdit, nil
			}
			return LevelRead, nil
		}
		return "", nil
	}
	if kind == KindSpace || kind == KindChannel {
		if isAdmin && isShared {
			return LevelEdit, nil
		}
		hasRead := false
		for _, lv := range levels {
			if lv == string(LevelEdit) {
				return LevelEdit, nil
			}
			if lv == string(LevelRead) {
				hasRead = true
			}
		}
		if hasRead || visibility == "org" {
			return LevelRead, nil
		}
		return "", nil
	}
	if isAdmin {
		return LevelEdit, nil
	}
	hasRead := false
	for _, lv := range levels {
		if lv == string(LevelEdit) {
			return LevelEdit, nil
		}
		if lv == string(LevelRead) {
			hasRead = true
		}
	}
	if hasRead || visibility == "org" {
		return LevelRead, nil
	}
	return "", nil
}

// CanManage reports whether the caller may edit sharing grants on (kind, itemID).
// Standalone Spaces, Projects, and Channels restrict sharing management to the owner and organization admins;
// Project Spaces cannot be independently shared (their access follows their owning Project);
// apps and agents allow any edit-level collaborator.
func (s *Store) CanManage(ctx context.Context, orgID string, kind Kind, itemID, userID string, isAdmin bool) (bool, error) {
	if _, ok := itemTables[kind]; !ok {
		return false, errBadRequest("kind must be agent, app, space, project, or channel")
	}
	if kind == KindSpace {
		var ownerID, spaceKind string
		var isShared bool
		err := s.pool.QueryRow(ctx,
			`SELECT owner_user_id::text, kind,
			        (visibility = 'org' OR EXISTS (SELECT 1 FROM space_access sa WHERE sa.space_id = spaces.id)) AS is_shared
			 FROM spaces WHERE org_id = $1 AND id = $2 AND deleted_at IS NULL`,
			orgID, itemID,
		).Scan(&ownerID, &spaceKind, &isShared)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if spaceKind == "project" {
			return false, errForbidden("project workspace spaces are private to their project and cannot be shared")
		}
		return ownerID == userID || (isAdmin && isShared), nil
	}
	if kind == KindChannel {
		var ownerID string
		var isShared bool
		err := s.pool.QueryRow(ctx,
			`SELECT owner_user_id::text,
			        (visibility = 'org' OR EXISTS (SELECT 1 FROM channel_access ca WHERE ca.channel_id = channels.id)) AS is_shared
			 FROM channels WHERE org_id = $1 AND id = $2 AND deleted_at IS NULL`,
			orgID, itemID,
		).Scan(&ownerID, &isShared)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return ownerID == userID || (isAdmin && isShared), nil
	}
	if kind == KindProject {
		var ownerID string
		err := s.pool.QueryRow(ctx,
			`SELECT user_id::text FROM projects WHERE org_id = $1 AND id = $2`,
			orgID, itemID,
		).Scan(&ownerID)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return isAdmin || ownerID == userID, nil
	}
	lv, err := s.Level(ctx, orgID, kind, itemID, userID, isAdmin)
	if err != nil {
		return false, err
	}
	return lv == LevelEdit, nil
}

// Entries lists the current access entries for (kind, itemID).
func (s *Store) Entries(ctx context.Context, orgID string, kind Kind, itemID string) ([]Entry, error) {
	meta, ok := itemTables[kind]
	if !ok {
		return nil, errBadRequest("kind must be agent, app, space, project, or channel")
	}
	var visibility string
	if kind == KindSpace {
		var spaceKind string
		err := s.pool.QueryRow(ctx,
			`SELECT visibility, kind FROM spaces WHERE org_id = $1 AND id = $2 AND deleted_at IS NULL`,
			orgID, itemID,
		).Scan(&visibility, &spaceKind)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errNotFound(fmt.Sprintf("no such %s", kind))
		}
		if err != nil {
			return nil, err
		}
		if spaceKind == "project" {
			return nil, errForbidden("project workspace spaces are private to their project and cannot be shared")
		}
	} else if kind == KindChannel {
		err := s.pool.QueryRow(ctx,
			`SELECT visibility FROM channels WHERE org_id = $1 AND id = $2 AND deleted_at IS NULL`,
			orgID, itemID,
		).Scan(&visibility)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errNotFound(fmt.Sprintf("no such %s", kind))
		}
		if err != nil {
			return nil, err
		}
	} else {
		err := s.pool.QueryRow(ctx,
			fmt.Sprintf("SELECT visibility FROM %s WHERE org_id = $1 AND id = $2", meta.table),
			orgID, itemID,
		).Scan(&visibility)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errNotFound(fmt.Sprintf("no such %s", kind))
		}
		if err != nil {
			return nil, err
		}
	}

	out := make([]Entry, 0)
	if visibility == "org" {
		out = append(out, Entry{
			SubjectKind:  SubjectOrg,
			SubjectID:    nil,
			SubjectLabel: "Everyone in the org",
			Level:        LevelRead,
		})
	}

	rows, err := s.pool.Query(ctx,
		fmt.Sprintf(`SELECT g.user_id::text, g.team_id::text, g.level,
		                    COALESCE(NULLIF(u.display_name, ''), u.email) AS user_label,
		                    u.email AS user_email,
		                    u.avatar_url AS user_avatar_url,
		                    t.name AS team_label
		             FROM %s g
		             LEFT JOIN users u ON u.id = g.user_id
		             LEFT JOIN teams t ON t.id = g.team_id
		             WHERE g.%s = $1
		             ORDER BY t.name NULLS LAST, u.display_name NULLS LAST, u.email`,
			meta.grants, meta.grantsColumn),
		itemID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var userID, teamID, userLabel, userEmail, userAvatarURL, teamLabel *string
		var lv string
		if err := rows.Scan(&userID, &teamID, &lv, &userLabel, &userEmail, &userAvatarURL, &teamLabel); err != nil {
			return nil, err
		}
		if teamID != nil {
			label := ""
			if teamLabel != nil {
				label = *teamLabel
			}
			out = append(out, Entry{
				SubjectKind:  SubjectTeam,
				SubjectID:    teamID,
				SubjectLabel: label,
				Level:        Level(lv),
			})
		} else if userID != nil {
			label := ""
			if userLabel != nil {
				label = *userLabel
			}
			out = append(out, Entry{
				SubjectKind:      SubjectUser,
				SubjectID:        userID,
				SubjectLabel:     label,
				SubjectEmail:     userEmail,
				SubjectAvatarURL: userAvatarURL,
				Level:            Level(lv),
			})
		}
	}
	return out, rows.Err()
}

// Replace atomically replaces all sharing grants for (kind, itemID).
func (s *Store) Replace(ctx context.Context, orgID string, kind Kind, itemID string, entries []Input) error {
	meta, ok := itemTables[kind]
	if !ok {
		return errBadRequest("kind must be agent, app, space, project, or channel")
	}
	if err := ValidateInputs(entries); err != nil {
		return err
	}

	var orgShared bool
	var userIDs, teamIDs []string
	var rows []Input
	for _, e := range entries {
		if e.SubjectKind == SubjectOrg {
			orgShared = true
			continue
		}
		rows = append(rows, e)
		if e.SubjectKind == SubjectUser && e.SubjectID != nil {
			userIDs = append(userIDs, *e.SubjectID)
		} else if e.SubjectKind == SubjectTeam && e.SubjectID != nil {
			teamIDs = append(teamIDs, *e.SubjectID)
		}
	}

	if len(userIDs) > 0 {
		var count int
		if err := s.pool.QueryRow(ctx,
			"SELECT COUNT(*) FROM users WHERE org_id = $1 AND id = ANY($2::uuid[])",
			orgID, userIDs,
		).Scan(&count); err != nil {
			return err
		}
		if count != len(userIDs) {
			return errBadRequest("unknown member")
		}
	}
	if len(teamIDs) > 0 {
		var count int
		if err := s.pool.QueryRow(ctx,
			"SELECT COUNT(*) FROM teams WHERE org_id = $1 AND id = ANY($2::uuid[])",
			orgID, teamIDs,
		).Scan(&count); err != nil {
			return err
		}
		if count != len(teamIDs) {
			return errBadRequest("unknown team")
		}
	}

	visibility := "private"
	if orgShared {
		visibility = "org"
	}

	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if kind == KindSpace {
			var spaceKind string
			err := tx.QueryRow(ctx,
				`SELECT kind FROM spaces WHERE org_id = $1 AND id = $2 AND deleted_at IS NULL FOR UPDATE`,
				orgID, itemID,
			).Scan(&spaceKind)
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound(fmt.Sprintf("no such %s", kind))
			}
			if err != nil {
				return err
			}
			if spaceKind == "project" {
				return errForbidden("project workspace spaces are private to their project and cannot be shared")
			}
		}
		updateQuery := fmt.Sprintf("UPDATE %s SET visibility = $3, updated_at = now() WHERE org_id = $1 AND id = $2", meta.table)
		if kind == KindChannel {
			updateQuery += " AND deleted_at IS NULL"
		}
		tag, err := tx.Exec(ctx, updateQuery, orgID, itemID, visibility)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound(fmt.Sprintf("no such %s", kind))
		}
		if _, err := tx.Exec(ctx,
			fmt.Sprintf("DELETE FROM %s WHERE %s = $1", meta.grants, meta.grantsColumn),
			itemID,
		); err != nil {
			return err
		}
		for _, e := range rows {
			var uID, tID *string
			if e.SubjectKind == SubjectUser {
				uID = e.SubjectID
			} else {
				tID = e.SubjectID
			}
			if _, err := tx.Exec(ctx,
				fmt.Sprintf("INSERT INTO %s (%s, user_id, team_id, level) VALUES ($1, $2, $3, $4)", meta.grants, meta.grantsColumn),
				itemID, uID, tID, string(e.Level),
			); err != nil {
				return err
			}
		}
		if kind == KindProject {
			if _, err := tx.Exec(ctx,
				`DELETE FROM project_machine_roots pmr
				 USING machine_roots r, projects p
				 WHERE pmr.project_id = $1::uuid
				   AND pmr.root_id = r.id
				   AND p.id = pmr.project_id
				   AND NOT (
				     r.user_id = p.user_id
				     OR p.visibility = 'org'
				     OR EXISTS (
				       SELECT 1 FROM project_access g
				       WHERE g.project_id = p.id AND (
				         g.user_id = r.user_id
				         OR (g.team_id IS NOT NULL AND EXISTS (
				           SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = r.user_id
				         ))
				       )
				     )
				   )`,
				itemID,
			); err != nil {
				return err
			}
		}
		payload, _ := json.Marshal(map[string]string{"org_id": orgID})
		return db.Notify(ctx, tx, meta.notifyChannel, string(payload))
	})
}

// People lists all members of orgID for the sharing picker.
func (s *Store) People(ctx context.Context, orgID string) ([]Person, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id::text, COALESCE(NULLIF(display_name, ''), email) AS label, email, avatar_url
		 FROM users WHERE org_id = $1 ORDER BY label`,
		orgID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Person, 0)
	for rows.Next() {
		var p Person
		if err := rows.Scan(&p.ID, &p.Label, &p.Email, &p.AvatarURL); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Teams lists all Keycloak-synced teams of orgID for the sharing picker.
func (s *Store) Teams(ctx context.Context, orgID string) ([]Team, error) {
	rows, err := s.pool.Query(ctx, "SELECT id::text, name FROM teams WHERE org_id = $1 ORDER BY name", orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Team, 0)
	for rows.Next() {
		var t Team
		if err := rows.Scan(&t.ID, &t.Label); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
