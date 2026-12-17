package apps

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

// Visibility is an App's base visibility ("private" or "org").
type Visibility string

const (
	VisibilityPrivate Visibility = "private"
	VisibilityOrg     Visibility = "org"
)

// ToolCheckFailure names one tool blocking an App for a simulated Keycloak Team.
type ToolCheckFailure struct {
	Integration string `json:"integration"`
	Tool        string `json:"tool"`
	Reason      string `json:"reason"`
}

// TeamAppSimulation is one Keycloak Team's simulated ability to run an App's safe data functions.
type TeamAppSimulation struct {
	TeamID              string             `json:"team_id"`
	TeamName            string             `json:"team_name"`
	MemberCount         int                `json:"member_count"`
	Status              string             `json:"status"` // "ready" | "requires_user_connection" | "blocked"
	RequiredConnections []string           `json:"required_connections"`
	BlockingTools       []ToolCheckFailure `json:"blocking_tools"`
}

// AppRow is the wire representation of an App (metadata + current version's functions).
type AppRow struct {
	ID                 string        `json:"id"`
	OrgID              string        `json:"org_id"`
	OwnerUserID        string        `json:"owner_user_id"`
	OwnerLabel         string        `json:"owner_label"`
	OwnerAvatarURL     *string       `json:"owner_avatar_url"`
	AgentID            *string       `json:"agent_id"`
	AgentName          *string       `json:"agent_name"`
	ChatID             *string       `json:"chat_id"`
	Name               string        `json:"name"`
	Description        string        `json:"description"`
	Visibility         Visibility    `json:"visibility"`
	CanEdit            bool          `json:"can_edit"`
	Version            int           `json:"version"`
	Functions          []AppFunction `json:"functions"`
	CreatedAt          string        `json:"created_at"`
	UpdatedAt          string        `json:"updated_at"`
	AccessStatus       string        `json:"access_status,omitempty"`
	MissingConnections []string      `json:"missing_connections,omitempty"`
	MissingTools       []string      `json:"missing_tools,omitempty"`
}

// PublishInput holds inputs for creating a new App or publishing a new version of an existing App.
type PublishInput struct {
	OrgID       string
	OwnerUserID string
	Role        string
	AgentID     *string
	ChatID      *string
	AppID       *string
	Name        string
	Description string
	HTML        string
	Functions   []AppFunction
}

// ErrApprovalRequired is matched via errors.Is when an Actor-initiated write, admin,
// or always-ask App function call lacks a verified Thread approval decision.
var ErrApprovalRequired = errors.New("approval required")

// APIError is a structured HTTP error for Apps routes and services.
type APIError struct {
	Status  int
	Code    string
	Message string
	Details map[string]any
	Err     error
}

func (e *APIError) Error() string     { return e.Message }
func (e *APIError) HTTPStatus() int   { return e.Status }
func (e *APIError) ErrorCode() string { return e.Code }
func (e *APIError) Unwrap() error     { return e.Err }

func errBadRequest(msg string) *APIError {
	return &APIError{Status: http.StatusBadRequest, Code: "bad_request", Message: msg}
}
func errUnauthorized(msg string) *APIError {
	return &APIError{Status: http.StatusUnauthorized, Code: "unauthorized", Message: msg}
}
func errForbidden(msg string) *APIError {
	return &APIError{Status: http.StatusForbidden, Code: "forbidden", Message: msg}
}
func errNotFound(msg string) *APIError {
	return &APIError{Status: http.StatusNotFound, Code: "not_found", Message: msg}
}
func errConflict(code, msg string, details map[string]any) *APIError {
	return &APIError{Status: http.StatusConflict, Code: code, Message: msg, Details: details}
}
func errApprovalRequired(msg string, details map[string]any) *APIError {
	return &APIError{
		Status:  http.StatusConflict,
		Code:    "approval_required",
		Message: msg,
		Details: details,
		Err:     ErrApprovalRequired,
	}
}
func errRateLimited(msg string) *APIError {
	return &APIError{Status: http.StatusTooManyRequests, Code: "rate_limited", Message: msg}
}
func errInternal(msg string) *APIError {
	return &APIError{Status: http.StatusInternalServerError, Code: "internal", Message: msg}
}

