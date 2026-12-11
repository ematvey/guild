package substrate

import (
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	actorSubjectPrefix       = "actor/"
	workerActorSubjectPrefix = "worker-for-actor/"
	actorClaimNamespace      = "actor.ate.dev"
	workerClaimNamespace     = "worker-for-actor.ate.dev"
)

// ActorJWTClaims holds the verified claims of a Substrate ES256 ActorJWT.
type ActorJWTClaims struct {
	Issuer    string
	Subject   string
	Audiences []string
	JTI       string
	Atespace  string
	ActorName string
	ActorUID  string
	ExpiresAt time.Time
	NotBefore time.Time
	IssuedAt  time.Time
}

// ActorJWTVerifierConfig configures the shared ES256 ActorJWT verifier used by
// guild-gateway (aud: "guild-gateway") and guild-server (aud: "guild-control").
type ActorJWTVerifierConfig struct {
	Issuer             string
	JWKSURL            string
	RequiredAudience   string
	CAFile             string
	HTTPClient         *http.Client
	CacheTTL           time.Duration
	MinRefreshInterval time.Duration
	ClockSkew          time.Duration
	Now                func() time.Time
}

// ActorJWTVerifier verifies Substrate ate-idp-server ES256 ActorJWTs using
// fail-closed validation against the configured JWKS endpoint.
type ActorJWTVerifier struct {
	issuer             string
	jwksURL            string
	requiredAudience   string
	httpClient         *http.Client
	cacheTTL           time.Duration
	minRefreshInterval time.Duration
	clockSkew          time.Duration
	now                func() time.Time

	mu        sync.RWMutex
	keys      map[string]*ecdsa.PublicKey
	fetchedAt time.Time
}

