package gateway

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	defaultJWKSCacheTTL        = 5 * time.Minute
	defaultJWKSMinRefreshDelay = 10 * time.Second
	defaultJWTClockSkewLeeway  = 60 * time.Second
)

type jwkKey struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	Use string `json:"use"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

// JWKSVerifierConfig configures a JWKSVerifier for OIDC or Substrate ate-idp-server JWTs.
type JWKSVerifierConfig struct {
	Issuer             string
	JWKSURL            string
	JWKSFile           string // optional local/static file-backed JWKS fallback
	CAFile             string // optional PEM root CA bundle (e.g. ClusterTrustBundle for ate-idp-server)
	Audience           string // optional required aud claim (string or []string)
	HTTPClient         *http.Client
	MinRefreshInterval time.Duration // minimum interval between forced unknown-kid refreshes (default 10s)
}

// ActorJWTClaims holds verified identity claims from a Substrate ate-idp-server ActorJWT.
type ActorJWTClaims struct {
	Issuer    string
	Subject   string
	ActorUID  string
	Atespace  string
	ActorName string
	Audiences []string
	ExpiresAt time.Time
	Raw       map[string]any
}

// JWKSVerifier cryptographically verifies RS256 and ES256 JWTs against a remote or file-backed JWKS.
type JWKSVerifier struct {
	issuer             string
	jwksURL            string
	jwksFile           string
	audience           string
	httpClient         *http.Client
	minRefreshInterval time.Duration

	refreshMu          sync.Mutex
	mu                 sync.RWMutex
	keys               map[string]any // kid -> *rsa.PublicKey or *ecdsa.PublicKey
	fetchedAt          time.Time
	lastRefreshAttempt time.Time
}

// NewJWKSVerifier constructs a verifier for an OIDC issuer and JWKS endpoint.
func NewJWKSVerifier(issuer, jwksURL string) *JWKSVerifier {
	if jwksURL == "" && issuer != "" {
		jwksURL = strings.TrimRight(issuer, "/") + "/protocol/openid-connect/certs"
	}
	return &JWKSVerifier{
		issuer:             strings.TrimRight(issuer, "/"),
		jwksURL:            jwksURL,
		httpClient:         &http.Client{Timeout: 10 * time.Second},
		minRefreshInterval: defaultJWKSMinRefreshDelay,
		keys:               map[string]any{},
	}
}

// NewJWKSVerifierWithConfig constructs a JWKSVerifier supporting optional CA bundles,
// audience validation, file-backed JWKS, and unknown-kid refresh rate limiting.
func NewJWKSVerifierWithConfig(cfg JWKSVerifierConfig) (*JWKSVerifier, error) {
	jwksURL := strings.TrimSpace(cfg.JWKSURL)
	jwksFile := strings.TrimSpace(cfg.JWKSFile)
	issuer := strings.TrimRight(strings.TrimSpace(cfg.Issuer), "/")
	if jwksURL == "" && jwksFile == "" && issuer != "" {
		jwksURL = issuer + "/protocol/openid-connect/certs"
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		if caFile := strings.TrimSpace(cfg.CAFile); caFile != "" {
			pemBytes, err := os.ReadFile(caFile)
			if err != nil {
				return nil, fmt.Errorf("read JWKS CA file %q: %w", caFile, err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pemBytes) {
				return nil, fmt.Errorf("parse JWKS CA file %q: no valid PEM certificates found", caFile)
			}
			if tr.TLSClientConfig == nil {
				tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
			} else {
				tr.TLSClientConfig = tr.TLSClientConfig.Clone()
			}
			tr.TLSClientConfig.RootCAs = pool
		}
		httpClient = &http.Client{
			Timeout:   10 * time.Second,
			Transport: tr,
		}
	}

	minRefresh := cfg.MinRefreshInterval
	if minRefresh <= 0 {
		minRefresh = defaultJWKSMinRefreshDelay
	}

	return &JWKSVerifier{
		issuer:             issuer,
		jwksURL:            jwksURL,
		jwksFile:           jwksFile,
		audience:           strings.TrimSpace(cfg.Audience),
		httpClient:         httpClient,
		minRefreshInterval: minRefresh,
		keys:               map[string]any{},
	}, nil
}

// Issuer returns the normalized expected JWT issuer.
func (v *JWKSVerifier) Issuer() string {
	if v == nil {
		return ""
	}
	return v.issuer
}

// Verify parses and cryptographically verifies a JWT, returning its claims map.
func (v *JWKSVerifier) Verify(ctx context.Context, token string) (map[string]any, error) {
	if v == nil {
		return nil, errors.New("OIDC JWKS verifier is not configured")
	}
	return v.verify(ctx, token, v.audience)
}

// VerifyActorJWT cryptographically verifies a Substrate ate-idp-server ActorJWT,
// enforcing requiredAudience, the "actor/" subject prefix (explicitly rejecting
// "worker-for-actor/" tokens), and a non-empty actor.ate.dev.actorUID claim.
func (v *JWKSVerifier) VerifyActorJWT(ctx context.Context, rawToken, requiredAudience string) (*ActorJWTClaims, error) {
	if v == nil {
		return nil, errors.New("actor JWT verifier is not configured")
	}
	aud := strings.TrimSpace(requiredAudience)
	if aud == "" {
		aud = v.audience
	}
	claims, err := v.verify(ctx, rawToken, aud)
	if err != nil {
		return nil, err
	}

	sub, _ := claims["sub"].(string)
	if !strings.HasPrefix(sub, "actor/") {
		return nil, fmt.Errorf("invalid actor JWT subject %q: must start with actor/", sub)
	}

	actorObj, ok := claims["actor.ate.dev"].(map[string]any)
	if !ok {
		return nil, errors.New("actor JWT missing actor.ate.dev claim")
	}
	actorUID, _ := actorObj["actorUID"].(string)
	actorUID = strings.TrimSpace(actorUID)
	if actorUID == "" {
		return nil, errors.New("actor JWT missing actor.ate.dev.actorUID")
	}
	atespace, _ := actorObj["atespace"].(string)
	actorName, _ := actorObj["actorName"].(string)
	iss, _ := claims["iss"].(string)
	expFloat, _ := claims["exp"].(float64)

	return &ActorJWTClaims{
		Issuer:    iss,
		Subject:   sub,
		ActorUID:  actorUID,
		Atespace:  strings.TrimSpace(atespace),
		ActorName: strings.TrimSpace(actorName),
		Audiences: extractAudienceSlice(claims["aud"]),
		ExpiresAt: time.Unix(int64(expFloat), 0).UTC(),
		Raw:       claims,
	}, nil
}

func (v *JWKSVerifier) verify(ctx context.Context, token, requiredAudience string) (map[string]any, error) {
	if v == nil || (v.jwksURL == "" && v.jwksFile == "") {
		return nil, errors.New("OIDC JWKS verifier is not configured")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("invalid JWT format")
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errors.New("invalid JWT header")
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		return nil, errors.New("malformed JWT header")
	}
	if hdr.Alg != "RS256" && hdr.Alg != "ES256" {
		return nil, fmt.Errorf("unsupported JWT alg %q", hdr.Alg)
	}

	pub, err := v.getKey(ctx, hdr.Kid)
	if err != nil {
		return nil, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("invalid JWT signature encoding")
	}
	signed := []byte(parts[0] + "." + parts[1])
	digest := sha256.Sum256(signed)

	switch hdr.Alg {
	case "RS256":
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			return nil, errors.New("JWKS key type mismatch for RS256")
		}
		if err := rsa.VerifyPKCS1v15(rsaPub, crypto.SHA256, digest[:], sig); err != nil {
			return nil, errors.New("invalid RS256 JWT signature")
		}
	case "ES256":
		ecPub, ok := pub.(*ecdsa.PublicKey)
		if !ok || len(sig) != 64 {
			return nil, errors.New("invalid ES256 key or signature")
		}
		r := new(big.Int).SetBytes(sig[:32])
		s := new(big.Int).SetBytes(sig[32:])
		if !ecdsa.Verify(ecPub, digest[:], r, s) {
			return nil, errors.New("invalid ES256 JWT signature")
		}
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("invalid JWT payload")
	}
	var claims map[string]any
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return nil, errors.New("malformed JWT payload")
	}
	if v.issuer != "" {
		iss, _ := claims["iss"].(string)
		if strings.TrimRight(iss, "/") != v.issuer {
			return nil, fmt.Errorf("JWT issuer mismatch: %q", iss)
		}
	}
	now := time.Now().Unix()
	exp, ok := claims["exp"].(float64)
	if !ok || now >= int64(exp) {
		return nil, errors.New("JWT is expired")
	}
	if rawNbf, hasNbf := claims["nbf"]; hasNbf {
		nbf, ok := rawNbf.(float64)
		if !ok {
			return nil, errors.New("malformed JWT nbf claim")
		}
		if int64(nbf) > now+int64(defaultJWTClockSkewLeeway/time.Second) {
			return nil, errors.New("JWT is not yet valid")
		}
	}
	if requiredAudience != "" && !matchAudience(claims["aud"], requiredAudience) {
		return nil, fmt.Errorf("JWT audience mismatch: expected %q", requiredAudience)
	}
	return claims, nil
}

func matchAudience(audClaim any, required string) bool {
	if required == "" {
		return true
	}
	switch v := audClaim.(type) {
	case string:
		return v == required
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s == required {
				return true
			}
		}
		return false
	case []string:
		for _, s := range v {
			if s == required {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func extractAudienceSlice(audClaim any) []string {
	switch v := audClaim.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return nil
		}
		return []string{v}
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return append([]string(nil), v...)
	default:
		return nil
	}
}

// peekJWTIssuer decodes the unverified "iss" claim from a JWT payload solely to
// route verification to the right JWKSVerifier before cryptographic validation.
func peekJWTIssuer(rawToken string) string {
	parts := strings.Split(rawToken, ".")
	if len(parts) != 3 || parts[1] == "" {
		return ""
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var doc struct {
		Iss string `json:"iss"`
	}
	if err := json.Unmarshal(payloadBytes, &doc); err != nil {
		return ""
	}
	return strings.TrimRight(strings.TrimSpace(doc.Iss), "/")
}

func (v *JWKSVerifier) lookupKeyLocked(kid string) (any, bool) {
	if k, ok := v.keys[kid]; ok {
		return k, true
	}
	if kid == "" && len(v.keys) == 1 {
		for _, only := range v.keys {
			return only, true
		}
	}
	return nil, false
}

func (v *JWKSVerifier) getKey(ctx context.Context, kid string) (any, error) {
	v.mu.RLock()
	k, ok := v.lookupKeyLocked(kid)
	fresh := !v.fetchedAt.IsZero() && time.Since(v.fetchedAt) < defaultJWKSCacheTTL
	rateLimited := !v.lastRefreshAttempt.IsZero() && time.Since(v.lastRefreshAttempt) < v.minRefreshInterval
	v.mu.RUnlock()

	if ok && fresh {
		return k, nil
	}
	if rateLimited {
		if ok {
			return k, nil
		}
		return nil, fmt.Errorf("JWKS key %q not found", kid)
	}

	v.refreshMu.Lock()
	// Double-check after acquiring refreshMu to prevent thundering-herd refreshes.
	v.mu.RLock()
	k, ok = v.lookupKeyLocked(kid)
	fresh = !v.fetchedAt.IsZero() && time.Since(v.fetchedAt) < defaultJWKSCacheTTL
	rateLimited = !v.lastRefreshAttempt.IsZero() && time.Since(v.lastRefreshAttempt) < v.minRefreshInterval
	v.mu.RUnlock()

	if ok && fresh {
		v.refreshMu.Unlock()
		return k, nil
	}
	if rateLimited {
		v.refreshMu.Unlock()
		if ok {
			return k, nil
		}
		return nil, fmt.Errorf("JWKS key %q not found", kid)
	}

	v.mu.Lock()
	v.lastRefreshAttempt = time.Now()
	v.mu.Unlock()

	err := v.refresh(ctx)
	v.refreshMu.Unlock()
	if err != nil {
		return nil, err
	}

	v.mu.RLock()
	defer v.mu.RUnlock()
	if k, ok := v.lookupKeyLocked(kid); ok {
		return k, nil
	}
	return nil, fmt.Errorf("JWKS key %q not found", kid)
}

func (v *JWKSVerifier) refresh(ctx context.Context) error {
	var raw []byte
	var fetchErr error

	if v.jwksURL != "" {
		raw, fetchErr = v.fetchJWKSURL(ctx)
	}
	if (len(raw) == 0 || fetchErr != nil) && v.jwksFile != "" {
		fileBytes, err := os.ReadFile(v.jwksFile)
		if err == nil {
			raw = fileBytes
			fetchErr = nil
		} else if fetchErr == nil {
			fetchErr = fmt.Errorf("read JWKS file %q: %w", v.jwksFile, err)
		}
	}
	if fetchErr != nil {
		return fetchErr
	}

	parsed, err := parseJWKSBytes(raw)
	if err != nil {
		return err
	}
	v.mu.Lock()
	v.keys = parsed
	v.fetchedAt = time.Now()
	v.mu.Unlock()
	return nil
}

func (v *JWKSVerifier) fetchJWKSURL(ctx context.Context) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.jwksURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := v.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch JWKS: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch JWKS HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 2<<20))
}

func parseJWKSBytes(raw []byte) (map[string]any, error) {
	var doc struct {
		Keys []jwkKey `json:"keys"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("decode JWKS: %w", err)
	}
	parsed := make(map[string]any, len(doc.Keys))
	for _, jk := range doc.Keys {
		if jk.Use != "" && jk.Use != "sig" {
			continue
		}
		switch jk.Kty {
		case "RSA":
			nb, err1 := base64.RawURLEncoding.DecodeString(jk.N)
			eb, err2 := base64.RawURLEncoding.DecodeString(jk.E)
			if err1 != nil || err2 != nil || len(nb) == 0 || len(eb) == 0 {
				continue
			}
			eVal := int(new(big.Int).SetBytes(eb).Int64())
			parsed[jk.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: eVal}
		case "EC":
			if jk.Crv != "P-256" {
				continue
			}
			xb, err1 := base64.RawURLEncoding.DecodeString(jk.X)
			yb, err2 := base64.RawURLEncoding.DecodeString(jk.Y)
			if err1 != nil || err2 != nil {
				continue
			}
			parsed[jk.Kid] = &ecdsa.PublicKey{
				Curve: elliptic.P256(),
				X:     new(big.Int).SetBytes(xb),
				Y:     new(big.Int).SetBytes(yb),
			}
		}
	}
	return parsed, nil
}
