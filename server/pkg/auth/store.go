package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

const (
	sessionTTL        = 30 * 24 * time.Hour
	sessionSlideAfter = 24 * time.Hour

	userSelectCols = `id::text, org_id::text, email, role, identity_type, display_name, avatar_url,
		onboarded_at, auth_generation, oidc_issuer, oidc_subject, COALESCE(oidc_roles, '{}'),
		active, external_id, given_name, family_name, title, department, scim_managed`

	userSelectColsU = `u.id::text, u.org_id::text, u.email, u.role, u.identity_type, u.display_name, u.avatar_url,
		u.onboarded_at, u.auth_generation, u.oidc_issuer, u.oidc_subject, COALESCE(u.oidc_roles, '{}'),
		u.active, u.external_id, u.given_name, u.family_name, u.title, u.department, u.scim_managed`
)

// Store implements PostgreSQL persistence for identity, sessions, OIDC links,
// synced Keycloak teams, pairing tokens, and API keys.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore creates an auth Store backed by pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// Pool returns the underlying connection pool.
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// EnsureDefaultOrg guarantees the single default organization exists without any
// local bootstrap endpoint. Safe under concurrent startups.
func (s *Store) EnsureDefaultOrg(ctx context.Context, orgName string) (string, error) {
	if orgName == "" {
		orgName = "Guild"
	}
	var orgID string
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('guild:default-org'))"); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, "SELECT id::text FROM orgs ORDER BY created_at ASC LIMIT 1").Scan(&orgID)
		if err == nil {
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		orgID = crypto.UUIDv7()
		_, err = tx.Exec(ctx, "INSERT INTO orgs (id, name) VALUES ($1, $2)", orgID, orgName)
		return err
	})
	if err != nil {
		return "", fmt.Errorf("ensure default org: %w", err)
	}
	return orgID, nil
}

// FirstOrgID returns the installation's org ID, or "" if none exists.
func (s *Store) FirstOrgID(ctx context.Context) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx, "SELECT id::text FROM orgs ORDER BY created_at ASC LIMIT 1").Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// OIDCLoginSyncInput holds all validated IdP attributes for an OIDC login transaction.
type OIDCLoginSyncInput struct {
	OrgID                 string
	Issuer                string
	Subject               string
	ExternalID            *string
	Email                 string
	EmailUnverified       bool
	DisplayName           *string
	AvatarURL             *string
	GivenName             *string
	FamilyName            *string
	Title                 *string
	Department            *string
	Role                  string
	OIDCRoles             []string
	Groups                []string
	HasGroups             bool
	TokenEndpoint         string
	EncryptedRefreshToken string
	ProviderKey           string
	EncryptedIDToken      string
	IDTokenExpiresAt      time.Time
}

// FederatedLoginSyncInput holds validated upstream IdP attributes for an OIDC or SAML login.
type FederatedLoginSyncInput struct {
	OrgID                     string
	IdentityType              string // "oidc" or "saml"
	Issuer                    string
	Subject                   string
	ExternalID                *string
	Email                     string
	EmailUnverified           bool
	AllowLegacyManagedUpgrade bool // true only for env-configured OIDC migrating unlinked 0.7.15 password accounts
	DisplayName               *string
	AvatarURL             *string
	GivenName             *string
	FamilyName            *string
	Title                 *string
	Department            *string
	Role                  string
	OIDCRoles             []string
	Groups                []string
	HasGroups             bool
	TokenEndpoint         string
	EncryptedRefreshToken string
	ProviderKey           string
	EncryptedIDToken      string
	IDTokenExpiresAt      time.Time
}

func (in OIDCLoginSyncInput) toFederated() FederatedLoginSyncInput {
	return FederatedLoginSyncInput{
		OrgID:                 in.OrgID,
		IdentityType:          ProtocolOIDC,
		Issuer:                in.Issuer,
		Subject:               in.Subject,
		ExternalID:            in.ExternalID,
		Email:                 in.Email,
		EmailUnverified:       in.EmailUnverified,
		DisplayName:           in.DisplayName,
		AvatarURL:             in.AvatarURL,
		GivenName:             in.GivenName,
		FamilyName:            in.FamilyName,
		Title:                 in.Title,
		Department:            in.Department,
		Role:                  in.Role,
		OIDCRoles:             in.OIDCRoles,
		Groups:                in.Groups,
		HasGroups:             in.HasGroups,
		TokenEndpoint:         in.TokenEndpoint,
		EncryptedRefreshToken: in.EncryptedRefreshToken,
		ProviderKey:           in.ProviderKey,
		EncryptedIDToken:      in.EncryptedIDToken,
		IDTokenExpiresAt:      in.IDTokenExpiresAt,
	}
}

func trimOptString(p *string) *string {
	if p == nil {
		return nil
	}
	v := strings.TrimSpace(*p)
	if v == "" {
		return nil
	}
	return &v
}

// ResolveAndSyncOIDCLogin atomically upserts/links an OIDC user, reconciles groups,
// persists oidc_identities (when refresh token present), and issues a Guild session.
func (s *Store) ResolveAndSyncOIDCLogin(ctx context.Context, in OIDCLoginSyncInput) (*User, string, error) {
	return s.ResolveAndSyncFederatedLogin(ctx, in.toFederated())
}

// UpsertOIDCUser atomically upserts or links an OIDC user (including SCIM pre-provisioned linking)
// and reconciles IdP group memberships without creating a session.
func (s *Store) UpsertOIDCUser(ctx context.Context, in OIDCLoginSyncInput) (*User, error) {
	return s.UpsertFederatedUser(ctx, in.toFederated())
}

// UpsertFederatedUser atomically upserts or links an OIDC or SAML user, respecting SCIM
// pre-provisioning and activation state, and optionally reconciles IdP group memberships.
func (s *Store) UpsertFederatedUser(ctx context.Context, in FederatedLoginSyncInput) (*User, error) {
	var user *User
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		u, err := upsertFederatedUserTx(ctx, tx, in)
		if err != nil {
			return err
		}
		if in.HasGroups {
			if err := syncUserGroupsTx(ctx, tx, in.OrgID, u.ID, in.Groups); err != nil {
				return err
			}
		}
		user = u
		return nil
	})
	if err != nil {
		return nil, err
	}
	return user, nil
}

