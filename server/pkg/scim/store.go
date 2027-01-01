package scim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

const (
	scimTokenPrefix = "gscim_"
	maxPageCount    = 200
)

// Store implements PostgreSQL persistence for SCIM 2.0 bearer tokens,
// user provisioning, and group (team) provisioning.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore creates a SCIM Store backed by pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// Pool returns the underlying PostgreSQL connection pool.
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// ---------------------------------------------------------------------------
// SCIM Bearer Token CRUD & Authentication
// ---------------------------------------------------------------------------

// CreateToken generates a new org-scoped SCIM provisioning bearer token, stores
// its SHA-256 hash in scim_tokens, and returns the raw token exactly once.
func (s *Store) CreateToken(ctx context.Context, orgID, name string, createdBy *string, expiresAt *time.Time) (*CreatedSCIMToken, error) {
	if !crypto.IsUUID(orgID) {
		return nil, errInvalidValue("invalid org_id")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errInvalidValue("token name is required")
	}
	var createdByArg *string
	if createdBy != nil && strings.TrimSpace(*createdBy) != "" {
		cb := strings.TrimSpace(*createdBy)
		if !crypto.IsUUID(cb) {
			return nil, errInvalidValue("invalid created_by user id")
		}
		createdByArg = &cb
	}

	rawHex, err := crypto.RandomHex(32)
	if err != nil {
		return nil, fmt.Errorf("generate scim token: %w", err)
	}
	rawToken := scimTokenPrefix + rawHex
	tokenHash := crypto.SHA256HexString(rawToken)
	maskedPrefix := scimTokenPrefix + rawHex[:8] + "…"
	id := crypto.UUIDv7()

	var tok SCIMToken
	err = s.pool.QueryRow(ctx, `
		INSERT INTO scim_tokens (id, org_id, name, token_hash, token_prefix, created_by, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id::text, org_id::text, name, token_prefix, created_by::text, last_used_at, expires_at, revoked_at, created_at
	`, id, orgID, name, tokenHash, maskedPrefix, createdByArg, expiresAt).Scan(
		&tok.ID, &tok.OrgID, &tok.Name, &tok.TokenPrefix,
		&tok.CreatedBy, &tok.LastUsedAt, &tok.ExpiresAt, &tok.RevokedAt, &tok.CreatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("insert scim token: %w", err)
	}
	return &CreatedSCIMToken{
		SCIMToken: tok,
		Token:     rawToken,
	}, nil
}

// ListTokens lists all SCIM bearer tokens for orgID (newest first).
func (s *Store) ListTokens(ctx context.Context, orgID string) ([]SCIMToken, error) {
	if !crypto.IsUUID(orgID) {
		return nil, errInvalidValue("invalid org_id")
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, org_id::text, name, token_prefix, created_by::text,
		       last_used_at, expires_at, revoked_at, created_at
		FROM scim_tokens
		WHERE org_id = $1
		ORDER BY created_at DESC, id DESC
	`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]SCIMToken, 0)
	for rows.Next() {
		var tok SCIMToken
		if err := rows.Scan(
			&tok.ID, &tok.OrgID, &tok.Name, &tok.TokenPrefix,
			&tok.CreatedBy, &tok.LastUsedAt, &tok.ExpiresAt, &tok.RevokedAt, &tok.CreatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, tok)
	}
	return out, rows.Err()
}

// RevokeToken marks a SCIM bearer token in orgID as revoked.
func (s *Store) RevokeToken(ctx context.Context, orgID, tokenID string) error {
	if !crypto.IsUUID(orgID) || !crypto.IsUUID(tokenID) {
		return errNotFound("scim token not found")
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE scim_tokens
		SET revoked_at = now()
		WHERE id = $1 AND org_id = $2 AND revoked_at IS NULL
	`, tokenID, orgID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errNotFound("scim token not found")
	}
	return nil
}

// AuthenticateToken validates a raw SCIM bearer token against scim_tokens,
// rejects revoked or expired tokens, and atomically updates last_used_at.
func (s *Store) AuthenticateToken(ctx context.Context, rawToken string) (orgID string, tokenID string, err error) {
	rawToken = strings.TrimSpace(rawToken)
	if !strings.HasPrefix(rawToken, scimTokenPrefix) || len(rawToken) < len(scimTokenPrefix)+16 {
		return "", "", errUnauthorized("invalid or missing SCIM bearer token")
	}
	hash := crypto.SHA256HexString(rawToken)
	err = s.pool.QueryRow(ctx, `
		UPDATE scim_tokens
		SET last_used_at = now()
		WHERE token_hash = $1
		  AND revoked_at IS NULL
		  AND (expires_at IS NULL OR expires_at > now())
		RETURNING org_id::text, id::text
	`, hash).Scan(&orgID, &tokenID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", errUnauthorized("invalid, revoked, or expired SCIM bearer token")
	}
	if err != nil {
		return "", "", err
	}
	return orgID, tokenID, nil
}

// ---------------------------------------------------------------------------
// SCIM User Provisioning CRUD
// ---------------------------------------------------------------------------