// NewActorJWTVerifier builds a fail-closed ES256 ActorJWT verifier.
func NewActorJWTVerifier(cfg ActorJWTVerifierConfig) (*ActorJWTVerifier, error) {
	if strings.TrimSpace(cfg.RequiredAudience) == "" {
		return nil, errors.New("required audience must be configured")
	}
	issuer := strings.TrimRight(strings.TrimSpace(cfg.Issuer), "/")
	if issuer == "" {
		issuer = DefaultIDPIssuer
	}
	jwksURL := strings.TrimSpace(cfg.JWKSURL)
	if jwksURL == "" {
		jwksURL = issuer + "/openid/v1/jwks"
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		if cfg.CAFile != "" {
			parsedURL, err := url.Parse(jwksURL)
			if err != nil {
				return nil, fmt.Errorf("parse JWKS URL: %w", err)
			}
			caLoader, err := NewCABundleLoader(cfg.CAFile)
			if err != nil {
				return nil, fmt.Errorf("load JWKS CA bundle: %w", err)
			}
			dialTLS, err := NewDynamicDialTLSContext(parsedURL.Hostname(), caLoader, nil)
			if err != nil {
				return nil, fmt.Errorf("configure JWKS TLS: %w", err)
			}
			transport.DialTLSContext = dialTLS
		}
		httpClient = &http.Client{
			Timeout:   10 * time.Second,
			Transport: transport,
		}
	}

	cacheTTL := cfg.CacheTTL
	if cacheTTL <= 0 {
		cacheTTL = 5 * time.Minute
	}
	minRefresh := cfg.MinRefreshInterval
	if minRefresh < 0 {
		minRefresh = 0
	} else if minRefresh == 0 {
		minRefresh = 5 * time.Second
	}
	clockSkew := cfg.ClockSkew
	if clockSkew <= 0 {
		clockSkew = 30 * time.Second
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &ActorJWTVerifier{
		issuer:             issuer,
		jwksURL:            jwksURL,
		requiredAudience:   cfg.RequiredAudience,
		httpClient:         httpClient,
		cacheTTL:           cacheTTL,
		minRefreshInterval: minRefresh,
		clockSkew:          clockSkew,
		now:                nowFn,
		keys:               make(map[string]*ecdsa.PublicKey),
	}, nil
}

// ExtractBearerToken extracts a raw JWT from an Authorization: Bearer <token> header.
func ExtractBearerToken(authHeader string) (string, error) {
	parts := strings.SplitN(strings.TrimSpace(authHeader), " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", errors.New("missing Bearer authorization header")
	}
	tok := strings.TrimSpace(parts[1])
	if tok == "" {
		return "", errors.New("empty Bearer token")
	}
	return tok, nil
}

// Verify performs the mandatory fail-closed validation sequence on an ActorJWT:
//  1. Header alg MUST be "ES256" only.
//  2. ECDSA P-256 signature MUST verify against matching kid in JWKS.
//  3. iss MUST exactly match configured issuer.
//  4. exp MUST be present and strictly in the future; nbf (if set) <= now + skew.
//  5. aud MUST contain RequiredAudience.
//  6. sub MUST start with "actor/" (explicitly rejecting "worker-for-actor/").
//  7. actor.ate.dev MUST provide atespace, actorName, actorUID consistent with sub.
func (v *ActorJWTVerifier) Verify(ctx context.Context, rawToken string) (*ActorJWTClaims, error) {
	if v == nil {
		return nil, errors.New("ActorJWTVerifier is not configured")
	}
	parts := strings.Split(rawToken, ".")
	if len(parts) != 3 {
		return nil, errors.New("invalid JWT format")
	}

	// 1. Header algorithm check (ES256 ONLY).
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errors.New("invalid JWT header encoding")
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		return nil, errors.New("malformed JWT header")
	}
	if hdr.Alg != "ES256" {
		return nil, fmt.Errorf("disallowed JWT alg %q (ES256 required)", hdr.Alg)
	}

	// 2. Cryptographic signature verification against JWKS.
	pub, err := v.getKey(ctx, hdr.Kid)
	if err != nil {
		return nil, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		return nil, errors.New("invalid ES256 JWT signature")
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r := new(big.Int).SetBytes(sig[:32])
	s := new(big.Int).SetBytes(sig[32:])
	if !ecdsa.Verify(pub, digest[:], r, s) {
		return nil, errors.New("invalid ES256 JWT signature")
	}

	// Parse payload claims.
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("invalid JWT payload encoding")
	}
	var rawClaims map[string]any
	if err := json.Unmarshal(payloadBytes, &rawClaims); err != nil {
		return nil, errors.New("malformed JWT payload")
	}

	// 3. Exact issuer match.
	iss, _ := rawClaims["iss"].(string)
	if strings.TrimRight(iss, "/") != v.issuer {
		return nil, fmt.Errorf("JWT issuer mismatch: got %q, want %q", iss, v.issuer)
	}

	// 4. Timestamps (exp required, nbf bounded by clock skew).
	now := v.now()
	expUnix, ok := parseNumericClaim(rawClaims["exp"])
	if !ok {
		return nil, errors.New("JWT missing exp claim")
	}
	expTime := time.Unix(expUnix, 0)
	if !now.Before(expTime) {
		return nil, errors.New("JWT is expired")
	}

	var nbfTime time.Time
	if rawNBF, hasNBF := rawClaims["nbf"]; hasNBF {
		nbfUnix, ok := parseNumericClaim(rawNBF)
		if !ok {
			return nil, errors.New("JWT has malformed nbf claim")
		}
		nbfTime = time.Unix(nbfUnix, 0)
		if nbfTime.After(now.Add(v.clockSkew)) {
			return nil, errors.New("JWT is not valid yet (nbf in future)")
		}
	}

	var iatTime time.Time
	if rawIAT, hasIAT := rawClaims["iat"]; hasIAT {
		if iatUnix, ok := parseNumericClaim(rawIAT); ok {
			iatTime = time.Unix(iatUnix, 0)
		}
	}

	// 5. Exact audience match.
	audiences, err := parseAudienceClaim(rawClaims["aud"])
	if err != nil {
		return nil, err
	}
	matchedAud := false
	for _, aud := range audiences {
		if aud == v.requiredAudience {
			matchedAud = true
			break
		}
	}
	if !matchedAud {
		return nil, fmt.Errorf("JWT audience %v does not include required %q", audiences, v.requiredAudience)
	}

	// 6. Subject prefix check: MUST start with "actor/", NEVER "worker-for-actor/".
	sub, _ := rawClaims["sub"].(string)
	if strings.HasPrefix(sub, workerActorSubjectPrefix) {
		return nil, errors.New("worker-for-actor JWT is not accepted as an actor identity")
	}
	if !strings.HasPrefix(sub, actorSubjectPrefix) {
		return nil, fmt.Errorf("invalid actor JWT subject %q (must begin with %q)", sub, actorSubjectPrefix)
	}
	if _, hasWorkerClaim := rawClaims[workerClaimNamespace]; hasWorkerClaim {
		return nil, errors.New("worker-for-actor claim is not accepted as an actor identity")
	}

	// 7. Structured actor.ate.dev claim extraction and consistency check.
	actorObj, ok := rawClaims[actorClaimNamespace].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("JWT missing structured %q claim", actorClaimNamespace)
	}
	atespace, _ := actorObj["atespace"].(string)
	actorName, _ := actorObj["actorName"].(string)
	actorUID, _ := actorObj["actorUID"].(string)
	if atespace == "" || actorName == "" || actorUID == "" {
		return nil, fmt.Errorf("JWT %q claim missing atespace, actorName, or actorUID", actorClaimNamespace)
	}
	expectedSub := actorSubjectPrefix + atespace + "/" + actorName
	if sub != expectedSub {
		return nil, fmt.Errorf("JWT subject %q does not match %q", sub, expectedSub)
	}

	jti, _ := rawClaims["jti"].(string)
	return &ActorJWTClaims{
		Issuer:    iss,
		Subject:   sub,
		Audiences: audiences,
		JTI:       jti,
		Atespace:  atespace,
		ActorName: actorName,
		ActorUID:  actorUID,
		ExpiresAt: expTime,
		NotBefore: nbfTime,
		IssuedAt:  iatTime,
	}, nil
}