// ResolveAndSyncFederatedLogin atomically:
//  1. Resolves or links the user by (org_id, oidc_issuer, oidc_subject), then (org_id, external_id),
//     then lower(email) for pre-provisioned SCIM / unlinked accounts, or creates a new user.
//  2. Enforces active == true (returning 403 account_deactivated when deactivated).
//  3. Reconciles IdP groups into non-SCIM-managed teams.
//  4. Persists oidc_identities for OIDC logins with refresh tokens.
//  5. Issues a new Guild session token stamped with the user's auth_generation.
func (s *Store) ResolveAndSyncFederatedLogin(ctx context.Context, in FederatedLoginSyncInput) (*User, string, error) {
	sessionToken, err := crypto.RandomToken()
	if err != nil {
		return nil, "", fmt.Errorf("generate session token: %w", err)
	}

	var user *User
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		u, err := upsertFederatedUserTx(ctx, tx, in)
		if err != nil {
			return err
		}

		if in.HasGroups {
			if err := syncUserGroupsTx(ctx, tx, in.OrgID, u.ID, in.Groups); err != nil {
				return err
			}
		}

		idType := strings.TrimSpace(in.IdentityType)
		if idType == "" {
			idType = ProtocolOIDC
		}
		if idType == ProtocolOIDC && in.EncryptedRefreshToken != "" {
			if _, err := tx.Exec(ctx,
				`INSERT INTO oidc_identities (
				   user_id, token_endpoint, encrypted_refresh_token, provider_key,
				   encrypted_id_token, id_token_expires_at, checked_at
				 ) VALUES ($1, $2, $3, $4, $5, $6, now())
				 ON CONFLICT (user_id) DO UPDATE
				 SET token_endpoint = EXCLUDED.token_endpoint,
				     encrypted_refresh_token = EXCLUDED.encrypted_refresh_token,
				     provider_key = EXCLUDED.provider_key,
				     encrypted_id_token = EXCLUDED.encrypted_id_token,
				     id_token_expires_at = EXCLUDED.id_token_expires_at,
				     checked_at = now()`,
				u.ID, in.TokenEndpoint, in.EncryptedRefreshToken, in.ProviderKey, in.EncryptedIDToken, in.IDTokenExpiresAt,
			); err != nil {
				return fmt.Errorf("persist oidc_identities: %w", err)
			}
		} else {
			// Reconcile away any stale refresh credentials from a previously used
			// OIDC client/provider when the current sign-in did not issue a refresh token.
			if _, err := tx.Exec(ctx, `DELETE FROM oidc_identities WHERE user_id = $1`, u.ID); err != nil {
				return fmt.Errorf("clear stale oidc_identities: %w", err)
			}
		}

		if _, err := tx.Exec(ctx,
			`INSERT INTO sessions (token_hash, user_id, expires_at, auth_generation)
			 VALUES ($1, $2, $3, $4)`,
			crypto.SHA256HexString(sessionToken), u.ID, time.Now().UTC().Add(sessionTTL), u.AuthGeneration,
		); err != nil {
			return fmt.Errorf("create session: %w", err)
		}

		user = u
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return user, sessionToken, nil
}

