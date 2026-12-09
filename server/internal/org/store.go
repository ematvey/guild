package org

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/internal/config"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/db"
)

const (
	KVThreadKagentAgent       = "thread_kagent_agent"
	KVRoutineKagentAgent      = "routine_kagent_agent"
	KVRemoteImages            = "remote_images"
	KVWorkspaceName           = "workspace_name"
	KVWorkspaceLogoKey        = "workspace_logo_key"
	KVManagedAssistantPrompt  = "managed_assistant_prompt"
	KVManagedAssistantHarness = "managed_assistant_harness"
	KVKagentAgentAvailability = "kagent_agent_availability"
	KVKagentAgentDisplayNames = "kagent_agent_display_names"
)

var reKagentTarget = regexp.MustCompile(`^[a-z0-9](?:[-a-z0-9.]*[a-z0-9])?/[a-z0-9](?:[-a-z0-9.]*[a-z0-9])?$`)

// Identity is the organization identity and settings snapshot returned by /api/v1/org
// and /api/v1/org/settings.
type Identity struct {
	Name               string  `json:"name"`
	LogoURL            *string `json:"logo_url"`
	Telemetry          bool    `json:"telemetry"`
	TelemetryEnabled   bool    `json:"telemetry_enabled"`
	RemoteImages       string  `json:"remote_images"`
	ThreadKagentAgent  string  `json:"thread_kagent_agent"`
	RoutineKagentAgent string  `json:"routine_kagent_agent"`
	WorkspaceLogoKey   *string `json:"workspace_logo_key,omitempty"`
}

// UpdatePatch holds optional fields for PUT /api/v1/org and PUT /api/v1/org/settings.
type UpdatePatch struct {
	Name               *string
	RemoteImages       *string
	ThreadKagentAgent  *string
	RoutineKagentAgent *string
}

