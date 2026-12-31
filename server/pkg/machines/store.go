package machines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

const (
	NotifyChannelMachines      = "guild_machines"
	NotifyChannelMachineStatus = "guild_machine_status"
	NotifyChannelWorkspace     = "guild_workspace"
)

// APIError is a structured HTTP error for machine routes.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string     { return e.Message }
func (e *APIError) HTTPStatus() int   { return e.Status }
func (e *APIError) ErrorCode() string { return e.Code }

func errBadRequest(msg string) *APIError { return &APIError{http.StatusBadRequest, "bad_request", msg} }
func errUnauthorized(msg string) *APIError {
	return &APIError{http.StatusUnauthorized, "unauthorized", msg}
}
func errForbidden(msg string) *APIError { return &APIError{http.StatusForbidden, "forbidden", msg} }
func errNotFound(msg string) *APIError  { return &APIError{http.StatusNotFound, "not_found", msg} }
func errConflict(code, msg string) *APIError {
	return &APIError{http.StatusConflict, code, msg}
}
func errInternal(msg string) *APIError {
	return &APIError{http.StatusInternalServerError, "internal", msg}
}

// MachineRoot is one approved local root folder exposed by a paired Machine or Team Executor.
type MachineRoot struct {
	ID            string `json:"id"`
	MachineID     string `json:"-"`
	Label         string `json:"label"`
	Folder        string `json:"folder"`
	IsolationMode string `json:"isolation_mode,omitempty"`
	CreatedAt     string `json:"created_at"`
}

// MachineRow represents one durable paired-Machine registry record.
type MachineRow struct {
	MachineID           string        `json:"machine_id"`
	OrgID               string        `json:"org_id"`
	UserID              string        `json:"user_id"`
	Label               *string       `json:"label"`
	DeviceName          *string       `json:"device_name"`
	HardwareFingerprint *string       `json:"hardware_fingerprint"`
	OS                  *string       `json:"os"`
	OSVersion           *string       `json:"os_version"`
	AppVersion          *string       `json:"app_version"`
	LastIP              *string       `json:"last_ip"`
	FirstConnectedAt    string        `json:"first_connected_at"`
	LastConnectedAt     string        `json:"last_connected_at"`
	LastSeenAt          string        `json:"last_seen_at"`
	RePairedAt          *string       `json:"re_paired_at"`
	Online              bool          `json:"online"`
	Roots               []MachineRoot `json:"roots,omitempty"`
}

// MachineInfo is the wire representation matching protocol/rest.schema.json#/$defs/MachineInfo.
type MachineInfo struct {
	MachineID        string        `json:"machine_id"`
	Name             string        `json:"name"`
	DeviceName       string        `json:"device_name,omitempty"`
	OS               string        `json:"os,omitempty"`
	OSVersion        string        `json:"os_version,omitempty"`
	AppVersion       string        `json:"app_version,omitempty"`
	LastIP           string        `json:"last_ip,omitempty"`
	FirstConnectedAt string        `json:"first_connected_at"`
	LastConnectedAt  string        `json:"last_connected_at"`
	LastSeenAt       string        `json:"last_seen_at"`
	Connected        bool          `json:"connected"`
	Roots            []MachineRoot `json:"roots,omitempty"`
}

// ToInfo projects a durable MachineRow into the wire MachineInfo contract.
func (r MachineRow) ToInfo() MachineInfo {
	name := r.MachineID
	if r.Label != nil && strings.TrimSpace(*r.Label) != "" {
		name = *r.Label
	} else if r.DeviceName != nil && strings.TrimSpace(*r.DeviceName) != "" {
		name = *r.DeviceName
	}
	info := MachineInfo{
		MachineID:        r.MachineID,
		Name:             name,
		FirstConnectedAt: r.FirstConnectedAt,
		LastConnectedAt:  r.LastConnectedAt,
		LastSeenAt:       r.LastSeenAt,
		Connected:        r.Online,
	}
	if r.DeviceName != nil && *r.DeviceName != "" {
		info.DeviceName = *r.DeviceName
	}
	if r.OS != nil && *r.OS != "" {
		info.OS = *r.OS
	}
	if r.OSVersion != nil && *r.OSVersion != "" {
		info.OSVersion = *r.OSVersion
	}
	if r.AppVersion != nil && *r.AppVersion != "" {
		info.AppVersion = *r.AppVersion
	}
	if r.LastIP != nil && *r.LastIP != "" {
		info.LastIP = *r.LastIP
	}
	if len(r.Roots) > 0 {
		info.Roots = r.Roots
	}
	return info
}

// UpsertInput carries metadata reported when registering or reconnecting a Machine.
type UpsertInput struct {
	OrgID               string
	UserID              string
	MachineID           string
	Label               *string
	HardwareFingerprint *string
	OS                  *string
	OSVersion           *string
	AppVersion          *string
	LastIP              *string
	SessionHash         *string
}

// UpsertOutcome reports the upserted Machine and whether an earlier machine_id
// was adopted via matching hardware fingerprint.
type UpsertOutcome struct {
	Row         MachineRow
	AdoptedFrom *string
}

// UpdatePatch holds editable metadata fields for PATCH /api/v1/machines/{id}.
type UpdatePatch struct {
	Label      *string
	OS         *string
	OSVersion  *string
	AppVersion *string
}

// DeauthorizeKind describes the outcome of removing a Machine.
type DeauthorizeKind string

const (
	DeauthorizeRemoved DeauthorizeKind = "removed"
	DeauthorizeBlocked DeauthorizeKind = "blocked"
	DeauthorizeMissing DeauthorizeKind = "missing"
)

// DeauthorizeResult is returned by Store.Deauthorize.
type DeauthorizeResult struct {
	Kind        DeauthorizeKind
	SessionHash *string
	Projects    []string
}