func (v *ActorJWTVerifier) getKey(ctx context.Context, kid string) (*ecdsa.PublicKey, error) {
	now := v.now()
	v.mu.RLock()
	expired := v.fetchedAt.IsZero() || now.Sub(v.fetchedAt) >= v.cacheTTL
	key, found := v.lookupLocked(kid)
	recentlyFetched := !v.fetchedAt.IsZero() && now.Sub(v.fetchedAt) < v.minRefreshInterval
	v.mu.RUnlock()

	if found && !expired {
		return key, nil
	}

	// Rate-limit cache-miss refreshes to protect ate-idp-server from unknown-kid DoS.
	if !found && recentlyFetched && !expired {
		return nil, fmt.Errorf("JWKS key %q not found", kid)
	}

	if err := v.refresh(ctx); err != nil {
		// Fall back to cached key only if it was already present (transient IDP blip).
		if found {
			return key, nil
		}
		return nil, err
	}

	v.mu.RLock()
	defer v.mu.RUnlock()
	if key, found := v.lookupLocked(kid); found {
		return key, nil
	}
	return nil, fmt.Errorf("JWKS key %q not found", kid)
}

func (v *ActorJWTVerifier) lookupLocked(kid string) (*ecdsa.PublicKey, bool) {
	if kid != "" {
		k, ok := v.keys[kid]
		return k, ok
	}
	if len(v.keys) == 1 {
		for _, only := range v.keys {
			return only, true
		}
	}
	return nil, false
}

func (v *ActorJWTVerifier) refresh(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.jwksURL, nil)
	if err != nil {
		return fmt.Errorf("build JWKS request: %w", err)
	}
	resp, err := v.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetch JWKS %q: %w", v.jwksURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch JWKS %q: HTTP %d", v.jwksURL, resp.StatusCode)
	}

	var doc struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			Alg string `json:"alg"`
			Use string `json:"use"`
			Crv string `json:"crv"`
			X   string `json:"x"`
			Y   string `json:"y"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&doc); err != nil {
		return fmt.Errorf("decode JWKS: %w", err)
	}

	parsed := make(map[string]*ecdsa.PublicKey, len(doc.Keys))
	for _, jk := range doc.Keys {
		if jk.Use != "" && jk.Use != "sig" {
			continue
		}
		if jk.Alg != "" && jk.Alg != "ES256" {
			continue
		}
		if jk.Kty != "EC" || jk.Crv != "P-256" {
			continue
		}
		pub, err := parseP256JWK(jk.X, jk.Y)
		if err != nil {
			continue
		}
		parsed[jk.Kid] = pub
	}

	v.mu.Lock()
	v.keys = parsed
	v.fetchedAt = v.now()
	v.mu.Unlock()
	return nil
}

func parseP256JWK(xB64, yB64 string) (*ecdsa.PublicKey, error) {
	xb, err := base64.RawURLEncoding.DecodeString(xB64)
	if err != nil || len(xb) == 0 || len(xb) > 32 {
		return nil, errors.New("invalid P-256 x coordinate")
	}
	yb, err := base64.RawURLEncoding.DecodeString(yB64)
	if err != nil || len(yb) == 0 || len(yb) > 32 {
		return nil, errors.New("invalid P-256 y coordinate")
	}

	// Validate point lies on P-256 via crypto/ecdh uncompressed encoding.
	var uncompressed [65]byte
	uncompressed[0] = 0x04
	copy(uncompressed[1+(32-len(xb)):33], xb)
	copy(uncompressed[33+(32-len(yb)):65], yb)
	if _, err := ecdh.P256().NewPublicKey(uncompressed[:]); err != nil {
		return nil, fmt.Errorf("invalid P-256 point: %w", err)
	}

	return &ecdsa.PublicKey{
		Curve: elliptic.P256(),
		X:     new(big.Int).SetBytes(xb),
		Y:     new(big.Int).SetBytes(yb),
	}, nil
}

func parseNumericClaim(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	default:
		return 0, false
	}
}

func parseAudienceClaim(v any) ([]string, error) {
	switch a := v.(type) {
	case string:
		if a == "" {
			return nil, errors.New("JWT aud claim is empty")
		}
		return []string{a}, nil
	case []any:
		out := make([]string, 0, len(a))
		for _, item := range a {
			s, ok := item.(string)
			if !ok || s == "" {
				return nil, errors.New("JWT aud claim contains non-string entry")
			}
			out = append(out, s)
		}
		if len(out) == 0 {
			return nil, errors.New("JWT aud claim is empty")
		}
		return out, nil
	default:
		return nil, errors.New("JWT missing aud claim")
	}
}
