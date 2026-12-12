package auth

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
)

// IDTokenClaims holds validated claims decoded from an OIDC ID token.
type IDTokenClaims struct {
	Raw       map[string]any
	Issuer    string
	Subject   string
	ExpiresAt time.Time
}

// ParseAndValidateIDToken decodes the JWT payload of an ID token received directly from
// the configured OIDC token endpoint and validates iss, sub, aud, azp, and exp.
func ParseAndValidateIDToken(oidcCfg *config.OIDCConfig, token string, minExp time.Time) (*IDTokenClaims, error) {
	if token == "" || len(token) > 16384 {
		return nil, errUnauthorized("identity provider did not return a valid ID token")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return nil, errUnauthorized("identity provider did not return a valid ID token")
	}
	payloadBytes, err := crypto.Base64URLDecode(parts[1])
	if err != nil {
		return nil, errUnauthorized("identity provider did not return a valid ID token")
	}
	var claims map[string]any
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return nil, errUnauthorized("identity provider did not return a valid ID token")
	}

	iss, _ := claims["iss"].(string)
	sub, _ := claims["sub"].(string)
	expNum, hasExp := claims["exp"].(float64)
	if strings.TrimRight(iss, "/") != strings.TrimRight(oidcCfg.Issuer, "/") {
		return nil, errUnauthorized("identity provider returned mismatched issuer in ID token")
	}
	if sub == "" {
		return nil, errUnauthorized("identity provider returned missing subject in ID token")
	}
	if !validAudience(claims["aud"], claims["azp"], oidcCfg.ClientID) {
		return nil, errUnauthorized("identity provider returned mismatched audience in ID token")
	}
	if !hasExp || int64(expNum) <= minExp.Unix() {
		return nil, errUnauthorized("identity provider returned an expired ID token")
	}

	return &IDTokenClaims{
		Raw:       claims,
		Issuer:    iss,
		Subject:   sub,
		ExpiresAt: time.Unix(int64(expNum), 0).UTC(),
	}, nil
}

