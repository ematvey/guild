package push

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/db"
)

// SubscriptionRow represents one row from push_subscriptions.
type SubscriptionRow struct {
	ID         string  `json:"id"`
	OrgID      string  `json:"org_id"`
	UserID     string  `json:"user_id"`
	DeviceID   string  `json:"device_id"`
	Endpoint   string  `json:"endpoint"`
	P256DH     string  `json:"p256dh"`
	Auth       string  `json:"auth"`
	Platform   string  `json:"platform"`
	CreatedAt  string  `json:"created_at"`
	LastSeenAt string  `json:"last_seen_at"`
	LastError  *string `json:"last_error"`
	FailedAt   *string `json:"failed_at"`
}

// SubscriptionSummary is the public settings-page view (omitting the endpoint capability).
type SubscriptionSummary struct {
	DeviceID   string  `json:"device_id"`
	Platform   string  `json:"platform"`
	CreatedAt  string  `json:"created_at"`
	LastSeenAt string  `json:"last_seen_at"`
	LastError  *string `json:"last_error"`
}

// SubscriptionInput holds browser-supplied subscription parameters.
type SubscriptionInput struct {
	DeviceID  string
	Endpoint  string
	P256DH    string
	Auth      string
	Platform  string
	UserAgent *string
}

// Store persists Web Push subscriptions in PostgreSQL.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore creates a push subscription Store.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// Upsert registers or refreshes a device subscription for (orgID, userID).
func (s *Store) Upsert(ctx context.Context, orgID, userID string, in SubscriptionInput) (*SubscriptionRow, error) {
	platform := strings.TrimSpace(in.Platform)
	if platform == "" {
		platform = "web"
	}
	if len(platform) > 40 {
		platform = platform[:40]
	}

	var out SubscriptionRow
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`DELETE FROM push_subscriptions WHERE user_id = $1 AND device_id = $2 AND endpoint <> $3`,
			userID, in.DeviceID, in.Endpoint,
		); err != nil {
			return err
		}
		var createdAt, lastSeenAt time.Time
		var failedAt *time.Time
		err := tx.QueryRow(ctx,
			`INSERT INTO push_subscriptions
			   (id, org_id, user_id, device_id, endpoint, p256dh, auth, platform, user_agent)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			 ON CONFLICT (endpoint) DO UPDATE SET
			   org_id = EXCLUDED.org_id,
			   user_id = EXCLUDED.user_id,
			   device_id = EXCLUDED.device_id,
			   p256dh = EXCLUDED.p256dh,
			   auth = EXCLUDED.auth,
			   platform = EXCLUDED.platform,
			   user_agent = EXCLUDED.user_agent,
			   last_seen_at = now(),
			   last_error = NULL,
			   failed_at = NULL
			 RETURNING id::text, org_id::text, user_id::text, device_id, endpoint, p256dh, auth,
			           platform, created_at, last_seen_at, last_error, failed_at`,
			crypto.UUIDv7(), orgID, userID, in.DeviceID, in.Endpoint, in.P256DH, in.Auth, platform, in.UserAgent,
		).Scan(
			&out.ID, &out.OrgID, &out.UserID, &out.DeviceID, &out.Endpoint, &out.P256DH, &out.Auth,
			&out.Platform, &createdAt, &lastSeenAt, &out.LastError, &failedAt,
		)
		if err != nil {
			return err
		}
		out.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
		out.LastSeenAt = lastSeenAt.UTC().Format(time.RFC3339Nano)
		if failedAt != nil {
			s := failedAt.UTC().Format(time.RFC3339Nano)
			out.FailedAt = &s
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// Remove deletes a user's subscription matching endpoint.
func (s *Store) Remove(ctx context.Context, userID, endpoint string) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM push_subscriptions WHERE user_id = $1 AND endpoint = $2`,
		userID, endpoint,
	)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// RemoveByEndpoint deletes a dead subscription endpoint regardless of owner.
func (s *Store) RemoveByEndpoint(ctx context.Context, endpoint string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM push_subscriptions WHERE endpoint = $1`, endpoint)
	return err
}

// ForUser lists all push subscriptions registered by userID.
func (s *Store) ForUser(ctx context.Context, userID string) ([]SubscriptionRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id::text, org_id::text, user_id::text, device_id, endpoint, p256dh, auth,
		        platform, created_at, last_seen_at, last_error, failed_at
		 FROM push_subscriptions WHERE user_id = $1 ORDER BY created_at`,
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]SubscriptionRow, 0)
	for rows.Next() {
		var r SubscriptionRow
		var createdAt, lastSeenAt time.Time
		var failedAt *time.Time
		if err := rows.Scan(
			&r.ID, &r.OrgID, &r.UserID, &r.DeviceID, &r.Endpoint, &r.P256DH, &r.Auth,
			&r.Platform, &createdAt, &lastSeenAt, &r.LastError, &failedAt,
		); err != nil {
			return nil, err
		}
		r.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
		r.LastSeenAt = lastSeenAt.UTC().Format(time.RFC3339Nano)
		if failedAt != nil {
			ts := failedAt.UTC().Format(time.RFC3339Nano)
			r.FailedAt = &ts
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RecordFailure records a push send failure, removing permanently gone (404/410) endpoints.
func (s *Store) RecordFailure(ctx context.Context, endpoint, message string, permanent bool) error {
	if permanent {
		return s.RemoveByEndpoint(ctx, endpoint)
	}
	msg := strings.TrimSpace(message)
	if msg == "" {
		msg = "Push service returned no error details"
	}
	if len(msg) > 200 {
		msg = msg[:200]
	}
	_, err := s.pool.Exec(ctx,
		`UPDATE push_subscriptions SET last_error = $2, failed_at = now() WHERE endpoint = $1`,
		endpoint, msg,
	)
	return err
}

// MarkSeen clears previous delivery errors and refreshes last_seen_at.
func (s *Store) MarkSeen(ctx context.Context, endpoint string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE push_subscriptions SET last_seen_at = now(), last_error = NULL, failed_at = NULL WHERE endpoint = $1`,
		endpoint,
	)
	return err
}