// Store manages Apps, App versions, viewer function grants, and audit events in PostgreSQL.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore creates an Apps Store.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

const appSelectColumns = `
	a.id::text, a.org_id::text, a.owner_user_id::text,
	COALESCE(NULLIF(u.display_name, ''), u.email) AS owner_label,
	u.avatar_url AS owner_avatar_url,
	a.agent_id::text, ag.name AS agent_name, a.chat_id::text,
	a.name, a.description, a.visibility, a.version, v.functions,
	to_char(a.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS created_at,
	to_char(a.updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS updated_at`

const appFromJoins = `
	FROM apps a
	JOIN users u ON u.id = a.owner_user_id
	LEFT JOIN agents ag ON ag.id = a.agent_id
	JOIN app_versions v ON v.app_id = a.id AND v.version = a.version`

// canEditSQL checks whether ($2::boolean isAdmin, $3::uuid userID) may edit app alias "a".
const canEditSQL = `(
	$2::boolean
	OR a.owner_user_id = $3::uuid
	OR EXISTS (
		SELECT 1 FROM app_access g
		WHERE g.app_id = a.id AND g.level = 'edit' AND (
			g.user_id = $3::uuid
			OR (g.team_id IS NOT NULL AND EXISTS (
				SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = $3::uuid
			))
		)
	)
)`

// canViewSQL checks whether ($2::boolean isAdmin, $3::uuid userID) may view app alias "a".
const canViewSQL = `(
	$2::boolean
	OR a.owner_user_id = $3::uuid
	OR a.visibility = 'org'
	OR EXISTS (
		SELECT 1 FROM app_access g
		WHERE g.app_id = a.id AND (
			g.user_id = $3::uuid
			OR (g.team_id IS NOT NULL AND EXISTS (
				SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = $3::uuid
			))
		)
	)
)`

func scanAppRow(row pgx.Row) (AppRow, error) {
	var r AppRow
	var vis string
	var fnRaw []byte
	err := row.Scan(
		&r.ID, &r.OrgID, &r.OwnerUserID, &r.OwnerLabel, &r.OwnerAvatarURL,
		&r.AgentID, &r.AgentName, &r.ChatID,
		&r.Name, &r.Description, &vis, &r.Version, &fnRaw,
		&r.CreatedAt, &r.UpdatedAt, &r.CanEdit,
	)
	if err != nil {
		return AppRow{}, err
	}
	r.Visibility = Visibility(vis)
	r.Functions = []AppFunction{}
	if len(fnRaw) > 0 {
		_ = json.Unmarshal(fnRaw, &r.Functions)
	}
	if r.Functions == nil {
		r.Functions = []AppFunction{}
	}
	for i := range r.Functions {
		if r.Functions[i].Args == nil {
			r.Functions[i].Args = map[string]any{}
		}
		if r.Functions[i].Params == nil {
			r.Functions[i].Params = map[string]AppParam{}
		}
	}
	return r, nil
}

