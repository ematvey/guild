package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/substrate"
	"guild.dev/server/pkg/threads"
)

var reRuntimeSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// Store manages PostgreSQL persistence for Harnesses, Profiles, Actor bindings,
// Subagent runs, Dispatch approvals, and runtime-neutral Turn command state.
type Store struct {
	pool    *pgxpool.Pool
	objects s3.Store
}

// NewStore creates a runtime Store backed by pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// WithObjects attaches object storage so profile memory commits into the
// unified memory_repos Git store via pkg/gitmemory.
func (s *Store) WithObjects(objects s3.Store) *Store {
	if s != nil {
		s.objects = objects
	}
	return s
}

// Pool exposes the underlying pgxpool for coordinated transactions.
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// ValidateSlug checks that slug is a valid lowercase identifier for a Harness or Profile.
func ValidateSlug(slug string) error {
	if !reRuntimeSlug.MatchString(strings.TrimSpace(slug)) {
		return ErrBadRequest(fmt.Sprintf("slug %q must match %s", slug, reRuntimeSlug.String()))
	}
	return nil
}

// ============================================================================
// 1. Harnesses CRUD
// ============================================================================

const harnessSelectCols = `
	id::text, org_id::text, slug, label, description, image_ref, capabilities,
	default_cpu_millicores, default_memory_bytes, snapshot_fidelity,
	wakeup_probe_port, wakeup_probe_path, worker_pool, idle_timeout_seconds,
	default_env, builtin, enabled, created_at, updated_at`

func scanHarnessRow(row pgx.Row) (*HarnessRow, error) {
	var h HarnessRow
	var capsRaw, envRaw []byte
	err := row.Scan(
		&h.ID, &h.OrgID, &h.Slug, &h.Label, &h.Description, &h.ImageRef, &capsRaw,
		&h.DefaultCPUMillicores, &h.DefaultMemoryBytes, &h.SnapshotFidelity,
		&h.WakeupProbePort, &h.WakeupProbePath, &h.WorkerPool, &h.IdleTimeoutSeconds,
		&envRaw, &h.Builtin, &h.Enabled, &h.CreatedAt, &h.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	if len(capsRaw) > 0 && string(capsRaw) != "null" {
		_ = json.Unmarshal(capsRaw, &h.Capabilities)
	}
	h.DefaultEnv = make(map[string]string)
	if len(envRaw) > 0 && string(envRaw) != "null" {
		_ = json.Unmarshal(envRaw, &h.DefaultEnv)
	}
	return &h, nil
}

// ListHarnesses lists global built-in harnesses (org_id IS NULL) and org-specific harnesses.
func (s *Store) ListHarnesses(ctx context.Context, orgID string, includeDisabled bool) ([]HarnessRow, error) {
	enabledClause := "AND enabled = true"
	if includeDisabled {
		enabledClause = ""
	}
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT %s
		FROM harnesses
		WHERE (org_id IS NULL OR org_id = $1::uuid) %s
		ORDER BY builtin DESC, org_id NULLS LAST, label ASC, slug ASC
	`, harnessSelectCols, enabledClause), orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]HarnessRow, 0)
	for rows.Next() {
		h, err := scanHarnessRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *h)
	}
	return out, rows.Err()
}

// GetHarness returns a harness visible to orgID (either owned by orgID or global).
func (s *Store) GetHarness(ctx context.Context, orgID, id string) (*HarnessRow, error) {
	h, err := scanHarnessRow(s.pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT %s
		FROM harnesses
		WHERE id = $1::uuid AND (org_id IS NULL OR org_id = $2::uuid)
	`, harnessSelectCols), id, orgID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound("no such harness")
	}
	return h, err
}

// GetHarnessByID returns a harness by primary key without org filtering (for runtime execution).
func (s *Store) GetHarnessByID(ctx context.Context, id string) (*HarnessRow, error) {
	h, err := scanHarnessRow(s.pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT %s FROM harnesses WHERE id = $1::uuid
	`, harnessSelectCols), id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound("no such harness")
	}
	return h, err
}

// GetHarnessBySlug resolves a harness by slug for orgID, preferring an org-scoped override over global.
func (s *Store) GetHarnessBySlug(ctx context.Context, orgID, slug string) (*HarnessRow, error) {
	h, err := scanHarnessRow(s.pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT %s
		FROM harnesses
		WHERE slug = $2 AND (org_id = $1::uuid OR org_id IS NULL)
		ORDER BY (org_id IS NOT NULL) DESC
		LIMIT 1
	`, harnessSelectCols), orgID, strings.TrimSpace(slug)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound("no such harness")
	}
	return h, err
}

// UpsertHarness validates and inserts or updates a Harness row.
// Image references MUST be digest-pinned (@sha256:...).
func (s *Store) UpsertHarness(ctx context.Context, in HarnessRow) (*HarnessRow, error) {
	in.Slug = strings.TrimSpace(in.Slug)
	if err := ValidateSlug(in.Slug); err != nil {
		return nil, err
	}
	in.Label = strings.TrimSpace(in.Label)
	if in.Label == "" {
		in.Label = in.Slug
	}
	in.ImageRef = strings.TrimSpace(in.ImageRef)
	if err := substrate.ValidateDigestPinnedImage(in.ImageRef); err != nil {
		return nil, ErrBadRequest(err.Error())
	}
	var orgID string
	if in.OrgID != nil {
		orgID = strings.TrimSpace(*in.OrgID)
	}
	if orgID != "" {
		if !crypto.IsUUID(orgID) {
			return nil, ErrBadRequest("invalid org_id")
		}
		in.OrgID = &orgID
	} else {
		in.OrgID = nil
	}
	in.ID = strings.TrimSpace(in.ID)
	callerSuppliedID := in.ID != ""
	if !callerSuppliedID {
		in.ID = crypto.UUIDv7()
	} else if !crypto.IsUUID(in.ID) {
		return nil, ErrBadRequest("invalid harness id")
	}
	if in.DefaultCPUMillicores <= 0 {
		in.DefaultCPUMillicores = int(substrate.DefaultCPUMillicores)
	}
	if in.DefaultMemoryBytes < 268435456 {
		in.DefaultMemoryBytes = substrate.DefaultMemoryBytes
	}
	switch strings.ToLower(strings.TrimSpace(in.SnapshotFidelity)) {
	case "none", "volumes", "disk", "memory":
		in.SnapshotFidelity = strings.ToLower(strings.TrimSpace(in.SnapshotFidelity))
	case "":
		in.SnapshotFidelity = DefaultSnapshotFidelity
	default:
		return nil, ErrBadRequest("snapshot_fidelity must be none, volumes, disk, or memory")
	}
	if in.WakeupProbePort <= 0 {
		in.WakeupProbePort = int(substrate.DefaultWakeupProbePort)
	}
	if strings.TrimSpace(in.WakeupProbePath) == "" {
		in.WakeupProbePath = substrate.DefaultWakeupProbePath
	}
	if strings.TrimSpace(in.WorkerPool) == "" {
		in.WorkerPool = DefaultWorkerPool
	}
	if in.IdleTimeoutSeconds < 30 {
		in.IdleTimeoutSeconds = DefaultIdleTimeoutSeconds
	}
	if in.DefaultEnv == nil {
		in.DefaultEnv = map[string]string{}
	}

	capsBytes, err := json.Marshal(in.Capabilities)
	if err != nil {
		return nil, fmt.Errorf("marshal harness capabilities: %w", err)
	}
	envBytes, err := json.Marshal(in.DefaultEnv)
	if err != nil {
		return nil, fmt.Errorf("marshal harness default_env: %w", err)
	}

	var out *HarnessRow
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		// Check if an existing row with the same id or (org_id, slug) exists, strictly
		// enforcing org ownership so an org-scoped upsert can never mutate global built-ins
		// (org_id IS NULL) or another organization's harness.
		var existingID string
		if callerSuppliedID {
			var ownerOrgID *string
			qerr := tx.QueryRow(ctx,
				`SELECT org_id::text FROM harnesses WHERE id = $1::uuid`,
				in.ID,
			).Scan(&ownerOrgID)
			if qerr != nil && !errors.Is(qerr, pgx.ErrNoRows) {
				return qerr
			}
			if qerr == nil {
				if orgID != "" {
					if ownerOrgID == nil {
						return ErrForbidden("global built-in harnesses cannot be modified")
					}
					if *ownerOrgID != orgID {
						return ErrNotFound("no such harness")
					}
				} else if ownerOrgID != nil {
					return ErrForbidden("cannot modify org-scoped harness as global")
				}
				existingID = in.ID
			}
		}
		if existingID == "" {
			var qerr error
			if orgID != "" {
				qerr = tx.QueryRow(ctx,
					`SELECT id::text FROM harnesses WHERE org_id = $1::uuid AND slug = $2 LIMIT 1`,
					orgID, in.Slug,
				).Scan(&existingID)
			} else {
				qerr = tx.QueryRow(ctx,
					`SELECT id::text FROM harnesses WHERE org_id IS NULL AND slug = $1 LIMIT 1`,
					in.Slug,
				).Scan(&existingID)
			}
			if qerr != nil && !errors.Is(qerr, pgx.ErrNoRows) {
				return qerr
			}
		}

		if existingID != "" {
			if orgID != "" {
				out, err = scanHarnessRow(tx.QueryRow(ctx, fmt.Sprintf(`
					UPDATE harnesses
					SET slug = $2,
					    label = $3,
					    description = $4,
					    image_ref = $5,
					    capabilities = $6::jsonb,
					    default_cpu_millicores = $7,
					    default_memory_bytes = $8,
					    snapshot_fidelity = $9,
					    wakeup_probe_port = $10,
					    wakeup_probe_path = $11,
					    worker_pool = $12,
					    idle_timeout_seconds = $13,
					    default_env = $14::jsonb,
					    builtin = $15,
					    enabled = $16,
					    updated_at = now()
					WHERE id = $1::uuid AND org_id = $17::uuid
					RETURNING %s
				`, harnessSelectCols),
					existingID, in.Slug, in.Label, in.Description, in.ImageRef, string(capsBytes),
					in.DefaultCPUMillicores, in.DefaultMemoryBytes, in.SnapshotFidelity,
					in.WakeupProbePort, in.WakeupProbePath, in.WorkerPool, in.IdleTimeoutSeconds,
					string(envBytes), in.Builtin, in.Enabled, orgID,
				))
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrNotFound("no such harness")
				}
				if err != nil {
					return err
				}
				notifyPayload, _ := json.Marshal(map[string]string{"org_id": orgID, "harness_id": out.ID})
				return db.Notify(ctx, tx, "guild_harnesses", string(notifyPayload))
			}
			out, err = scanHarnessRow(tx.QueryRow(ctx, fmt.Sprintf(`
				UPDATE harnesses
				SET slug = $2,
				    label = $3,
				    description = $4,
				    image_ref = $5,
				    capabilities = $6::jsonb,
				    default_cpu_millicores = $7,
				    default_memory_bytes = $8,
				    snapshot_fidelity = $9,
				    wakeup_probe_port = $10,
				    wakeup_probe_path = $11,
				    worker_pool = $12,
				    idle_timeout_seconds = $13,
				    default_env = $14::jsonb,
				    builtin = $15,
				    enabled = $16,
				    updated_at = now()
				WHERE id = $1::uuid AND org_id IS NULL
				RETURNING %s
			`, harnessSelectCols),
				existingID, in.Slug, in.Label, in.Description, in.ImageRef, string(capsBytes),
				in.DefaultCPUMillicores, in.DefaultMemoryBytes, in.SnapshotFidelity,
				in.WakeupProbePort, in.WakeupProbePath, in.WorkerPool, in.IdleTimeoutSeconds,
				string(envBytes), in.Builtin, in.Enabled,
			))
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound("no such harness")
			}
			if err != nil {
				var pgErr *pgconn.PgError
				if errors.As(err, &pgErr) && pgErr.Code == "23505" {
					return ErrConflict("profile_slug_exists", fmt.Sprintf("profile slug %q already exists", in.Slug))
				}
				return err
			}
			notifyPayload, _ := json.Marshal(map[string]string{"org_id": "", "harness_id": out.ID})
			return db.Notify(ctx, tx, "guild_harnesses", string(notifyPayload))
		}

		out, err = scanHarnessRow(tx.QueryRow(ctx, fmt.Sprintf(`
			INSERT INTO harnesses (
				id, org_id, slug, label, description, image_ref, capabilities,
				default_cpu_millicores, default_memory_bytes, snapshot_fidelity,
				wakeup_probe_port, wakeup_probe_path, worker_pool, idle_timeout_seconds,
				default_env, builtin, enabled
			)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7::jsonb, $8, $9, $10, $11, $12, $13, $14, $15::jsonb, $16, $17)
			RETURNING %s
		`, harnessSelectCols),
			in.ID, in.OrgID, in.Slug, in.Label, in.Description, in.ImageRef, string(capsBytes),
			in.DefaultCPUMillicores, in.DefaultMemoryBytes, in.SnapshotFidelity,
			in.WakeupProbePort, in.WakeupProbePath, in.WorkerPool, in.IdleTimeoutSeconds,
			string(envBytes), in.Builtin, in.Enabled,
		))
		if err != nil {
			return err
		}
		notifyPayload, _ := json.Marshal(map[string]string{"org_id": orgID, "harness_id": out.ID})
		return db.Notify(ctx, tx, "guild_harnesses", string(notifyPayload))
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// UpdateHarnessCapabilities refreshes the cached CapabilitiesResponse JSON on a harness row.
func (s *Store) UpdateHarnessCapabilities(ctx context.Context, id string, caps HarnessCapabilities) error {
	b, err := json.Marshal(caps)
	if err != nil {
		return err
	}
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var ownerOrgID *string
		err := tx.QueryRow(ctx,
			`UPDATE harnesses SET capabilities = $2::jsonb, updated_at = now() WHERE id = $1::uuid RETURNING org_id::text`,
			id, string(b),
		).Scan(&ownerOrgID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		orgID := ""
		if ownerOrgID != nil {
			orgID = *ownerOrgID
		}
		notifyPayload, _ := json.Marshal(map[string]string{"org_id": orgID, "harness_id": id})
		return db.Notify(ctx, tx, "guild_harnesses", string(notifyPayload))
	})
}