func validAudience(aud any, azp any, clientID string) bool {
	if azp != nil {
		azpStr, ok := azp.(string)
		if !ok || azpStr != clientID {
			return false
		}
	}
	switch v := aud.(type) {
	case string:
		return v == clientID
	case []any:
		if len(v) == 0 {
			return false
		}
		if len(v) == 1 {
			s, ok := v[0].(string)
			return ok && s == clientID
		}
		// Multi-audience token is allowed only when azp equals clientID and clientID is in aud.
		azpStr, _ := azp.(string)
		if azpStr != clientID {
			return false
		}
		for _, item := range v {
			if s, ok := item.(string); ok && s == clientID {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// ParseAccessTokenClaims best-effort decodes claims from a JWT access_token returned
// directly by the configured OIDC token endpoint (Keycloak's default `roles` client scope
// places `realm_access.roles` in access_token rather than id_token/userinfo). Returns nil
// for opaque access tokens or when issuer, subject, authorized party, or expiry fail checks.
func ParseAccessTokenClaims(oidcCfg *config.OIDCConfig, token, expectedSub string, minExp time.Time) map[string]any {
	if oidcCfg == nil || token == "" || len(token) > 32768 || expectedSub == "" {
		return nil
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return nil
	}
	payloadBytes, err := crypto.Base64URLDecode(parts[1])
	if err != nil {
		return nil
	}
	var claims map[string]any
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return nil
	}
	iss, _ := claims["iss"].(string)
	sub, _ := claims["sub"].(string)
	expNum, hasExp := claims["exp"].(float64)
	if strings.TrimRight(iss, "/") != strings.TrimRight(oidcCfg.Issuer, "/") {
		return nil
	}
	if sub != expectedSub {
		return nil
	}
	if azp, hasAzp := claims["azp"]; hasAzp {
		azpStr, ok := azp.(string)
		if !ok || azpStr != oidcCfg.ClientID {
			return nil
		}
	}
	if !hasExp || int64(expNum) <= minExp.Unix() {
		return nil
	}
	return claims
}

// ExtractAllRoles extracts, deduplicates, and sorts all OIDC roles from ID token, access token,
// and userinfo claims. It checks rolesClaim (default "realm_access.roles"), top-level "roles",
// "realm_access.roles", and "resource_access.<client>.roles" if present.
func ExtractAllRoles(rolesClaim string, sources ...map[string]any) []string {
	roles, _ := ExtractAllRolesWithPresence(rolesClaim, sources...)
	return roles
}

// ExtractAllRolesWithPresence extracts, deduplicates, and sorts all OIDC roles from token claims
// and reports whether any recognized roles claim was explicitly present (even if empty).
func ExtractAllRolesWithPresence(rolesClaim string, sources ...map[string]any) ([]string, bool) {
	if rolesClaim == "" {
		rolesClaim = config.DefaultOIDCRolesClaim
	}
	seen := make(map[string]struct{})
	roles := make([]string, 0)
	foundClaim := false
	add := func(raw any) {
		if raw == nil {
			return
		}
		foundClaim = true
		for _, r := range extractStringSlice(raw) {
			clean := strings.TrimSpace(r)
			if clean == "" {
				continue
			}
			if _, dup := seen[clean]; !dup {
				seen[clean] = struct{}{}
				roles = append(roles, clean)
			}
		}
	}
	for _, src := range sources {
		if src == nil {
			continue
		}
		add(lookupClaimPath(src, rolesClaim))
		if rolesClaim != "roles" {
			add(src["roles"])
		}
		if rolesClaim != "realm_access.roles" {
			add(lookupClaimPath(src, "realm_access.roles"))
		}
		if ra, ok := src["resource_access"].(map[string]any); ok {
			for _, entry := range ra {
				if clientMap, ok := entry.(map[string]any); ok {
					add(clientMap["roles"])
				}
			}
		}
	}
	slices.Sort(roles)
	return roles, foundClaim
}

// ExtractRole determines the Guild role ("admin" or "member") from ID token, access token,
// and userinfo claims using rolesClaim (dot-separated, e.g. "realm_access.roles") and top-level "roles".
func ExtractRole(rolesClaim, adminRole string, sources ...map[string]any) string {
	if adminRole == "" {
		adminRole = config.DefaultOIDCAdminRole
	}
	for _, src := range sources {
		if src == nil {
			continue
		}
		if rolesClaim != "" {
			if slices.Contains(extractStringSlice(lookupClaimPath(src, rolesClaim)), adminRole) {
				return "admin"
			}
		}
		if rolesClaim != "roles" {
			if slices.Contains(extractStringSlice(src["roles"]), adminRole) {
				return "admin"
			}
		}
	}
	return "member"
}

// ExtractGroups extracts and normalizes group names from ID token and/or userinfo claims.
// Leading "/" characters are stripped (e.g. "/engineering" -> "engineering"), duplicates
// are removed, and empty values are ignored.
func ExtractGroups(groupsClaim string, sources ...map[string]any) ([]string, bool) {
	if groupsClaim == "" {
		groupsClaim = config.DefaultOIDCGroupsClaim
	}
	seen := make(map[string]struct{})
	var groups []string
	foundClaim := false

	for _, src := range sources {
		if src == nil {
			continue
		}
		raw := lookupClaimPath(src, groupsClaim)
		if raw == nil {
			continue
		}
		foundClaim = true
		for _, g := range extractStringSlice(raw) {
			name := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(g), "/"))
			if name == "" {
				continue
			}
			if _, dup := seen[name]; !dup {
				seen[name] = struct{}{}
				groups = append(groups, name)
			}
		}
	}
	slices.Sort(groups)
	return groups, foundClaim
}

func lookupClaimPath(claims map[string]any, path string) any {
	if claims == nil || path == "" {
		return nil
	}
	// Check exact key match first (in case claim literally contains dots).
	if v, ok := claims[path]; ok {
		return v
	}
	var current any = claims
	for _, seg := range strings.Split(path, ".") {
		m, ok := current.(map[string]any)
		if !ok {
			return nil
		}
		current, ok = m[seg]
		if !ok {
			return nil
		}
	}
	return current
}

func extractStringSlice(v any) []string {
	switch val := v.(type) {
	case []string:
		return val
	case []any:
		out := make([]string, 0, len(val))
		for _, item := range val {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case string:
		if val == "" {
			return nil
		}
		return []string{val}
	default:
		return nil
	}
}

func extractStringField(claims map[string]any, key string) string {
	if claims == nil {
		return ""
	}
	s, _ := claims[key].(string)
	return s
}

func extractBoolField(claims map[string]any, key string) bool {
	if claims == nil {
		return false
	}
	b, _ := claims[key].(bool)
	return b
}

// ExtractStringClaim resolves a trimmed string claim across ordered claim maps using
// dot-separated paths (with exact-key fallback for dotted claim names).
func ExtractStringClaim(claimPath, defaultPath string, sources ...map[string]any) string {
	val, _ := ExtractStringClaimWithSource(claimPath, defaultPath, sources...)
	return val
}

// ExtractStringClaimWithSource resolves a trimmed string claim across ordered claim maps using
// dot-separated paths (with exact-key fallback for dotted claim names) and returns both the
// claim value and the source map that supplied it.
func ExtractStringClaimWithSource(claimPath, defaultPath string, sources ...map[string]any) (string, map[string]any) {
	path := strings.TrimSpace(claimPath)
	if path == "" {
		path = defaultPath
	}
	if path == "" {
		return "", nil
	}
	for _, src := range sources {
		if src == nil {
			continue
		}
		raw := lookupClaimPath(src, path)
		if s, ok := raw.(string); ok {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				return trimmed, src
			}
		}
	}
	return "", nil
}

// ExtractBoolClaimWithPresence returns the boolean claim value for key from the first source
// that defines it (even when false), along with whether the claim key was present.
func ExtractBoolClaimWithPresence(key string, sources ...map[string]any) (bool, bool) {
	for _, src := range sources {
		if src == nil {
			continue
		}
		raw := lookupClaimPath(src, key)
		if raw == nil {
			continue
		}
		if b, ok := raw.(bool); ok {
			return b, true
		}
		return false, true
	}
	return false, false
}

// SecretFromPairingCode extracts the hex secret from "g1|<server_url>|<hex secret>".
func SecretFromPairingCode(code string) (string, error) {
	if !strings.HasPrefix(code, "g1|") {
		return "", fmt.Errorf("malformed pairing code")
	}
	rest := strings.TrimPrefix(code, "g1|")
	parts := strings.Split(rest, "|")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", fmt.Errorf("malformed pairing code")
	}
	secret := parts[1]
	for i := 0; i < len(secret); i++ {
		c := secret[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return "", fmt.Errorf("malformed pairing code")
		}
	}
	return secret, nil
}