// ListVisible returns all Apps visible to (userID, isAdmin) within orgID, ordered by updated_at DESC.
func (s *Store) ListVisible(ctx context.Context, orgID, userID string, isAdmin bool) ([]AppRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+appSelectColumns+`, `+canEditSQL+` AS can_edit `+
			appFromJoins+`
		 WHERE a.org_id = $1 AND `+canViewSQL+`
		 ORDER BY a.updated_at DESC, a.id`,
		orgID, isAdmin, userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AppRow, 0)
	for rows.Next() {
		r, err := scanAppRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListVisibleForUsers returns visible Apps keyed by user ID in one query for live socket fan-out.
func (s *Store) ListVisibleForUsers(ctx context.Context, orgID string, userIDs []string) (map[string][]AppRow, error) {
	out := make(map[string][]AppRow, len(userIDs))
	for _, id := range userIDs {
		out[id] = []AppRow{}
	}
	if len(userIDs) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+appSelectColumns+`,
		        (vw.role = 'admin' OR a.owner_user_id = vw.id OR EXISTS (
		            SELECT 1 FROM app_access g WHERE g.app_id = a.id AND g.level = 'edit' AND (
		                g.user_id = vw.id OR (g.team_id IS NOT NULL AND EXISTS (
		                    SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = vw.id
		                ))
		            )
		        )) AS can_edit,
		        vw.id::text AS viewer_id `+
			appFromJoins+`
		 JOIN users vw ON vw.org_id = a.org_id
		 WHERE a.org_id = $1 AND vw.id = ANY($2::uuid[])
		   AND (
		        vw.role = 'admin'
		        OR a.owner_user_id = vw.id
		        OR a.visibility = 'org'
		        OR EXISTS (
		            SELECT 1 FROM app_access g WHERE g.app_id = a.id AND (
		                g.user_id = vw.id OR (g.team_id IS NOT NULL AND EXISTS (
		                    SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = vw.id
		                ))
		            )
		        )
		   )
		 ORDER BY a.updated_at DESC, a.id`,
		orgID, userIDs,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r AppRow
		var vis string
		var fnRaw []byte
		var viewerID string
		if err := rows.Scan(
			&r.ID, &r.OrgID, &r.OwnerUserID, &r.OwnerLabel, &r.OwnerAvatarURL,
			&r.AgentID, &r.AgentName, &r.ChatID,
			&r.Name, &r.Description, &vis, &r.Version, &fnRaw,
			&r.CreatedAt, &r.UpdatedAt, &r.CanEdit, &viewerID,
		); err != nil {
			return nil, err
		}
		r.Visibility = Visibility(vis)
		r.Functions = []AppFunction{}
		if len(fnRaw) > 0 {
			_ = json.Unmarshal(fnRaw, &r.Functions)
		}
		out[viewerID] = append(out[viewerID], r)
	}
	return out, rows.Err()
}

// GetVisible returns one App visible to (userID, isAdmin), or 404 when missing or invisible.
func (s *Store) GetVisible(ctx context.Context, orgID, id, userID string, isAdmin bool) (*AppRow, error) {
	r, err := scanAppRow(s.pool.QueryRow(ctx,
		`SELECT `+appSelectColumns+`, `+canEditSQL+` AS can_edit `+
			appFromJoins+`
		 WHERE a.org_id = $1 AND a.id = $4 AND `+canViewSQL,
		orgID, isAdmin, userID, id,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such app")
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// Page returns the HTML and SHA-256 hash of a published App version.
func (s *Store) Page(ctx context.Context, appID string, version int) (string, string, error) {
	var html, sha string
	err := s.pool.QueryRow(ctx,
		"SELECT html, sha256 FROM app_versions WHERE app_id = $1 AND version = $2",
		appID, version,
	).Scan(&html, &sha)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", errNotFound("no such app version")
	}
	if err != nil {
		return "", "", err
	}
	return html, sha, nil
}

// Publish creates a new App at v1 or adds a new version to an existing editable App.
// Emits a guild_apps PostgreSQL NOTIFY inside the transaction.
func (s *Store) Publish(ctx context.Context, in PublishInput) (*AppRow, error) {
	sha := crypto.SHA256HexString(in.HTML)
	fns := in.Functions
	if fns == nil {
		fns = []AppFunction{}
	}
	fnJSON, err := json.Marshal(fns)
	if err != nil {
		return nil, errBadRequest("invalid functions")
	}

	var appID string
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if in.AppID == nil || *in.AppID == "" {
			appID = crypto.UUIDv7()
			if _, err := tx.Exec(ctx,
				`INSERT INTO apps (id, org_id, owner_user_id, agent_id, chat_id, name, description)
				 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
				appID, in.OrgID, in.OwnerUserID, in.AgentID, in.ChatID, in.Name, in.Description,
			); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO app_versions (app_id, version, html, functions, sha256, created_by)
				 VALUES ($1, 1, $2, $3, $4, $5)`,
				appID, in.HTML, fnJSON, sha, in.OwnerUserID,
			); err != nil {
				return err
			}
		} else {
			appID = *in.AppID
			var ownerID string
			var curVersion int
			err := tx.QueryRow(ctx,
				"SELECT owner_user_id::text, version FROM apps WHERE org_id = $1 AND id = $2 FOR UPDATE",
				in.OrgID, appID,
			).Scan(&ownerID, &curVersion)
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such app")
			}
			if err != nil {
				return err
			}
			if ownerID != in.OwnerUserID {
				var isAdmin bool
				_ = tx.QueryRow(ctx, "SELECT role = 'admin' FROM users WHERE id = $1", in.OwnerUserID).Scan(&isAdmin)
				var allowed int
				err := tx.QueryRow(ctx,
					`SELECT 1 FROM apps a WHERE a.org_id = $1 AND a.id = $4 AND `+canEditSQL,
					in.OrgID, isAdmin, in.OwnerUserID, appID,
				).Scan(&allowed)
				if errors.Is(err, pgx.ErrNoRows) {
					return errForbidden("only the app's owner or an editor can publish it")
				}
				if err != nil {
					return err
				}
			}
			nextVersion := curVersion + 1
			if _, err := tx.Exec(ctx,
				`INSERT INTO app_versions (app_id, version, html, functions, sha256, created_by)
				 VALUES ($1, $2, $3, $4, $5, $6)`,
				appID, nextVersion, in.HTML, fnJSON, sha, in.OwnerUserID,
			); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`UPDATE apps
				 SET version = $2, name = $3, description = $4,
				     agent_id = COALESCE($5, agent_id),
				     chat_id = COALESCE($6, chat_id),
				     updated_at = now()
				 WHERE id = $1`,
				appID, nextVersion, in.Name, in.Description, in.AgentID, in.ChatID,
			); err != nil {
				return err
			}
		}
		payload, _ := json.Marshal(map[string]string{"org_id": in.OrgID})
		return db.Notify(ctx, tx, "guild_apps", string(payload))
	})
	if err != nil {
		return nil, err
	}
	return s.GetVisible(ctx, in.OrgID, appID, in.OwnerUserID, in.Role == "admin")
}