// Store manages the durable paired-Machine registry in PostgreSQL.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore creates a machines Store.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

const machineSelectColumns = `
	machine_id, org_id::text, COALESCE(user_id::text, ''), label, device_name, hardware_fingerprint,
	os, os_version, app_version, last_ip,
	first_connected_at, last_connected_at, last_seen_at, re_paired_at
`

func scanMachine(row pgx.Row) (*MachineRow, error) {
	var m MachineRow
	var firstConn, lastConn, lastSeen time.Time
	var rePaired *time.Time
	err := row.Scan(
		&m.MachineID, &m.OrgID, &m.UserID, &m.Label, &m.DeviceName, &m.HardwareFingerprint,
		&m.OS, &m.OSVersion, &m.AppVersion, &m.LastIP,
		&firstConn, &lastConn, &lastSeen, &rePaired,
	)
	if err != nil {
		return nil, err
	}
	m.FirstConnectedAt = firstConn.UTC().Format(time.RFC3339Nano)
	m.LastConnectedAt = lastConn.UTC().Format(time.RFC3339Nano)
	m.LastSeenAt = lastSeen.UTC().Format(time.RFC3339Nano)
	if rePaired != nil {
		s := rePaired.UTC().Format(time.RFC3339Nano)
		m.RePairedAt = &s
	}
	return &m, nil
}

func nonEmptyPtr(p *string) *string {
	if p == nil {
		return nil
	}
	s := strings.TrimSpace(*p)
	if s == "" {
		return nil
	}
	return &s
}

func notifyMachinesTx(ctx context.Context, exec db.Querier, orgID, userID, machineID, action string) error {
	payload, _ := json.Marshal(map[string]string{
		"org_id":     orgID,
		"user_id":    userID,
		"machine_id": machineID,
		"action":     action,
	})
	if err := db.Notify(ctx, exec, NotifyChannelMachines, string(payload)); err != nil {
		return err
	}
	wsPayload, _ := json.Marshal(map[string]any{
		"org_id":  orgID,
		"user_id": userID,
		"parts":   []string{"machines"},
	})
	return db.Notify(ctx, exec, NotifyChannelWorkspace, string(wsPayload))
}

// notifyProjectFoldersTx tells the Project list to refresh after a machine root
// changes, because Project local folder links cascade with the root. When a
// linked Project is shared with more Members than its owner, the refresh must
// reach every Member in the Organization, not only the root owner.
func notifyProjectFoldersTx(ctx context.Context, exec db.Querier, orgID, userID, rootID string) error {
	var linked int
	var shared bool
	err := exec.QueryRow(ctx,
		`SELECT COUNT(*),
		        COALESCE(BOOL_OR(
		          p.visibility = 'org'
		          OR EXISTS (SELECT 1 FROM project_access g WHERE g.project_id = p.id)
		        ), false)
		 FROM project_machine_roots pmr
		 JOIN projects p ON p.id = pmr.project_id AND p.org_id = $2
		 WHERE pmr.root_id = $1::uuid`,
		rootID, orgID,
	).Scan(&linked, &shared)
	if err != nil {
		return err
	}
	if linked == 0 {
		return nil
	}
	payload := map[string]string{"org_id": orgID, "user_id": userID}
	if shared {
		payload["user_id"] = ""
	}
	raw, _ := json.Marshal(payload)
	return db.Notify(ctx, exec, "guild_projects", string(raw))
}

// notifyMachineProjectsTx refreshes Projects whose linked folders belong to the
// changed Machine. When includeCollaborators is false (label/device_name/id
// updates visible only to the owner), only the owner's Projects refresh; when
// true (machine deletion cascading roots away), shared Projects refresh for
// every Member in the Organization.
func notifyMachineProjectsTx(ctx context.Context, exec db.Querier, orgID, userID, machineID string, includeCollaborators bool) error {
	var linked int
	var shared bool
	err := exec.QueryRow(ctx,
		`SELECT COUNT(*),
		        COALESCE(BOOL_OR(
		          p.visibility = 'org'
		          OR EXISTS (SELECT 1 FROM project_access g WHERE g.project_id = p.id)
		        ), false)
		 FROM project_machine_roots pmr
		 JOIN machine_roots r ON r.id = pmr.root_id
		 JOIN projects p ON p.id = pmr.project_id AND p.org_id = $2
		 WHERE r.machine_id = $1 AND r.org_id = $2 AND r.user_id = $3::uuid`,
		machineID, orgID, userID,
	).Scan(&linked, &shared)
	if err != nil {
		return err
	}
	if linked == 0 {
		return nil
	}
	payload := map[string]string{"org_id": orgID, "user_id": userID}
	if includeCollaborators && shared {
		payload["user_id"] = ""
	}
	raw, _ := json.Marshal(payload)
	return db.Notify(ctx, exec, "guild_projects", string(raw))
}

// NotifyStatus emits a guild_machine_status PG NOTIFY when a Machine goes online or offline.
func (s *Store) NotifyStatus(ctx context.Context, orgID, userID, machineID string, online bool) error {
	payload, _ := json.Marshal(map[string]any{
		"org_id":     orgID,
		"user_id":    userID,
		"machine_id": machineID,
		"online":     online,
	})
	return db.Notify(ctx, s.pool, NotifyChannelMachineStatus, string(payload))
}