func upsertFederatedUserTx(ctx context.Context, tx pgx.Tx, in FederatedLoginSyncInput) (*User, error) {
	idType := strings.TrimSpace(in.IdentityType)
	if idType == "" {
		idType = ProtocolOIDC
	}
	if idType != ProtocolOIDC && idType != ProtocolSAML {
		return nil, errBadRequest("unsupported federated identity type")
	}
	if _, err := tx.Exec(ctx, "SELECT id FROM orgs WHERE id = $1 FOR NO KEY UPDATE", in.OrgID); err != nil {
		return nil, err
	}

	oidcRoles := in.OIDCRoles
	if oidcRoles == nil {
		oidcRoles = []string{}
	}
	issuer := normalizeIssuer(in.Issuer)
	extID := trimOptString(in.ExternalID)
	displayName := trimOptString(in.DisplayName)
	var avatarURL *string
	if in.AvatarURL != nil {
		if clean := sanitizeAvatarURL(*in.AvatarURL); clean != "" {
			avatarURL = &clean
		}
	}
	givenName := trimOptString(in.GivenName)
	familyName := trimOptString(in.FamilyName)
	title := trimOptString(in.Title)
	department := trimOptString(in.Department)

	// 1. Lookup by (org_id, oidc_issuer, oidc_subject) using trailing-slash-normalized issuer.
	u, err := scanUser(tx.QueryRow(ctx,
		`SELECT `+userSelectCols+`
		 FROM users
		 WHERE org_id = $1 AND RTRIM(oidc_issuer, '/') = $2 AND oidc_subject = $3
		 FOR UPDATE`,
		in.OrgID, issuer, in.Subject,
	))
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if u != nil {
		if !u.Active {
			return nil, errAccountDeactivated()
		}
		u, err = scanUser(tx.QueryRow(ctx,
			`UPDATE users
			 SET email = $2,
			     role = $3,
			     identity_type = $4,
			     oidc_issuer = $5,
			     display_name = COALESCE($6, display_name),
			     avatar_url = COALESCE($7, avatar_url),
			     oidc_roles = $8,
			     external_id = COALESCE($9, external_id),
			     given_name = COALESCE($10, given_name),
			     family_name = COALESCE($11, family_name),
			     title = COALESCE($12, title),
			     department = COALESCE($13, department),
			     updated_at = now()
			 WHERE id = $1
			 RETURNING `+userSelectCols,
			u.ID, in.Email, in.Role, idType, issuer, displayName, avatarURL, oidcRoles,
			extID, givenName, familyName, title, department,
		))
		if err != nil {
			return nil, mapUniqueUserError(err)
		}
		if err := notifyMemberProfile(ctx, tx, u.OrgID, u.ID); err != nil {
			return nil, err
		}
		return u, nil
	}

	// 2. Lookup by (org_id, external_id) when provided — ONLY link onto an unlinked SCIM account.
	if extID != nil {
		u, err = scanUser(tx.QueryRow(ctx,
			`SELECT `+userSelectCols+`
			 FROM users
			 WHERE org_id = $1 AND external_id = $2
			 FOR UPDATE`,
			in.OrgID, *extID,
		))
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if u != nil {
			if u.IdentityType != "scim" || u.OIDCSubject != nil {
				return nil, errConflict("external_id_taken", "this external_id belongs to a different account")
			}
			if !u.Active {
				return nil, errAccountDeactivated()
			}
			u, err = scanUser(tx.QueryRow(ctx,
				`UPDATE users
				 SET email = $2,
				     identity_type = $3,
				     oidc_issuer = $4,
				     oidc_subject = $5,
				     role = $6,
				     display_name = COALESCE($7, display_name),
				     avatar_url = COALESCE($8, avatar_url),
				     oidc_roles = $9,
				     given_name = COALESCE($10, given_name),
				     family_name = COALESCE($11, family_name),
				     title = COALESCE($12, title),
				     department = COALESCE($13, department),
				     updated_at = now()
				 WHERE id = $1
				 RETURNING `+userSelectCols,
				u.ID, in.Email, idType, issuer, in.Subject, in.Role,
				displayName, avatarURL, oidcRoles, givenName, familyName, title, department,
			))
			if err != nil {
				return nil, mapUniqueUserError(err)
			}
			if err := notifyMemberProfile(ctx, tx, u.OrgID, u.ID); err != nil {
				return nil, err
			}
			return u, nil
		}
	}

	// 3. Lookup by lower(email) in org_id — ONLY auto-link onto an unlinked SCIM account
	// (or a legacy 0.7.15 OIDC account with no issuer/subject yet) with verified email.
	u, err = scanUser(tx.QueryRow(ctx,
		`SELECT `+userSelectCols+`
		 FROM users
		 WHERE org_id = $1 AND LOWER(email) = LOWER($2)
		 FOR UPDATE`,
		in.OrgID, in.Email,
	))
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if u != nil {
		canAutoLink := u.OIDCSubject == nil && (u.IdentityType == "scim" ||
			(idType == ProtocolOIDC && u.OIDCIssuer == nil &&
				(u.IdentityType == ProtocolOIDC ||
					(in.AllowLegacyManagedUpgrade && u.IdentityType == "managed" && u.ExternalID == nil))))
		if !canAutoLink {
			return nil, errConflict("email_taken", "this email belongs to a different account")
		}
		if in.EmailUnverified {
			return nil, errUnauthorized("identity provider did not verify the email claim")
		}
		if !u.Active {
			return nil, errAccountDeactivated()
		}
		u, err = scanUser(tx.QueryRow(ctx,
			`UPDATE users
			 SET identity_type = $2,
			     oidc_issuer = $3,
			     oidc_subject = $4,
			     role = $5,
			     display_name = COALESCE($6, display_name),
			     avatar_url = COALESCE($7, avatar_url),
			     oidc_roles = $8,
			     external_id = COALESCE($9, external_id),
			     given_name = COALESCE($10, given_name),
			     family_name = COALESCE($11, family_name),
			     title = COALESCE($12, title),
			     department = COALESCE($13, department),
			     updated_at = now()
			 WHERE id = $1
			 RETURNING `+userSelectCols,
			u.ID, idType, issuer, in.Subject, in.Role,
			displayName, avatarURL, oidcRoles, extID, givenName, familyName, title, department,
		))
		if err != nil {
			return nil, mapUniqueUserError(err)
		}
		if err := notifyMemberProfile(ctx, tx, u.OrgID, u.ID); err != nil {
			return nil, err
		}
		return u, nil
	}

	// 4. Insert new federated user.
	placeholderHash, err := crypto.RandomToken()
	if err != nil {
		return nil, fmt.Errorf("generate placeholder hash: %w", err)
	}
	newID := crypto.UUIDv7()
	u, err = scanUser(tx.QueryRow(ctx,
		`INSERT INTO users
		   (id, org_id, email, password_hash, role, identity_type, display_name, avatar_url,
		    oidc_issuer, oidc_subject, oidc_roles, external_id, given_name, family_name, title, department)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
		 RETURNING `+userSelectCols,
		newID, in.OrgID, in.Email, idType+"-locked:"+placeholderHash, in.Role, idType,
		displayName, avatarURL, issuer, in.Subject, oidcRoles,
		extID, givenName, familyName, title, department,
	))
	if err != nil {
		return nil, mapUniqueUserError(err)
	}
	return u, nil
}

// SyncRoleAndGroups updates the user's role, persisted OIDC roles, and reconciles team memberships atomically.
func (s *Store) SyncRoleAndGroups(ctx context.Context, orgID, userID, role string, groups []string, hasGroups bool, oidcRoles []string) error {
	if oidcRoles == nil {
		oidcRoles = []string{}
	}
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "UPDATE users SET role = $2, oidc_roles = $4 WHERE id = $1 AND org_id = $3", userID, role, orgID, oidcRoles); err != nil {
			return err
		}
		if err := notifyMemberProfile(ctx, tx, orgID, userID); err != nil {
			return err
		}
		if hasGroups {
			if err := syncUserGroupsTx(ctx, tx, orgID, userID, groups); err != nil {
				return err
			}
		}
		return nil
	})
}