// Grants returns the set of function names viewer userID granted for (appID, version).
func (s *Store) Grants(ctx context.Context, appID, userID string, version int) (map[string]bool, error) {
	rows, err := s.pool.Query(ctx,
		"SELECT function FROM app_grants WHERE app_id = $1 AND user_id = $2 AND version = $3",
		appID, userID, version,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var fn string
		if err := rows.Scan(&fn); err != nil {
			return nil, err
		}
		out[fn] = true
	}
	return out, rows.Err()
}

// Grant records a viewer's standing approval for one function of one App version.
func (s *Store) Grant(ctx context.Context, appID, userID string, version int, fnName string) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO app_grants (app_id, user_id, version, function)
		 VALUES ($1, $2, $3, $4)
		 ON CONFLICT DO NOTHING`,
		appID, userID, version, fnName,
	)
	return err
}

// ClearGrants revokes all remembered function grants a viewer gave an App.
func (s *Store) ClearGrants(ctx context.Context, appID, userID string) error {
	_, err := s.pool.Exec(ctx,
		"DELETE FROM app_grants WHERE app_id = $1 AND user_id = $2",
		appID, userID,
	)
	return err
}

// Delete removes an App (owner or admin only) and emits a guild_apps PG NOTIFY.
func (s *Store) Delete(ctx context.Context, orgID, id, userID string, isAdmin bool) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			"DELETE FROM apps WHERE org_id = $1 AND id = $2 AND (owner_user_id = $3 OR $4)",
			orgID, id, userID, isAdmin,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound("no such app")
		}
		payload, _ := json.Marshal(map[string]string{"org_id": orgID})
		return db.Notify(ctx, tx, "guild_apps", string(payload))
	})
}

// RecordAuditEvent writes an audit event into the org events table and notifies guild_events.
func (s *Store) RecordAuditEvent(ctx context.Context, orgID, kind string, payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	eventID := crypto.UUIDv7()
	if _, err := s.pool.Exec(ctx,
		"INSERT INTO events (id, org_id, kind, payload) VALUES ($1, $2, $3, $4)",
		eventID, orgID, kind, b,
	); err != nil {
		return err
	}
	notifyPayload, _ := json.Marshal(map[string]string{"org_id": orgID, "kind": kind})
	_ = db.Notify(ctx, s.pool, "guild_events", string(notifyPayload))
	return nil
}