// OwnerOf returns the (userID, orgID) owning machineID, or ok=false when unregistered.
func (s *Store) OwnerOf(ctx context.Context, machineID string) (userID, orgID string, ok bool, err error) {
	err = s.pool.QueryRow(ctx,
		`SELECT COALESCE(user_id::text, ''), org_id::text FROM machines WHERE machine_id = $1`,
		machineID,
	).Scan(&userID, &orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	return userID, orgID, true, nil
}

// UpsertConnected registers or refreshes a paired Machine, adopting an earlier row
// with the same hardware fingerprint for the same org and user.
func (s *Store) UpsertConnected(ctx context.Context, in UpsertInput) (*UpsertOutcome, error) {
	in.MachineID = strings.TrimSpace(in.MachineID)
	if in.MachineID == "" {
		return nil, errBadRequest("machine_id is required")
	}
	label := nonEmptyPtr(in.Label)
	fp := nonEmptyPtr(in.HardwareFingerprint)
	osName := nonEmptyPtr(in.OS)
	osVer := nonEmptyPtr(in.OSVersion)
	appVer := nonEmptyPtr(in.AppVersion)
	ip := nonEmptyPtr(in.LastIP)
	sessHash := nonEmptyPtr(in.SessionHash)

	var outcome UpsertOutcome
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		existing, err := scanMachine(tx.QueryRow(ctx,
			fmt.Sprintf(`SELECT %s FROM machines WHERE machine_id = $1 FOR UPDATE`, machineSelectColumns),
			in.MachineID,
		))
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if existing != nil {
			if existing.OrgID != in.OrgID {
				return errForbidden("this machine belongs to another organization")
			}
			if existing.UserID != "" && existing.UserID != in.UserID {
				return errForbidden("this machine belongs to another user")
			}
			updated, err := scanMachine(tx.QueryRow(ctx,
				fmt.Sprintf(`UPDATE machines SET
				   device_name = COALESCE($2, device_name),
				   label = COALESCE(NULLIF(label, ''), $2),
				   hardware_fingerprint = COALESCE($3, hardware_fingerprint),
				   os = COALESCE($4, os),
				   os_version = COALESCE($5, os_version),
				   app_version = COALESCE($6, app_version),
				   last_ip = COALESCE($7, last_ip),
				   session_hash = COALESCE($8, session_hash),
				   last_connected_at = now(), last_seen_at = now()
				 WHERE machine_id = $1
				 RETURNING %s`, machineSelectColumns),
				in.MachineID, label, fp, osName, osVer, appVer, ip, sessHash,
			))
			if err != nil {
				return err
			}
			outcome.Row = *updated
			if err := notifyMachinesTx(ctx, tx, in.OrgID, in.UserID, in.MachineID, "updated"); err != nil {
				return err
			}
			return notifyMachineProjectsTx(ctx, tx, in.OrgID, in.UserID, in.MachineID, false)
		}

		// New registration: adopt same-org same-user fingerprint if present.
		if fp != nil {
			oldRow, err := scanMachine(tx.QueryRow(ctx,
				fmt.Sprintf(`SELECT %s FROM machines
				 WHERE org_id = $1 AND hardware_fingerprint = $2 AND user_id = $3
				 ORDER BY last_seen_at DESC LIMIT 1 FOR UPDATE`, machineSelectColumns),
				in.OrgID, *fp, in.UserID,
			))
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if oldRow != nil {
				oldID := oldRow.MachineID
				adopted, err := scanMachine(tx.QueryRow(ctx,
					fmt.Sprintf(`UPDATE machines SET
					   machine_id = $2,
					   device_name = COALESCE($3, device_name),
					   label = COALESCE(NULLIF(label, ''), $3),
					   os = COALESCE($4, os),
					   os_version = COALESCE($5, os_version),
					   app_version = COALESCE($6, app_version),
					   last_ip = COALESCE($7, last_ip),
					   session_hash = COALESCE($8, session_hash),
					   last_connected_at = now(), last_seen_at = now(), re_paired_at = now()
					 WHERE machine_id = $1
					 RETURNING %s`, machineSelectColumns),
					oldID, in.MachineID, label, osName, osVer, appVer, ip, sessHash,
				))
				if err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE chats SET machine_id = $2 WHERE machine_id = $1 AND org_id = $3`, oldID, in.MachineID, in.OrgID); err != nil {
					return err
				}
				outcome.Row = *adopted
				outcome.AdoptedFrom = &oldID
				if err := notifyMachinesTx(ctx, tx, in.OrgID, in.UserID, in.MachineID, "adopted"); err != nil {
					return err
				}
				return notifyMachineProjectsTx(ctx, tx, in.OrgID, in.UserID, in.MachineID, false)
			}
		}

		inserted, err := scanMachine(tx.QueryRow(ctx,
			fmt.Sprintf(`INSERT INTO machines
			   (machine_id, org_id, user_id, label, device_name, hardware_fingerprint, os, os_version, app_version, last_ip, session_hash)
			 VALUES ($1, $2, $3, $4, $4, $5, $6, $7, $8, $9, $10)
			 RETURNING %s`, machineSelectColumns),
			in.MachineID, in.OrgID, in.UserID, label, fp, osName, osVer, appVer, ip, sessHash,
		))
		if err != nil {
			return err
		}
		outcome.Row = *inserted
		return notifyMachinesTx(ctx, tx, in.OrgID, in.UserID, in.MachineID, "created")
	})
	if err != nil {
		return nil, err
	}
	return &outcome, nil
}

// Get returns one Machine owned by (orgID, userID) with its approved roots.
func (s *Store) Get(ctx context.Context, orgID, userID, machineID string) (*MachineRow, error) {
	m, err := scanMachine(s.pool.QueryRow(ctx,
		fmt.Sprintf(`SELECT %s FROM machines WHERE machine_id = $1 AND org_id = $2 AND user_id = $3`, machineSelectColumns),
		machineID, orgID, userID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such machine")
	}
	if err != nil {
		return nil, err
	}
	list := []MachineRow{*m}
	if err := s.hydrateRoots(ctx, orgID, userID, list); err != nil {
		return nil, err
	}
	return &list[0], nil
}

// ListForUser returns all Machines registered to (orgID, userID), ordered by last_connected_at DESC.
func (s *Store) ListForUser(ctx context.Context, orgID, userID string) ([]MachineRow, error) {
	rows, err := s.pool.Query(ctx,
		fmt.Sprintf(`SELECT %s FROM machines WHERE org_id = $1 AND user_id = $2 ORDER BY last_connected_at DESC`, machineSelectColumns),
		orgID, userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]MachineRow, 0)
	for rows.Next() {
		m, err := scanMachine(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.hydrateRoots(ctx, orgID, userID, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) hydrateRoots(ctx context.Context, orgID, userID string, machines []MachineRow) error {
	if len(machines) == 0 {
		return nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id::text, machine_id, label, folder, created_at
		 FROM machine_roots
		 WHERE org_id = $1 AND user_id = $2
		 ORDER BY lower(label) ASC, created_at ASC`,
		orgID, userID,
	)
	if err != nil {
		return err
	}
	defer rows.Close()
	byMachine := make(map[string][]MachineRoot, len(machines))
	for rows.Next() {
		var r MachineRoot
		var created time.Time
		if err := rows.Scan(&r.ID, &r.MachineID, &r.Label, &r.Folder, &created); err != nil {
			return err
		}
		r.CreatedAt = created.UTC().Format(time.RFC3339Nano)
		byMachine[r.MachineID] = append(byMachine[r.MachineID], r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range machines {
		if roots := byMachine[machines[i].MachineID]; len(roots) > 0 {
			machines[i].Roots = roots
		}
	}
	return nil
}

func defaultRootLabel(folder string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(folder), `/\`)
	if trimmed == "" {
		return strings.TrimSpace(folder)
	}
	idx := strings.LastIndexAny(trimmed, `/\`)
	if idx >= 0 && idx+1 < len(trimmed) {
		return trimmed[idx+1:]
	}
	return trimmed
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

// AddRoot approves a local folder on an owned paired Machine (idempotent on folder path)
// and pushes a live machine_list update to the Member.
func (s *Store) AddRoot(ctx context.Context, orgID, userID, machineID, folder, label string) (*MachineRoot, error) {
	machineID = strings.TrimSpace(machineID)
	folder = strings.TrimSpace(folder)
	label = strings.TrimSpace(label)
	if machineID == "" || folder == "" {
		return nil, errBadRequest("machine_id and folder are required")
	}
	if strings.ContainsRune(folder, 0) || len(folder) > 1024 {
		return nil, errBadRequest("invalid folder path")
	}
	if label == "" {
		label = defaultRootLabel(folder)
	}
	if len(label) > 120 {
		label = truncateUTF8(label, 120)
	}

	var out MachineRoot
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM machines WHERE machine_id = $1 AND org_id = $2 AND user_id = $3)`,
			machineID, orgID, userID,
		).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return errNotFound("no such machine")
		}
		var created time.Time
		if err := tx.QueryRow(ctx,
			`INSERT INTO machine_roots (org_id, user_id, machine_id, label, folder)
			 VALUES ($1, $2, $3, $4, $5)
			 ON CONFLICT (org_id, user_id, machine_id, folder)
			 DO UPDATE SET label = COALESCE(NULLIF(EXCLUDED.label, ''), machine_roots.label)
			 RETURNING id::text, machine_id, label, folder, created_at`,
			orgID, userID, machineID, label, folder,
		).Scan(&out.ID, &out.MachineID, &out.Label, &out.Folder, &created); err != nil {
			return err
		}
		out.CreatedAt = created.UTC().Format(time.RFC3339Nano)
		if err := notifyMachinesTx(ctx, tx, orgID, userID, machineID, "updated"); err != nil {
			return err
		}
		return notifyProjectFoldersTx(ctx, tx, orgID, userID, out.ID)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// RemoveRoot revokes one approved local root folder on an owned paired Machine.
func (s *Store) RemoveRoot(ctx context.Context, orgID, userID, machineID, rootID string) error {
	machineID = strings.TrimSpace(machineID)
	rootID = strings.TrimSpace(rootID)
	if machineID == "" || rootID == "" {
		return errBadRequest("machine_id and root_id are required")
	}
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var rootExists bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (
			   SELECT 1 FROM machine_roots
			   WHERE id = $1::uuid AND org_id = $2 AND user_id = $3 AND machine_id = $4
			 )`,
			rootID, orgID, userID, machineID,
		).Scan(&rootExists); err != nil {
			return err
		}
		if !rootExists {
			return errNotFound("no such folder")
		}
		if err := notifyProjectFoldersTx(ctx, tx, orgID, userID, rootID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM machine_roots
			 WHERE id = $1::uuid AND org_id = $2 AND user_id = $3 AND machine_id = $4`,
			rootID, orgID, userID, machineID,
		); err != nil {
			return err
		}
		return notifyMachinesTx(ctx, tx, orgID, userID, machineID, "updated")
	})
}