func syncUserGroupsTx(ctx context.Context, tx pgx.Tx, orgID, userID string, groups []string) error {
	teamIDs := make([]string, 0, len(groups))
	for _, name := range groups {
		var teamID string
		var scimManaged bool
		err := tx.QueryRow(ctx,
			`INSERT INTO teams (id, org_id, name, scim_managed) VALUES ($1, $2, $3, false)
			 ON CONFLICT (org_id, name) DO UPDATE SET updated_at = teams.updated_at
			 RETURNING id::text, scim_managed`,
			crypto.UUIDv7(), orgID, name,
		).Scan(&teamID, &scimManaged)
		if err != nil {
			return fmt.Errorf("upsert team %q: %w", name, err)
		}
		if scimManaged {
			// SCIM is strictly authoritative for both additions and removals on scim_managed teams.
			continue
		}
		teamIDs = append(teamIDs, teamID)
	}

	if len(teamIDs) == 0 {
		tag, err := tx.Exec(ctx,
			`DELETE FROM team_members tm
			 USING teams t
			 WHERE tm.team_id = t.id AND t.org_id = $1 AND tm.user_id = $2
			   AND t.scim_managed = false`,
			orgID, userID,
		)
		if err != nil {
			return fmt.Errorf("clear team_members: %w", err)
		}
		if tag.RowsAffected() > 0 {
			return notifyTeamMembers(ctx, tx, orgID)
		}
		return nil
	}

	changed := false
	tag, err := tx.Exec(ctx,
		`DELETE FROM team_members tm
		 USING teams t
		 WHERE tm.team_id = t.id AND t.org_id = $1 AND tm.user_id = $2
		   AND t.scim_managed = false
		   AND NOT (tm.team_id = ANY($3::uuid[]))`,
		orgID, userID, teamIDs,
	)
	if err != nil {
		return fmt.Errorf("prune team_members: %w", err)
	}
	if tag.RowsAffected() > 0 {
		changed = true
	}

	for _, tid := range teamIDs {
		insTag, err := tx.Exec(ctx,
			`INSERT INTO team_members (team_id, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
			tid, userID,
		)
		if err != nil {
			return fmt.Errorf("add team member: %w", err)
		}
		if insTag.RowsAffected() > 0 {
			changed = true
		}
	}
	if changed {
		return notifyTeamMembers(ctx, tx, orgID)
	}
	return nil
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
	return db.Notify(ctx, exec, "guild_workspace", string(payload))
}

func notifyTeamMembers(ctx context.Context, exec db.Querier, orgID string) error {
	if exec == nil || strings.TrimSpace(orgID) == "" {
		return nil
	}
	payload, err := json.Marshal(map[string]string{"org_id": orgID})
	if err != nil {
		return err
	}
	for _, channel := range []string{"guild_agents", "guild_apps", "guild_spaces", "guild_execution_profiles", "guild_member_connections"} {
		if err := db.Notify(ctx, exec, channel, string(payload)); err != nil {
			return err
		}
	}
	raw, _ := json.Marshal(map[string]string{"org_id": orgID, "resource": "swarms"})
	return db.Notify(ctx, exec, "guild_workspace_sync", string(raw))
}

// GetUser fetches a user by ID.
func (s *Store) GetUser(ctx context.Context, userID string) (*User, error) {
	u, err := scanUser(s.pool.QueryRow(ctx,
		`SELECT `+userSelectCols+` FROM users WHERE id = $1`, userID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such user")
	}
	return u, err
}

// GetUserByID is an alias for GetUser.
func (s *Store) GetUserByID(ctx context.Context, userID string) (*User, error) {
	return s.GetUser(ctx, userID)
}

// FindByOIDCSubject fetches a user bound to (orgID, issuer, subject), or nil if absent.
func (s *Store) FindByOIDCSubject(ctx context.Context, orgID, issuer, subject string) (*User, error) {
	u, err := scanUser(s.pool.QueryRow(ctx,
		`SELECT `+userSelectCols+`
		 FROM users WHERE org_id = $1 AND RTRIM(oidc_issuer, '/') = $2 AND oidc_subject = $3`,
		orgID, normalizeIssuer(issuer), subject,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return u, err
}

// FindByOIDCSubjectGlobal fetches a user strictly by bound (issuer, subject) across orgs, or nil if absent.
func (s *Store) FindByOIDCSubjectGlobal(ctx context.Context, issuer, subject string) (*User, error) {
	u, err := scanUser(s.pool.QueryRow(ctx,
		`SELECT `+userSelectCols+`
		 FROM users WHERE RTRIM(oidc_issuer, '/') = $1 AND oidc_subject = $2 LIMIT 1`,
		normalizeIssuer(issuer), subject,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return u, err
}

// EnsureWorkloadUser resolves or idempotently provisions a bound workload user row
// for a verified OIDC client_credentials token (issuer, subject) inside orgID.
func (s *Store) EnsureWorkloadUser(ctx context.Context, orgID, issuer, subject, displayName string) (*User, error) {
	issuer = normalizeIssuer(issuer)
	if existing, err := s.FindByOIDCSubjectGlobal(ctx, issuer, subject); err != nil {
		return nil, err
	} else if existing != nil {
		if !existing.Active {
			return nil, errAccountDeactivated()
		}
		return existing, nil
	}
	if !crypto.IsUUID(orgID) {
		if err := s.pool.QueryRow(ctx, `SELECT id::text FROM orgs ORDER BY created_at ASC LIMIT 1`).Scan(&orgID); err != nil {
			return nil, fmt.Errorf("resolve default org for workload: %w", err)
		}
	}
	id := crypto.UUIDv7()
	email := fmt.Sprintf("workload-%s@workload.invalid", id)
	label := strings.TrimSpace(displayName)
	if label == "" {
		label = "Workload"
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO users (id, org_id, email, password_hash, role, identity_type, display_name, oidc_issuer, oidc_subject, oidc_roles)
		VALUES ($1::uuid, $2::uuid, $3, '', 'member', 'oidc', $4, $5, $6, '{}')
		ON CONFLICT DO NOTHING
	`, id, orgID, email, label, issuer, subject)
	if err != nil {
		return nil, err
	}
	u, err := s.FindByOIDCSubjectGlobal(ctx, issuer, subject)
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, errUnauthorized("failed to resolve workload identity")
	}
	return u, nil
}