// DeleteHarness deletes an org-owned harness by id. Returns 404 if absent or owned by another org,
// 403 if it is a global built-in harness, or 409 if referenced by profiles.
func (s *Store) DeleteHarness(ctx context.Context, orgID, id string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var ownerOrgID *string
		err := tx.QueryRow(ctx, `SELECT org_id::text FROM harnesses WHERE id = $1::uuid FOR UPDATE`, id).Scan(&ownerOrgID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound("no such harness")
		}
		if err != nil {
			return err
		}
		if ownerOrgID == nil {
			return ErrForbidden("global built-in harnesses cannot be deleted")
		}
		if *ownerOrgID != orgID {
			return ErrNotFound("no such harness")
		}
		var inUse bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM profiles WHERE harness_id = $1::uuid)`, id).Scan(&inUse); err != nil {
			return err
		}
		if inUse {
			return ErrConflict("harness_in_use", "harness is referenced by one or more profiles")
		}
		tag, err := tx.Exec(ctx,
			`DELETE FROM harnesses WHERE id = $1::uuid AND org_id = $2::uuid`,
			id, orgID,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound("no such harness")
		}
		notifyPayload, _ := json.Marshal(map[string]string{"org_id": orgID, "harness_id": id})
		return db.Notify(ctx, tx, "guild_harnesses", string(notifyPayload))
	})
}

// EnsureBuiltinHarnesses idempotently seeds default built-in harnesses for orgID (or global if orgID == nil).
func (s *Store) EnsureBuiltinHarnesses(ctx context.Context, orgID *string, defaults []HarnessRow) ([]HarnessRow, error) {
	out := make([]HarnessRow, 0, len(defaults))
	for _, def := range defaults {
		def.OrgID = orgID
		def.Builtin = true
		if !def.Enabled {
			def.Enabled = true
		}
		var existing *HarnessRow
		var err error
		if orgID != nil && *orgID != "" {
			existing, err = s.GetHarnessBySlug(ctx, *orgID, def.Slug)
		} else {
			existing, err = scanHarnessRow(s.pool.QueryRow(ctx, fmt.Sprintf(`
				SELECT %s FROM harnesses WHERE org_id IS NULL AND slug = $1 LIMIT 1
			`, harnessSelectCols), strings.TrimSpace(def.Slug)))
			if errors.Is(err, pgx.ErrNoRows) {
				existing = nil
				err = nil
			}
		}
		if err == nil && existing != nil {
			desiredImage := strings.TrimSpace(def.ImageRef)
			if existing.Builtin && desiredImage != "" && existing.ImageRef != desiredImage {
				if verr := substrate.ValidateDigestPinnedImage(desiredImage); verr != nil {
					return nil, ErrBadRequest(verr.Error())
				}
				var updated *HarnessRow
				uerr := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
					row, serr := scanHarnessRow(tx.QueryRow(ctx, fmt.Sprintf(`
						UPDATE harnesses
						SET image_ref = $2, updated_at = NOW()
						WHERE id = $1::uuid AND builtin = true
						RETURNING %s
					`, harnessSelectCols), existing.ID, desiredImage))
					if serr != nil {
						return serr
					}
					updated = row
					notifyOrg := ""
					if updated.OrgID != nil {
						notifyOrg = *updated.OrgID
					}
					notifyPayload, _ := json.Marshal(map[string]string{"org_id": notifyOrg, "harness_id": updated.ID})
					return db.Notify(ctx, tx, "guild_harnesses", string(notifyPayload))
				})
				if uerr != nil {
					return nil, uerr
				}
				out = append(out, *updated)
				continue
			}
			out = append(out, *existing)
			continue
		}
		created, err := s.UpsertHarness(ctx, def)
		if err != nil {
			return nil, err
		}
		out = append(out, *created)
	}
	return out, nil
}

// ============================================================================
// 2. Profiles CRUD
// ============================================================================

const profileSelectCols = `
	swarm_id::text, swarm_instance_id::text, sponsor_id::text, COALESCE((SELECT NULLIF(btrim(u.display_name),'') FROM users u
	WHERE u.id=profiles.sponsor_id AND u.org_id=profiles.org_id AND u.active),''),
	id::text, org_id::text, slug, label, description, harness_id::text,
	model_route, system_prompt, mcp_policy, egress_profile,
	subagent_policy, COALESCE(allowed_teams, '{}'), COALESCE(default_space_ids, '{}')::text[],
	COALESCE(runtime_kind, 'guild'), COALESCE(session_mode, 'per_task'),
	singleton_chat_id::text, COALESCE(can_invoke, '{}'),
	COALESCE(external_harness, ''), COALESCE(machine_pool, ''), curator_space_id::text,
	COALESCE(dream_enabled, TRUE), COALESCE(dream_interval_hours, 6), COALESCE(dream_min_events, 5),
	last_dream_at, last_dream_cursor,
	available_in_work, is_default_thread, is_default_routine, revision, created_at, updated_at`

func scanProfileRow(row pgx.Row) (*ProfileRow, error) {
	var p ProfileRow
	var mcpRaw, egressRaw, subRaw []byte
	err := row.Scan(
		&p.SwarmID, &p.SwarmInstanceID, &p.SponsorID, &p.SponsorName,
		&p.ID, &p.OrgID, &p.Slug, &p.Label, &p.Description, &p.HarnessID,
		&p.ModelRoute, &p.SystemPrompt, &mcpRaw, &egressRaw,
		&subRaw, &p.AllowedTeams, &p.DefaultSpaceIDs,
		&p.RuntimeKind, &p.SessionMode, &p.SingletonChatID, &p.CanInvoke,
		&p.ExternalHarness, &p.MachinePool, &p.CuratorSpaceID,
		&p.DreamEnabled, &p.DreamIntervalHours, &p.DreamMinEvents,
		&p.LastDreamAt, &p.LastDreamCursor,
		&p.AvailableInWork,
		&p.IsDefaultThread, &p.IsDefaultRoutine, &p.Revision, &p.CreatedAt, &p.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	if len(mcpRaw) > 0 && string(mcpRaw) != "null" {
		_ = json.Unmarshal(mcpRaw, &p.MCPPolicy)
	}
	if len(egressRaw) > 0 && string(egressRaw) != "null" {
		_ = json.Unmarshal(egressRaw, &p.EgressProfile)
	}
	if len(subRaw) > 0 && string(subRaw) != "null" {
		_ = json.Unmarshal(subRaw, &p.SubagentPolicy)
	}
	if p.AllowedTeams == nil {
		p.AllowedTeams = []string{}
	}
	if p.DefaultSpaceIDs == nil {
		p.DefaultSpaceIDs = []string{}
	}
	if p.CanInvoke == nil {
		p.CanInvoke = []string{}
	}
	if p.RuntimeKind == "" {
		p.RuntimeKind = "guild"
	}
	if p.SessionMode == "" {
		p.SessionMode = "per_task"
	}
	return &p, nil
}

// ListProfiles returns profiles in orgID (optionally restricted to available_in_work = true).
func (s *Store) ListProfiles(ctx context.Context, orgID string, workOnly bool) ([]ProfileRow, error) {
	workClause := ""
	if workOnly {
		workClause = "AND available_in_work = true"
	}
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT %s
		FROM profiles
		WHERE org_id = $1::uuid AND swarm_id IS NULL AND swarm_instance_id IS NULL %s
		ORDER BY is_default_thread DESC, label ASC, slug ASC
	`, profileSelectCols, workClause), orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ProfileRow, 0)
	for rows.Next() {
		p, err := scanProfileRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// GetProfile loads one profile in orgID by id.
func (s *Store) GetProfile(ctx context.Context, orgID, id string) (*ProfileRow, error) {
	return s.getProfile(ctx, s.pool, orgID, id)
}

// GetProfileTx loads one profile in orgID by id using an active transaction (or pool if tx is nil).
func (s *Store) GetProfileTx(ctx context.Context, tx pgx.Tx, orgID, id string) (*ProfileRow, error) {
	if tx != nil {
		return s.getProfile(ctx, tx, orgID, id)
	}
	return s.getProfile(ctx, s.pool, orgID, id)
}

func (s *Store) getProfile(ctx context.Context, q db.Querier, orgID, id string) (*ProfileRow, error) {
	p, err := scanProfileRow(q.QueryRow(ctx, fmt.Sprintf(`
		SELECT %s FROM profiles WHERE id = $1::uuid AND org_id = $2::uuid
	`, profileSelectCols), id, orgID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound("no such profile")
	}
	return p, err
}

// GetProfileByID loads one profile by primary key without org filter.
func (s *Store) GetProfileByID(ctx context.Context, id string) (*ProfileRow, error) {
	p, err := scanProfileRow(s.pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT %s FROM profiles WHERE id = $1::uuid
	`, profileSelectCols), id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound("no such profile")
	}
	return p, err
}

// GetProfileBySlug loads one profile in orgID by unique slug.
func (s *Store) GetProfileBySlug(ctx context.Context, orgID, slug string) (*ProfileRow, error) {
	p, err := scanProfileRow(s.pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT %s FROM profiles WHERE org_id = $1::uuid AND swarm_id IS NULL AND swarm_instance_id IS NULL AND slug = $2
	`, profileSelectCols), orgID, strings.TrimSpace(slug)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound("no such profile")
	}
	return p, err
}

// GetDefaultThreadProfile returns the org's default Thread profile (or first work-available profile fallback).
func (s *Store) GetDefaultThreadProfile(ctx context.Context, orgID string) (*ProfileRow, error) {
	p, err := scanProfileRow(s.pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT %s FROM profiles
		WHERE org_id = $1::uuid AND swarm_id IS NULL AND swarm_instance_id IS NULL
		ORDER BY is_default_thread DESC, available_in_work DESC, created_at ASC
		LIMIT 1
	`, profileSelectCols), orgID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrConflict("profile_not_configured", "no execution profile is configured for this organization")
	}
	return p, err
}

// GetDefaultRoutineProfile returns the org's default Routine profile (falling back to default Thread profile).
func (s *Store) GetDefaultRoutineProfile(ctx context.Context, orgID string) (*ProfileRow, error) {
	p, err := scanProfileRow(s.pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT %s FROM profiles
		WHERE org_id = $1::uuid AND swarm_id IS NULL AND swarm_instance_id IS NULL
		ORDER BY is_default_routine DESC, is_default_thread DESC, created_at ASC
		LIMIT 1
	`, profileSelectCols), orgID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrConflict("profile_not_configured", "no execution profile is configured for this organization")
	}
	return p, err
}

// UpsertProfile inserts a new Profile or updates an existing one (bumping revision monotonically).
func (s *Store) UpsertProfile(ctx context.Context, in ProfileRow) (*ProfileRow, error) {
	in.SwarmID = nil
	in.SwarmInstanceID = nil
	return s.upsertProfile(ctx, nil, in)
}

// CreateSwarmProfile stores a new participant in the same transaction as its template.
func (s *Store) CreateSwarmProfile(ctx context.Context, tx pgx.Tx, orgID, swarmID string, in ProfileRow) (*ProfileRow, error) {
	in.ID, in.OrgID, in.SwarmID, in.SwarmInstanceID = crypto.UUIDv7(), orgID, &swarmID, nil
	return s.upsertProfile(ctx, tx, in)
}

// UpdateSwarmProfile saves a template member alongside the template in one transaction.
func (s *Store) UpdateSwarmProfile(ctx context.Context, tx pgx.Tx, orgID, swarmID, id string, in ProfileRow) error {
	if !crypto.IsUUID(id) {
		return ErrBadRequest("Invalid template member.")
	}
	var owner string
	if err := tx.QueryRow(ctx, "SELECT swarm_id::text FROM profiles WHERE id=$1 AND org_id=$2 AND swarm_id=$3 FOR UPDATE", id, orgID, swarmID).Scan(&owner); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrBadRequest("Choose a member of this template.")
		}
		return err
	}
	in.ID, in.OrgID, in.SwarmID, in.SwarmInstanceID = id, orgID, &owner, nil
	_, err := s.upsertProfile(ctx, tx, in)
	return err
}

func sanitizeInstanceProfileSlug(raw string) string {
	var b strings.Builder
	lastDash := true
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if (r == '-' || r == '_') && !lastDash && b.Len() > 0 {
			b.WriteRune(r)
			lastDash = true
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
		if b.Len() >= 64 {
			break
		}
	}
	slug := strings.Trim(b.String(), "-_")
	if slug == "" {
		return "peer"
	}
	if len(slug) > 64 {
		slug = strings.TrimRight(slug[:64], "-_")
	}
	if slug == "" {
		return "peer"
	}
	return slug
}