// Update modifies editable metadata on an owned Machine and notifies listeners.
func (s *Store) Update(ctx context.Context, orgID, userID, machineID string, patch UpdatePatch) (*MachineRow, error) {
	label := nonEmptyPtr(patch.Label)
	if label != nil {
		trimmed := truncateUTF8(*label, 120)
		label = &trimmed
	}
	osName := nonEmptyPtr(patch.OS)
	osVer := nonEmptyPtr(patch.OSVersion)
	appVer := nonEmptyPtr(patch.AppVersion)

	var updated *MachineRow
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		m, err := scanMachine(tx.QueryRow(ctx,
			fmt.Sprintf(`UPDATE machines SET
			   label = COALESCE($4, label),
			   os = COALESCE($5, os),
			   os_version = COALESCE($6, os_version),
			   app_version = COALESCE($7, app_version)
			 WHERE machine_id = $1 AND org_id = $2 AND user_id = $3
			 RETURNING %s`, machineSelectColumns),
			machineID, orgID, userID, label, osName, osVer, appVer,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such machine")
		}
		if err != nil {
			return err
		}
		if label != nil {
			if _, err := tx.Exec(ctx,
				`UPDATE chats SET machine_label = $2 WHERE machine_id = $1 AND org_id = $3`,
				machineID, *label, orgID,
			); err != nil {
				return err
			}
		}
		updated = m
		if err := notifyMachinesTx(ctx, tx, orgID, userID, machineID, "updated"); err != nil {
			return err
		}
		if label != nil {
			return notifyMachineProjectsTx(ctx, tx, orgID, userID, machineID, false)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// Deauthorize removes a Machine owned by (orgID, userID) along with its
// approved roots (via ON DELETE CASCADE). Projects are independent of Machines
// and remain untouched.
func (s *Store) Deauthorize(ctx context.Context, orgID, userID, machineID string) (DeauthorizeResult, error) {
	var res DeauthorizeResult
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var sessHash *string
		err := tx.QueryRow(ctx,
			`SELECT session_hash FROM machines WHERE machine_id = $1 AND org_id = $2 AND user_id = $3 FOR UPDATE`,
			machineID, orgID, userID,
		).Scan(&sessHash)
		if errors.Is(err, pgx.ErrNoRows) {
			res = DeauthorizeResult{Kind: DeauthorizeMissing}
			return nil
		}
		if err != nil {
			return err
		}

		if err := notifyMachineProjectsTx(ctx, tx, orgID, userID, machineID, true); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE chats SET machine_id = NULL, machine_label = NULL WHERE machine_id = $1 AND org_id = $2`,
			machineID, orgID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM machines WHERE machine_id = $1`, machineID); err != nil {
			return err
		}
		if err := notifyMachinesTx(ctx, tx, orgID, userID, machineID, "deleted"); err != nil {
			return err
		}
		statusPayload, _ := json.Marshal(map[string]any{
			"org_id":     orgID,
			"user_id":    userID,
			"machine_id": machineID,
			"online":     false,
		})
		if err := db.Notify(ctx, tx, NotifyChannelMachineStatus, string(statusPayload)); err != nil {
			return err
		}
		res = DeauthorizeResult{Kind: DeauthorizeRemoved, SessionHash: sessHash}
		return nil
	})
	return res, err
}