// ListUsers returns a filtered, paginated page of users in orgID and the total match count.
// startIndex is 1-based per RFC 7644 §3.4.2.4.
func (s *Store) ListUsers(ctx context.Context, orgID, filter string, startIndex, count int) ([]UserRecord, int, error) {
	if startIndex < 1 {
		startIndex = 1
	}
	if count < 0 {
		count = 0
	}
	if count > maxPageCount {
		count = maxPageCount
	}

	filterSQL, filterArgs, err := CompileUserFilter(filter, 2)
	if err != nil {
		return nil, 0, err
	}

	where := "u.org_id = $1"
	args := make([]any, 0, 1+len(filterArgs)+2)
	args = append(args, orgID)
	if filterSQL != "" {
		where += " AND (" + filterSQL + ")"
		args = append(args, filterArgs...)
	}

	var total int
	countQuery := "SELECT COUNT(*)::int FROM users u WHERE " + where
	if err := s.pool.QueryRow(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	offset := startIndex - 1
	if count == 0 || total == 0 || offset >= total {
		return []UserRecord{}, total, nil
	}

	limitArg := len(args) + 1
	offsetArg := len(args) + 2
	listArgs := append(args, count, offset)
	listQuery := fmt.Sprintf(`
		SELECT u.id::text, u.org_id::text, u.email, u.external_id, u.display_name,
		       u.given_name, u.family_name, u.title, u.department, u.avatar_url,
		       u.role, u.identity_type, u.active, u.scim_managed, u.auth_generation,
		       u.created_at, u.updated_at
		FROM users u
		WHERE %s
		ORDER BY u.created_at ASC, u.id ASC
		LIMIT $%d OFFSET $%d
	`, where, limitArg, offsetArg)

	rows, err := s.pool.Query(ctx, listQuery, listArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	users := make([]UserRecord, 0)
	userIDs := make([]string, 0)
	for rows.Next() {
		u, err := scanUserRecord(rows)
		if err != nil {
			return nil, 0, err
		}
		users = append(users, u)
		userIDs = append(userIDs, u.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	if err := loadGroupsForUsers(ctx, s.pool, orgID, users, userIDs); err != nil {
		return nil, 0, err
	}
	return users, total, nil
}

// GetUser fetches a single user in orgID by UUID.
func (s *Store) GetUser(ctx context.Context, orgID, userID string) (*UserRecord, error) {
	if !crypto.IsUUID(userID) {
		return nil, errNotFound("user not found")
	}
	u, err := scanUserRecord(s.pool.QueryRow(ctx, `
		SELECT u.id::text, u.org_id::text, u.email, u.external_id, u.display_name,
		       u.given_name, u.family_name, u.title, u.department, u.avatar_url,
		       u.role, u.identity_type, u.active, u.scim_managed, u.auth_generation,
		       u.created_at, u.updated_at
		FROM users u
		WHERE u.id = $1 AND u.org_id = $2
	`, userID, orgID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("user not found")
	}
	if err != nil {
		return nil, err
	}
	slice := []UserRecord{u}
	if err := loadGroupsForUsers(ctx, s.pool, orgID, slice, []string{u.ID}); err != nil {
		return nil, err
	}
	return &slice[0], nil
}

// CreateUser provisions a new SCIM-managed user in orgID.
func (s *Store) CreateUser(ctx context.Context, orgID string, input UserInput) (*UserRecord, error) {
	email, err := normalizeEmail(input.Email)
	if err != nil {
		return nil, err
	}
	avatarURL, err := validateAvatarURL(input.AvatarURL)
	if err != nil {
		return nil, err
	}
	extID := trimOptPtr(input.ExternalID)
	displayName := trimOptPtr(input.DisplayName)
	givenName := trimOptPtr(input.GivenName)
	familyName := trimOptPtr(input.FamilyName)
	title := trimOptPtr(input.Title)
	department := trimOptPtr(input.Department)
	active := true
	if input.Active != nil {
		active = *input.Active
	}

	var out UserRecord
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE LOWER(email) = $1)`, email).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return errConflict("a user with this userName/email already exists")
		}
		id := crypto.UUIDv7()
		rec, err := scanUserRecord(tx.QueryRow(ctx, `
			INSERT INTO users (
				id, org_id, email, password_hash, role, identity_type,
				display_name, avatar_url, active, external_id,
				given_name, family_name, title, department, scim_managed, updated_at
			) VALUES (
				$1, $2, $3, '', 'member', 'scim',
				$4, $5, $6, $7,
				$8, $9, $10, $11, true, now()
			)
			RETURNING id::text, org_id::text, email, external_id, display_name,
			          given_name, family_name, title, department, avatar_url,
			          role, identity_type, active, scim_managed, auth_generation,
			          created_at, updated_at
		`, id, orgID, email, displayName, avatarURL, active, extID,
			givenName, familyName, title, department))
		if err != nil {
			return mapUniqueViolation(err, "user")
		}
		rec.Groups = []GroupSummary{}
		out = rec
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ReplaceUser performs a full SCIM PUT replacement on a user in orgID while preserving
// role, identity_type, oidc_issuer, and oidc_subject. Deactivation atomically increments
// auth_generation and revokes active sessions, API keys, and unused pairing tokens.
func (s *Store) ReplaceUser(ctx context.Context, orgID, userID string, input UserInput) (*UserRecord, error) {
	if !crypto.IsUUID(userID) {
		return nil, errNotFound("user not found")
	}
	email, err := normalizeEmail(input.Email)
	if err != nil {
		return nil, err
	}
	avatarURL, err := validateAvatarURL(input.AvatarURL)
	if err != nil {
		return nil, err
	}
	extID := trimOptPtr(input.ExternalID)
	displayName := trimOptPtr(input.DisplayName)
	givenName := trimOptPtr(input.GivenName)
	familyName := trimOptPtr(input.FamilyName)
	title := trimOptPtr(input.Title)
	department := trimOptPtr(input.Department)
	active := true
	if input.Active != nil {
		active = *input.Active
	}

	var out UserRecord
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var prevActive bool
		if err := tx.QueryRow(ctx, `
			SELECT active FROM users WHERE id = $1 AND org_id = $2 FOR UPDATE
		`, userID, orgID).Scan(&prevActive); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("user not found")
			}
			return err
		}

		var emailTaken bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS(SELECT 1 FROM users WHERE LOWER(email) = $1 AND id <> $2)
		`, email, userID).Scan(&emailTaken); err != nil {
			return err
		}
		if emailTaken {
			return errConflict("a user with this userName/email already exists")
		}

		deactivating := prevActive && !active
		genBump := 0
		if deactivating {
			genBump = 1
		}

		rec, err := scanUserRecord(tx.QueryRow(ctx, `
			UPDATE users
			SET email = $3,
			    display_name = $4,
			    avatar_url = $5,
			    active = $6,
			    external_id = $7,
			    given_name = $8,
			    family_name = $9,
			    title = $10,
			    department = $11,
			    scim_managed = true,
			    auth_generation = auth_generation + $12,
			    updated_at = now()
			WHERE id = $1 AND org_id = $2
			RETURNING id::text, org_id::text, email, external_id, display_name,
			          given_name, family_name, title, department, avatar_url,
			          role, identity_type, active, scim_managed, auth_generation,
			          created_at, updated_at
		`, userID, orgID, email, displayName, avatarURL, active, extID,
			givenName, familyName, title, department, genBump))
		if err != nil {
			return mapUniqueViolation(err, "user")
		}

		if !active {
			if err := revokeUserCredentialsTx(ctx, tx, userID); err != nil {
				return err
			}
		}

		slice := []UserRecord{rec}
		if err := loadGroupsForUsers(ctx, tx, orgID, slice, []string{rec.ID}); err != nil {
			return err
		}
		if err := notifyMemberProfile(ctx, tx, orgID, rec.ID); err != nil {
			return err
		}
		out = slice[0]
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// PatchUser applies RFC 7644 PatchOp operations (supporting both Okta and Entra ID
// path-based and pathless object forms) to a user in orgID.
func (s *Store) PatchUser(ctx context.Context, orgID, userID string, ops []PatchOperation) (*UserRecord, error) {
	if !crypto.IsUUID(userID) {
		return nil, errNotFound("user not found")
	}
	if len(ops) == 0 {
		return nil, errInvalidSyntax("Operations must contain at least one operation")
	}

	var out UserRecord
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		cur, err := scanUserRecord(tx.QueryRow(ctx, `
			SELECT id::text, org_id::text, email, external_id, display_name,
			       given_name, family_name, title, department, avatar_url,
			       role, identity_type, active, scim_managed, auth_generation,
			       created_at, updated_at
			FROM users
			WHERE id = $1 AND org_id = $2
			FOR UPDATE
		`, userID, orgID))
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("user not found")
		}
		if err != nil {
			return err
		}

		prevActive := cur.Active
		for _, operation := range ops {
			if err := applyUserPatchOp(&cur, operation); err != nil {
				return err
			}
		}

		// Re-validate final email & avatar URL after all operations.
		email, err := normalizeEmail(cur.Email)
		if err != nil {
			return err
		}
		cur.Email = email
		avatarURL, err := validateAvatarURL(cur.AvatarURL)
		if err != nil {
			return err
		}
		cur.AvatarURL = avatarURL

		var emailTaken bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS(SELECT 1 FROM users WHERE LOWER(email) = $1 AND id <> $2)
		`, cur.Email, userID).Scan(&emailTaken); err != nil {
			return err
		}
		if emailTaken {
			return errConflict("a user with this userName/email already exists")
		}

		genBump := 0
		if prevActive && !cur.Active {
			genBump = 1
		}

		rec, err := scanUserRecord(tx.QueryRow(ctx, `
			UPDATE users
			SET email = $3,
			    display_name = $4,
			    avatar_url = $5,
			    active = $6,
			    external_id = $7,
			    given_name = $8,
			    family_name = $9,
			    title = $10,
			    department = $11,
			    scim_managed = true,
			    auth_generation = auth_generation + $12,
			    updated_at = now()
			WHERE id = $1 AND org_id = $2
			RETURNING id::text, org_id::text, email, external_id, display_name,
			          given_name, family_name, title, department, avatar_url,
			          role, identity_type, active, scim_managed, auth_generation,
			          created_at, updated_at
		`, userID, orgID, cur.Email, cur.DisplayName, cur.AvatarURL, cur.Active,
			cur.ExternalID, cur.GivenName, cur.FamilyName, cur.Title, cur.Department, genBump))
		if err != nil {
			return mapUniqueViolation(err, "user")
		}

		if !rec.Active {
			if err := revokeUserCredentialsTx(ctx, tx, userID); err != nil {
				return err
			}
		}

		slice := []UserRecord{rec}
		if err := loadGroupsForUsers(ctx, tx, orgID, slice, []string{rec.ID}); err != nil {
			return err
		}
		if err := notifyMemberProfile(ctx, tx, orgID, rec.ID); err != nil {
			return err
		}
		out = slice[0]
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteUser soft-deactivates a user in orgID, bumps auth_generation, revokes all active
// sessions, API keys, and unused pairing tokens, and removes the user from SCIM-managed
// teams while preserving foreign-key references on threads and audit history.
func (s *Store) DeleteUser(ctx context.Context, orgID, userID string) error {
	if !crypto.IsUUID(userID) {
		return errNotFound("user not found")
	}
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE users
			SET active = false,
			    auth_generation = auth_generation + 1,
			    updated_at = now()
			WHERE id = $1 AND org_id = $2
		`, userID, orgID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound("user not found")
		}
		if err := revokeUserCredentialsTx(ctx, tx, userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			DELETE FROM team_members tm
			USING teams t
			WHERE tm.team_id = t.id
			  AND t.org_id = $1
			  AND t.scim_managed = true
			  AND tm.user_id = $2
		`, orgID, userID); err != nil {
			return err
		}
		return notifyTeamMembers(ctx, tx, orgID)
	})
}

func notifyMemberProfile(ctx context.Context, exec db.Querier, orgID, userID string) error {
	if exec == nil || strings.TrimSpace(orgID) == "" || strings.TrimSpace(userID) == "" {
		return nil
	}
	payload, err := json.Marshal(map[string]any{
		"org_id":  orgID,
		"user_id": userID,
		"parts":   []string{"member"},
	})
	if err != nil {
		return err
	}
	if err := db.Notify(ctx, exec, "guild_workspace", string(payload)); err != nil {
		return err
	}
	return db.Notify(ctx, exec, "guild_channel_tasks", string(payload))
}

func notifyTeamMembers(ctx context.Context, exec db.Querier, orgID string) error {
	if exec == nil || strings.TrimSpace(orgID) == "" {
		return nil
	}
	payload, err := json.Marshal(map[string]string{"org_id": orgID})
	if err != nil {
		return err
	}
	for _, channel := range []string{"guild_agents", "guild_apps", "guild_spaces", "guild_execution_profiles", "guild_member_connections", "guild_channel_tasks"} {
		if err := db.Notify(ctx, exec, channel, string(payload)); err != nil {
			return err
		}
	}
	return nil
}

func revokeUserCredentialsTx(ctx context.Context, tx pgx.Tx, userID string) error {
	if _, err := tx.Exec(ctx, `
		DELETE FROM pairing_tokens
		WHERE user_id = $1 AND used_at IS NULL
	`, userID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE sessions SET revoked_at = now()
		WHERE user_id = $1 AND revoked_at IS NULL
	`, userID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE api_keys SET revoked_at = now()
		WHERE (user_id = $1 OR created_by = $1) AND revoked_at IS NULL
	`, userID); err != nil {
		return err
	}
	return nil
}

// ---------------------------------------------------------------------------
// SCIM Group Provisioning CRUD
// ---------------------------------------------------------------------------

// ListGroups returns a filtered, paginated page of groups (teams) in orgID and total count.
func (s *Store) ListGroups(ctx context.Context, orgID, filter string, startIndex, count int) ([]GroupRecord, int, error) {
	if startIndex < 1 {
		startIndex = 1
	}
	if count < 0 {
		count = 0
	}
	if count > maxPageCount {
		count = maxPageCount
	}

	filterSQL, filterArgs, err := CompileGroupFilter(filter, 2)
	if err != nil {
		return nil, 0, err
	}

	where := "t.org_id = $1"
	args := make([]any, 0, 1+len(filterArgs)+2)
	args = append(args, orgID)
	if filterSQL != "" {
		where += " AND (" + filterSQL + ")"
		args = append(args, filterArgs...)
	}

	var total int
	if err := s.pool.QueryRow(ctx, "SELECT COUNT(*)::int FROM teams t WHERE "+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	offset := startIndex - 1
	if count == 0 || total == 0 || offset >= total {
		return []GroupRecord{}, total, nil
	}

	limitArg := len(args) + 1
	offsetArg := len(args) + 2
	listArgs := append(args, count, offset)
	listQuery := fmt.Sprintf(`
		SELECT t.id::text, t.org_id::text, t.name, t.external_id, t.scim_managed,
		       t.created_at, t.updated_at
		FROM teams t
		WHERE %s
		ORDER BY t.created_at ASC, t.id ASC
		LIMIT $%d OFFSET $%d
	`, where, limitArg, offsetArg)

	rows, err := s.pool.Query(ctx, listQuery, listArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	groups := make([]GroupRecord, 0)
	groupIDs := make([]string, 0)
	for rows.Next() {
		g, err := scanGroupRecord(rows)
		if err != nil {
			return nil, 0, err
		}
		groups = append(groups, g)
		groupIDs = append(groupIDs, g.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	if err := loadMembersForGroups(ctx, s.pool, orgID, groups, groupIDs); err != nil {
		return nil, 0, err
	}
	return groups, total, nil
}

// GetGroup fetches a single group (team) in orgID with its members.
func (s *Store) GetGroup(ctx context.Context, orgID, groupID string) (*GroupRecord, error) {
	if !crypto.IsUUID(groupID) {
		return nil, errNotFound("group not found")
	}
	g, err := scanGroupRecord(s.pool.QueryRow(ctx, `
		SELECT id::text, org_id::text, name, external_id, scim_managed, created_at, updated_at
		FROM teams
		WHERE id = $1 AND org_id = $2
	`, groupID, orgID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("group not found")
	}
	if err != nil {
		return nil, err
	}
	slice := []GroupRecord{g}
	if err := loadMembersForGroups(ctx, s.pool, orgID, slice, []string{g.ID}); err != nil {
		return nil, err
	}
	return &slice[0], nil
}

// CreateGroup creates a SCIM-managed team and inserts all validated org member IDs atomically.
func (s *Store) CreateGroup(ctx context.Context, orgID string, input GroupInput) (*GroupRecord, error) {
	displayName := strings.TrimSpace(input.DisplayName)
	if displayName == "" {
		return nil, errInvalidValue("displayName is required")
	}
	extID := trimOptPtr(input.ExternalID)

	var out GroupRecord
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		memberIDs, err := validateOrgMembersTx(ctx, tx, orgID, input.MemberIDs)
		if err != nil {
			return err
		}
		id := crypto.UUIDv7()
		g, err := scanGroupRecord(tx.QueryRow(ctx, `
			INSERT INTO teams (id, org_id, name, external_id, scim_managed, updated_at)
			VALUES ($1, $2, $3, $4, true, now())
			RETURNING id::text, org_id::text, name, external_id, scim_managed, created_at, updated_at
		`, id, orgID, displayName, extID))
		if err != nil {
			return mapUniqueViolation(err, "group")
		}
		for _, uid := range memberIDs {
			if _, err := tx.Exec(ctx, `
				INSERT INTO team_members (team_id, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING
			`, g.ID, uid); err != nil {
				return err
			}
		}
		if len(memberIDs) > 0 {
			if err := notifyTeamMembers(ctx, tx, orgID); err != nil {
				return err
			}
		}
		slice := []GroupRecord{g}
		if err := loadMembersForGroups(ctx, tx, orgID, slice, []string{g.ID}); err != nil {
			return err
		}
		out = slice[0]
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ReplaceGroup performs a full SCIM PUT replacement on a group (team) and its exact member set.
func (s *Store) ReplaceGroup(ctx context.Context, orgID, groupID string, input GroupInput) (*GroupRecord, error) {
	if !crypto.IsUUID(groupID) {
		return nil, errNotFound("group not found")
	}
	displayName := strings.TrimSpace(input.DisplayName)
	if displayName == "" {
		return nil, errInvalidValue("displayName is required")
	}
	extID := trimOptPtr(input.ExternalID)

	var out GroupRecord
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var existing string
		if err := tx.QueryRow(ctx, `
			SELECT id::text FROM teams WHERE id = $1 AND org_id = $2 FOR UPDATE
		`, groupID, orgID).Scan(&existing); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("group not found")
			}
			return err
		}

		memberIDs, err := validateOrgMembersTx(ctx, tx, orgID, input.MemberIDs)
		if err != nil {
			return err
		}

		g, err := scanGroupRecord(tx.QueryRow(ctx, `
			UPDATE teams
			SET name = $3,
			    external_id = $4,
			    scim_managed = true,
			    updated_at = now()
			WHERE id = $1 AND org_id = $2
			RETURNING id::text, org_id::text, name, external_id, scim_managed, created_at, updated_at
		`, groupID, orgID, displayName, extID))
		if err != nil {
			return mapUniqueViolation(err, "group")
		}

		if _, err := tx.Exec(ctx, `DELETE FROM team_members WHERE team_id = $1`, groupID); err != nil {
			return err
		}
		for _, uid := range memberIDs {
			if _, err := tx.Exec(ctx, `
				INSERT INTO team_members (team_id, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING
			`, groupID, uid); err != nil {
				return err
			}
		}
		if err := notifyTeamMembers(ctx, tx, orgID); err != nil {
			return err
		}

		slice := []GroupRecord{g}
		if err := loadMembersForGroups(ctx, tx, orgID, slice, []string{g.ID}); err != nil {
			return err
		}
		out = slice[0]
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// PatchGroup applies RFC 7644 PatchOp operations to a group in orgID, validating that
// every referenced member UUID belongs to orgID.
func (s *Store) PatchGroup(ctx context.Context, orgID, groupID string, ops []PatchOperation) (*GroupRecord, error) {
	if !crypto.IsUUID(groupID) {
		return nil, errNotFound("group not found")
	}
	if len(ops) == 0 {
		return nil, errInvalidSyntax("Operations must contain at least one operation")
	}

	var out GroupRecord
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		cur, err := scanGroupRecord(tx.QueryRow(ctx, `
			SELECT id::text, org_id::text, name, external_id, scim_managed, created_at, updated_at
			FROM teams
			WHERE id = $1 AND org_id = $2
			FOR UPDATE
		`, groupID, orgID))
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("group not found")
		}
		if err != nil {
			return err
		}

		for _, operation := range ops {
			if err := applyGroupPatchOpTx(ctx, tx, orgID, &cur, operation); err != nil {
				return err
			}
		}

		cur.DisplayName = strings.TrimSpace(cur.DisplayName)
		if cur.DisplayName == "" {
			return errInvalidValue("displayName must not be empty")
		}

		g, err := scanGroupRecord(tx.QueryRow(ctx, `
			UPDATE teams
			SET name = $3,
			    external_id = $4,
			    scim_managed = true,
			    updated_at = now()
			WHERE id = $1 AND org_id = $2
			RETURNING id::text, org_id::text, name, external_id, scim_managed, created_at, updated_at
		`, groupID, orgID, cur.DisplayName, cur.ExternalID))
		if err != nil {
			return mapUniqueViolation(err, "group")
		}

		if err := notifyTeamMembers(ctx, tx, orgID); err != nil {
			return err
		}
		slice := []GroupRecord{g}
		if err := loadMembersForGroups(ctx, tx, orgID, slice, []string{g.ID}); err != nil {
			return err
		}
		out = slice[0]
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteGroup deletes a team (clearing skill ownership and cascading team_members) scoped to orgID.
func (s *Store) DeleteGroup(ctx context.Context, orgID, groupID string) error {
	if !crypto.IsUUID(groupID) {
		return errNotFound("group not found")
	}
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`UPDATE registry_items SET owner_team_id = NULL WHERE owner_team_id = $1 AND org_id = $2`,
			groupID, orgID,
		); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM teams WHERE id = $1 AND org_id = $2`, groupID, orgID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound("group not found")
		}
		return notifyTeamMembers(ctx, tx, orgID)
	})
}

// ---------------------------------------------------------------------------
// Patch Helpers (User & Group)
// ---------------------------------------------------------------------------

func applyUserPatchOp(u *UserRecord, op PatchOperation) error {
	verb := strings.ToLower(strings.TrimSpace(op.Op))
	if verb != "add" && verb != "replace" && verb != "remove" {
		return errInvalidSyntax(fmt.Sprintf("unsupported patch op %q", op.Op))
	}

	path := strings.TrimSpace(op.Path)
	if path == "" {
		if verb == "remove" {
			return errInvalidPath("remove operation requires a path")
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(op.Value, &obj); err != nil {
			return errInvalidSyntax("pathless patch operation requires a JSON object value")
		}
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if err := applyUserAttrPatch(u, verb, k, obj[k]); err != nil {
				return err
			}
		}
		return nil
	}

	return applyUserAttrPatch(u, verb, path, op.Value)
}

func applyUserAttrPatch(u *UserRecord, verb, rawPath string, rawVal json.RawMessage) error {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return errInvalidPath("empty patch path")
	}

	// Check for bracketed valuePath (e.g. emails[type eq "work"].value, photos[type eq "photo"].value).
	base, filterAST, subAttr, isBracketed, err := parseBracketedAttrPath(trimmed)
	if err != nil {
		return err
	}
	if isBracketed {
		normBase := normalizeUserPath(base)
		normSub := strings.ToLower(strings.TrimSpace(subAttr))
		switch normBase {
		case "emails":
			matched, err := evalStaticValuePath(filterAST, map[string]any{
				"type":    "work",
				"primary": true,
				"value":   u.Email,
			})
			if err != nil {
				return err
			}
			if !matched {
				return nil
			}
			if normSub != "" && normSub != "value" {
				return nil
			}
			if verb == "remove" {
				return errInvalidValue("cannot remove primary user email")
			}
			emailVal, err := extractEmailFromRaw(rawVal)
			if err != nil {
				return err
			}
			email, err := normalizeEmail(emailVal)
			if err != nil {
				return err
			}
			u.Email = email
			return nil

		case "photos":
			curAvatar := ""
			if u.AvatarURL != nil {
				curAvatar = *u.AvatarURL
			}
			matched, err := evalStaticValuePath(filterAST, map[string]any{
				"type":    "photo",
				"primary": true,
				"value":   curAvatar,
			})
			if err != nil {
				return err
			}
			if !matched {
				return nil
			}
			if normSub != "" && normSub != "value" {
				return nil
			}
			if verb == "remove" {
				u.AvatarURL = nil
				return nil
			}
			photoVal, err := extractPhotoFromRaw(rawVal)
			if err != nil {
				return err
			}
			validated, err := validateAvatarURL(photoVal)
			if err != nil {
				return err
			}
			u.AvatarURL = validated
			return nil

		default:
			// Valid syntax for unmapped optional multi-valued SCIM attributes (e.g. addresses, phoneNumbers).
			return nil
		}
	}

	norm := normalizeUserPath(trimmed)
	switch norm {
	case "active":
		if verb == "remove" {
			return errInvalidValue("cannot remove required attribute active")
		}
		b, err := decodeFlexibleBool(rawVal)
		if err != nil {
			return err
		}
		u.Active = b
		return nil

	case "username":
		if verb == "remove" {
			return errInvalidValue("cannot remove required attribute userName")
		}
		s, err := decodeStringValue(rawVal)
		if err != nil {
			return err
		}
		email, err := normalizeEmail(s)
		if err != nil {
			return err
		}
		u.Email = email
		return nil

	case "externalid":
		if verb == "remove" || isJSONNull(rawVal) {
			u.ExternalID = nil
			return nil
		}
		s, err := decodeStringValue(rawVal)
		if err != nil {
			return err
		}
		u.ExternalID = trimOptStr(s)
		return nil

	case "displayname":
		if verb == "remove" || isJSONNull(rawVal) {
			u.DisplayName = nil
			return nil
		}
		s, err := decodeStringValue(rawVal)
		if err != nil {
			return err
		}
		u.DisplayName = trimOptStr(s)
		return nil

	case "name":
		if verb == "remove" || isJSONNull(rawVal) {
			u.GivenName = nil
			u.FamilyName = nil
			return nil
		}
		var nameObj map[string]json.RawMessage
		if err := json.Unmarshal(rawVal, &nameObj); err != nil {
			return errInvalidValue("name must be a JSON object")
		}
		keys := make([]string, 0, len(nameObj))
		for k := range nameObj {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if err := applyUserAttrPatch(u, verb, "name."+k, nameObj[k]); err != nil {
				return err
			}
		}
		return nil

	case "name.givenname":
		if verb == "remove" || isJSONNull(rawVal) {
			u.GivenName = nil
			return nil
		}
		s, err := decodeStringValue(rawVal)
		if err != nil {
			return err
		}
		u.GivenName = trimOptStr(s)
		return nil

	case "name.familyname":
		if verb == "remove" || isJSONNull(rawVal) {
			u.FamilyName = nil
			return nil
		}
		s, err := decodeStringValue(rawVal)
		if err != nil {
			return err
		}
		u.FamilyName = trimOptStr(s)
		return nil

	case "name.formatted":
		if verb == "remove" || isJSONNull(rawVal) {
			u.DisplayName = nil
			return nil
		}
		s, err := decodeStringValue(rawVal)
		if err != nil {
			return err
		}
		u.DisplayName = trimOptStr(s)
		return nil

	case "title":
		if verb == "remove" || isJSONNull(rawVal) {
			u.Title = nil
			return nil
		}
		s, err := decodeStringValue(rawVal)
		if err != nil {
			return err
		}
		u.Title = trimOptStr(s)
		return nil

	case "department", strings.ToLower(SchemaEnterpriseUser) + ":department":
		if verb == "remove" || isJSONNull(rawVal) {
			u.Department = nil
			return nil
		}
		s, err := decodeStringValue(rawVal)
		if err != nil {
			return err
		}
		u.Department = trimOptStr(s)
		return nil

	case strings.ToLower(SchemaEnterpriseUser):
		if verb == "remove" || isJSONNull(rawVal) {
			u.Department = nil
			return nil
		}
		var extObj map[string]json.RawMessage
		if err := json.Unmarshal(rawVal, &extObj); err != nil {
			return errInvalidValue("enterprise user extension must be a JSON object")
		}
		for k, v := range extObj {
			if strings.EqualFold(k, "department") {
				if err := applyUserAttrPatch(u, verb, SchemaEnterpriseUser+":department", v); err != nil {
					return err
				}
			}
		}
		return nil

	case "emails", "emails.value":
		if verb == "remove" {
			return errInvalidValue("cannot remove primary user email")
		}
		emailVal, err := extractEmailFromRaw(rawVal)
		if err != nil {
			return err
		}
		email, err := normalizeEmail(emailVal)
		if err != nil {
			return err
		}
		u.Email = email
		return nil

	case "photos", "photos.value":
		if verb == "remove" || isJSONNull(rawVal) {
			u.AvatarURL = nil
			return nil
		}
		photoVal, err := extractPhotoFromRaw(rawVal)
		if err != nil {
			return err
		}
		validated, err := validateAvatarURL(photoVal)
		if err != nil {
			return err
		}
		u.AvatarURL = validated
		return nil

	default:
		// Ignore valid unmapped optional SCIM User attributes (e.g. locale, phoneNumbers, schemas).
		return nil
	}
}

func normalizeUserPath(path string) string {
	low := strings.ToLower(strings.TrimSpace(path))
	low = strings.TrimPrefix(low, strings.ToLower(SchemaUser)+":")
	return low
}

func applyGroupPatchOpTx(ctx context.Context, tx pgx.Tx, orgID string, g *GroupRecord, op PatchOperation) error {
	verb := strings.ToLower(strings.TrimSpace(op.Op))
	if verb != "add" && verb != "replace" && verb != "remove" {
		return errInvalidSyntax(fmt.Sprintf("unsupported patch op %q", op.Op))
	}

	path := strings.TrimSpace(op.Path)
	if path == "" {
		if verb == "remove" {
			return errInvalidPath("remove operation requires a path")
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(op.Value, &obj); err != nil {
			return errInvalidSyntax("pathless patch operation requires a JSON object value")
		}
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if err := applyGroupAttrPatchTx(ctx, tx, orgID, g, verb, k, obj[k]); err != nil {
				return err
			}
		}
		return nil
	}

	return applyGroupAttrPatchTx(ctx, tx, orgID, g, verb, path, op.Value)
}

func applyGroupAttrPatchTx(ctx context.Context, tx pgx.Tx, orgID string, g *GroupRecord, verb, rawPath string, rawVal json.RawMessage) error {
	// Check members[value eq "<uuid>"] path filter first.
	memberID, isMemberFilter, err := ParseMemberPathFilter(rawPath)
	if err != nil {
		return err
	}
	if isMemberFilter {
		if !crypto.IsUUID(memberID) {
			return errInvalidValue(fmt.Sprintf("invalid member id %q", memberID))
		}
		switch verb {
		case "remove":
			_, err := tx.Exec(ctx, `
				DELETE FROM team_members tm
				USING users u
				WHERE tm.team_id = $1
				  AND tm.user_id = u.id
				  AND u.org_id = $2
				  AND tm.user_id = $3
			`, g.ID, orgID, memberID)
			return err
		case "add":
			validIDs, err := validateOrgMembersTx(ctx, tx, orgID, []string{memberID})
			if err != nil {
				return err
			}
			for _, uid := range validIDs {
				if _, err := tx.Exec(ctx, `
					INSERT INTO team_members (team_id, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING
				`, g.ID, uid); err != nil {
					return err
				}
			}
			return nil
		case "replace":
			newIDs, err := extractMemberIDsFromRaw(rawVal)
			if err != nil {
				return err
			}
			validIDs, err := validateOrgMembersTx(ctx, tx, orgID, newIDs)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				DELETE FROM team_members WHERE team_id = $1 AND user_id = $2
			`, g.ID, memberID); err != nil {
				return err
			}
			for _, uid := range validIDs {
				if _, err := tx.Exec(ctx, `
					INSERT INTO team_members (team_id, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING
				`, g.ID, uid); err != nil {
					return err
				}
			}
			return nil
		}
	}

	norm := strings.ToLower(strings.TrimSpace(rawPath))
	norm = strings.TrimPrefix(norm, strings.ToLower(SchemaGroup)+":")

	switch norm {
	case "displayname":
		if verb == "remove" {
			return errInvalidValue("cannot remove required attribute displayName")
		}
		s, err := decodeStringValue(rawVal)
		if err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return errInvalidValue("displayName must not be empty")
		}
		g.DisplayName = s
		return nil

	case "externalid":
		if verb == "remove" || isJSONNull(rawVal) {
			g.ExternalID = nil
			return nil
		}
		s, err := decodeStringValue(rawVal)
		if err != nil {
			return err
		}
		g.ExternalID = trimOptStr(s)
		return nil

	case "members":
		switch verb {
		case "add":
			ids, err := extractMemberIDsFromRaw(rawVal)
			if err != nil {
				return err
			}
			validIDs, err := validateOrgMembersTx(ctx, tx, orgID, ids)
			if err != nil {
				return err
			}
			for _, uid := range validIDs {
				if _, err := tx.Exec(ctx, `
					INSERT INTO team_members (team_id, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING
				`, g.ID, uid); err != nil {
					return err
				}
			}
			return nil

		case "replace":
			ids, err := extractMemberIDsFromRaw(rawVal)
			if err != nil {
				return err
			}
			validIDs, err := validateOrgMembersTx(ctx, tx, orgID, ids)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM team_members WHERE team_id = $1`, g.ID); err != nil {
				return err
			}
			for _, uid := range validIDs {
				if _, err := tx.Exec(ctx, `
					INSERT INTO team_members (team_id, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING
				`, g.ID, uid); err != nil {
					return err
				}
			}
			return nil

		case "remove":
			if isJSONNull(rawVal) {
				_, err := tx.Exec(ctx, `DELETE FROM team_members WHERE team_id = $1`, g.ID)
				return err
			}
			ids, err := extractMemberIDsFromRaw(rawVal)
			if err != nil {
				return err
			}
			if len(ids) == 0 {
				return nil
			}
			for _, uid := range ids {
				if !crypto.IsUUID(uid) {
					return errInvalidValue(fmt.Sprintf("invalid member id %q", uid))
				}
			}
			_, err = tx.Exec(ctx, `
				DELETE FROM team_members tm
				USING users u
				WHERE tm.team_id = $1
				  AND tm.user_id = u.id
				  AND u.org_id = $2
				  AND tm.user_id = ANY($3::uuid[])
			`, g.ID, orgID, ids)
			return err
		}
		return nil

	case "schemas", "id":
		return nil

	default:
		return errInvalidPath(fmt.Sprintf("unsupported group patch path %q", rawPath))
	}
}

// ---------------------------------------------------------------------------
// Scanning, Validation, and Decoding Helpers
// ---------------------------------------------------------------------------

type rowScanner interface {
	Scan(dest ...any) error
}

func scanUserRecord(r rowScanner) (UserRecord, error) {
	var u UserRecord
	err := r.Scan(
		&u.ID, &u.OrgID, &u.Email, &u.ExternalID, &u.DisplayName,
		&u.GivenName, &u.FamilyName, &u.Title, &u.Department, &u.AvatarURL,
		&u.Role, &u.IdentityType, &u.Active, &u.SCIMManaged, &u.AuthGeneration,
		&u.CreatedAt, &u.UpdatedAt,
	)
	if err != nil {
		return UserRecord{}, err
	}
	u.Groups = []GroupSummary{}
	return u, nil
}

func scanGroupRecord(r rowScanner) (GroupRecord, error) {
	var g GroupRecord
	err := r.Scan(
		&g.ID, &g.OrgID, &g.DisplayName, &g.ExternalID, &g.SCIMManaged,
		&g.CreatedAt, &g.UpdatedAt,
	)
	if err != nil {
		return GroupRecord{}, err
	}
	g.Members = []GroupMemberRecord{}
	return g, nil
}

func loadGroupsForUsers(ctx context.Context, q db.Querier, orgID string, users []UserRecord, userIDs []string) error {
	if len(userIDs) == 0 {
		return nil
	}
	rows, err := q.Query(ctx, `
		SELECT tm.user_id::text, t.id::text, t.name
		FROM team_members tm
		JOIN teams t ON t.id = tm.team_id
		WHERE t.org_id = $1 AND tm.user_id = ANY($2::uuid[])
		ORDER BY t.name ASC, t.id ASC
	`, orgID, userIDs)
	if err != nil {
		return err
	}
	defer rows.Close()

	byUser := make(map[string][]GroupSummary, len(userIDs))
	for rows.Next() {
		var uid, tid, tname string
		if err := rows.Scan(&uid, &tid, &tname); err != nil {
			return err
		}
		byUser[uid] = append(byUser[uid], GroupSummary{ID: tid, Name: tname})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range users {
		if gs, ok := byUser[users[i].ID]; ok {
			users[i].Groups = gs
		} else {
			users[i].Groups = []GroupSummary{}
		}
	}
	return nil
}

func loadMembersForGroups(ctx context.Context, q db.Querier, orgID string, groups []GroupRecord, groupIDs []string) error {
	if len(groupIDs) == 0 {
		return nil
	}
	rows, err := q.Query(ctx, `
		SELECT tm.team_id::text, u.id::text, COALESCE(NULLIF(u.display_name, ''), u.email)
		FROM team_members tm
		JOIN users u ON u.id = tm.user_id
		WHERE tm.team_id = ANY($1::uuid[]) AND u.org_id = $2
		ORDER BY u.email ASC, u.id ASC
	`, groupIDs, orgID)
	if err != nil {
		return err
	}
	defer rows.Close()

	byGroup := make(map[string][]GroupMemberRecord, len(groupIDs))
	for rows.Next() {
		var gid, uid, display string
		if err := rows.Scan(&gid, &uid, &display); err != nil {
			return err
		}
		byGroup[gid] = append(byGroup[gid], GroupMemberRecord{UserID: uid, Display: display})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range groups {
		if ms, ok := byGroup[groups[i].ID]; ok {
			groups[i].Members = ms
		} else {
			groups[i].Members = []GroupMemberRecord{}
		}
	}
	return nil
}

func validateOrgMembersTx(ctx context.Context, tx pgx.Tx, orgID string, rawIDs []string) ([]string, error) {
	if len(rawIDs) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]struct{}, len(rawIDs))
	dedup := make([]string, 0, len(rawIDs))
	for _, raw := range rawIDs {
		id := strings.TrimSpace(raw)
		if !crypto.IsUUID(id) {
			return nil, errInvalidValue(fmt.Sprintf("invalid member UUID %q", raw))
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		dedup = append(dedup, id)
	}

	var matched int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*)::int FROM users WHERE org_id = $1 AND id = ANY($2::uuid[])
	`, orgID, dedup).Scan(&matched); err != nil {
		return nil, err
	}
	if matched != len(dedup) {
		return nil, errInvalidValue("one or more member IDs do not exist in this organization")
	}
	return dedup, nil
}

func normalizeEmail(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "", errInvalidValue("userName/email is required")
	}
	if strings.ContainsAny(s, " \t\r\n") {
		return "", errInvalidValue("userName/email must not contain whitespace")
	}
	return s, nil
}

func validateAvatarURL(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	s := strings.TrimSpace(*raw)
	if s == "" {
		return nil, nil
	}
	parsed, err := url.Parse(s)
	if err != nil {
		return nil, errInvalidValue("invalid photo URL")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "https" && scheme != "http") || parsed.Host == "" {
		return nil, errInvalidValue("photo URL must use http:// or https://")
	}
	return &s, nil
}

func trimOptPtr(p *string) *string {
	if p == nil {
		return nil
	}
	return trimOptStr(*p)
}

func trimOptStr(s string) *string {
	t := strings.TrimSpace(s)
	if t == "" {
		return nil
	}
	return &t
}

func mapUniqueViolation(err error, resource string) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return errConflict(fmt.Sprintf("%s violates uniqueness constraint (%s)", resource, pgErr.ConstraintName))
	}
	return err
}

func isJSONNull(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed == "" || trimmed == "null"
}

func decodeStringValue(raw json.RawMessage) (string, error) {
	if isJSONNull(raw) {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", errInvalidValue("expected string value")
	}
	return s, nil
}

func decodeFlexibleBool(raw json.RawMessage) (bool, error) {
	var b bool
	if err := json.Unmarshal(raw, &b); err == nil {
		return b, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "true":
			return true, nil
		case "false":
			return false, nil
		}
	}
	return false, errInvalidValue("expected boolean value for active")
}

func extractEmailFromRaw(raw json.RawMessage) (string, error) {
	if isJSONNull(raw) {
		return "", errInvalidValue("email value is required")
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}
	var single MultiValuedAttr
	if err := json.Unmarshal(raw, &single); err == nil && strings.TrimSpace(single.Value) != "" {
		return single.Value, nil
	}
	var list []MultiValuedAttr
	if err := json.Unmarshal(raw, &list); err == nil {
		if picked := pickPrimaryMultiVal(list, "work"); picked != "" {
			return picked, nil
		}
		return "", errInvalidValue("emails must include at least one non-empty value")
	}
	return "", errInvalidValue("invalid emails patch value")
}

func extractPhotoFromRaw(raw json.RawMessage) (*string, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return trimOptStr(s), nil
	}
	var single MultiValuedAttr
	if err := json.Unmarshal(raw, &single); err == nil {
		return trimOptStr(single.Value), nil
	}
	var list []MultiValuedAttr
	if err := json.Unmarshal(raw, &list); err == nil {
		if picked := pickPrimaryMultiVal(list, "photo"); picked != "" {
			return &picked, nil
		}
		return nil, nil
	}
	return nil, errInvalidValue("invalid photos patch value")
}

func pickPrimaryMultiVal(items []MultiValuedAttr, preferredType string) string {
	for _, it := range items {
		if it.Primary && strings.TrimSpace(it.Value) != "" {
			return strings.TrimSpace(it.Value)
		}
	}
	for _, it := range items {
		if strings.EqualFold(it.Type, preferredType) && strings.TrimSpace(it.Value) != "" {
			return strings.TrimSpace(it.Value)
		}
	}
	for _, it := range items {
		if strings.TrimSpace(it.Value) != "" {
			return strings.TrimSpace(it.Value)
		}
	}
	return ""
}

func extractMemberIDsFromRaw(raw json.RawMessage) ([]string, error) {
	if isJSONNull(raw) {
		return []string{}, nil
	}
	var list []GroupMember
	if err := json.Unmarshal(raw, &list); err == nil {
		out := make([]string, 0, len(list))
		for _, m := range list {
			v := strings.TrimSpace(m.Value)
			if v == "" {
				return nil, errInvalidValue("member entry missing value")
			}
			out = append(out, v)
		}
		return out, nil
	}
	var single GroupMember
	if err := json.Unmarshal(raw, &single); err == nil && strings.TrimSpace(single.Value) != "" {
		return []string{strings.TrimSpace(single.Value)}, nil
	}
	var strList []string
	if err := json.Unmarshal(raw, &strList); err == nil {
		out := make([]string, 0, len(strList))
		for _, s := range strList {
			v := strings.TrimSpace(s)
			if v == "" {
				return nil, errInvalidValue("member entry missing value")
			}
			out = append(out, v)
		}
		return out, nil
	}
	var singleStr string
	if err := json.Unmarshal(raw, &singleStr); err == nil && strings.TrimSpace(singleStr) != "" {
		return []string{strings.TrimSpace(singleStr)}, nil
	}
	return nil, errInvalidValue("invalid members value")
}