func pickUniqueSwarmInstanceSlug(ctx context.Context, q db.Querier, instanceID, desired string) (string, error) {
	base := sanitizeInstanceProfileSlug(desired)
	cand := base
	for suffix := 2; ; suffix++ {
		var exists bool
		if err := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM profiles WHERE swarm_instance_id = $1::uuid AND slug = $2)`, instanceID, cand).Scan(&exists); err != nil {
			return "", err
		}
		if !exists {
			return cand, nil
		}
		tail := fmt.Sprintf("-%d", suffix)
		prefix := base
		if len(prefix)+len(tail) > 64 {
			prefix = strings.TrimRight(prefix[:64-len(tail)], "-_")
		}
		if prefix == "" {
			prefix = "peer"
		}
		cand = prefix + tail
	}
}

// CreateSwarmInstanceProfile creates a new profile owned by a live swarm instance.
func (s *Store) CreateSwarmInstanceProfile(ctx context.Context, tx pgx.Tx, orgID, instanceID string, in ProfileRow) (*ProfileRow, error) {
	if !crypto.IsUUID(orgID) || !crypto.IsUUID(instanceID) {
		return nil, ErrBadRequest("valid org_id and swarm_instance_id are required")
	}
	var q db.Querier = s.pool
	if tx != nil {
		q = tx
	}
	desired := strings.TrimSpace(in.Slug)
	if desired == "" {
		desired = in.Label
	}
	uniqueSlug, err := pickUniqueSwarmInstanceSlug(ctx, q, instanceID, desired)
	if err != nil {
		return nil, err
	}
	in.ID = crypto.UUIDv7()
	in.OrgID = orgID
	in.Slug = uniqueSlug
	in.SwarmID = nil
	in.SwarmInstanceID = &instanceID
	in.AvailableInWork = false
	in.IsDefaultThread = false
	in.IsDefaultRoutine = false
	in.SessionMode = "per_task"
	in.SingletonChatID = nil
	return s.upsertProfile(ctx, tx, in)
}

// UpdateSwarmInstanceProfile updates a profile owned by a live swarm instance.
func (s *Store) UpdateSwarmInstanceProfile(ctx context.Context, tx pgx.Tx, orgID, instanceID, id string, in ProfileRow) error {
	if !crypto.IsUUID(id) || !crypto.IsUUID(instanceID) {
		return ErrBadRequest("invalid swarm instance profile")
	}
	var q db.Querier = s.pool
	if tx != nil {
		q = tx
	}
	var owner string
	if err := q.QueryRow(ctx, `SELECT swarm_instance_id::text FROM profiles WHERE id = $1::uuid AND org_id = $2::uuid AND swarm_instance_id = $3::uuid FOR UPDATE`, id, orgID, instanceID).Scan(&owner); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrBadRequest("profile does not belong to this swarm instance")
		}
		return err
	}
	in.ID = id
	in.OrgID = orgID
	in.SwarmID = nil
	in.SwarmInstanceID = &owner
	in.AvailableInWork = false
	in.IsDefaultThread = false
	in.IsDefaultRoutine = false
	in.SessionMode = "per_task"
	in.SingletonChatID = nil
	_, err := s.upsertProfile(ctx, tx, in)
	return err
}

// CloneProfileForSwarmInstance copies a source profile's full runtime configuration
// into an isolated profile owned by instanceID (swarm_id = NULL, swarm_instance_id = instanceID).
func (s *Store) CloneProfileForSwarmInstance(ctx context.Context, tx pgx.Tx, orgID, instanceID, sourceProfileID, desiredSlug string) (*ProfileRow, error) {
	if !crypto.IsUUID(orgID) || !crypto.IsUUID(instanceID) || !crypto.IsUUID(sourceProfileID) {
		return nil, ErrBadRequest("valid org_id, swarm_instance_id, and source_profile_id are required")
	}
	var q db.Querier = s.pool
	if tx != nil {
		q = tx
	}
	src, err := s.getProfile(ctx, q, orgID, sourceProfileID)
	if err != nil {
		return nil, err
	}
	slugBase := strings.TrimSpace(desiredSlug)
	if slugBase == "" {
		slugBase = src.Slug
	}
	uniqueSlug, err := pickUniqueSwarmInstanceSlug(ctx, q, instanceID, slugBase)
	if err != nil {
		return nil, err
	}
	clone := *src
	clone.ID = crypto.UUIDv7()
	clone.OrgID = orgID
	clone.Slug = uniqueSlug
	clone.SwarmID = nil
	clone.SwarmInstanceID = &instanceID
	clone.AvailableInWork = false
	clone.IsDefaultThread = false
	clone.IsDefaultRoutine = false
	clone.SessionMode = "per_task"
	clone.SingletonChatID = nil
	clone.LastDreamAt = nil
	clone.LastDreamCursor = nil
	clone.AllowedTeams = append([]string(nil), src.AllowedTeams...)
	clone.DefaultSpaceIDs = append([]string(nil), src.DefaultSpaceIDs...)
	clone.CanInvoke = append([]string(nil), src.CanInvoke...)
	return s.upsertProfile(ctx, tx, clone)
}

func (s *Store) upsertProfile(ctx context.Context, outer pgx.Tx, in ProfileRow) (*ProfileRow, error) {
	var q db.Querier = s.pool
	if outer != nil {
		q = outer
	}
	if strings.TrimSpace(in.HarnessID) == "" {
		harness, err := scanHarnessRow(q.QueryRow(ctx, fmt.Sprintf(`
			SELECT %s FROM harnesses
			WHERE slug = 'general' AND builtin AND enabled AND (org_id = $1::uuid OR org_id IS NULL)
			ORDER BY (org_id IS NOT NULL) DESC LIMIT 1
		`, harnessSelectCols), in.OrgID))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrBadRequest("a built-in general harness is required")
		}
		if err != nil {
			return nil, err
		}
		in.HarnessID = harness.ID
	}
	if !crypto.IsUUID(in.OrgID) {
		return nil, ErrBadRequest("valid org_id is required")
	}
	in.Slug = strings.TrimSpace(in.Slug)
	if err := ValidateSlug(in.Slug); err != nil {
		return nil, err
	}
	in.Label = strings.TrimSpace(in.Label)
	if in.Label == "" {
		in.Label = in.Slug
	}
	if !crypto.IsUUID(in.HarnessID) {
		return nil, ErrBadRequest("valid harness_id is required")
	}
	if err := ValidateMCPPolicy(in.MCPPolicy); err != nil {
		return nil, err
	}
	in.ID = strings.TrimSpace(in.ID)
	callerSuppliedID := in.ID != ""
	if !callerSuppliedID {
		in.ID = crypto.UUIDv7()
	} else if !crypto.IsUUID(in.ID) {
		return nil, ErrBadRequest("invalid profile id")
	}
	if in.AllowedTeams == nil {
		in.AllowedTeams = []string{}
	}
	in.RuntimeKind = strings.TrimSpace(in.RuntimeKind)
	if in.RuntimeKind == "" {
		in.RuntimeKind = "guild"
	}
	if in.RuntimeKind != "guild" && in.RuntimeKind != "external_harness" {
		return nil, ErrBadRequest("runtime_kind must be 'guild' or 'external_harness'")
	}
	in.SessionMode = strings.TrimSpace(in.SessionMode)
	if in.SessionMode == "" {
		in.SessionMode = "per_task"
	}
	if in.SessionMode != "per_task" && in.SessionMode != "singleton" {
		return nil, ErrBadRequest("session_mode must be 'per_task' or 'singleton'")
	}
	if in.CanInvoke == nil {
		in.CanInvoke = []string{}
	}
	in.ExternalHarness = strings.TrimSpace(in.ExternalHarness)
	in.MachinePool = strings.TrimSpace(in.MachinePool)
	if in.CuratorSpaceID != nil {
		trimmed := strings.TrimSpace(*in.CuratorSpaceID)
		if trimmed == "" {
			in.CuratorSpaceID = nil
		} else if !crypto.IsUUID(trimmed) {
			return nil, ErrBadRequest("invalid curator_space_id")
		} else {
			in.CuratorSpaceID = &trimmed
		}
	}
	if in.SingletonChatID != nil {
		trimmed := strings.TrimSpace(*in.SingletonChatID)
		if trimmed == "" {
			in.SingletonChatID = nil
		} else if !crypto.IsUUID(trimmed) {
			return nil, ErrBadRequest("invalid singleton_chat_id")
		} else {
			in.SingletonChatID = &trimmed
		}
	}
	defaultSpaces := make([]string, 0, len(in.DefaultSpaceIDs))
	seenSpaces := make(map[string]struct{}, len(in.DefaultSpaceIDs))
	for _, rawID := range in.DefaultSpaceIDs {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		if !crypto.IsUUID(id) {
			return nil, ErrBadRequest("invalid default_space_id")
		}
		if _, dup := seenSpaces[id]; dup {
			continue
		}
		seenSpaces[id] = struct{}{}
		defaultSpaces = append(defaultSpaces, id)
	}
	in.DefaultSpaceIDs = defaultSpaces

	mcpBytes, err := json.Marshal(in.MCPPolicy)
	if err != nil {
		return nil, fmt.Errorf("marshal mcp_policy: %w", err)
	}
	egressBytes, err := json.Marshal(in.EgressProfile)
	if err != nil {
		return nil, fmt.Errorf("marshal egress_profile: %w", err)
	}
	subBytes, err := json.Marshal(in.SubagentPolicy)
	if err != nil {
		return nil, fmt.Errorf("marshal subagent_policy: %w", err)
	}

	var out *ProfileRow
	seededMemory := false
	save := func(tx pgx.Tx) error {
		var harnessEnabled bool
		hErr := tx.QueryRow(ctx,
			`SELECT enabled FROM harnesses WHERE id = $1::uuid AND (org_id IS NULL OR org_id = $2::uuid)`,
			in.HarnessID, in.OrgID,
		).Scan(&harnessEnabled)
		if errors.Is(hErr, pgx.ErrNoRows) {
			return ErrNotFound("no such harness")
		}
		if hErr != nil {
			return hErr
		}
		var existingID, existingHarnessID string
		if callerSuppliedID {
			var ownerOrgID string
			qerr := tx.QueryRow(ctx, `SELECT org_id::text, harness_id::text, swarm_id::text, swarm_instance_id::text FROM profiles WHERE id = $1::uuid FOR UPDATE`, in.ID).Scan(&ownerOrgID, &existingHarnessID, &in.SwarmID, &in.SwarmInstanceID)
			if qerr != nil && !errors.Is(qerr, pgx.ErrNoRows) {
				return qerr
			}
			if qerr == nil {
				if ownerOrgID != in.OrgID {
					return ErrNotFound("no such profile")
				}
				existingID = in.ID
			}
			// Reject renaming or inserting a profile with a slug already owned by another profile in the same ownership scope.
			var slugOwnerID string
			serr := tx.QueryRow(ctx,
				`SELECT id::text FROM profiles WHERE org_id = $1::uuid AND slug = $2 AND id <> $3::uuid AND swarm_id IS NOT DISTINCT FROM $4::uuid AND swarm_instance_id IS NOT DISTINCT FROM $5::uuid LIMIT 1`,
				in.OrgID, in.Slug, in.ID, in.SwarmID, in.SwarmInstanceID,
			).Scan(&slugOwnerID)
			if serr != nil && !errors.Is(serr, pgx.ErrNoRows) {
				return serr
			}
			if slugOwnerID != "" {
				return ErrConflict("profile_slug_exists", fmt.Sprintf("profile slug %q already exists", in.Slug))
			}
		} else {
			qerr := tx.QueryRow(ctx,
				`SELECT id::text, harness_id::text FROM profiles WHERE org_id = $1::uuid AND slug = $2 AND swarm_id IS NULL AND swarm_instance_id IS NULL LIMIT 1`,
				in.OrgID, in.Slug,
			).Scan(&existingID, &existingHarnessID)
			if qerr != nil && !errors.Is(qerr, pgx.ErrNoRows) {
				return qerr
			}
		}
		// Reject binding a new profile or rebinding an existing profile to a disabled harness,
		// while allowing unrelated edits on an existing profile that keeps its current harness.
		if (existingID == "" || existingHarnessID != in.HarnessID) && !harnessEnabled {
			return ErrBadRequest("cannot bind profile to a disabled harness")
		}

		// Omitting the sponsor preserves it. An explicit empty string clears it.
		if in.SponsorID != nil && *in.SponsorID != "" {
			if !crypto.IsUUID(*in.SponsorID) {
				return ErrBadRequest("invalid sponsor")
			}
			var active bool
			err := tx.QueryRow(ctx, `SELECT active FROM users WHERE id=$1 AND org_id=$2 FOR SHARE`, *in.SponsorID, in.OrgID).Scan(&active)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && !active) {
				return ErrBadRequest("choose an active sponsor in this organization")
			}
			if err != nil {
				return err
			}
		}

		targetID := in.ID
		if existingID != "" {
			targetID = existingID
		}

		if in.SwarmID != nil && in.SwarmInstanceID != nil {
			return ErrBadRequest("profile cannot belong to both a swarm template and a swarm instance")
		}
		if in.SwarmID != nil || in.SwarmInstanceID != nil {
			in.IsDefaultThread, in.IsDefaultRoutine, in.AvailableInWork = false, false, false
			in.SessionMode, in.SingletonChatID = "per_task", nil
		}
		if in.IsDefaultThread {
			if _, err := tx.Exec(ctx,
				`UPDATE profiles SET is_default_thread = false WHERE org_id = $1::uuid AND id <> $2::uuid AND is_default_thread = true`,
				in.OrgID, targetID,
			); err != nil {
				return err
			}
		}
		if in.IsDefaultRoutine {
			if _, err := tx.Exec(ctx,
				`UPDATE profiles SET is_default_routine = false WHERE org_id = $1::uuid AND id <> $2::uuid AND is_default_routine = true`,
				in.OrgID, targetID,
			); err != nil {
				return err
			}
		}

		if existingID != "" {
			out, err = scanProfileRow(tx.QueryRow(ctx, fmt.Sprintf(`
				UPDATE profiles
				SET slug = $3,
				    label = $4,
				    description = $5,
				    harness_id = $6::uuid,
				    model_route = $7,
				    system_prompt = $8,
				    mcp_policy = $9::jsonb,
				    egress_profile = $10::jsonb,
				    subagent_policy = $11::jsonb,
				    allowed_teams = $12,
				    default_space_ids = $13::uuid[],
				    available_in_work = $14,
				    is_default_thread = $15,
				    is_default_routine = $16,
				    runtime_kind = $17,
				    session_mode = $18,
				    singleton_chat_id = COALESCE($19::uuid, singleton_chat_id),
				    can_invoke = $20,
				    external_harness = $21,
				    machine_pool = $22,
				    curator_space_id = $23::uuid,
				    dream_enabled = $24,
				    dream_interval_hours = $25,
				    dream_min_events = $26,
				    sponsor_id = NULLIF(COALESCE($27::text,sponsor_id::text),'')::uuid,
				    revision = revision + 1,
				    updated_at = now()
				WHERE id = $1::uuid AND org_id = $2::uuid
				RETURNING %s
			`, profileSelectCols),
				existingID, in.OrgID, in.Slug, in.Label, in.Description, in.HarnessID,
				in.ModelRoute, in.SystemPrompt, string(mcpBytes), string(egressBytes),
				string(subBytes), in.AllowedTeams, in.DefaultSpaceIDs, in.AvailableInWork,
				in.IsDefaultThread, in.IsDefaultRoutine,
				in.RuntimeKind, in.SessionMode, in.SingletonChatID, in.CanInvoke,
				in.ExternalHarness, in.MachinePool, in.CuratorSpaceID,
				in.DreamEnabled, max(1, in.DreamIntervalHours), max(1, in.DreamMinEvents), in.SponsorID,
			))
			if err != nil {
				var pgErr *pgconn.PgError
				if errors.As(err, &pgErr) && pgErr.Code == "23505" {
					return ErrConflict("profile_slug_exists", fmt.Sprintf("profile slug %q already exists", in.Slug))
				}
				return err
			}
			if in.SwarmID != nil {
				payload, _ := json.Marshal(map[string]string{"org_id": in.OrgID, "resource": "swarms", "entity_id": *in.SwarmID})
				return db.Notify(ctx, tx, "guild_workspace_sync", string(payload))
			}
			if in.SwarmInstanceID != nil {
				payload, _ := json.Marshal(map[string]string{"org_id": in.OrgID, "resource": "swarms", "entity_id": *in.SwarmInstanceID})
				return db.Notify(ctx, tx, "guild_workspace_sync", string(payload))
			}
			notifyPayload, _ := json.Marshal(map[string]string{"org_id": in.OrgID})
			return db.Notify(ctx, tx, "guild_execution_profiles", string(notifyPayload))
		}

		out, err = scanProfileRow(tx.QueryRow(ctx, fmt.Sprintf(`
			INSERT INTO profiles (
				id, org_id, slug, label, description, harness_id,
				model_route, system_prompt, mcp_policy, egress_profile,
				subagent_policy, allowed_teams, default_space_ids, available_in_work,
				is_default_thread, is_default_routine,
				runtime_kind, session_mode, singleton_chat_id, can_invoke,
				external_harness, machine_pool, curator_space_id,
				dream_enabled, dream_interval_hours, dream_min_events, sponsor_id, revision, swarm_id, swarm_instance_id
			)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6::uuid, $7, $8, $9::jsonb, $10::jsonb, $11::jsonb, $12, $13::uuid[], $14, $15, $16, $17, $18, $19::uuid, $20, $21, $22, $23::uuid, $24, $25, $26, NULLIF($27::text,'')::uuid, 1, $28::uuid, $29::uuid)
			RETURNING %s
		`, profileSelectCols),
			in.ID, in.OrgID, in.Slug, in.Label, in.Description, in.HarnessID,
			in.ModelRoute, in.SystemPrompt, string(mcpBytes), string(egressBytes),
			string(subBytes), in.AllowedTeams, in.DefaultSpaceIDs, in.AvailableInWork,
			in.IsDefaultThread, in.IsDefaultRoutine,
			in.RuntimeKind, in.SessionMode, in.SingletonChatID, in.CanInvoke,
			in.ExternalHarness, in.MachinePool, in.CuratorSpaceID,
			in.DreamEnabled, max(1, in.DreamIntervalHours), max(1, in.DreamMinEvents), in.SponsorID, in.SwarmID, in.SwarmInstanceID,
		))
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				return ErrConflict("profile_slug_exists", fmt.Sprintf("profile slug %q already exists", in.Slug))
			}
			return err
		}
		if tag, err := tx.Exec(ctx, `
			INSERT INTO agent_memory_files (id, org_id, profile_id, path, title, content, updated_by)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, $7)
			ON CONFLICT (profile_id, path) DO NOTHING
		`,
			crypto.UUIDv7(), out.OrgID, out.ID,
			MemoryIndexPath,
			"Memory",
			"# Memory\n\nDurable notes, conventions, and lessons learned across tasks.\n",
			"system",
		); err != nil {
			return err
		} else if tag.RowsAffected() > 0 {
			seededMemory = true
		}
		notifyPayload, _ := json.Marshal(map[string]string{"org_id": in.OrgID})
		if in.SwarmID != nil || in.SwarmInstanceID != nil {
			return nil
		}
		return db.Notify(ctx, tx, "guild_execution_profiles", string(notifyPayload))
	}
	if outer != nil {
		err = save(outer)
	} else {
		err = db.WithTx(ctx, s.pool, save)
	}
	if err != nil {
		return nil, err
	}
	if outer == nil && seededMemory && out != nil && s.objects != nil {
		s.bestEffortCommitProfileMemoryGit(ctx, out.OrgID, out.ID, "system", "Initialize profile memory", nil, nil)
	}
	return out, nil
}

// SetProfileSingletonChatID atomically binds a persistent Unified Brain thread
// to a singleton-mode Profile if one is not already bound.
func (s *Store) SetProfileSingletonChatID(ctx context.Context, orgID, profileID, chatID string) (string, error) {
	var bound string
	err := s.pool.QueryRow(ctx, `
		UPDATE profiles
		SET singleton_chat_id = COALESCE(singleton_chat_id, $3::uuid),
		    updated_at = now()
		WHERE id = $1::uuid AND org_id = $2::uuid
		RETURNING singleton_chat_id::text`,
		profileID, orgID, chatID,
	).Scan(&bound)
	return bound, err
}

// DeleteProfile deletes a profile in orgID by id.
func (s *Store) DeleteProfile(ctx context.Context, orgID, id string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM profiles WHERE swarm_id IS NULL AND swarm_instance_id IS NULL AND id = $1::uuid AND org_id = $2::uuid`, id, orgID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound("no such profile")
		}
		notifyPayload, _ := json.Marshal(map[string]string{"org_id": orgID})
		return db.Notify(ctx, tx, "guild_execution_profiles", string(notifyPayload))
	})
}