// EventRow represents a single row from the events table.
type EventRow struct {
	ID        string          `json:"id"`
	OrgID     string          `json:"org_id"`
	Kind      string          `json:"kind"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt string          `json:"created_at"`
}

// APIError is a structured HTTP error for org routes.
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
func errInternal(msg string) *APIError   { return &APIError{http.StatusInternalServerError, "internal", msg} }

// Store manages org identity, org_kv settings, and org_events in PostgreSQL.
type Store struct {
	pool *pgxpool.Pool
	cfg  *config.Config
}

// NewStore creates an org Store.
func NewStore(pool *pgxpool.Pool, cfg *config.Config) *Store {
	return &Store{pool: pool, cfg: cfg}
}

// GetIdentity loads workspace name, logo URL, effective remote_images policy,
// effective Thread/Routine kagent target Agents, and always-on telemetry state.
func (s *Store) GetIdentity(ctx context.Context, orgID string) (*Identity, error) {
	var name string
	var logoURL *string
	err := s.pool.QueryRow(ctx, "SELECT name, logo_url FROM orgs WHERE id = $1", orgID).Scan(&name, &logoURL)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("organization not found")
	}
	if err != nil {
		return nil, err
	}

	kv, err := s.loadKV(ctx, orgID,
		KVRemoteImages, KVThreadKagentAgent, KVRoutineKagentAgent, KVWorkspaceLogoKey,
	)
	if err != nil {
		return nil, err
	}

	remoteImages := string(s.cfg.RemoteImages)
	if saved, ok := kv[KVRemoteImages]; ok && config.IsValidRemoteImagesPolicy(saved) {
		remoteImages = saved
	}

	defaultTarget := s.cfg.Kagent.PersonalAgent
	if defaultTarget == "" {
		defaultTarget = config.DefaultPersonalAgent
	}
	threadTarget := defaultTarget
	if saved := strings.TrimSpace(kv[KVThreadKagentAgent]); saved != "" {
		threadTarget = saved
	}
	routineTarget := defaultTarget
	if saved := strings.TrimSpace(kv[KVRoutineKagentAgent]); saved != "" {
		routineTarget = saved
	}

	var logoKey *string
	if k := strings.TrimSpace(kv[KVWorkspaceLogoKey]); k != "" {
		logoKey = &k
	}

	return &Identity{
		Name:               name,
		LogoURL:            logoURL,
		Telemetry:          true,
		TelemetryEnabled:   true,
		RemoteImages:       remoteImages,
		ThreadKagentAgent:  threadTarget,
		RoutineKagentAgent: routineTarget,
		WorkspaceLogoKey:   logoKey,
	}, nil
}

// Update atomically applies org branding and settings changes and notifies listeners.
func (s *Store) Update(ctx context.Context, orgID string, patch UpdatePatch) (*Identity, error) {
	if patch.Name == nil && patch.RemoteImages == nil && patch.ThreadKagentAgent == nil && patch.RoutineKagentAgent == nil {
		return nil, errBadRequest("no settings fields provided")
	}

	if patch.Name != nil {
		trimmed := strings.TrimSpace(*patch.Name)
		if trimmed == "" {
			return nil, errBadRequest("missing name")
		}
		if len([]byte(trimmed)) > 100 {
			return nil, errBadRequest("name too long (max 100 bytes)")
		}
		patch.Name = &trimmed
	}
	if patch.RemoteImages != nil {
		v := strings.TrimSpace(*patch.RemoteImages)
		if !config.IsValidRemoteImagesPolicy(v) {
			return nil, errBadRequest("remote_images must be auto, click or never")
		}
		patch.RemoteImages = &v
	}
	if patch.ThreadKagentAgent != nil {
		v := strings.TrimSpace(*patch.ThreadKagentAgent)
		if v != "" && !reKagentTarget.MatchString(v) {
			return nil, errBadRequest("thread_kagent_agent must be namespace/name")
		}
		patch.ThreadKagentAgent = &v
	}
	if patch.RoutineKagentAgent != nil {
		v := strings.TrimSpace(*patch.RoutineKagentAgent)
		if v != "" && !reKagentTarget.MatchString(v) {
			return nil, errBadRequest("routine_kagent_agent must be namespace/name")
		}
		patch.RoutineKagentAgent = &v
	}

	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if patch.Name != nil {
			tag, err := tx.Exec(ctx, "UPDATE orgs SET name = $2 WHERE id = $1", orgID, *patch.Name)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return errNotFound("organization not found")
			}
			if err := putKVTx(ctx, tx, orgID, KVWorkspaceName, *patch.Name); err != nil {
				return err
			}
		}
		if patch.RemoteImages != nil {
			if err := putKVTx(ctx, tx, orgID, KVRemoteImages, *patch.RemoteImages); err != nil {
				return err
			}
		}
		if patch.ThreadKagentAgent != nil {
			if *patch.ThreadKagentAgent == "" {
				if err := deleteKVTx(ctx, tx, orgID, KVThreadKagentAgent); err != nil {
					return err
				}
			} else if err := putKVTx(ctx, tx, orgID, KVThreadKagentAgent, *patch.ThreadKagentAgent); err != nil {
				return err
			}
		}
		if patch.RoutineKagentAgent != nil {
			if *patch.RoutineKagentAgent == "" {
				if err := deleteKVTx(ctx, tx, orgID, KVRoutineKagentAgent); err != nil {
					return err
				}
			} else if err := putKVTx(ctx, tx, orgID, KVRoutineKagentAgent, *patch.RoutineKagentAgent); err != nil {
				return err
			}
		}
		return notifyWorkspaceIdentityTx(ctx, tx, orgID)
	})
	if err != nil {
		return nil, err
	}
	return s.GetIdentity(ctx, orgID)
}

// SetLogo updates orgs.logo_url and org_kv['workspace_logo_key'] and notifies listeners.
func (s *Store) SetLogo(ctx context.Context, orgID, objectKey, logoURL string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "UPDATE orgs SET logo_url = $2 WHERE id = $1", orgID, logoURL)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound("organization not found")
		}
		if err := putKVTx(ctx, tx, orgID, KVWorkspaceLogoKey, objectKey); err != nil {
			return err
		}
		return notifyWorkspaceIdentityTx(ctx, tx, orgID)
	})
}

// ClearLogo clears orgs.logo_url and org_kv['workspace_logo_key'] and returns the previous key if any.
func (s *Store) ClearLogo(ctx context.Context, orgID string) (string, error) {
	var prevKey string
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		_ = tx.QueryRow(ctx, "SELECT value FROM org_kv WHERE org_id = $1 AND key = $2", orgID, KVWorkspaceLogoKey).Scan(&prevKey)
		if _, err := tx.Exec(ctx, "UPDATE orgs SET logo_url = NULL WHERE id = $1", orgID); err != nil {
			return err
		}
		if err := deleteKVTx(ctx, tx, orgID, KVWorkspaceLogoKey); err != nil {
			return err
		}
		return notifyWorkspaceIdentityTx(ctx, tx, orgID)
	})
	return prevKey, err
}

// EmitEvent records an organization audit event and notifies guild_events in one tx.
func (s *Store) EmitEvent(ctx context.Context, orgID, kind string, payload any) (*EventRow, error) {
	id := crypto.UUIDv7()
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal event payload: %w", err)
	}
	if len(payloadBytes) == 0 {
		payloadBytes = []byte("null")
	}
	var out EventRow
	var createdAt time.Time
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx,
			`INSERT INTO events (id, org_id, kind, payload)
			 VALUES ($1, $2, $3, $4::jsonb)
			 RETURNING id::text, org_id::text, kind, payload, created_at`,
			id, orgID, kind, string(payloadBytes),
		).Scan(&out.ID, &out.OrgID, &out.Kind, &out.Payload, &createdAt); err != nil {
			return err
		}
		notifyBody, _ := json.Marshal(map[string]string{
			"org_id":   orgID,
			"event_id": id,
			"kind":     kind,
		})
		return db.Notify(ctx, tx, "guild_events", string(notifyBody))
	})
	if err != nil {
		return nil, err
	}
	out.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	return &out, nil
}

// ListEvents returns the most recent org events up to limit (1..500).
func (s *Store) ListEvents(ctx context.Context, orgID string, limit int) ([]EventRow, error) {
	if limit < 1 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id::text, org_id::text, kind, payload, created_at
		 FROM events WHERE org_id = $1 ORDER BY created_at DESC LIMIT $2`,
		orgID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]EventRow, 0)
	for rows.Next() {
		var r EventRow
		var createdAt time.Time
		if err := rows.Scan(&r.ID, &r.OrgID, &r.Kind, &r.Payload, &createdAt); err != nil {
			return nil, err
		}
		r.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
		out = append(out, r)
	}
	return out, rows.Err()
}