// TouchLastSeen refreshes last_seen_at for a connected Machine.
func (s *Store) TouchLastSeen(ctx context.Context, machineID string) error {
	_, err := s.pool.Exec(ctx, `UPDATE machines SET last_seen_at = now() WHERE machine_id = $1`, machineID)
	return err
}

// Bindable reports whether machineID is registered to userID in orgID.
func (s *Store) Bindable(ctx context.Context, machineID, userID, orgID string) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM machines WHERE machine_id = $1 AND user_id = $2 AND org_id = $3)`,
		machineID, userID, orgID,
	).Scan(&ok)
	return ok, err
}

// TeamExecutor represents an org-owned headless runner (owner_kind = 'org').
type TeamExecutor struct {
	MachineID         string        `json:"machine_id"`
	OrgID             string        `json:"org_id"`
	OwnerKind         string        `json:"owner_kind"`
	Label             *string       `json:"label"`
	DeviceName        *string       `json:"device_name"`
	OS                *string       `json:"os"`
	OSVersion         *string       `json:"os_version"`
	AppVersion        *string       `json:"app_version"`
	LastIP            *string       `json:"last_ip"`
	Pool              string        `json:"pool"`
	AllowedTeams      []string      `json:"allowed_teams"`
	AllowChannels     bool          `json:"allow_channels"`
	MaxConcurrentRuns  int              `json:"max_concurrent_runs"`
	ExecPolicyName     string           `json:"exec_policy_name"`
	AlertChannelID     *string          `json:"alert_channel_id,omitempty"`
	Telemetry          MachineTelemetry `json:"telemetry,omitempty"`
	Harnesses          []HarnessHealth  `json:"harnesses,omitempty"`
	TelemetryUpdatedAt *string          `json:"telemetry_updated_at,omitempty"`
	FirstConnectedAt   string           `json:"first_connected_at"`
	LastConnectedAt   string        `json:"last_connected_at"`
	LastSeenAt        string        `json:"last_seen_at"`
	Online            bool          `json:"online"`
	Roots             []MachineRoot `json:"roots"`
}

// TeamExecutorPatch holds editable configuration fields for PATCH /api/v1/org/executors/{id}.
type TeamExecutorPatch struct {
	Label             *string
	Pool              *string
	AllowedTeams      *[]string
	AllowChannels     *bool
	MaxConcurrentRuns *int
	ExecPolicyName    *string
	AlertChannelID    *string
}

// TeamEnrollmentToken is the one-time enrollment secret returned when creating an org runner token.
type TeamEnrollmentToken struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
}

const teamExecutorSelectColumns = `
	machine_id, org_id::text, owner_kind, label, device_name,
	os, os_version, app_version, last_ip,
	pool, allowed_teams, allow_channels, max_concurrent_runs, exec_policy_name,
	alert_channel_id::text, COALESCE(telemetry_json, '{}'::jsonb), COALESCE(harness_status_json, '[]'::jsonb), telemetry_updated_at,
	first_connected_at, last_connected_at, last_seen_at