// ValidateSession validates a bearer token by sha256 hash, revocation, expiration,
// active account state, and matching auth_generation. Slides the TTL forward when more than 24h has elapsed.
func (s *Store) ValidateSession(ctx context.Context, token string) (*User, error) {
	hash := crypto.SHA256HexString(token)
	var u User
	var sessGen int64
	var expiresAt time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT `+userSelectColsU+`, s.auth_generation, s.expires_at
		 FROM sessions s
		 JOIN users u ON u.id = s.user_id
		 WHERE s.token_hash = $1 AND s.revoked_at IS NULL AND s.expires_at > now()
		   AND s.auth_generation = u.auth_generation`,
		hash,
	).Scan(
		&u.ID, &u.OrgID, &u.Email, &u.Role, &u.IdentityType, &u.DisplayName, &u.AvatarURL,
		&u.OnboardedAt, &u.AuthGeneration, &u.OIDCIssuer, &u.OIDCSubject, &u.OIDCRoles,
		&u.Active, &u.ExternalID, &u.GivenName, &u.FamilyName, &u.Title, &u.Department, &u.SCIMManaged,
		&sessGen, &expiresAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errUnauthorized("invalid or expired session")
	}
	if err != nil {
		return nil, err
	}
	if !u.Active {
		return nil, errAccountDeactivated()
	}
	if u.OIDCRoles == nil {
		u.OIDCRoles = []string{}
	}
	u.SessionGeneration = &sessGen

	// Sliding TTL: extend silently when remaining lifetime is below sessionTTL - sessionSlideAfter.
	if time.Until(expiresAt) < sessionTTL-sessionSlideAfter {
		_, _ = s.pool.Exec(ctx,
			`UPDATE sessions SET expires_at = now() + interval '30 days'
			 WHERE token_hash = $1 AND revoked_at IS NULL AND expires_at > now()`,
			hash,
		)
	}
	return &u, nil
}

// LookupSession is an alias for ValidateSession.
func (s *Store) LookupSession(ctx context.Context, token string) (*User, error) {
	return s.ValidateSession(ctx, token)
}

// CreateConnectorSessionTx stores only a random session hash. No member
// bearer is created or returned. The caller signs a Machine-scoped credential.
func CreateConnectorSessionTx(ctx context.Context, tx pgx.Tx, userID string, generation int64) (string, error) {
	random, err := crypto.RandomToken()
	if err != nil {
		return "", err
	}
	hash := "connector:" + crypto.SHA256HexString(random)
	_, err = tx.Exec(ctx, `INSERT INTO sessions (token_hash, user_id, expires_at, auth_generation) VALUES ($1, $2, $3, $4)`, hash, userID, time.Now().UTC().Add(sessionTTL), generation)
	return hash, err
}

// CreateSessionForCredential mints a new session stamped with a captured auth_generation.
func (s *Store) CreateSessionForCredential(ctx context.Context, userID string, authGeneration int64) (string, error) {
	token, err := crypto.RandomToken()
	if err != nil {
		return "", err
	}
	_, err = s.pool.Exec(ctx,
		`INSERT INTO sessions (token_hash, user_id, expires_at, auth_generation) VALUES ($1, $2, $3, $4)`,
		crypto.SHA256HexString(token), userID, time.Now().UTC().Add(sessionTTL), authGeneration,
	)
	if err != nil {
		return "", err
	}
	return token, nil
}

// RefreshSession extends an active session's expiry by 30 days.
func (s *Store) RefreshSession(ctx context.Context, token string) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE sessions s SET expires_at = now() + interval '30 days'
		 FROM users u
		 WHERE s.user_id = u.id AND u.active = true AND s.token_hash = $1 AND s.revoked_at IS NULL
		   AND s.expires_at > now() AND s.auth_generation = u.auth_generation`,
		crypto.SHA256HexString(token),
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errUnauthorized("invalid or expired session")
	}
	return nil
}

// RevokeSession revokes a session by bearer token.
func (s *Store) RevokeSession(ctx context.Context, token string) error {
	_, err := s.pool.Exec(ctx,
		"UPDATE sessions SET revoked_at = now() WHERE token_hash = $1",
		crypto.SHA256HexString(token),
	)
	return err
}

// RevokeCredentialsForOIDCLink bumps auth_generation and revokes all sessions, unused
// pairing tokens, and API keys for userID if the refused refresh token still matches.
func (s *Store) RevokeCredentialsForOIDCLink(ctx context.Context, userID, encryptedRefreshToken string) (bool, error) {
	var revoked bool
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var dummy string
		if err := tx.QueryRow(ctx, "SELECT id::text FROM users WHERE id = $1 FOR UPDATE", userID).Scan(&dummy); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		var matched int
		err := tx.QueryRow(ctx,
			"SELECT 1 FROM oidc_identities WHERE user_id = $1 AND encrypted_refresh_token = $2 FOR UPDATE",
			userID, encryptedRefreshToken,
		).Scan(&matched)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE users SET auth_generation = auth_generation + 1 WHERE id = $1", userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM pairing_tokens WHERE user_id = $1 AND used_at IS NULL", userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE api_keys SET revoked_at = now() WHERE (user_id = $1 OR created_by = $1) AND revoked_at IS NULL", userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE sessions SET revoked_at = now() WHERE user_id = $1", userID); err != nil {
			return err
		}
		revoked = true
		return nil
	})
	return revoked, err
}

// GetOIDCIdentity reads a user's stored OIDC refresh/ID token row.
func (s *Store) GetOIDCIdentity(ctx context.Context, q db.Querier, userID string) (*OIDCIdentity, error) {
	if q == nil {
		q = s.pool
	}
	var row OIDCIdentity
	err := q.QueryRow(ctx,
		`SELECT user_id::text, token_endpoint, encrypted_refresh_token, provider_key,
		        encrypted_id_token, id_token_expires_at
		 FROM oidc_identities WHERE user_id = $1`,
		userID,
	).Scan(
		&row.UserID, &row.TokenEndpoint, &row.EncryptedRefreshToken, &row.ProviderKey,
		&row.EncryptedIDToken, &row.IDTokenExpiresAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// WithRefreshLock acquires a per-user PostgreSQL advisory lock for OIDC refresh replay.
func (s *Store) WithRefreshLock(ctx context.Context, userID string, wait bool, fn func(conn *pgxpool.Conn) error) (bool, error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Release()

	key := "guild-oidc-refresh:" + userID
	acquired := false
	if wait {
		if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock(hashtextextended($1, 0))", key); err != nil {
			return false, err
		}
		acquired = true
	} else {
		if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock(hashtextextended($1, 0))", key).Scan(&acquired); err != nil {
			return false, err
		}
	}
	if !acquired {
		return false, nil
	}
	defer func() {
		_, _ = conn.Exec(context.Background(), "SELECT pg_advisory_unlock(hashtextextended($1, 0))", key)
	}()
	return true, fn(conn)
}