// FirstOrgID returns the installation's primary organization ID, or "" if none exists.
func (s *Store) FirstOrgID(ctx context.Context) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx, "SELECT id::text FROM orgs ORDER BY created_at ASC LIMIT 1").Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// GetKV reads one org_kv entry for orgID.
func (s *Store) GetKV(ctx context.Context, orgID, key string) (string, bool, error) {
	var val string
	err := s.pool.QueryRow(ctx, "SELECT value FROM org_kv WHERE org_id = $1 AND key = $2", orgID, key).Scan(&val)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return val, true, nil
}

// GetKVMulti reads multiple org_kv entries for orgID.
func (s *Store) GetKVMulti(ctx context.Context, orgID string, keys ...string) (map[string]string, error) {
	if len(keys) == 0 {
		return map[string]string{}, nil
	}
	return s.loadKV(ctx, orgID, keys...)
}

// SetKV upserts one org_kv entry for orgID.
func (s *Store) SetKV(ctx context.Context, orgID, key, value string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		return putKVTx(ctx, tx, orgID, key, value)
	})
}

// SetKVAndNotify upserts one or more org_kv entries and emits guild_workspace_identity in one transaction.
func (s *Store) SetKVAndNotify(ctx context.Context, orgID string, entries map[string]string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		for k, v := range entries {
			if err := putKVTx(ctx, tx, orgID, k, v); err != nil {
				return err
			}
		}
		return notifyWorkspaceIdentityTx(ctx, tx, orgID)
	})
}

// DeleteKV removes one org_kv entry for orgID.
func (s *Store) DeleteKV(ctx context.Context, orgID, key string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		return deleteKVTx(ctx, tx, orgID, key)
	})
}

// NotifyWorkspaceIdentity broadcasts a workspace identity refresh over PostgreSQL NOTIFY.
func (s *Store) NotifyWorkspaceIdentity(ctx context.Context, orgID string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		return notifyWorkspaceIdentityTx(ctx, tx, orgID)
	})
}

func (s *Store) loadKV(ctx context.Context, orgID string, keys ...string) (map[string]string, error) {
	rows, err := s.pool.Query(ctx,
		"SELECT key, value FROM org_kv WHERE org_id = $1 AND key = ANY($2::text[])",
		orgID, keys,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string, len(keys))
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

func putKVTx(ctx context.Context, tx pgx.Tx, orgID, key, value string) error {
	_, err := tx.Exec(ctx,
		`INSERT INTO org_kv (org_id, key, value) VALUES ($1, $2, $3)
		 ON CONFLICT (org_id, key) DO UPDATE SET value = EXCLUDED.value`,
		orgID, key, value,
	)
	return err
}

func deleteKVTx(ctx context.Context, tx pgx.Tx, orgID, key string) error {
	_, err := tx.Exec(ctx, "DELETE FROM org_kv WHERE org_id = $1 AND key = $2", orgID, key)
	return err
}

func notifyWorkspaceIdentityTx(ctx context.Context, tx pgx.Tx, orgID string) error {
	body, _ := json.Marshal(map[string]string{"org_id": orgID})
	return db.Notify(ctx, tx, "guild_workspace_identity", string(body))
}