// EnsureDefaultProfile idempotently ensures orgID has at least one default Profile.
func (s *Store) EnsureDefaultProfile(ctx context.Context, orgID string, def ProfileRow) (*ProfileRow, error) {
	existing, err := s.GetDefaultThreadProfile(ctx, orgID)
	if err == nil && existing != nil {
		return existing, nil
	}
	def.OrgID = orgID
	def.IsDefaultThread = true
	if !def.IsDefaultRoutine {
		def.IsDefaultRoutine = true
	}
	return s.UpsertProfile(ctx, def)
}

// ResolveOrgDefaultModelRoute resolves the fallback model route for orgID when a Profile
// leaves model_route blank ("leave blank for org default"). It checks:
//  1. A non-empty model_route on the org's default thread Profile (if set),
//  2. The first enabled Gateway route in model_routes ordered by model ASC.
func (s *Store) ResolveOrgDefaultModelRoute(ctx context.Context, orgID string) (string, error) {
	if s == nil || s.pool == nil || !crypto.IsUUID(orgID) {
		return "", nil
	}
	var route string
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(model_route, '')
		FROM profiles
		WHERE org_id = $1::uuid AND is_default_thread = true AND btrim(COALESCE(model_route, '')) <> ''
		ORDER BY created_at ASC
		LIMIT 1
	`, orgID).Scan(&route)
	if err == nil && strings.TrimSpace(route) != "" {
		return strings.TrimSpace(route), nil
	}
	err = s.pool.QueryRow(ctx, `
		SELECT model
		FROM model_routes
		WHERE org_id = $1::uuid AND enabled = true AND btrim(model) <> ''
		ORDER BY model ASC
		LIMIT 1
	`, orgID).Scan(&route)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(route), nil
}

// ============================================================================
// 3. Actor Bindings CRUD
// ============================================================================

const actorBindingSelectCols = `
	actor_uid, atespace, actor_name, org_id::text, user_id::text,
	principal_kind, email, role, COALESCE(oidc_roles, '{}'),
	chat_id::text, subagent_run_id::text, profile_id::text,
	tool_allowlist, COALESCE(tool_denylist, '{}'), COALESCE(egress_policy_hash, ''),
	created_at, last_seen_at, revoked_at`

func scanActorBindingRow(row pgx.Row) (*ActorBindingRow, error) {
	var b ActorBindingRow
	err := row.Scan(
		&b.ActorUID, &b.Atespace, &b.ActorName, &b.OrgID, &b.UserID,
		&b.PrincipalKind, &b.Email, &b.Role, &b.OIDCRoles,
		&b.ChatID, &b.SubagentRunID, &b.ProfileID,
		&b.ToolAllowlist, &b.ToolDenylist, &b.EgressPolicyHash,
		&b.CreatedAt, &b.LastSeenAt, &b.RevokedAt,
	)
	if err != nil {
		return nil, err
	}
	if b.OIDCRoles == nil {
		b.OIDCRoles = []string{}
	}
	return &b, nil
}

// CreateActorBinding inserts a new active actor_bindings row (called inside ProvisionActor OnCreated).
func (s *Store) CreateActorBinding(ctx context.Context, in ActorBindingRow) (*ActorBindingRow, error) {
	if strings.TrimSpace(in.ActorUID) == "" {
		return nil, ErrBadRequest("actor_uid is required")
	}
	if strings.TrimSpace(in.Atespace) == "" {
		in.Atespace = substrate.DefaultAtespace
	}
	if strings.TrimSpace(in.PrincipalKind) == "" {
		in.PrincipalKind = "human"
	}
	if strings.TrimSpace(in.Role) == "" {
		in.Role = "member"
	}
	if in.OIDCRoles == nil {
		in.OIDCRoles = []string{}
	}
	if in.ToolDenylist == nil {
		in.ToolDenylist = []string{}
	}
	return scanActorBindingRow(s.pool.QueryRow(ctx, fmt.Sprintf(`
		INSERT INTO actor_bindings (
			actor_uid, atespace, actor_name, org_id, user_id,
			principal_kind, email, role, oidc_roles,
			chat_id, subagent_run_id, profile_id, tool_allowlist, tool_denylist, egress_policy_hash
		)
		VALUES ($1, $2, $3, $4::uuid, $5::uuid, $6, $7, $8, $9, $10::uuid, $11::uuid, $12::uuid, $13, $14, $15)
		RETURNING %s
	`, actorBindingSelectCols),
		in.ActorUID, in.Atespace, in.ActorName, in.OrgID, in.UserID,
		in.PrincipalKind, in.Email, in.Role, in.OIDCRoles,
		in.ChatID, in.SubagentRunID, in.ProfileID, in.ToolAllowlist, in.ToolDenylist, in.EgressPolicyHash,
	))
}

// GetActiveByUID returns the active (non-revoked) actor_bindings row for actorUID, or nil if absent/revoked.
func (s *Store) GetActiveByUID(ctx context.Context, actorUID string) (*ActorBindingRow, error) {
	b, err := scanActorBindingRow(s.pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT %s FROM actor_bindings WHERE actor_uid = $1 AND revoked_at IS NULL LIMIT 1
	`, actorBindingSelectCols), strings.TrimSpace(actorUID)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return b, err
}

// GetActiveByChat returns the latest active Thread-level actor_bindings row for chatID, or nil.
func (s *Store) GetActiveByChat(ctx context.Context, chatID string) (*ActorBindingRow, error) {
	b, err := scanActorBindingRow(s.pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT %s FROM actor_bindings
		WHERE chat_id = $1::uuid AND subagent_run_id IS NULL AND revoked_at IS NULL
		ORDER BY created_at DESC LIMIT 1
	`, actorBindingSelectCols), chatID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return b, err
}

// GetActiveByChatProfile returns the latest active Thread-level actor_bindings row
// for chatID and profileID, or nil if absent/revoked.
func (s *Store) GetActiveByChatProfile(ctx context.Context, chatID, profileID string) (*ActorBindingRow, error) {
	b, err := scanActorBindingRow(s.pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT %s FROM actor_bindings
		WHERE chat_id = $1::uuid AND profile_id = $2::uuid AND subagent_run_id IS NULL AND revoked_at IS NULL
		ORDER BY created_at DESC LIMIT 1
	`, actorBindingSelectCols), chatID, profileID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return b, err
}

// TouchActorBinding updates last_seen_at for an active actor binding.
func (s *Store) TouchActorBinding(ctx context.Context, actorUID string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE actor_bindings SET last_seen_at = now() WHERE actor_uid = $1 AND revoked_at IS NULL`,
		strings.TrimSpace(actorUID),
	)
	return err
}

// RevokeActorBinding marks actorUID as revoked (triggering PG NOTIFY actor_binding_revoked).
func (s *Store) RevokeActorBinding(ctx context.Context, actorUID string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE actor_bindings SET revoked_at = COALESCE(revoked_at, now()) WHERE actor_uid = $1 AND revoked_at IS NULL`,
		strings.TrimSpace(actorUID),
	)
	return err
}

// RevokeActorBindingsByChat revokes all active actor bindings scoped to chatID.
func (s *Store) RevokeActorBindingsByChat(ctx context.Context, chatID string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE actor_bindings SET revoked_at = COALESCE(revoked_at, now()) WHERE chat_id = $1::uuid AND revoked_at IS NULL`,
		chatID,
	)
	return err
}

// RevokeActorBindingsBySubagent revokes all active actor bindings scoped to subagentRunID.
func (s *Store) RevokeActorBindingsBySubagent(ctx context.Context, subagentRunID string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE actor_bindings SET revoked_at = COALESCE(revoked_at, now()) WHERE subagent_run_id = $1::uuid AND revoked_at IS NULL`,
		subagentRunID,
	)
	return err
}

// ============================================================================
// 4. Subagent Runs CRUD
// ============================================================================

const subagentRunSelectCols = `
	id::text, org_id::text, parent_chat_id::text, parent_turn_id::text,
	child_chat_id::text, parent_subagent_id::text, profile_id::text,
	actor_uid, actor_name, request_id, role, prompt, mode, depth, status,
	model_route, tool_allowlist, COALESCE(tool_denylist, '{}'), result_text, error_text, usage_json,
	started_at, completed_at, delivered_at, created_at, updated_at`

