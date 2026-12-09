package push

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/internal/crypto"
)

const (
	// VAPIDPublicKeyKV is the server_kv key storing the server's VAPID public key.
	VAPIDPublicKeyKV = "push_vapid_public_key"
	// VAPIDPrivateKeyKV is the server_kv key storing the server's VAPID private key.
	VAPIDPrivateKeyKV = "push_vapid_private_key"
)

// VAPIDKeys holds the server's base64url-encoded P-256 VAPID key pair.
type VAPIDKeys struct {
	PublicKey  string
	PrivateKey string
}

// GenerateVAPIDKeys creates a fresh P-256 ECDSA key pair encoded for Web Push VAPID.
func GenerateVAPIDKeys() (VAPIDKeys, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return VAPIDKeys{}, fmt.Errorf("generate p256 key: %w", err)
	}
	pubBytes := make([]byte, 65)
	pubBytes[0] = 0x04
	priv.PublicKey.X.FillBytes(pubBytes[1:33])
	priv.PublicKey.Y.FillBytes(pubBytes[33:65])

	privBytes := make([]byte, 32)
	priv.D.FillBytes(privBytes)

	return VAPIDKeys{
		PublicKey:  base64.RawURLEncoding.EncodeToString(pubBytes),
		PrivateKey: base64.RawURLEncoding.EncodeToString(privBytes),
	}, nil
}

// LoadOrCreateVAPIDKeys loads the server's VAPID key pair from server_kv,
// minting and persisting one atomically on first use.
func LoadOrCreateVAPIDKeys(ctx context.Context, pool *pgxpool.Pool) (VAPIDKeys, error) {
	if keys, ok, err := readVAPIDKeys(ctx, pool); err != nil {
		return VAPIDKeys{}, err
	} else if ok {
		return keys, nil
	}

	minted, err := GenerateVAPIDKeys()
	if err != nil {
		return VAPIDKeys{}, err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return VAPIDKeys{}, fmt.Errorf("begin vapid tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx,
		`INSERT INTO server_kv (key, value) VALUES ($1, $2) ON CONFLICT (key) DO NOTHING`,
		VAPIDPrivateKeyKV, minted.PrivateKey,
	); err != nil {
		return VAPIDKeys{}, fmt.Errorf("store vapid private key: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO server_kv (key, value) VALUES ($1, $2) ON CONFLICT (key) DO NOTHING`,
		VAPIDPublicKeyKV, minted.PublicKey,
	); err != nil {
		return VAPIDKeys{}, fmt.Errorf("store vapid public key: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return VAPIDKeys{}, fmt.Errorf("commit vapid keys: %w", err)
	}
	if keys, ok, err := readVAPIDKeys(ctx, pool); err == nil && ok {
		return keys, nil
	}
	return minted, nil
}

func readVAPIDKeys(ctx context.Context, pool *pgxpool.Pool) (VAPIDKeys, bool, error) {
	var pub, priv string
	err := pool.QueryRow(ctx, `SELECT value FROM server_kv WHERE key = $1`, VAPIDPublicKeyKV).Scan(&pub)
	if errors.Is(err, pgx.ErrNoRows) {
		return VAPIDKeys{}, false, nil
	}
	if err != nil {
		return VAPIDKeys{}, false, err
	}
	err = pool.QueryRow(ctx, `SELECT value FROM server_kv WHERE key = $1`, VAPIDPrivateKeyKV).Scan(&priv)
	if errors.Is(err, pgx.ErrNoRows) {
		return VAPIDKeys{}, false, nil
	}
	if err != nil {
		return VAPIDKeys{}, false, err
	}
	if pub == "" || priv == "" {
		return VAPIDKeys{}, false, nil
	}
	return VAPIDKeys{PublicKey: pub, PrivateKey: priv}, true, nil
}

// Subject returns a VAPID-compliant contact URI (https: or mailto:).
func Subject(apiURL string) string {
	u, err := url.Parse(strings.TrimSpace(apiURL))
	if err != nil || u.Host == "" {
		return "mailto:guild@example.com"
	}
	if u.Scheme == "https" {
		return u.Scheme + "://" + u.Host
	}
	host := u.Hostname()
	if host == "" {
		host = "example.com"
	}
	return "mailto:guild@" + host
}

// SignVAPIDHeader produces an RFC 8292 Authorization header value (`vapid t=<jwt>, k=<pub>`).
func SignVAPIDHeader(keys VAPIDKeys, audience, subject string, now time.Time) (string, error) {
	privBytes, err := base64.RawURLEncoding.DecodeString(keys.PrivateKey)
	if err != nil || len(privBytes) != 32 {
		return "", errors.New("invalid vapid private key")
	}
	pubBytes, err := base64.RawURLEncoding.DecodeString(keys.PublicKey)
	if err != nil || len(pubBytes) != 65 || pubBytes[0] != 0x04 {
		return "", errors.New("invalid vapid public key")
	}
	priv := &ecdsa.PrivateKey{
		PublicKey: ecdsa.PublicKey{
			Curve: elliptic.P256(),
			X:     new(big.Int).SetBytes(pubBytes[1:33]),
			Y:     new(big.Int).SetBytes(pubBytes[33:65]),
		},
		D: new(big.Int).SetBytes(privBytes),
	}

	hdr, _ := json.Marshal(map[string]string{"typ": "JWT", "alg": "ES256"})
	claims, _ := json.Marshal(map[string]any{
		"aud": audience,
		"exp": now.Add(12 * time.Hour).Unix(),
		"sub": subject,
	})
	signingInput := crypto.Base64URLEncode(hdr) + "." + crypto.Base64URLEncode(claims)
	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, priv, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign vapid jwt: %w", err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	jwt := signingInput + "." + crypto.Base64URLEncode(sig)
	return fmt.Sprintf("vapid t=%s, k=%s", jwt, keys.PublicKey), nil
}

var knownPushHosts = []string{
	"fcm.googleapis.com",
	"updates.push.services.mozilla.com",
	"web.push.apple.com",
	"notify.windows.com",
	"wns.windows.com",
	"push.services.mozilla.com",
}

// IsPushServiceEndpoint validates that endpoint is an HTTPS URL on a known Web Push service.
func IsPushServiceEndpoint(endpoint string) bool {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, allowed := range knownPushHosts {
		if host == allowed || strings.HasSuffix(host, "."+allowed) {
			return true
		}
	}
	return false
}