func (s *Store) ClaimRecheck(ctx context.Context, q db.Querier, userID, encryptedRefreshToken string, intervalSec int) (bool, error) {
	tag, err := q.Exec(ctx,
		`UPDATE oidc_identities SET checked_at = now()
		 WHERE user_id = $1 AND encrypted_refresh_token = $2
		   AND checked_at < now() - make_interval(secs => $3::double precision)`,
		userID, encryptedRefreshToken, float64(intervalSec),
	)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func (s *Store) RotateRefreshToken(ctx context.Context, q db.Querier, userID, oldEncrypted, newEncrypted string) error {
	_, err := q.Exec(ctx,
		`UPDATE oidc_identities SET encrypted_refresh_token = $3, checked_at = now()
		 WHERE user_id = $1 AND encrypted_refresh_token = $2`,
		userID, oldEncrypted, newEncrypted,
	)
	return err
}

func (s *Store) SaveIDToken(ctx context.Context, q db.Querier, userID, encryptedIDToken string, expiresAt time.Time) error {
	_, err := q.Exec(ctx,
		`UPDATE oidc_identities SET encrypted_id_token = $2, id_token_expires_at = $3, checked_at = now()
		 WHERE user_id = $1`,
		userID, encryptedIDToken, expiresAt,
	)
	return err
}

// Approval reads the user's approval JSON (may be nil).
func (s *Store) Approval(ctx context.Context, userID string) (json.RawMessage, error) {
	var raw []byte
	err := s.pool.QueryRow(ctx, "SELECT approval FROM users WHERE id = $1", userID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such user")
	}
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// SetApproval updates (or clears when nil) the user's approval JSON.
func (s *Store) SetApproval(ctx context.Context, userID string, val json.RawMessage) error {
	var arg any
	if len(val) > 0 && string(val) != "null" {
		arg = string(val)
	}
	_, err := s.pool.Exec(ctx, "UPDATE users SET approval = $2::jsonb WHERE id = $1", userID, arg)
	return err
}

// MarkOnboarded marks the user's first-run onboarding as complete.
func (s *Store) MarkOnboarded(ctx context.Context, userID string) error {
	var orgID string
	err := s.pool.QueryRow(ctx,
		"UPDATE users SET onboarded_at = now() WHERE id = $1 AND onboarded_at IS NULL RETURNING org_id::text",
		userID,
	).Scan(&orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_ = notifyMemberProfile(ctx, s.pool, orgID, userID)
	return nil
}

// CreatePairingToken creates a one-time pairing token for userID.
func (s *Store) CreatePairingToken(ctx context.Context, orgID, userID string, ttlMinutes int, generation *int64) (*PairingTokenRow, string, error) {
	secret, err := crypto.RandomToken()
	if err != nil {
		return nil, "", err
	}
	id := crypto.UUIDv7()
	expiresAt := time.Now().UTC().Add(time.Duration(ttlMinutes) * time.Minute)
	var row PairingTokenRow
	var createdAt, expAt time.Time
	err = s.pool.QueryRow(ctx,
		`INSERT INTO pairing_tokens (id, org_id, user_id, secret_hash, expires_at, auth_generation)
		 SELECT $1, $2, $3, $4, $5, u.auth_generation FROM users u
		 WHERE u.id = $3 AND u.active = true AND u.auth_generation = COALESCE($6, u.auth_generation)
		 RETURNING id::text, org_id::text, user_id::text, created_at, expires_at`,
		id, orgID, userID, crypto.SHA256HexString(secret), expiresAt, generation,
	).Scan(&row.ID, &row.OrgID, &row.UserID, &createdAt, &expAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", errUnauthorized("invalid or expired session")
	}
	if err != nil {
		return nil, "", err
	}
	row.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	row.ExpiresAt = expAt.UTC().Format(time.RFC3339Nano)
	return &row, secret, nil
}

// RedeemPairingToken consumes an unused, unexpired pairing secret and returns (orgID, userID, authGeneration).
func (s *Store) RedeemPairingToken(ctx context.Context, secret string) (string, string, int64, error) {
	var orgID, userID string
	var authGen int64
	err := s.pool.QueryRow(ctx,
		`UPDATE pairing_tokens SET used_at = now()
		 WHERE secret_hash = $1 AND owner_kind = 'member' AND used_at IS NULL AND expires_at > now()
		 RETURNING org_id::text, user_id::text, auth_generation`,
		crypto.SHA256HexString(secret),
	).Scan(&orgID, &userID, &authGen)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", 0, errUnauthorized("invalid or expired pairing code")
	}
	return orgID, userID, authGen, err
}

// ListPairingTokens returns outstanding (unused, unexpired) pairing tokens for userID.
func (s *Store) ListPairingTokens(ctx context.Context, userID string) ([]PairingTokenRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id::text, org_id::text, user_id::text, created_at, expires_at
		 FROM pairing_tokens
		 WHERE user_id = $1 AND used_at IS NULL AND expires_at > now()
		 ORDER BY created_at DESC`,
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PairingTokenRow, 0)
	for rows.Next() {
		var r PairingTokenRow
		var createdAt, expAt time.Time
		if err := rows.Scan(&r.ID, &r.OrgID, &r.UserID, &createdAt, &expAt); err != nil {
			return nil, err
		}
		r.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
		r.ExpiresAt = expAt.UTC().Format(time.RFC3339Nano)
		out = append(out, r)
	}
	return out, rows.Err()
}

// RevokePairingToken deletes an outstanding pairing token owned by userID.
func (s *Store) RevokePairingToken(ctx context.Context, userID, tokenID string) error {
	tag, err := s.pool.Exec(ctx, "DELETE FROM pairing_tokens WHERE id = $1 AND user_id = $2", tokenID, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errNotFound("no such pairing token")
	}
	return nil
}

// CreateAPIKey mints a new API key (personal when ownerUserID != nil, org-level when nil).
func (s *Store) CreateAPIKey(ctx context.Context, orgID, createdBy, name string, ownerUserID *string, generation *int64) (*APIKeyRow, string, error) {
	rawHex, err := crypto.RandomHex(24)
	if err != nil {
		return nil, "", err
	}
	plaintext := "gk_" + rawHex
	prefix := plaintext[:10]
	id := crypto.UUIDv7()

	var row APIKeyRow
	var createdAt time.Time
	var revokedAt *time.Time
	err = s.pool.QueryRow(ctx,
		`INSERT INTO api_keys (id, org_id, created_by, name, prefix, key_hash, user_id, auth_generation)
		 SELECT $1, $2, $3, $4, $5, $6, $7, u.auth_generation FROM users u
		 WHERE u.id = $3 AND u.active = true AND u.auth_generation = COALESCE($8, u.auth_generation)
		 RETURNING id::text, org_id::text, created_by::text, name, prefix, created_at, revoked_at, user_id::text`,
		id, orgID, createdBy, name, prefix, crypto.SHA256HexString(plaintext), ownerUserID, generation,
	).Scan(&row.ID, &row.OrgID, &row.CreatedBy, &row.Name, &row.Prefix, &createdAt, &revokedAt, &row.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", errUnauthorized("invalid or expired session")
	}
	if err != nil {
		return nil, "", err
	}
	row.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	if revokedAt != nil {
		s := revokedAt.UTC().Format(time.RFC3339Nano)
		row.RevokedAt = &s
	}
	return &row, plaintext, nil
}

// ListOrgAPIKeys lists all API keys in an org.
func (s *Store) ListOrgAPIKeys(ctx context.Context, orgID string) ([]APIKeyRow, error) {
	return s.scanAPIKeys(ctx,
		`SELECT id::text, org_id::text, created_by::text, name, prefix, created_at, revoked_at, user_id::text
		 FROM api_keys WHERE org_id = $1 ORDER BY created_at`, orgID)
}

// ListUserAPIKeys lists personal API keys owned by userID.
func (s *Store) ListUserAPIKeys(ctx context.Context, userID string) ([]APIKeyRow, error) {
	return s.scanAPIKeys(ctx,
		`SELECT id::text, org_id::text, created_by::text, name, prefix, created_at, revoked_at, user_id::text
		 FROM api_keys WHERE user_id = $1 ORDER BY created_at`, userID)
}

func (s *Store) scanAPIKeys(ctx context.Context, query string, arg string) ([]APIKeyRow, error) {
	rows, err := s.pool.Query(ctx, query, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]APIKeyRow, 0)
	for rows.Next() {
		var r APIKeyRow
		var createdAt time.Time
		var revokedAt *time.Time
		if err := rows.Scan(&r.ID, &r.OrgID, &r.CreatedBy, &r.Name, &r.Prefix, &createdAt, &revokedAt, &r.UserID); err != nil {
			return nil, err
		}
		r.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
		if revokedAt != nil {
			s := revokedAt.UTC().Format(time.RFC3339Nano)
			r.RevokedAt = &s
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RevokeOrgAPIKey revokes an org API key.
func (s *Store) RevokeOrgAPIKey(ctx context.Context, orgID, id string) error {
	tag, err := s.pool.Exec(ctx,
		"UPDATE api_keys SET revoked_at = now() WHERE id = $1 AND org_id = $2 AND revoked_at IS NULL",
		id, orgID,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errNotFound("api key not found")
	}
	return nil
}

// RevokeUserAPIKey revokes a personal API key owned by userID.
func (s *Store) RevokeUserAPIKey(ctx context.Context, userID, id string) error {
	tag, err := s.pool.Exec(ctx,
		"UPDATE api_keys SET revoked_at = now() WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL",
		id, userID,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errNotFound("api key not found")
	}
	return nil
}

// ValidateAPIKey validates a raw Guild API key (`gk_...` or `guild_...`),
// verifying that the key is unrevoked, its owning/creating user is active,
// and it matches its creator's current auth_generation.
func (s *Store) ValidateAPIKey(ctx context.Context, rawKey string) (*APIKeyIdentity, error) {
	if !strings.HasPrefix(rawKey, "gk_") && !strings.HasPrefix(rawKey, "guild_") {
		return nil, errUnauthorized("invalid api key")
	}
	hash := crypto.SHA256HexString(rawKey)
	var id APIKeyIdentity
	var userID *string
	var creatorActive bool
	var ownerActive bool
	err := s.pool.QueryRow(ctx, `
		SELECT k.id::text,
		       k.org_id::text,
		       k.created_by::text,
		       k.user_id::text,
		       COALESCE(u.role, 'bot'),
		       COALESCE(u.email, ''),
		       COALESCE(u.oidc_roles, '{}'),
		       creator.active,
		       COALESCE(u.active, true)
		FROM api_keys k
		JOIN users creator ON creator.id = k.created_by
		LEFT JOIN users u ON u.id = k.user_id
		WHERE k.key_hash = $1
		  AND k.revoked_at IS NULL
		  AND k.auth_generation = creator.auth_generation
		LIMIT 1
	`, hash).Scan(&id.KeyID, &id.OrgID, &id.CreatedBy, &userID, &id.Role, &id.Email, &id.Roles, &creatorActive, &ownerActive)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errUnauthorized("invalid or revoked api key")
	}
	if err != nil {
		return nil, err
	}
	if !creatorActive || !ownerActive {
		return nil, errAccountDeactivated()
	}
	if userID != nil {
		id.UserID = *userID
	}
	id.IsBot = id.UserID == ""
	if id.Roles == nil {
		id.Roles = []string{}
	}
	if id.UserID != "" {
		rows, terr := s.pool.Query(ctx, `
			SELECT t.name
			FROM teams t
			JOIN team_members tm ON tm.team_id = t.id
			WHERE t.org_id = $1::uuid AND tm.user_id = $2::uuid
			ORDER BY t.name ASC
		`, id.OrgID, id.UserID)
		if terr == nil {
			defer rows.Close()
			for rows.Next() {
				var teamName string
				if rows.Scan(&teamName) == nil && teamName != "" {
					id.Teams = append(id.Teams, teamName)
				}
			}
		}
	}
	return &id, nil
}

// LookupAPIKey is an alias for ValidateAPIKey.
func (s *Store) LookupAPIKey(ctx context.Context, rawKey string) (*APIKeyIdentity, error) {
	return s.ValidateAPIKey(ctx, rawKey)
}

// ListUsers returns the read-only org member directory.
func (s *Store) ListUsers(ctx context.Context, orgID string) ([]UserListRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT u.id::text, u.email, u.display_name, u.avatar_url, u.role, u.identity_type,
		        u.active, u.external_id, u.given_name, u.family_name, u.title, u.department, u.scim_managed,
		        COALESCE((SELECT array_agg(t.name ORDER BY t.name) FROM team_members tm JOIN teams t ON t.id = tm.team_id WHERE tm.user_id = u.id), '{}') AS teams,
		        COALESCE(u.oidc_roles, '{}') AS oidc_roles,
		        COALESCE((SELECT COUNT(*)::int FROM member_integration_connections mic WHERE mic.org_id = u.org_id AND mic.user_id = u.id AND mic.status = 'connected'), 0) AS connected_integrations,
		        GREATEST(
		          (SELECT MAX(s.created_at) FROM sessions s WHERE s.user_id = u.id),
		          (SELECT MAX(ar.created_at) FROM agent_runs ar WHERE ar.user_id = u.id),
		          u.onboarded_at
		        ) AS last_active_at,
		        u.created_at
		 FROM users u
		 WHERE u.org_id = $1
		 ORDER BY u.created_at`,
		orgID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanUserListRows(rows)
}

// ListTeams returns the read-only list of IdP/SCIM-synced teams in the org.
func (s *Store) ListTeams(ctx context.Context, orgID string) ([]TeamRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT t.id::text, t.org_id::text, t.name, t.external_id, t.scim_managed, t.created_at, COUNT(m.user_id)::bigint AS member_count
		 FROM teams t
		 LEFT JOIN team_members m ON m.team_id = t.id
		 WHERE t.org_id = $1
		 GROUP BY t.id, t.org_id, t.name, t.external_id, t.scim_managed, t.created_at
		 ORDER BY t.name, t.created_at`,
		orgID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]TeamRow, 0)
	for rows.Next() {
		var r TeamRow
		var createdAt time.Time
		if err := rows.Scan(&r.ID, &r.OrgID, &r.Name, &r.ExternalID, &r.SCIMManaged, &createdAt, &r.MemberCount); err != nil {
			return nil, err
		}
		r.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListTeamMembers returns the read-only list of members in an IdP/SCIM-synced team.
func (s *Store) ListTeamMembers(ctx context.Context, orgID, teamID string) ([]UserListRow, error) {
	var teamOrg string
	err := s.pool.QueryRow(ctx, "SELECT org_id::text FROM teams WHERE id = $1", teamID).Scan(&teamOrg)
	if errors.Is(err, pgx.ErrNoRows) || teamOrg != orgID {
		return nil, errNotFound("no such team")
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx,
		`SELECT u.id::text, u.email, u.display_name, u.avatar_url, u.role, u.identity_type,
		        u.active, u.external_id, u.given_name, u.family_name, u.title, u.department, u.scim_managed,
		        COALESCE((SELECT array_agg(t.name ORDER BY t.name) FROM team_members tm JOIN teams t ON t.id = tm.team_id WHERE tm.user_id = u.id), '{}') AS teams,
		        COALESCE(u.oidc_roles, '{}') AS oidc_roles,
		        COALESCE((SELECT COUNT(*)::int FROM member_integration_connections mic WHERE mic.org_id = u.org_id AND mic.user_id = u.id AND mic.status = 'connected'), 0) AS connected_integrations,
		        GREATEST(
		          (SELECT MAX(s.created_at) FROM sessions s WHERE s.user_id = u.id),
		          (SELECT MAX(ar.created_at) FROM agent_runs ar WHERE ar.user_id = u.id),
		          u.onboarded_at
		        ) AS last_active_at,
		        u.created_at
		 FROM team_members m
		 JOIN users u ON u.id = m.user_id
		 WHERE m.team_id = $1
		 ORDER BY u.created_at`,
		teamID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanUserListRows(rows)
}

func scanUserListRows(rows pgx.Rows) ([]UserListRow, error) {
	out := make([]UserListRow, 0)
	for rows.Next() {
		var r UserListRow
		var lastActiveAt *time.Time
		var createdAt time.Time
		if err := rows.Scan(
			&r.ID, &r.Email, &r.DisplayName, &r.AvatarURL, &r.Role, &r.IdentityType,
			&r.Active, &r.ExternalID, &r.GivenName, &r.FamilyName, &r.Title, &r.Department, &r.SCIMManaged,
			&r.Teams, &r.OIDCRoles, &r.ConnectedIntegrations, &lastActiveAt, &createdAt,
		); err != nil {
			return nil, err
		}
		if r.Teams == nil {
			r.Teams = []string{}
		}
		if r.OIDCRoles == nil {
			r.OIDCRoles = []string{}
		}
		if lastActiveAt != nil {
			s := lastActiveAt.UTC().Format(time.RFC3339Nano)
			r.LastActiveAt = &s
		}
		r.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
		out = append(out, r)
	}
	return out, rows.Err()
}

func scanUser(row pgx.Row) (*User, error) {
	var u User
	err := row.Scan(
		&u.ID, &u.OrgID, &u.Email, &u.Role, &u.IdentityType, &u.DisplayName, &u.AvatarURL,
		&u.OnboardedAt, &u.AuthGeneration, &u.OIDCIssuer, &u.OIDCSubject, &u.OIDCRoles,
		&u.Active, &u.ExternalID, &u.GivenName, &u.FamilyName, &u.Title, &u.Department, &u.SCIMManaged,
	)
	if err != nil {
		return nil, err
	}
	if u.OIDCRoles == nil {
		u.OIDCRoles = []string{}
	}
	return &u, nil
}

func mapUniqueUserError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		if strings.Contains(strings.ToLower(pgErr.ConstraintName), "external_id") {
			return errConflict("external_id_taken", "this external_id belongs to a different account")
		}
		return errConflict("email_taken", "this email belongs to a different account")
	}
	return err
}