func scanSubagentRunRow(row pgx.Row) (*SubagentRunRow, error) {
	var r SubagentRunRow
	err := row.Scan(
		&r.ID, &r.OrgID, &r.ParentChatID, &r.ParentTurnID,
		&r.ChildChatID, &r.ParentSubagentID, &r.ProfileID,
		&r.ActorUID, &r.ActorName, &r.RequestID, &r.Role, &r.Prompt, &r.Mode, &r.Depth, &r.Status,
		&r.ModelRoute, &r.ToolAllowlist, &r.ToolDenylist, &r.ResultText, &r.ErrorText, &r.UsageJSON,
		&r.StartedAt, &r.CompletedAt, &r.DeliveredAt, &r.CreatedAt, &r.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// ReserveSubagentRun atomically checks idempotency, enforces max_concurrent and
// max_total_per_turn quotas under a transaction-scoped advisory lock keyed on
// ParentChatID, and inserts the subagent_runs row inside a single transaction.
// Returns (row, inserted, err).
func (s *Store) ReserveSubagentRun(
	ctx context.Context,
	in SubagentRunRow,
	rootTurnID string,
	maxConcurrent, maxTotalPerTurn int,
) (*SubagentRunRow, bool, error) {
	if in.ID == "" {
		in.ID = crypto.UUIDv7()
	}
	if in.Status == "" {
		in.Status = "spawning"
	}
	if in.Mode != "sync" && in.Mode != "async" {
		in.Mode = "sync"
	}
	if in.Depth < 1 {
		in.Depth = 1
	}

	var out *SubagentRunRow
	var inserted bool
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`SELECT pg_advisory_xact_lock(hashtextextended('subagent_quota:' || $1, 0))`,
			in.ParentChatID,
		); err != nil {
			return err
		}

		// 1. Idempotency check first so replays of already-accepted spawns succeed
		// even if the quota has subsequently been reached.
		if in.ParentTurnID != nil && *in.ParentTurnID != "" && in.RequestID != nil && *in.RequestID != "" {
			existing, err := scanSubagentRunRow(tx.QueryRow(ctx, fmt.Sprintf(`
				SELECT %s FROM subagent_runs
				WHERE parent_turn_id = $1::uuid AND request_id = $2 LIMIT 1
			`, subagentRunSelectCols), *in.ParentTurnID, *in.RequestID))
			if err == nil {
				out = existing
				inserted = false
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		} else if in.ParentSubagentID != nil && *in.ParentSubagentID != "" && in.RequestID != nil && *in.RequestID != "" {
			existing, err := scanSubagentRunRow(tx.QueryRow(ctx, fmt.Sprintf(`
				SELECT %s FROM subagent_runs
				WHERE parent_subagent_id = $1::uuid AND request_id = $2 LIMIT 1
			`, subagentRunSelectCols), *in.ParentSubagentID, *in.RequestID))
			if err == nil {
				out = existing
				inserted = false
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}

		// Serialize native reservations with active swarm instance state.
		var swarmInst, swarmPeer string
		err := tx.QueryRow(ctx, `WITH RECURSIVE ancestors(chat_id) AS (
				SELECT $1::uuid UNION SELECT r.parent_chat_id FROM subagent_runs r
				JOIN ancestors a ON r.child_chat_id = a.chat_id WHERE r.org_id = $2
			)
			SELECT i.id::text, p.id::text
			FROM swarm_instances i
			JOIN swarm_peers p ON p.instance_id = i.id
			WHERE p.chat_id IN (SELECT chat_id FROM ancestors) AND i.org_id = $2
			ORDER BY p.updated_at DESC LIMIT 1 FOR UPDATE OF i`, in.ParentChatID, in.OrgID).Scan(&swarmInst, &swarmPeer)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if swarmInst != "" {
			var active bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(
				SELECT 1 FROM swarm_peers p
				JOIN swarm_instances i ON i.id = p.instance_id
				WHERE p.id = $1 AND i.id = $2
				  AND p.status IN ('idle', 'working')
				  AND NOT i.paused AND i.ended_at IS NULL
			)`, swarmPeer, swarmInst).Scan(&active); err != nil {
				return err
			}
			if !active {
				return ErrBadRequest("swarm supervisor is inactive")
			}
		}

		// 2. Enforce active concurrency limit for this thread tree.
		if maxConcurrent > 0 {
			var activeCount int
			if err := tx.QueryRow(ctx, `
				SELECT COUNT(*) FROM subagent_runs
				WHERE parent_chat_id = $1::uuid AND status IN ('spawning', 'running', 'waiting_approval')
			`, in.ParentChatID).Scan(&activeCount); err != nil {
				return fmt.Errorf("check active subagent concurrency: %w", err)
			}
			if activeCount >= maxConcurrent {
				return fmt.Errorf("subagent max_concurrent limit (%d) reached", maxConcurrent)
			}
		}

		// 3. Enforce recursive total-per-turn limit across direct children and nested descendants.
		resolvedRootTurnID := strings.TrimSpace(rootTurnID)
		if resolvedRootTurnID == "" && in.ParentTurnID != nil {
			resolvedRootTurnID = strings.TrimSpace(*in.ParentTurnID)
		}
		if resolvedRootTurnID == "" && in.ParentSubagentID != nil && *in.ParentSubagentID != "" {
			var found *string
			rerr := tx.QueryRow(ctx, `
				WITH RECURSIVE lineage AS (
					SELECT id, parent_turn_id, parent_subagent_id
					FROM subagent_runs
					WHERE id = $1::uuid
					UNION ALL
					SELECT sr.id, sr.parent_turn_id, sr.parent_subagent_id
					FROM subagent_runs sr
					JOIN lineage l ON sr.id = l.parent_subagent_id
				)
				SELECT parent_turn_id::text
				FROM lineage
				WHERE parent_turn_id IS NOT NULL
				LIMIT 1
			`, *in.ParentSubagentID).Scan(&found)
			if rerr != nil && !errors.Is(rerr, pgx.ErrNoRows) {
				return fmt.Errorf("resolve root parent turn: %w", rerr)
			}
			if found != nil {
				resolvedRootTurnID = strings.TrimSpace(*found)
			}
		}
		if maxTotalPerTurn > 0 && crypto.IsUUID(resolvedRootTurnID) {
			var totalCount int
			if err := tx.QueryRow(ctx, `
				WITH RECURSIVE turn_tree AS (
					SELECT id FROM subagent_runs WHERE parent_turn_id = $1::uuid
					UNION ALL
					SELECT sr.id
					FROM subagent_runs sr
					JOIN turn_tree tt ON sr.parent_subagent_id = tt.id
				)
				SELECT COUNT(*) FROM turn_tree
			`, resolvedRootTurnID).Scan(&totalCount); err != nil {
				return fmt.Errorf("check subagent turn quota: %w", err)
			}
			if totalCount >= maxTotalPerTurn {
				return fmt.Errorf("subagent max_total_per_turn limit (%d) reached", maxTotalPerTurn)
			}
		}

		if in.ToolDenylist == nil {
			in.ToolDenylist = []string{}
		}
		out, err = scanSubagentRunRow(tx.QueryRow(ctx, fmt.Sprintf(`
			INSERT INTO subagent_runs (
				id, org_id, parent_chat_id, parent_turn_id, child_chat_id,
				parent_subagent_id, profile_id, actor_uid, actor_name, request_id,
				role, prompt, mode, depth, status, model_route, tool_allowlist, tool_denylist
			)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid, $7::uuid, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18)
			RETURNING %s
		`, subagentRunSelectCols),
			in.ID, in.OrgID, in.ParentChatID, in.ParentTurnID, in.ChildChatID,
			in.ParentSubagentID, in.ProfileID, in.ActorUID, in.ActorName, in.RequestID,
			in.Role, in.Prompt, in.Mode, in.Depth, in.Status, in.ModelRoute, in.ToolAllowlist, in.ToolDenylist,
		))
		if err != nil {
			return err
		}
		inserted = true
		return nil
	})
	return out, inserted, err
}

// CreateSubagentRun inserts a subagent_runs row idempotently per (parent_turn_id, request_id).
// Returns (row, inserted, err).
func (s *Store) CreateSubagentRun(ctx context.Context, in SubagentRunRow) (*SubagentRunRow, bool, error) {
	return s.ReserveSubagentRun(ctx, in, "", 0, 0)
}

// GetSubagentRun loads one subagent_runs row by id.
func (s *Store) GetSubagentRun(ctx context.Context, id string) (*SubagentRunRow, error) {
	r, err := scanSubagentRunRow(s.pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT %s FROM subagent_runs WHERE id = $1::uuid
	`, subagentRunSelectCols), id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound("no such subagent run")
	}
	return r, err
}

const (
	// DefaultCompletedSubagentWindow is the default number of recent terminal
	// subagent runs returned alongside all active subagent runs.
	DefaultCompletedSubagentWindow = 10
	// MaxCompletedSubagentLimit bounds explicit page sizes on subagent listings.
	MaxCompletedSubagentLimit = 200
)

// SubagentRunsPage holds all active subagent runs for a parent Thread plus a
// bounded slice of recently finished runs and summary counts for on-demand expansion.
type SubagentRunsPage struct {
	Subagents            []SubagentRunRow `json:"subagents"`
	ActiveCount          int              `json:"active_count"`
	CompletedCount       int              `json:"completed_count"`
	TotalCount           int              `json:"total_count"`
	HiddenCompletedCount int              `json:"hidden_completed_count"`
	HasMoreCompleted     bool             `json:"has_more_completed"`
}

// ListSubagentRunsByParentChatBounded returns all active (spawning, running,
// waiting_approval) subagent runs plus the latest completedLimit terminal runs
// (starting at completedOffset), or all terminal runs when includeAll is true.
func (s *Store) ListSubagentRunsByParentChatBounded(
	ctx context.Context,
	parentChatID string,
	completedLimit int,
	completedOffset int,
	includeAll bool,
) (SubagentRunsPage, error) {
	if completedLimit <= 0 {
		completedLimit = DefaultCompletedSubagentWindow
	}
	if completedLimit > MaxCompletedSubagentLimit {
		completedLimit = MaxCompletedSubagentLimit
	}
	if completedOffset < 0 {
		completedOffset = 0
	}

	var page SubagentRunsPage
	if err := s.pool.QueryRow(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE status IN ('spawning', 'running', 'waiting_approval'))::int,
			COUNT(*) FILTER (WHERE status NOT IN ('spawning', 'running', 'waiting_approval'))::int,
			COUNT(*)::int
		FROM subagent_runs
		WHERE parent_chat_id = $1::uuid`,
		parentChatID,
	).Scan(&page.ActiveCount, &page.CompletedCount, &page.TotalCount); err != nil {
		return SubagentRunsPage{}, err
	}

	activeRows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT %s FROM subagent_runs
		WHERE parent_chat_id = $1::uuid
		  AND status IN ('spawning', 'running', 'waiting_approval')
		ORDER BY created_at DESC`, subagentRunSelectCols), parentChatID)
	if err != nil {
		return SubagentRunsPage{}, err
	}
	defer activeRows.Close()

	out := make([]SubagentRunRow, 0, page.ActiveCount+completedLimit)
	for activeRows.Next() {
		r, err := scanSubagentRunRow(activeRows)
		if err != nil {
			return SubagentRunsPage{}, err
		}
		out = append(out, *r)
	}
	if err := activeRows.Err(); err != nil {
		return SubagentRunsPage{}, err
	}

	var termRows pgx.Rows
	if includeAll {
		termRows, err = s.pool.Query(ctx, fmt.Sprintf(`
			SELECT %s FROM subagent_runs
			WHERE parent_chat_id = $1::uuid
			  AND status NOT IN ('spawning', 'running', 'waiting_approval')
			ORDER BY COALESCE(completed_at, created_at) DESC, created_at DESC`, subagentRunSelectCols), parentChatID)
	} else {
		termRows, err = s.pool.Query(ctx, fmt.Sprintf(`
			SELECT %s FROM subagent_runs
			WHERE parent_chat_id = $1::uuid
			  AND status NOT IN ('spawning', 'running', 'waiting_approval')
			ORDER BY COALESCE(completed_at, created_at) DESC, created_at DESC
			LIMIT $2 OFFSET $3`, subagentRunSelectCols), parentChatID, completedLimit, completedOffset)
	}
	if err != nil {
		return SubagentRunsPage{}, err
	}
	defer termRows.Close()

	returnedTerminal := 0
	for termRows.Next() {
		r, err := scanSubagentRunRow(termRows)
		if err != nil {
			return SubagentRunsPage{}, err
		}
		out = append(out, *r)
		returnedTerminal++
	}
	if err := termRows.Err(); err != nil {
		return SubagentRunsPage{}, err
	}

	page.Subagents = out
	if !includeAll {
		shown := completedOffset + returnedTerminal
		if page.CompletedCount > shown {
			page.HiddenCompletedCount = page.CompletedCount - shown
			page.HasMoreCompleted = true
		}
	}
	return page, nil
}

// ListSubagentRunsByParentChat returns all subagent runs scoped to parentChatID ordered newest first.
func (s *Store) ListSubagentRunsByParentChat(ctx context.Context, parentChatID string) ([]SubagentRunRow, error) {
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT %s FROM subagent_runs
		WHERE parent_chat_id = $1::uuid
		ORDER BY created_at DESC
	`, subagentRunSelectCols), parentChatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]SubagentRunRow, 0)
	for rows.Next() {
		r, err := scanSubagentRunRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// ListActiveSubagentRunsByParentChat returns all non-terminal subagent runs for parentChatID.
func (s *Store) ListActiveSubagentRunsByParentChat(ctx context.Context, parentChatID string) ([]SubagentRunRow, error) {
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT %s FROM subagent_runs
		WHERE parent_chat_id = $1::uuid AND status IN ('spawning', 'running', 'waiting_approval')
		ORDER BY created_at ASC
	`, subagentRunSelectCols), parentChatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]SubagentRunRow, 0)
	for rows.Next() {
		r, err := scanSubagentRunRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// ListActiveChildSubagentRuns returns active direct child subagents spawned by parentSubagentID.
func (s *Store) ListActiveChildSubagentRuns(ctx context.Context, parentSubagentID string) ([]SubagentRunRow, error) {
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT %s FROM subagent_runs
		WHERE parent_subagent_id = $1::uuid AND status IN ('spawning', 'running', 'waiting_approval')
		ORDER BY created_at ASC
	`, subagentRunSelectCols), parentSubagentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]SubagentRunRow, 0)
	for rows.Next() {
		r, err := scanSubagentRunRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// CountActiveByParentChat counts currently active subagents on parentChatID.
func (s *Store) CountActiveByParentChat(ctx context.Context, parentChatID string) (int, error) {
	var count int
	err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM subagent_runs
		WHERE parent_chat_id = $1::uuid AND status IN ('spawning', 'running', 'waiting_approval')
	`, parentChatID).Scan(&count)
	return count, err
}

// CountByParentTurn counts total subagent runs created during parentTurnID,
// including nested descendants spawned via parent_subagent_id.
func (s *Store) CountByParentTurn(ctx context.Context, parentTurnID string) (int, error) {
	var count int
	err := s.pool.QueryRow(ctx, `
		WITH RECURSIVE turn_tree AS (
			SELECT id FROM subagent_runs WHERE parent_turn_id = $1::uuid
			UNION ALL
			SELECT sr.id
			FROM subagent_runs sr
			JOIN turn_tree tt ON sr.parent_subagent_id = tt.id
		)
		SELECT COUNT(*) FROM turn_tree
	`, parentTurnID).Scan(&count)
	return count, err
}

// ResolveRootParentTurnID walks up parent_subagent_id links from subagentRunID
// to locate the originating root turn_commands.id.
func (s *Store) ResolveRootParentTurnID(ctx context.Context, subagentRunID string) (string, error) {
	var rootTurnID *string
	err := s.pool.QueryRow(ctx, `
		WITH RECURSIVE lineage AS (
			SELECT id, parent_turn_id, parent_subagent_id
			FROM subagent_runs
			WHERE id = $1::uuid
			UNION ALL
			SELECT sr.id, sr.parent_turn_id, sr.parent_subagent_id
			FROM subagent_runs sr
			JOIN lineage l ON sr.id = l.parent_subagent_id
		)
		SELECT parent_turn_id::text
		FROM lineage
		WHERE parent_turn_id IS NOT NULL
		LIMIT 1
	`, subagentRunID).Scan(&rootTurnID)
	if errors.Is(err, pgx.ErrNoRows) || rootTurnID == nil {
		return "", nil
	}
	return *rootTurnID, err
}

// UpdateSubagentActor records the provisioned child chat, Actor UID, and Actor name on subagent_runs.
func (s *Store) UpdateSubagentActor(ctx context.Context, id, childChatID, actorUID, actorName string) error {
	var childPtr *string
	if strings.TrimSpace(childChatID) != "" {
		c := strings.TrimSpace(childChatID)
		childPtr = &c
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE subagent_runs
		SET child_chat_id = COALESCE($2::uuid, child_chat_id),
		    actor_uid = NULLIF($3, ''),
		    actor_name = NULLIF($4, ''),
		    status = CASE WHEN status = 'spawning' THEN 'running' ELSE status END,
		    started_at = COALESCE(started_at, now()),
		    updated_at = now()
		WHERE id = $1::uuid
	`, id, childPtr, actorUID, actorName)
	return err
}

// UpdateSubagentStatus updates a subagent run's non-terminal status (e.g., running, waiting_approval).
func (s *Store) UpdateSubagentStatus(ctx context.Context, id, status string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE subagent_runs
		SET status = $2, updated_at = now()
		WHERE id = $1::uuid AND status IN ('spawning', 'running', 'waiting_approval')
	`, id, status)
	return err
}

// CompleteSubagentRun settles a subagent_runs row with terminal status, output/error, and usage JSON.
func (s *Store) CompleteSubagentRun(ctx context.Context, id, status, resultText, errorText string, usageJSON json.RawMessage) error {
	var resPtr, errPtr *string
	if resultText != "" {
		resPtr = &resultText
	}
	if errorText != "" {
		errPtr = &errorText
	}
	var usageParam any
	if len(usageJSON) > 0 && string(usageJSON) != "null" {
		usageParam = string(usageJSON)
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE subagent_runs
		SET status = $2,
		    result_text = COALESCE($3, result_text),
		    error_text = COALESCE($4, error_text),
		    usage_json = COALESCE($5::jsonb, usage_json),
		    completed_at = COALESCE(completed_at, now()),
		    updated_at = now()
		WHERE id = $1::uuid AND status IN ('spawning', 'running', 'waiting_approval')
	`, id, status, resPtr, errPtr, usageParam)
	return err
}

// MarkSubagentDelivered atomically stamps delivered_at if it has not yet been delivered.
// Returns true if this caller claimed delivery (exactly-once parent wakeup guarantee).
func (s *Store) MarkSubagentDelivered(ctx context.Context, id string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE subagent_runs
		SET delivered_at = now(), updated_at = now()
		WHERE id = $1::uuid AND delivered_at IS NULL
	`, id)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// ListUndeliveredTerminalSubagentsByParentTurn returns terminal subagent runs for parentTurnID
// whose terminal SubagentUpdate has not yet been delivered to the parent stream.
func (s *Store) ListUndeliveredTerminalSubagentsByParentTurn(ctx context.Context, parentTurnID string) ([]SubagentRunRow, error) {
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT %s FROM subagent_runs
		WHERE parent_turn_id = $1::uuid
		  AND status IN ('completed', 'failed', 'cancelled', 'timed_out')
		  AND delivered_at IS NULL
		ORDER BY created_at ASC
	`, subagentRunSelectCols), parentTurnID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SubagentRunRow, 0)
	for rows.Next() {
		r, err := scanSubagentRunRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// ListUndeliveredTerminalAsyncSubagents returns terminal non-cancelled async subagent runs
// whose durable parent wakeup has not yet been delivered.
func (s *Store) ListUndeliveredTerminalAsyncSubagents(ctx context.Context) ([]SubagentRunRow, error) {
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT %s FROM subagent_runs
		WHERE mode = 'async'
		  AND status IN ('completed', 'failed', 'timed_out')
		  AND delivered_at IS NULL
		ORDER BY created_at ASC
	`, subagentRunSelectCols))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SubagentRunRow, 0)
	for rows.Next() {
		r, err := scanSubagentRunRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// GetTurnCommandOrigin loads minimal metadata for a parent turn_commands row so restart recovery
// can distinguish running vs settled parents and construct accurate async subagent wakeups.
func (s *Store) GetTurnCommandOrigin(ctx context.Context, commandID string) (userID string, profileID *string, unattended bool, status string, err error) {
	if s == nil || s.pool == nil || !crypto.IsUUID(commandID) {
		return "", nil, false, "", pgx.ErrNoRows
	}
	var payloadBytes []byte
	err = s.pool.QueryRow(ctx, `
		SELECT user_id::text, profile_id::text, status, payload
		FROM turn_commands
		WHERE id = $1::uuid
	`, commandID).Scan(&userID, &profileID, &status, &payloadBytes)
	if err != nil {
		return "", nil, false, "", err
	}
	var p runtimeTurnPayload
	if len(payloadBytes) > 0 {
		_ = json.Unmarshal(payloadBytes, &p)
		unattended = p.Unattended
	}
	return userID, profileID, unattended, status, nil
}

// FailOrphanedActiveSubagentRuns marks any active subagent_runs left behind by a server restart
// as failed and returns the rows that transitioned.
func (s *Store) FailOrphanedActiveSubagentRuns(ctx context.Context, reason string) ([]SubagentRunRow, error) {
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		UPDATE subagent_runs
		SET status = 'failed',
		    error_text = CASE WHEN COALESCE(error_text, '') = '' THEN $1 ELSE error_text END,
		    completed_at = COALESCE(completed_at, now()),
		    updated_at = now()
		WHERE status IN ('spawning', 'running', 'waiting_approval')
		RETURNING %s
	`, subagentRunSelectCols), reason)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SubagentRunRow, 0)
	for rows.Next() {
		r, err := scanSubagentRunRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// CancelOrRequestStopRun atomically cancels a specific queued turn_commands row,
// marks a specific running turn_commands row stop_requested=true, or returns
// "already_terminal" without affecting any other turn on chatID.
func (s *Store) CancelOrRequestStopRun(ctx context.Context, orgID, chatID, runID string) (string, error) {
	var outcome string
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT id FROM chats WHERE id = $1::uuid FOR UPDATE`, chatID); err != nil {
			return err
		}
		var status string
		err := tx.QueryRow(ctx, `
			SELECT status FROM turn_commands
			WHERE id = $1::uuid AND chat_id = $2::uuid AND org_id = $3::uuid
			FOR UPDATE
		`, runID, chatID, orgID).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound("no such run")
		}
		if err != nil {
			return err
		}
		switch status {
		case "pending":
			if _, err := tx.Exec(ctx, `
				UPDATE turn_commands
				SET status = 'cancelled',
				    stop_requested = true,
				    finished_at = COALESCE(finished_at, now())
				WHERE id = $1::uuid AND status = 'pending'
			`, runID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE chats
				SET state_seq = GREATEST(
				      state_seq,
				      COALESCE((SELECT MAX(seq) FROM thread_events WHERE chat_id = chats.id), 0)
				    ) + 1
				WHERE id = $1::uuid
			`, chatID); err != nil {
				return err
			}
			if err := db.Notify(ctx, tx, "guild_turn_queue", chatID); err != nil {
				return err
			}
			outcome = "cancelled_queued"
		case "running", "submitted":
			if _, err := tx.Exec(ctx, `
				UPDATE turn_commands
				SET stop_requested = true
				WHERE id = $1::uuid AND status IN ('running', 'submitted')
			`, runID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE chats
				SET state_seq = GREATEST(
				      state_seq,
				      COALESCE((SELECT MAX(seq) FROM thread_events WHERE chat_id = chats.id), 0)
				    ) + 1
				WHERE id = $1::uuid
			`, chatID); err != nil {
				return err
			}
			outcome = "stop_running"
		default:
			outcome = "already_terminal"
		}
		return nil
	})
	return outcome, err
}