`

func scanTeamExecutor(row pgx.Row) (*TeamExecutor, error) {
	var e TeamExecutor
	var firstConn, lastConn, lastSeen time.Time
	var telUpdated *time.Time
	var telRaw, harRaw []byte
	err := row.Scan(
		&e.MachineID, &e.OrgID, &e.OwnerKind, &e.Label, &e.DeviceName,
		&e.OS, &e.OSVersion, &e.AppVersion, &e.LastIP,
		&e.Pool, &e.AllowedTeams, &e.AllowChannels, &e.MaxConcurrentRuns, &e.ExecPolicyName,
		&e.AlertChannelID, &telRaw, &harRaw, &telUpdated,
		&firstConn, &lastConn, &lastSeen,
	)
	if err != nil {
		return nil, err
	}
	if len(telRaw) > 0 && string(telRaw) != "null" {
		_ = json.Unmarshal(telRaw, &e.Telemetry)
	}
	if len(harRaw) > 0 && string(harRaw) != "null" {
		_ = json.Unmarshal(harRaw, &e.Harnesses)
	}
	if telUpdated != nil {
		s := telUpdated.UTC().Format(time.RFC3339Nano)
		e.TelemetryUpdatedAt = &s
	}
	if e.AllowedTeams == nil {
		e.AllowedTeams = []string{}
	}
	e.Roots = []MachineRoot{}
	e.FirstConnectedAt = firstConn.UTC().Format(time.RFC3339Nano)
	e.LastConnectedAt = lastConn.UTC().Format(time.RFC3339Nano)
	e.LastSeenAt = lastSeen.UTC().Format(time.RFC3339Nano)
	return &e, nil
}

func sanitizeTeamList(teams []string) []string {
	out := make([]string, 0, len(teams))
	seen := make(map[string]struct{}, len(teams))
	for _, t := range teams {
		trimmed := truncateUTF8(strings.TrimSpace(t), 120)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func (s *Store) hydrateTeamExecutorRoots(ctx context.Context, orgID string, executors []TeamExecutor) error {
	if len(executors) == 0 {
		return nil
	}
	ids := make([]string, len(executors))
	for i := range executors {
		ids[i] = executors[i].MachineID
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id::text, machine_id, label, folder, isolation_mode, created_at
		 FROM machine_roots
		 WHERE org_id = $1 AND machine_id = ANY($2)
		 ORDER BY lower(label) ASC, created_at ASC`,
		orgID, ids,
	)
	if err != nil {
		return err
	}
	defer rows.Close()
	byMachine := make(map[string][]MachineRoot, len(executors))
	for rows.Next() {
		var r MachineRoot
		var created time.Time
		if err := rows.Scan(&r.ID, &r.MachineID, &r.Label, &r.Folder, &r.IsolationMode, &created); err != nil {
			return err
		}
		r.CreatedAt = created.UTC().Format(time.RFC3339Nano)
		byMachine[r.MachineID] = append(byMachine[r.MachineID], r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range executors {
		if roots := byMachine[executors[i].MachineID]; len(roots) > 0 {
			executors[i].Roots = roots
		}
	}
	return nil
}

// ListTeamExecutors returns all org-owned Team Executors (owner_kind = 'org') in orgID
// along with their configured machine_roots.
func (s *Store) ListTeamExecutors(ctx context.Context, orgID string) ([]TeamExecutor, error) {
	rows, err := s.pool.Query(ctx,
		fmt.Sprintf(`SELECT %s FROM machines
		 WHERE org_id = $1 AND owner_kind = 'org'
		 ORDER BY last_connected_at DESC`, teamExecutorSelectColumns),
		orgID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]TeamExecutor, 0)
	for rows.Next() {
		e, err := scanTeamExecutor(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.hydrateTeamExecutorRoots(ctx, orgID, out); err != nil {
		return nil, err
	}
	return out, nil
}

// CreateTeamEnrollmentToken issues a one-time pairing token with owner_kind = 'org'
// for enrolling a headless Team Executor into orgID.
func (s *Store) CreateTeamEnrollmentToken(
	ctx context.Context,
	orgID, creatorUserID, pool string,
	allowedTeams []string,
	allowChannels bool,
	ttlMinutes int,
) (*TeamEnrollmentToken, error) {
	if ttlMinutes <= 0 {
		ttlMinutes = 60
	}
	if ttlMinutes > 10080 {
		ttlMinutes = 10080
	}
	cleanPool := truncateUTF8(strings.TrimSpace(pool), 120)
	cleanTeams := sanitizeTeamList(allowedTeams)

	secret, err := crypto.RandomToken()
	if err != nil {
		return nil, err
	}
	id := crypto.UUIDv7()
	expiresAt := time.Now().UTC().Add(time.Duration(ttlMinutes) * time.Minute)
	var expAt time.Time
	err = s.pool.QueryRow(ctx,
		`INSERT INTO pairing_tokens
		   (id, org_id, user_id, secret_hash, expires_at, auth_generation, owner_kind, pool, allowed_teams, allow_channels)
		 SELECT $1, $2, $3, $4, $5, u.auth_generation, 'org', $6, $7, $8
		 FROM users u
		 WHERE u.id = $3 AND u.org_id = $2 AND u.active = true
		 RETURNING expires_at`,
		id, orgID, creatorUserID, crypto.SHA256HexString(secret), expiresAt,
		cleanPool, cleanTeams, allowChannels,
	).Scan(&expAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errUnauthorized("invalid or inactive creator")
	}
	if err != nil {
		return nil, err
	}
	return &TeamEnrollmentToken{
		Token:     secret,
		ExpiresAt: expAt.UTC().Format(time.RFC3339Nano),
	}, nil
}

// EnrollRootInput describes one approved folder root submitted during Team
// Executor enrollment, including its isolation mode ('shared' or 'worktree').
type EnrollRootInput struct {
	Folder        string `json:"folder"`
	Label         string `json:"label"`
	IsolationMode string `json:"isolation_mode"`
}

// RedeemTeamEnrollmentToken atomically consumes an org Team Executor enrollment
// token from pairing_tokens, registers the org-owned Team Executor with the
// token's policy (org, pool, allowed_teams, allow_channels), and registers any
// requested roots preserving their isolation_mode.
func (s *Store) RedeemTeamEnrollmentToken(
	ctx context.Context,
	secret, machineID, label, requestedPool string,
	roots []EnrollRootInput,
) (*TeamExecutor, error) {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return nil, errUnauthorized("missing enrollment token")
	}
	machineID = strings.TrimSpace(machineID)
	if machineID == "" {
		machineID = crypto.UUIDv7()
	} else {
		var exists bool
		if err := s.pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM machines WHERE machine_id = $1)`,
			machineID,
		).Scan(&exists); err != nil {
			return nil, err
		}
		if exists {
			return nil, &APIError{Status: http.StatusConflict, Code: "machine_id_taken", Message: "machine_id is already registered"}
		}
	}
	var (
		orgID         string
		creatorUserID string
		tokPool       string
		allowedTeams  []string
		allowChannels bool
	)
	err := s.pool.QueryRow(ctx,
		`UPDATE pairing_tokens SET used_at = now()
		 WHERE secret_hash = $1
		   AND owner_kind = 'org'
		   AND used_at IS NULL
		   AND expires_at > now()
		 RETURNING org_id::text, user_id::text, COALESCE(pool, ''), COALESCE(allowed_teams, '{}'), COALESCE(allow_channels, FALSE)`,
		crypto.SHA256HexString(secret),
	).Scan(&orgID, &creatorUserID, &tokPool, &allowedTeams, &allowChannels)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errUnauthorized("invalid or expired enrollment token")
	}
	if err != nil {
		return nil, err
	}
	pool := strings.TrimSpace(tokPool)
	if pool == "" {
		pool = strings.TrimSpace(requestedPool)
	}
	exec, err := s.RegisterTeamExecutor(ctx, orgID, creatorUserID, RegisterTeamExecutorInput{
		MachineID:     machineID,
		Label:         strings.TrimSpace(label),
		Pool:          pool,
		AllowedTeams:  allowedTeams,
		AllowChannels: allowChannels,
	})
	if err != nil {
		return nil, err
	}
	for _, r := range roots {
		folder := strings.TrimSpace(r.Folder)
		if folder == "" {
			continue
		}
		rootLabel := strings.TrimSpace(r.Label)
		if rootLabel == "" {
			rootLabel = filepath.Base(folder)
		}
		isoMode := strings.ToLower(strings.TrimSpace(r.IsolationMode))
		if isoMode != "worktree" {
			isoMode = "shared"
		}
		if _, err := s.pool.Exec(ctx,
			`INSERT INTO machine_roots (id, org_id, user_id, machine_id, label, folder, isolation_mode)
			 VALUES ($1::uuid, $2::uuid, NULL, $3, $4, $5, $6)
			 ON CONFLICT (org_id, machine_id, folder) WHERE user_id IS NULL DO UPDATE
			   SET label = EXCLUDED.label, isolation_mode = EXCLUDED.isolation_mode`,
			crypto.UUIDv7(), orgID, exec.MachineID, rootLabel, folder, isoMode,
		); err != nil {
			return nil, fmt.Errorf("register enrolled root %q: %w", folder, err)
		}
	}
	return exec, nil
}

// UpdateTeamExecutor updates configuration fields on an org-owned Team Executor.
func (s *Store) UpdateTeamExecutor(ctx context.Context, orgID, machineID string, patch TeamExecutorPatch) (*TeamExecutor, error) {
	machineID = strings.TrimSpace(machineID)
	if machineID == "" {
		return nil, errBadRequest("invalid executor id")
	}

	var setLabel bool
	var labelVal *string
	if patch.Label != nil {
		setLabel = true
		trimmed := truncateUTF8(strings.TrimSpace(*patch.Label), 120)
		if trimmed != "" {
			labelVal = &trimmed
		}
	}

	var setPool bool
	var poolVal string
	if patch.Pool != nil {
		setPool = true
		poolVal = truncateUTF8(strings.TrimSpace(*patch.Pool), 120)
	}

	var setTeams bool
	var teamsVal []string
	if patch.AllowedTeams != nil {
		setTeams = true
		teamsVal = sanitizeTeamList(*patch.AllowedTeams)
	} else {
		teamsVal = []string{}
	}

	var setAllowChannels bool
	var allowChannelsVal bool
	if patch.AllowChannels != nil {
		setAllowChannels = true
		allowChannelsVal = *patch.AllowChannels
	}

	var setMaxRuns bool
	var maxRunsVal int
	if patch.MaxConcurrentRuns != nil {
		if *patch.MaxConcurrentRuns < 1 || *patch.MaxConcurrentRuns > 128 {
			return nil, errBadRequest("max_concurrent_runs must be between 1 and 128")
		}
		setMaxRuns = true
		maxRunsVal = *patch.MaxConcurrentRuns
	}

	var setPolicy bool
	var policyVal string
	if patch.ExecPolicyName != nil {
		trimmed := truncateUTF8(strings.TrimSpace(*patch.ExecPolicyName), 120)
		if trimmed == "" {
			return nil, errBadRequest("exec_policy_name cannot be empty")
		}
		setPolicy = true
		policyVal = trimmed
	}

	var setAlertChannel bool
	var alertChannelVal *string
	if patch.AlertChannelID != nil {
		setAlertChannel = true
		trimmed := strings.TrimSpace(*patch.AlertChannelID)
		if trimmed != "" {
			if !crypto.IsUUID(trimmed) {
				return nil, errBadRequest("invalid alert_channel_id")
			}
			alertChannelVal = &trimmed
		}
	}

	updated, err := scanTeamExecutor(s.pool.QueryRow(ctx,
		fmt.Sprintf(`UPDATE machines SET
		   label               = CASE WHEN $3 THEN $4 ELSE label END,
		   pool                = CASE WHEN $5 THEN $6 ELSE pool END,
		   allowed_teams       = CASE WHEN $7 THEN $8 ELSE allowed_teams END,
		   allow_channels      = CASE WHEN $9 THEN $10 ELSE allow_channels END,
		   max_concurrent_runs = CASE WHEN $11 THEN $12 ELSE max_concurrent_runs END,
		   exec_policy_name    = CASE WHEN $13 THEN $14 ELSE exec_policy_name END,
		   alert_channel_id    = CASE WHEN $15 THEN $16::uuid ELSE alert_channel_id END
		 WHERE machine_id = $1 AND org_id = $2 AND owner_kind = 'org'
		 RETURNING %s`, teamExecutorSelectColumns),
		machineID, orgID,
		setLabel, labelVal,
		setPool, poolVal,
		setTeams, teamsVal,
		setAllowChannels, allowChannelsVal,
		setMaxRuns, maxRunsVal,
		setPolicy, policyVal,
		setAlertChannel, alertChannelVal,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such team executor")
	}
	if err != nil {
		return nil, err
	}
	list := []TeamExecutor{*updated}
	if err := s.hydrateTeamExecutorRoots(ctx, orgID, list); err != nil {
		return nil, err
	}
	return &list[0], nil
}

// RegisterTeamExecutorInput configures an org-owned Team Executor (owner_kind = 'org').
type RegisterTeamExecutorInput struct {
	MachineID         string
	Label             string
	Pool              string
	AllowedTeams      []string
	AllowChannels     bool
	MaxConcurrentRuns int
	ExecPolicyName    string
}

// RegisterTeamExecutor creates or updates an org-owned Team Executor row so headless
// guild-runner instances can be managed via /api/v1/org/executors and push telemetry.
func (s *Store) RegisterTeamExecutor(ctx context.Context, orgID, userID string, in RegisterTeamExecutorInput) (*TeamExecutor, error) {
	machineID := strings.TrimSpace(in.MachineID)
	if machineID == "" {
		return nil, errBadRequest("machine_id is required")
	}
	label := strings.TrimSpace(in.Label)
	if label == "" {
		label = machineID
	}
	pool := strings.TrimSpace(in.Pool)
	if pool == "" {
		pool = machineID
	}
	maxRuns := in.MaxConcurrentRuns
	if maxRuns <= 0 {
		maxRuns = 4
	}
	policy := strings.TrimSpace(in.ExecPolicyName)
	if policy == "" {
		policy = "default"
	}
	teams := make([]string, 0, len(in.AllowedTeams))
	seen := make(map[string]struct{}, len(in.AllowedTeams))
	for _, t := range in.AllowedTeams {
		trimmed := strings.TrimSpace(t)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; !dup {
			seen[trimmed] = struct{}{}
			teams = append(teams, trimmed)
		}
	}
	row, err := scanTeamExecutor(s.pool.QueryRow(ctx,
		fmt.Sprintf(`INSERT INTO machines
		   (machine_id, org_id, user_id, owner_kind, label, device_name, os, pool, allowed_teams, allow_channels, max_concurrent_runs, exec_policy_name)
		 VALUES ($1, $2, NULLIF($9, '')::uuid, 'org', $3, $3, 'linux', $4, $5, $6, $7, $8)
		 ON CONFLICT (machine_id) DO UPDATE SET
		   owner_kind          = 'org',
		   user_id             = COALESCE(machines.user_id, NULLIF($9, '')::uuid),
		   label               = EXCLUDED.label,
		   pool                = EXCLUDED.pool,
		   allowed_teams       = EXCLUDED.allowed_teams,
		   allow_channels      = EXCLUDED.allow_channels,
		   max_concurrent_runs = EXCLUDED.max_concurrent_runs,
		   exec_policy_name    = EXCLUDED.exec_policy_name
		 WHERE machines.org_id = $2
		 RETURNING %s`, teamExecutorSelectColumns),
		machineID, orgID, label, pool, teams, in.AllowChannels, maxRuns, policy, strings.TrimSpace(userID),
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errForbidden("machine belongs to another organization")
	}
	if err != nil {
		return nil, err
	}
	list := []TeamExecutor{*row}
	if err := s.hydrateTeamExecutorRoots(ctx, orgID, list); err != nil {
		return nil, err
	}
	return &list[0], nil
}

// DeleteTeamExecutor removes an org-owned Team Executor and cascades its machine_roots.
func (s *Store) DeleteTeamExecutor(ctx context.Context, orgID, machineID string) error {
	machineID = strings.TrimSpace(machineID)
	if machineID == "" {
		return errBadRequest("invalid executor id")
	}
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var existing string
		err := tx.QueryRow(ctx,
			`SELECT machine_id FROM machines
			 WHERE machine_id = $1 AND org_id = $2 AND owner_kind = 'org'
			 FOR UPDATE`,
			machineID, orgID,
		).Scan(&existing)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such team executor")
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE chats SET machine_id = NULL, machine_label = NULL WHERE machine_id = $1 AND org_id = $2`,
			machineID, orgID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM machines WHERE machine_id = $1 AND org_id = $2 AND owner_kind = 'org'`,
			machineID, orgID,
		); err != nil {
			return err
		}
		statusPayload, _ := json.Marshal(map[string]any{
			"org_id":     orgID,
			"user_id":    "",
			"machine_id": machineID,
			"online":     false,
		})
		return db.Notify(ctx, tx, NotifyChannelMachineStatus, string(statusPayload))
	})
}
