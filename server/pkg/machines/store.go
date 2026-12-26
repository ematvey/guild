package machines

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
	"github.com/jackc/pgx/v5/pgxpool"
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

// MachineRoot is one Member-approved local root folder exposed by a paired Machine.
type MachineRoot struct {
	ID        string `json:"id"`
	MachineID string `json:"-"`
	Label     string `json:"label"`
	Folder    string `json:"folder"`
	CreatedAt string `json:"created_at"`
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
	machine_id, org_id::text, user_id::text, label, device_name, hardware_fingerprint,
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
// changed Machine, because Project local_folders hydrate the machine name/id.
func notifyMachineProjectsTx(ctx context.Context, exec db.Querier, orgID, userID, machineID string) error {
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
		 WHERE r.machine_id = $1`,
		machineID, orgID,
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
		`SELECT user_id::text, org_id::text FROM machines WHERE machine_id = $1`,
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
			if existing.UserID != in.UserID {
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
			return notifyMachineProjectsTx(ctx, tx, in.OrgID, in.UserID, in.MachineID)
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
				return notifyMachineProjectsTx(ctx, tx, in.OrgID, in.UserID, in.MachineID)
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
		if err := notifyMachinesTx(ctx, tx, in.OrgID, in.UserID, in.MachineID, "created"); err != nil {
			return err
		}
		return notifyMachineProjectsTx(ctx, tx, in.OrgID, in.UserID, in.MachineID)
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
		return notifyMachineProjectsTx(ctx, tx, orgID, userID, machineID)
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

		rows, err := tx.Query(ctx,
			`SELECT id::text FROM machine_roots
			 WHERE org_id = $1 AND user_id = $2 AND machine_id = $3`,
			orgID, userID, machineID,
		)
		if err != nil {
			return err
		}
		var rootIDs []string
		for rows.Next() {
			var rootID string
			if err := rows.Scan(&rootID); err != nil {
				rows.Close()
				return err
			}
			rootIDs = append(rootIDs, rootID)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, rootID := range rootIDs {
			if err := notifyProjectFoldersTx(ctx, tx, orgID, userID, rootID); err != nil {
				return err
			}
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