// ============================================================================
// 5. Dispatch Approvals CRUD
// ============================================================================

const dispatchApprovalSelectCols = `
	request_event_id::text, org_id::text, chat_id::text, runtime_run_id,
	actor_uid, subagent_run_id::text, tool_name, arguments_hash,
	approved, decided_by_user_id::text, reason, created_at, consumed_at`

func scanDispatchApprovalRow(row pgx.Row) (*DispatchApprovalRow, error) {
	var d DispatchApprovalRow
	err := row.Scan(
		&d.RequestEventID, &d.OrgID, &d.ChatID, &d.RuntimeRunID,
		&d.ActorUID, &d.SubagentRunID, &d.ToolName, &d.ArgumentsHash,
		&d.Approved, &d.DecidedByUserID, &d.Reason, &d.CreatedAt, &d.ConsumedAt,
	)
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// CreateDispatchApproval idempotently inserts a pending dispatch_approvals row keyed by request_event_id.
func (s *Store) CreateDispatchApproval(ctx context.Context, in DispatchApprovalRow) (*DispatchApprovalRow, error) {
	return scanDispatchApprovalRow(s.pool.QueryRow(ctx, fmt.Sprintf(`
		INSERT INTO dispatch_approvals (
			request_event_id, org_id, chat_id, runtime_run_id, actor_uid,
			subagent_run_id, tool_name, arguments_hash, approved, decided_by_user_id, reason
		)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6::uuid, $7, $8, $9, $10::uuid, $11)
		ON CONFLICT (request_event_id) DO UPDATE SET
			tool_name = EXCLUDED.tool_name
		RETURNING %s
	`, dispatchApprovalSelectCols),
		in.RequestEventID, in.OrgID, in.ChatID, in.RuntimeRunID, in.ActorUID,
		in.SubagentRunID, in.ToolName, in.ArgumentsHash, in.Approved, in.DecidedByUserID, in.Reason,
	))
}

// ResolveDispatchApproval records the Member's or judge's allow/deny decision on a dispatch approval.
func (s *Store) ResolveDispatchApproval(ctx context.Context, requestEventID string, approved bool, decidedByUserID *string, reason string) (*DispatchApprovalRow, error) {
	// Guard with consumed_at IS NULL so once an approval receipt has been claimed,
	// subsequent calls cannot alter it; callers pass the authoritative durable decision.
	d, err := scanDispatchApprovalRow(s.pool.QueryRow(ctx, fmt.Sprintf(`
		UPDATE dispatch_approvals
		SET approved = $2,
		    decided_by_user_id = COALESCE($3::uuid, decided_by_user_id),
		    reason = CASE WHEN $4 <> '' THEN $4 ELSE reason END
		WHERE request_event_id = $1::uuid AND consumed_at IS NULL
		RETURNING %s
	`, dispatchApprovalSelectCols), requestEventID, approved, decidedByUserID, reason))
	if errors.Is(err, pgx.ErrNoRows) {
		existing, selErr := scanDispatchApprovalRow(s.pool.QueryRow(ctx, fmt.Sprintf(`
			SELECT %s FROM dispatch_approvals WHERE request_event_id = $1::uuid
		`, dispatchApprovalSelectCols), requestEventID))
		if errors.Is(selErr, pgx.ErrNoRows) {
			return nil, ErrNotFound("no such dispatch approval")
		}
		return existing, selErr
	}
	return d, err
}

// UpdateDispatchApprovalArgsHash updates the canonical arguments_hash on an unconsumed
// dispatch_approvals row when the approver supplies modified tool arguments.
func (s *Store) UpdateDispatchApprovalArgsHash(ctx context.Context, requestEventID, argsHash string) error {
	if s == nil || s.pool == nil || !crypto.IsUUID(requestEventID) || strings.TrimSpace(argsHash) == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE dispatch_approvals
		SET arguments_hash = $2
		WHERE request_event_id = $1::uuid AND consumed_at IS NULL
	`, requestEventID, argsHash)
	return err
}

// ListAlwaysAskIntegrationTools returns sorted, deduplicated Guild Gateway namespaced tool names
// ("<integration_slug>_<tool_name>") curated with always_ask=true on enabled integrations for orgID.
func (s *Store) ListAlwaysAskIntegrationTools(ctx context.Context, orgID string) ([]string, error) {
	if s == nil || s.pool == nil || !crypto.IsUUID(orgID) {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT name, tool_curation
		FROM integrations
		WHERE org_id = $1::uuid
		  AND enabled = true
		  AND tool_curation IS NOT NULL
		  AND tool_curation <> '{}'::jsonb
		ORDER BY name ASC
	`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type curationEntry struct {
		Enabled   *bool `json:"enabled"`
		AlwaysAsk bool  `json:"always_ask"`
	}
	seen := make(map[string]struct{})
	var out []string
	for rows.Next() {
		var slug string
		var rawCuration []byte
		if err := rows.Scan(&slug, &rawCuration); err != nil {
			return nil, err
		}
		if len(rawCuration) == 0 {
			continue
		}
		var curation map[string]curationEntry
		if err := json.Unmarshal(rawCuration, &curation); err != nil {
			continue
		}
		for toolName, cur := range curation {
			if !cur.AlwaysAsk {
				continue
			}
			if cur.Enabled != nil && !*cur.Enabled {
				continue
			}
			t := strings.TrimSpace(toolName)
			if t == "" {
				continue
			}
			namespaced := slug + "_" + t
			if _, dup := seen[namespaced]; !dup {
				seen[namespaced] = struct{}{}
				out = append(out, namespaced)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

// ClaimDispatchApproval atomically consumes an approved dispatch_approvals row exactly once.
func (s *Store) ClaimDispatchApproval(ctx context.Context, requestEventID string) (*DispatchApprovalRow, error) {
	d, err := scanDispatchApprovalRow(s.pool.QueryRow(ctx, fmt.Sprintf(`
		UPDATE dispatch_approvals
		SET consumed_at = now()
		WHERE request_event_id = $1::uuid AND approved = true AND consumed_at IS NULL
		RETURNING %s
	`, dispatchApprovalSelectCols), requestEventID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrConflict("approval_not_claimable", "approval is missing, denied, or already consumed")
	}
	return d, err
}

// ============================================================================
// 6. Runtime Chat, Turn Command, Occupancy & Principal Helpers
// ============================================================================

// IdlePersistentChatActor represents a non-archived persistent thread with a bound Substrate Actor.
type IdlePersistentChatActor struct {
	ChatID       string
	ActorName    string
	LastActiveAt time.Time
}

// ListIdlePersistentChatActors lists active persistent threads with a bound Substrate Actor
// that are not currently generating, along with their last activity timestamp.
func (s *Store) ListIdlePersistentChatActors(ctx context.Context) ([]IdlePersistentChatActor, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT c.id::text,
		       c.active_actor_name,
		       COALESCE(
		         (SELECT MAX(COALESCE(tc.finished_at, tc.created_at)) FROM turn_commands tc WHERE tc.chat_id = c.id),
		         c.created_at
		       ) AS last_active_at
		FROM chats c
		WHERE c.archived_at IS NULL
		  AND c.deleted_at IS NULL
		  AND c.subagent_run_id IS NULL
		  AND c.generating = false
		  AND c.active_actor_name IS NOT NULL
		  AND c.active_actor_name <> ''
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]IdlePersistentChatActor, 0)
	for rows.Next() {
		var item IdlePersistentChatActor
		if err := rows.Scan(&item.ChatID, &item.ActorName, &item.LastActiveAt); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// GetChatBinding loads a Thread's v0.9 Profile and Substrate Actor binding columns.
func (s *Store) GetChatBinding(ctx context.Context, chatID string) (*ChatBinding, error) {
	var b ChatBinding
	err := s.pool.QueryRow(ctx, `
		SELECT id::text, org_id::text, user_id::text, type, title,
		       profile_id::text, active_actor_uid, active_actor_name,
		       parent_chat_id::text, subagent_run_id::text,
		       project_id::text, machine_id, machine_label,
		       generating, archived_at, deleted_at
		FROM chats
		WHERE id = $1::uuid
	`, chatID).Scan(
		&b.ChatID, &b.OrgID, &b.UserID, &b.Type, &b.Title,
		&b.ProfileID, &b.ActiveActorUID, &b.ActiveActorName,
		&b.ParentChatID, &b.SubagentRunID,
		&b.ProjectID, &b.MachineID, &b.MachineLabel,
		&b.Generating, &b.ArchivedAt, &b.DeletedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound("no such thread")
	}
	return &b, err
}

// BindChatActor persists the Profile ID and active Substrate Actor UID/name on chats.
func (s *Store) BindChatActor(ctx context.Context, chatID, profileID, actorUID, actorName string) error {
	var profPtr *string
	if crypto.IsUUID(profileID) {
		profPtr = &profileID
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE chats
		SET profile_id = COALESCE($2::uuid, profile_id),
		    active_actor_uid = $3,
		    active_actor_name = $4
		WHERE id = $1::uuid
	`, chatID, profPtr, actorUID, actorName)
	return err
}

// SetChatProfile binds a Profile ID onto a Thread.
func (s *Store) SetChatProfile(ctx context.Context, chatID, profileID string) error {
	_, err := s.pool.Exec(ctx, `UPDATE chats SET profile_id = $2::uuid WHERE id = $1::uuid`, chatID, profileID)
	return err
}

// ClearChatActor clears active_actor_uid and active_actor_name on chats (e.g., on replacement).
func (s *Store) ClearChatActor(ctx context.Context, chatID string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE chats
		SET active_actor_uid = NULL,
		    active_actor_name = NULL
		WHERE id = $1::uuid
	`, chatID)
	return err
}

// CreateChildChat creates a child Thread row in chats linked to parentChatID and subagentRunID.
func (s *Store) CreateChildChat(ctx context.Context, orgID, userID, parentChatID, subagentRunID, profileID, title string) (string, error) {
	childID := crypto.UUIDv7()
	var profPtr *string
	if crypto.IsUUID(profileID) {
		profPtr = &profileID
	}
	var titlePtr *string
	if strings.TrimSpace(title) != "" {
		t := strings.TrimSpace(title)
		titlePtr = &t
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO chats (id, org_id, user_id, title, profile_id, parent_chat_id, subagent_run_id, type)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5::uuid, $6::uuid, $7::uuid, 'subagent')
	`, childID, orgID, userID, titlePtr, profPtr, parentChatID, subagentRunID)
	if err != nil {
		return "", err
	}
	return childID, nil
}

// HasConversationHistory reports whether chatID already has persisted user or assistant messages.
func (s *Store) HasConversationHistory(ctx context.Context, chatID string) (bool, error) {
	var exists bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM thread_events
			WHERE chat_id = $1::uuid AND type IN ('user_message', 'assistant_message')
		)
	`, chatID).Scan(&exists)
	return exists, err
}

type runtimeTurnPayload struct {
	Principal      *PrincipalInfo    `json:"principal,omitempty"`
	UserMessage    string            `json:"user_message,omitempty"`
	AttachmentIDs  []string          `json:"attachment_ids,omitempty"`
	ProjectID      *string           `json:"project_id,omitempty"`
	Unattended     bool              `json:"unattended,omitempty"`
	SendMode       string            `json:"send_mode,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	PrincipalKind  string            `json:"principal_kind,omitempty"`
	PrincipalRole  string            `json:"principal_role,omitempty"`
	PrincipalEmail string            `json:"principal_email,omitempty"`
	OIDCRoles      []string          `json:"oidc_roles,omitempty"`
	TurnNum        int               `json:"turn_num,omitempty"`
	Usage          *UsageCheckpoint  `json:"usage,omitempty"`
}

// AcceptRuntimeTurnCommand durably inserts a v0.9 turn_commands row (for user_message,
// headless_run, or subagent_result), advancing chats.state_seq and emitting PG NOTIFY.
func (s *Store) AcceptRuntimeTurnCommand(ctx context.Context, in RuntimeTurnInput) (*threads.TurnCommand, error) {
	out, _, _, err := s.AcceptRuntimeTurnCommandDetailed(ctx, in)
	return out, err
}

// AcceptRuntimeTurnCommandDetailed durably inserts a v0.9 turn_commands row and also returns
// whether this call inserted a new command (false on deduplicated retry) and the ID of any
// prior running command marked stop_requested by a newly accepted stop_and_send submission.
func (s *Store) AcceptRuntimeTurnCommandDetailed(ctx context.Context, in RuntimeTurnInput) (*threads.TurnCommand, bool, string, error) {
	var (
		out              *threads.TurnCommand
		inserted         bool
		stoppedRunningID string
	)
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		out, inserted, stoppedRunningID, err = acceptRuntimeTurnCommandTx(ctx, tx, in)
		return err
	})
	if err != nil {
		return nil, false, "", err
	}
	return out, inserted, stoppedRunningID, nil
}

// DeliverAsyncSubagentWakeup atomically marks subagent_runs.delivered_at AND admits
// the parent thread's subagent_result wakeup command inside a single PostgreSQL
// transaction so a crash or admission failure (e.g., archived/deleted thread)
// rolls back delivered_at instead of silently dropping the async subagent result.
// Returns (cmd, delivered, err).
func (s *Store) DeliverAsyncSubagentWakeup(ctx context.Context, subagentRunID string, in RuntimeTurnInput) (*threads.TurnCommand, bool, error) {
	var out *threads.TurnCommand
	var delivered bool
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE subagent_runs
			SET delivered_at = now(), updated_at = now()
			WHERE id = $1::uuid AND delivered_at IS NULL
		`, subagentRunID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			delivered = false
			return nil
		}
		cmd, _, _, err := acceptRuntimeTurnCommandTx(ctx, tx, in)
		if err != nil {
			return err
		}
		out = cmd
		delivered = true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return out, delivered, nil
}

// AcceptRuntimeTurnCommandTx inserts a turn_commands row inside an existing
// PostgreSQL transaction, validating thread ownership/archive status and
// deduplicating retries by CommandID (or (chat_id, subagent_run_id) for wakeups).
func AcceptRuntimeTurnCommandTx(ctx context.Context, tx pgx.Tx, in RuntimeTurnInput) (*threads.TurnCommand, bool, string, error) {
	return acceptRuntimeTurnCommandTx(ctx, tx, in)
}

func acceptRuntimeTurnCommandTx(ctx context.Context, tx pgx.Tx, in RuntimeTurnInput) (*threads.TurnCommand, bool, string, error) {
	if in.CommandID == "" {
		in.CommandID = crypto.UUIDv7()
	}
	kind := in.Kind
	if kind == "" {
		kind = "user_message"
	}
	reqBytes, err := json.Marshal(in.Request)
	if err != nil {
		return nil, false, "", fmt.Errorf("marshal turn request: %w", err)
	}
	if len(reqBytes) == 0 || string(reqBytes) == "null" {
		reqBytes = []byte("{}")
	}

	var out threads.TurnCommand
	var projID *string
	var archivedAt *time.Time
	err = tx.QueryRow(ctx, `
		SELECT project_id::text, archived_at
		FROM chats WHERE id = $1::uuid AND org_id = $2::uuid AND deleted_at IS NULL FOR UPDATE
	`, in.ChatID, in.OrgID).Scan(&projID, &archivedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, "", ErrNotFound("no such thread")
	}
	if err != nil {
		return nil, false, "", err
	}
	if archivedAt != nil {
		return nil, false, "", ErrConflict("chat_archived", "thread is archived — unarchive it to send")
	}

	// Deduplicate subagent wakeup commands by (chat_id, subagent_run_id).
	if kind == "subagent_result" && in.SubagentRunID != nil && *in.SubagentRunID != "" {
		qerr := tx.QueryRow(ctx, `
			SELECT id::text, org_id::text, user_id::text, chat_id::text, position,
			       request, payload, status, invocation_id, stop_and_send, created_at, finished_at
			FROM turn_commands
			WHERE chat_id = $1::uuid AND subagent_run_id = $2::uuid AND kind = 'subagent_result'
			LIMIT 1
		`, in.ChatID, *in.SubagentRunID).Scan(
			&out.ID, &out.OrgID, &out.UserID, &out.ChatID, &out.Position,
			&out.Request, &out.Payload, &out.Status, &out.InvocationID,
			&out.StopAndSend, &out.CreatedAt, &out.FinishedAt,
		)
		if qerr == nil {
			return &out, false, "", nil
		}
		if !errors.Is(qerr, pgx.ErrNoRows) {
			return nil, false, "", qerr
		}
	}

	if in.ProjectID != nil {
		trimmed := strings.TrimSpace(*in.ProjectID)
		if trimmed == "" {
			in.ProjectID = nil
		} else if !crypto.IsUUID(trimmed) {
			return nil, false, "", ErrBadRequest("invalid project_id")
		} else {
			in.ProjectID = &trimmed
		}
	}

	p := runtimeTurnPayload{
		Principal:      in.Principal,
		UserMessage:    in.UserText,
		AttachmentIDs:  in.AttachmentIDs,
		ProjectID:      in.ProjectID,
		Unattended:     in.Unattended,
		SendMode:       in.SendMode,
		Metadata:       in.Metadata,
		PrincipalKind:  in.PrincipalKind,
		PrincipalRole:  in.PrincipalRole,
		PrincipalEmail: in.PrincipalEmail,
		OIDCRoles:      in.OIDCRoles,
	}
	if p.ProjectID == nil {
		p.ProjectID = projID
	}
	if in.StopAndSend {
		p.SendMode = "stop_and_send"
	} else if p.SendMode == "" {
		p.SendMode = "queue"
	}
	payloadBytes, err := json.Marshal(p)
	if err != nil {
		return nil, false, "", fmt.Errorf("marshal turn payload: %w", err)
	}

	tag, err := tx.Exec(ctx, `
		INSERT INTO turn_commands (
			id, org_id, user_id, chat_id, request, payload, stop_and_send,
			kind, profile_id, subagent_run_id
		)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::jsonb, $6::jsonb, $7, $8, $9::uuid, $10::uuid)
		ON CONFLICT (id) DO NOTHING
	`, in.CommandID, in.OrgID, in.UserID, in.ChatID, string(reqBytes), string(payloadBytes),
		in.StopAndSend, kind, in.ProfileID, in.SubagentRunID)
	if err != nil {
		return nil, false, "", err
	}
	inserted := tag.RowsAffected() == 1

	if err := tx.QueryRow(ctx, `
		SELECT id::text, org_id::text, user_id::text, chat_id::text, position,
		       request, payload, status, invocation_id, stop_and_send, created_at, finished_at
		FROM turn_commands WHERE id = $1::uuid
	`, in.CommandID).Scan(
		&out.ID, &out.OrgID, &out.UserID, &out.ChatID, &out.Position,
		&out.Request, &out.Payload, &out.Status, &out.InvocationID,
		&out.StopAndSend, &out.CreatedAt, &out.FinishedAt,
	); err != nil {
		return nil, false, "", err
	}

	if out.OrgID != in.OrgID || out.UserID != in.UserID || out.ChatID != in.ChatID {
		return nil, false, "", ErrConflict("command_id_conflict", "message ID was already used for a different command")
	}
	if !inserted && !jsonSemanticallyEqual(out.Request, reqBytes) {
		return nil, false, "", ErrConflict("command_id_conflict", "message ID was already used with different request material")
	}

	var stoppedRunningID string
	if inserted && in.StopAndSend && out.Status == "pending" {
		err := tx.QueryRow(ctx, `
			UPDATE turn_commands
			SET stop_requested = true
			WHERE chat_id = $1::uuid AND status = 'running' AND finished_at IS NULL AND id <> $2::uuid
			RETURNING id::text
		`, in.ChatID, out.ID).Scan(&stoppedRunningID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, false, "", err
		}
	}

	if !in.SuppressQueueNotify && (inserted || out.Status == "pending") {
		if _, err := tx.Exec(ctx, `
			UPDATE chats
			SET state_seq = GREATEST(
				state_seq,
				COALESCE((SELECT MAX(seq) FROM thread_events WHERE chat_id = chats.id), 0)
			) + 1
			WHERE id = $1::uuid
		`, in.ChatID); err != nil {
			return nil, false, "", err
		}
		if err := db.Notify(ctx, tx, "guild_turn_queue", in.ChatID); err != nil {
			return nil, false, "", err
		}
	}
	return &out, inserted, stoppedRunningID, nil
}

func jsonSemanticallyEqual(a, b []byte) bool {
	var va, vb any
	if err := json.Unmarshal(a, &va); err != nil {
		return bytes.Equal(bytes.TrimSpace(a), bytes.TrimSpace(b))
	}
	if err := json.Unmarshal(b, &vb); err != nil {
		return false
	}
	return reflect.DeepEqual(va, vb)
}

// AdmitNextTurn atomically claims the next pending Turn command for chatID.
// Enforces at most one running command per chat, preferring stop_and_send then FIFO position.
func (s *Store) AdmitNextTurn(ctx context.Context, chatID string) (*AdmittedTurn, error) {
	var admitted *AdmittedTurn
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var orgID, userID string
		var archivedAt, deletedAt *time.Time
		err := tx.QueryRow(ctx, `
			SELECT org_id::text, user_id::text, archived_at, deleted_at
			FROM chats WHERE id = $1::uuid FOR UPDATE
		`, chatID).Scan(&orgID, &userID, &archivedAt, &deletedAt)
		if errors.Is(err, pgx.ErrNoRows) || archivedAt != nil || deletedAt != nil {
			return nil
		}
		if err != nil {
			return err
		}

		var hasRunning bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM turn_commands
				WHERE chat_id = $1::uuid AND status = 'running' AND finished_at IS NULL
			)
		`, chatID).Scan(&hasRunning); err != nil {
			return err
		}
		if hasRunning {
			return nil
		}

		var cmd AdmittedTurn
		var payloadBytes, projectCtxBytes []byte
		var lastSeq int64
		err = tx.QueryRow(ctx, `
			UPDATE turn_commands tc
			SET status = 'running',
			    invocation_id = 'runtime:' || tc.position,
			    runtime_run_id = tc.id::text,
			    payload = tc.payload - 'machine_binding'
			FROM chats c
			WHERE c.id = $1::uuid AND c.id = tc.chat_id
			  AND tc.id = (
			    SELECT q.id FROM turn_commands q
			    WHERE q.chat_id = $1::uuid AND q.status = 'pending'
			    ORDER BY q.stop_and_send DESC, q.position ASC
			    LIMIT 1
			  )
			  AND tc.status = 'pending'
			RETURNING tc.id::text, tc.chat_id::text, tc.org_id::text, tc.user_id::text,
			          tc.invocation_id, COALESCE(tc.runtime_run_id, tc.id::text),
			          tc.kind, tc.profile_id::text, tc.subagent_run_id::text,
			          tc.last_harness_seq, tc.stop_requested,
			          tc.created_at, tc.position, tc.stop_and_send,
			          tc.payload,
			          (SELECT jsonb_build_object('id', p.id::text, 'name', p.name)
			           FROM projects p
			           WHERE p.id = COALESCE(NULLIF(tc.payload->>'project_id', '')::uuid, c.project_id)
			             AND p.org_id = tc.org_id AND p.user_id = tc.user_id AND p.archived_at IS NULL)
		`, chatID).Scan(
			&cmd.ID, &cmd.ChatID, &cmd.OrgID, &cmd.UserID,
			&cmd.InvocationID, &cmd.RuntimeRunID,
			&cmd.Kind, &cmd.ProfileID, &cmd.SubagentRunID,
			&lastSeq, &cmd.StopRequested,
			&cmd.CreatedAt, &cmd.Position, &cmd.StopAndSend,
			&payloadBytes, &projectCtxBytes,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if lastSeq > 0 {
			cmd.LastHarnessSeq = uint64(lastSeq)
		}
		var p runtimeTurnPayload
		_ = json.Unmarshal(payloadBytes, &p)
		cmd.MemberText = p.UserMessage
		cmd.AttachmentIDs = p.AttachmentIDs
		cmd.Unattended = p.Unattended
		cmd.SendMode = p.SendMode
		cmd.Metadata = p.Metadata
		cmd.PrincipalKind = p.PrincipalKind
		cmd.PrincipalRole = p.PrincipalRole
		cmd.PrincipalEmail = p.PrincipalEmail
		cmd.OIDCRoles = p.OIDCRoles
		cmd.TurnNum = p.TurnNum
		cmd.Usage = p.Usage

		if len(projectCtxBytes) > 0 {
			var pctx threads.ProjectContext
			if json.Unmarshal(projectCtxBytes, &pctx) == nil && pctx.Name != "" {
				cmd.ProjectContext = &pctx
			}
		}

		if _, err := tx.Exec(ctx, `
			UPDATE chats
			SET generating = true,
			    state_seq = GREATEST(
			      state_seq,
			      COALESCE((SELECT MAX(seq) FROM thread_events WHERE chat_id = chats.id), 0)
			    ) + 1
			WHERE id = $1::uuid
		`, chatID); err != nil {
			return err
		}
		statusBody, _ := json.Marshal(map[string]any{
			"org_id":     orgID,
			"user_id":    userID,
			"chat_id":    chatID,
			"generating": true,
		})
		if err := db.Notify(ctx, tx, "guild_chat_status", string(statusBody)); err != nil {
			return err
		}
		if err := db.Notify(ctx, tx, "guild_turn_queue", chatID); err != nil {
			return err
		}
		admitted = &cmd
		return nil
	})
	return admitted, err
}

// UpdateLastHarnessSeq advances turn_commands.last_harness_seq monotonically.
func (s *Store) UpdateLastHarnessSeq(ctx context.Context, commandID string, seq uint64) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE turn_commands
		SET last_harness_seq = GREATEST(last_harness_seq, $2)
		WHERE id = $1::uuid
	`, commandID, int64(seq))
	return err
}

// UpdateTurnCheckpoint atomically advances turn_commands.last_harness_seq and persists
// the accumulated usage snapshot inside payload.usage when usage is known.
func (s *Store) UpdateTurnCheckpoint(ctx context.Context, commandID string, seq uint64, usage *UsageCheckpoint) error {
	if s == nil || s.pool == nil || !crypto.IsUUID(commandID) {
		return nil
	}
	if usage == nil || !usage.Known {
		if seq == 0 {
			return nil
		}
		return s.UpdateLastHarnessSeq(ctx, commandID, seq)
	}
	usageBytes, err := json.Marshal(usage)
	if err != nil {
		return fmt.Errorf("marshal usage checkpoint: %w", err)
	}
	if seq == 0 {
		_, err = s.pool.Exec(ctx, `
			UPDATE turn_commands
			SET payload = COALESCE(payload, '{}'::jsonb) || jsonb_build_object('usage', $2::jsonb)
			WHERE id = $1::uuid
		`, commandID, string(usageBytes))
		return err
	}
	_, err = s.pool.Exec(ctx, `
		UPDATE turn_commands
		SET payload = CASE
		      WHEN $2 >= last_harness_seq
		        THEN COALESCE(payload, '{}'::jsonb) || jsonb_build_object('usage', $3::jsonb)
		      ELSE payload
		    END,
		    last_harness_seq = GREATEST(last_harness_seq, $2)
		WHERE id = $1::uuid
	`, commandID, int64(seq), string(usageBytes))
	return err
}

// SetTurnNumber durably records the allocated turn number on turn_commands.payload so
// restart recovery reuses the original turn number for post-restart step, tool, and final events.
func (s *Store) SetTurnNumber(ctx context.Context, commandID string, turnNum int) error {
	if s == nil || s.pool == nil || !crypto.IsUUID(commandID) || turnNum <= 0 {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE turn_commands
		SET payload = COALESCE(payload, '{}'::jsonb) || jsonb_build_object('turn_num', $2::int)
		WHERE id = $1::uuid
	`, commandID, turnNum)
	return err
}

// IsTurnStopRequested reports whether commandID has stop_requested = true in PostgreSQL.
func (s *Store) IsTurnStopRequested(ctx context.Context, commandID string) (bool, error) {
	if s == nil || s.pool == nil || !crypto.IsUUID(commandID) {
		return false, nil
	}
	var stopRequested bool
	err := s.pool.QueryRow(ctx, `
		SELECT stop_requested
		FROM turn_commands
		WHERE id = $1::uuid
	`, commandID).Scan(&stopRequested)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return stopRequested, err
}

// RequestStopTurn durably marks any active running command on chatID as stop_requested.
func (s *Store) RequestStopTurn(ctx context.Context, chatID string) (*AdmittedTurn, error) {
	var running *AdmittedTurn
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT id FROM chats WHERE id = $1::uuid FOR UPDATE`, chatID); err != nil {
			return err
		}
		var cmd AdmittedTurn
		var payloadBytes []byte
		var lastSeq int64
		err := tx.QueryRow(ctx, `
			UPDATE turn_commands
			SET stop_requested = true
			WHERE chat_id = $1::uuid AND status = 'running' AND finished_at IS NULL
			RETURNING id::text, chat_id::text, org_id::text, user_id::text,
			          COALESCE(invocation_id, ''), COALESCE(runtime_run_id, id::text),
			          kind, profile_id::text, subagent_run_id::text,
			          last_harness_seq, stop_requested, created_at, position, stop_and_send, payload
		`, chatID).Scan(
			&cmd.ID, &cmd.ChatID, &cmd.OrgID, &cmd.UserID,
			&cmd.InvocationID, &cmd.RuntimeRunID,
			&cmd.Kind, &cmd.ProfileID, &cmd.SubagentRunID,
			&lastSeq, &cmd.StopRequested, &cmd.CreatedAt, &cmd.Position, &cmd.StopAndSend, &payloadBytes,
		)
		if err == nil {
			if lastSeq > 0 {
				cmd.LastHarnessSeq = uint64(lastSeq)
			}
			var p runtimeTurnPayload
			_ = json.Unmarshal(payloadBytes, &p)
			cmd.MemberText = p.UserMessage
			cmd.AttachmentIDs = p.AttachmentIDs
			cmd.Unattended = p.Unattended
			cmd.TurnNum = p.TurnNum
			cmd.Usage = p.Usage
			running = &cmd
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		return nil
	})
	return running, err
}

// MarkStopAndSendTurn marks pending messageID as stop_and_send and marks any running turn stop_requested.
func (s *Store) MarkStopAndSendTurn(ctx context.Context, chatID, messageID string) (*AdmittedTurn, error) {
	var running *AdmittedTurn
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT id FROM chats WHERE id = $1::uuid FOR UPDATE`, chatID); err != nil {
			return err
		}
		var status string
		err := tx.QueryRow(ctx,
			`SELECT status FROM turn_commands WHERE id = $1::uuid AND chat_id = $2::uuid FOR UPDATE`,
			messageID, chatID,
		).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound("no such message")
		}
		if err != nil {
			return err
		}
		if status == "running" || status == "submitted" {
			return ErrConflict("already_placed", "message already placed")
		}
		if status != "pending" {
			return ErrConflict("already_settled", "message already settled")
		}
		if _, err := tx.Exec(ctx, `
			UPDATE turn_commands
			SET stop_and_send = true,
			    payload = payload || '{"send_mode": "stop_and_send"}'::jsonb
			WHERE id = $1::uuid AND chat_id = $2::uuid AND status = 'pending'
		`, messageID, chatID); err != nil {
			return err
		}

		var cmd AdmittedTurn
		var payloadBytes []byte
		var lastSeq int64
		err = tx.QueryRow(ctx, `
			UPDATE turn_commands
			SET stop_requested = true
			WHERE chat_id = $1::uuid AND status = 'running' AND finished_at IS NULL
			RETURNING id::text, chat_id::text, org_id::text, user_id::text,
			          COALESCE(invocation_id, ''), COALESCE(runtime_run_id, id::text),
			          kind, profile_id::text, subagent_run_id::text,
			          last_harness_seq, stop_requested, created_at, position, stop_and_send, payload
		`, chatID).Scan(
			&cmd.ID, &cmd.ChatID, &cmd.OrgID, &cmd.UserID,
			&cmd.InvocationID, &cmd.RuntimeRunID,
			&cmd.Kind, &cmd.ProfileID, &cmd.SubagentRunID,
			&lastSeq, &cmd.StopRequested, &cmd.CreatedAt, &cmd.Position, &cmd.StopAndSend, &payloadBytes,
		)
		if err == nil {
			if lastSeq > 0 {
				cmd.LastHarnessSeq = uint64(lastSeq)
			}
			var p runtimeTurnPayload
			_ = json.Unmarshal(payloadBytes, &p)
			cmd.MemberText = p.UserMessage
			cmd.AttachmentIDs = p.AttachmentIDs
			cmd.Unattended = p.Unattended
			cmd.TurnNum = p.TurnNum
			cmd.Usage = p.Usage
			running = &cmd
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		return db.Notify(ctx, tx, "guild_turn_queue", chatID)
	})
	return running, err
}

// ActiveRunningTurns lists currently running turn commands (optionally filtered by chatID).
func (s *Store) ActiveRunningTurns(ctx context.Context, chatID string) ([]AdmittedTurn, error) {
	var rows pgx.Rows
	var err error
	if chatID != "" {
		rows, err = s.pool.Query(ctx, `
			SELECT id::text, chat_id::text, org_id::text, user_id::text,
			       COALESCE(invocation_id, ''), COALESCE(runtime_run_id, id::text),
			       kind, profile_id::text, subagent_run_id::text,
			       last_harness_seq, stop_requested, created_at, position, stop_and_send, payload
			FROM turn_commands
			WHERE status = 'running' AND finished_at IS NULL AND chat_id = $1::uuid
			ORDER BY position ASC
		`, chatID)
	} else {
		rows, err = s.pool.Query(ctx, `
			SELECT id::text, chat_id::text, org_id::text, user_id::text,
			       COALESCE(invocation_id, ''), COALESCE(runtime_run_id, id::text),
			       kind, profile_id::text, subagent_run_id::text,
			       last_harness_seq, stop_requested, created_at, position, stop_and_send, payload
			FROM turn_commands
			WHERE status = 'running' AND finished_at IS NULL
			ORDER BY position ASC
		`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]AdmittedTurn, 0)
	for rows.Next() {
		var cmd AdmittedTurn
		var payloadBytes []byte
		var lastSeq int64
		if err := rows.Scan(
			&cmd.ID, &cmd.ChatID, &cmd.OrgID, &cmd.UserID,
			&cmd.InvocationID, &cmd.RuntimeRunID,
			&cmd.Kind, &cmd.ProfileID, &cmd.SubagentRunID,
			&lastSeq, &cmd.StopRequested, &cmd.CreatedAt, &cmd.Position, &cmd.StopAndSend, &payloadBytes,
		); err != nil {
			return nil, err
		}
		if lastSeq > 0 {
			cmd.LastHarnessSeq = uint64(lastSeq)
		}
		var p runtimeTurnPayload
		_ = json.Unmarshal(payloadBytes, &p)
		cmd.MemberText = p.UserMessage
		cmd.AttachmentIDs = p.AttachmentIDs
		cmd.Unattended = p.Unattended
		cmd.SendMode = p.SendMode
		cmd.Metadata = p.Metadata
		cmd.PrincipalKind = p.PrincipalKind
		cmd.PrincipalRole = p.PrincipalRole
		cmd.PrincipalEmail = p.PrincipalEmail
		cmd.OIDCRoles = p.OIDCRoles
		cmd.TurnNum = p.TurnNum
		cmd.Usage = p.Usage
		out = append(out, cmd)
	}
	return out, rows.Err()
}

// QueuedChats returns distinct chat IDs that have pending turn commands.
func (s *Store) QueuedChats(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT chat_id::text FROM turn_commands WHERE status = 'pending'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// UpdateChatContextOccupancy persists last-request context occupancy directly onto chats
// and emits guild_context_usage + guild_compaction PG NOTIFYs.
func (s *Store) UpdateChatContextOccupancy(ctx context.Context, chatID, sessionID string, occupied, limit int, model string) error {
	if occupied < 0 || limit <= 0 {
		return nil
	}
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var orgID, userID string
		err := tx.QueryRow(ctx, `
			UPDATE chats
			SET context_occupied_tokens = $3,
			    context_limit_tokens = $4,
			    context_session_id = NULLIF($2, ''),
			    kagent_session_id = NULL,
			    context_updated_at = now(),
			    state_seq = GREATEST(
			      state_seq,
			      COALESCE((SELECT MAX(seq) FROM thread_events WHERE chat_id = chats.id), 0)
			    ) + 1
			WHERE id = $1::uuid
			RETURNING org_id::text, user_id::text
		`, chatID, sessionID, occupied, limit).Scan(&orgID, &userID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		body, _ := json.Marshal(map[string]any{
			"org_id":        orgID,
			"user_id":       userID,
			"chat_id":       chatID,
			"tokens":        occupied,
			"context_limit": limit,
			"session_id":    sessionID,
			"model":         model,
		})
		if err := db.Notify(ctx, tx, "guild_context_usage", string(body)); err != nil {
			return err
		}
		return db.Notify(ctx, tx, "guild_compaction", chatID)
	})
}

// LookupCompactionEvent loads a persisted compaction event from thread_events by
// deterministic event ID or payload task_id so CompactionStatus survives server restarts.
func (s *Store) LookupCompactionEvent(ctx context.Context, chatID, eventID, taskID string) (*threads.CompactionResult, error) {
	if s == nil || s.pool == nil || !crypto.IsUUID(chatID) {
		return nil, nil
	}
	var seq int64
	var rawEvent []byte
	err := s.pool.QueryRow(ctx, `
		SELECT seq, payload
		FROM thread_events
		WHERE chat_id = $1::uuid
		  AND type = 'compaction'
		  AND (id = $2::uuid OR payload->>'task_id' = $3)
		ORDER BY seq DESC
		LIMIT 1
	`, chatID, eventID, taskID).Scan(&seq, &rawEvent)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var doc struct {
		Summary      string `json:"summary"`
		BeforeTokens *int   `json:"before_tokens"`
		AfterTokens  *int   `json:"after_tokens"`
		TaskID       string `json:"task_id"`
	}
	_ = json.Unmarshal(rawEvent, &doc)
	tid := doc.TaskID
	if tid == "" {
		tid = taskID
	}
	return &threads.CompactionResult{
		OK:           true,
		Status:       "compacted",
		TaskID:       tid,
		Compacted:    true,
		BeforeTokens: doc.BeforeTokens,
		AfterTokens:  doc.AfterTokens,
		Summary:      doc.Summary,
		Seq:          seq,
	}, nil
}

// ResolvePrincipal loads verified user identity and team memberships from PostgreSQL.
func (s *Store) ResolvePrincipal(ctx context.Context, orgID, userID string) (*PrincipalInfo, error) {
	info := &PrincipalInfo{
		OrgID:         orgID,
		UserID:        userID,
		PrincipalKind: "human",
		Role:          "member",
		OIDCRoles:     []string{},
		Teams:         []string{},
	}
	if !crypto.IsUUID(userID) {
		info.CanonicalID = fmt.Sprintf("%s|%s|%s", info.PrincipalKind, orgID, userID)
		return info, nil
	}

	var email, role, identityType string
	var oidcIssuer, oidcSub *string
	var oidcRoles []string
	err := s.pool.QueryRow(ctx, `
		SELECT email, role, identity_type, oidc_issuer, oidc_subject, COALESCE(oidc_roles, '{}')
		FROM users
		WHERE id = $1::uuid AND org_id = $2::uuid
	`, userID, orgID).Scan(&email, &role, &identityType, &oidcIssuer, &oidcSub, &oidcRoles)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if err == nil {
		info.Email = email
		if role != "" {
			info.Role = role
		}
		if oidcRoles != nil {
			info.OIDCRoles = oidcRoles
		}
		if role == "bot" || identityType == "workload" || identityType == "client_credentials" {
			info.PrincipalKind = "bot"
		}
		if oidcIssuer != nil && *oidcIssuer != "" && oidcSub != nil && *oidcSub != "" {
			info.CanonicalID = fmt.Sprintf("%s|%s|%s", info.PrincipalKind, *oidcIssuer, *oidcSub)
		}
	}
	if info.CanonicalID == "" {
		info.CanonicalID = fmt.Sprintf("%s|%s|%s", info.PrincipalKind, orgID, userID)
	}

	rows, err := s.pool.Query(ctx, `
		SELECT t.name
		FROM teams t
		JOIN team_members m ON m.team_id = t.id
		WHERE m.user_id = $1::uuid AND t.org_id = $2::uuid
		ORDER BY t.name ASC
	`, userID, orgID)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err == nil && name != "" {
				info.Teams = append(info.Teams, name)
			}
		}
	}
	return info, nil
}

// IsHeadlessRun reports whether runID exists in turn_commands for orgID with kind = 'headless_run'.
func (s *Store) IsHeadlessRun(ctx context.Context, orgID, runID string) (bool, error) {
	if !crypto.IsUUID(orgID) || !crypto.IsUUID(runID) {
		return false, nil
	}
	var isHeadless bool
	err := s.pool.QueryRow(ctx, `
		SELECT kind = 'headless_run'
		FROM turn_commands
		WHERE id = $1::uuid AND org_id = $2::uuid
	`, runID, orgID).Scan(&isHeadless)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return isHeadless, err
}

// GetRunSummary loads a HeadlessRunView by runID (matching turn_commands.id / agent_runs.id) for orgID.
func (s *Store) GetRunSummary(ctx context.Context, orgID, runID string) (*HeadlessRunView, string, error) {
	var view HeadlessRunView
	var ownerUserID string
	var summary, errMsg *string
	var tokens *int64
	var profileSlug *string
	var resultPayload []byte
	resultEventID := RuntimeEventID("result:" + runID)
	err := s.pool.QueryRow(ctx, `
		SELECT tc.id::text, tc.chat_id::text, tc.user_id::text,
		       COALESCE(ar.profile_id, tc.profile_id, c.profile_id)::text,
		       p.slug,
		       COALESCE(ar.status, tc.status),
		       ar.summary, ar.error_message, ar.tokens,
		       COALESCE(ar.started_at, tc.created_at),
		       COALESCE(ar.finished_at, tc.finished_at),
		       te.payload
		FROM turn_commands tc
		JOIN chats c ON c.id = tc.chat_id
		LEFT JOIN agent_runs ar ON ar.id = tc.id
		LEFT JOIN profiles p ON p.id = COALESCE(ar.profile_id, tc.profile_id, c.profile_id)
		LEFT JOIN LATERAL (
		 SELECT payload FROM thread_events
		 WHERE chat_id = tc.chat_id AND type = 'assistant_message'
		   AND (
		    id = $3
		    OR payload->>'run_id' = tc.id::text
		    OR (
		     tc.payload ? 'restate_start_seq'
		     AND seq > COALESCE((tc.payload->>'restate_start_seq')::bigint, 0)
		     AND (
		      NOT (tc.payload ? 'restate_end_seq')
		      OR seq <= COALESCE((tc.payload->>'restate_end_seq')::bigint, 0)
		     )
		    )
		   )
		 ORDER BY (id = $3) DESC, seq DESC LIMIT 1
		) te ON true
		WHERE tc.id = $1::uuid AND tc.org_id = $2::uuid
	`, runID, orgID, resultEventID).Scan(
		&view.RunID, &view.ThreadID, &ownerUserID,
		&view.ProfileID, &profileSlug, &view.Status,
		&summary, &errMsg, &tokens,
		&view.StartedAt, &view.FinishedAt,
		&resultPayload,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", ErrNotFound("no such run")
	}
	if err != nil {
		return nil, "", err
	}
	if profileSlug != nil {
		view.ProfileSlug = *profileSlug
	}
	if fullText := extractAssistantEventText(resultPayload); fullText != "" {
		view.FinalText = fullText
	} else if summary != nil {
		view.FinalText = *summary
	}
	if errMsg != nil {
		view.ErrorMessage = *errMsg
	}
	if tokens != nil {
		view.Tokens = *tokens
	}
	subs, err := s.ListSubagentRunsByParentChat(ctx, view.ThreadID)
	if err == nil {
		view.Subagents = subs
	}
	return &view, ownerUserID, nil
}

func extractAssistantEventText(payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	var ev struct {
		Blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal(payload, &ev); err != nil {
		return ""
	}
	var b strings.Builder
	for _, blk := range ev.Blocks {
		if blk.Type == "text" && blk.Text != "" {
			b.WriteString(blk.Text)
		}
	}
	return b.String()
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes])
}
