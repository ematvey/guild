package auth

import (
	"slices"
	"testing"
	"time"

	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
)

func TestExtractRoleAndGroups(t *testing.T) {
	claims := map[string]any{
		"realm_access": map[string]any{
			"roles": []any{"offline_access", "guild-admin"},
		},
		"groups": []any{"/engineering", " /finance ", "/engineering", "/", "/org/platform"},
	}
	if role := ExtractRole("realm_access.roles", "guild-admin", claims); role != "admin" {
		t.Fatalf("expected admin, got %q", role)
	}
	if role := ExtractRole("realm_access.roles", "other-admin", claims); role != "member" {
		t.Fatalf("expected member, got %q", role)
	}
	// Top-level roles fallback
	topClaims := map[string]any{"roles": []any{"guild-admin"}}
	if role := ExtractRole("realm_access.roles", "guild-admin", topClaims); role != "admin" {
		t.Fatalf("expected top-level roles fallback to grant admin, got %q", role)
	}

	groups, ok := ExtractGroups("groups", claims)
	if !ok {
		t.Fatal("expected groups claim found")
	}
	want := []string{"engineering", "finance", "org/platform"}
	if !slices.Equal(groups, want) {
		t.Fatalf("groups mismatch: got %v, want %v", groups, want)
	}
}

func TestExtractAllRoles(t *testing.T) {
	idClaims := map[string]any{
		"roles": []any{"mcp:hubspot", " offline_access ", ""},
	}
	accessClaims := map[string]any{
		"realm_access": map[string]any{
			"roles": []any{"guild-admin", "mcp:hubspot", "mcp:hubspot:extended"},
		},
		"resource_access": map[string]any{
			"guild-client": map[string]any{
				"roles": []any{"mcp:jira:personal", "mcp:hubspot"},
			},
			"account": map[string]any{
				"roles": []any{"manage-account"},
			},
		},
	}
	got := ExtractAllRoles("realm_access.roles", idClaims, accessClaims, nil)
	want := []string{
		"guild-admin",
		"manage-account",
		"mcp:hubspot",
		"mcp:hubspot:extended",
		"mcp:jira:personal",
		"offline_access",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ExtractAllRoles mismatch:\ngot:  %v\nwant: %v", got, want)
	}

	empty := ExtractAllRoles("", nil, map[string]any{})
	if empty == nil || len(empty) != 0 {
		t.Fatalf("expected empty non-nil slice, got %#v", empty)
	}
}

func TestParseAndValidateIDToken(t *testing.T) {
	cfg := &config.OIDCConfig{
		Issuer:   "https://idp.example.com/realms/guild",
		ClientID: "guild-client",
	}
	validTok, _ := crypto.SignHS256JWT("key", map[string]any{
		"iss": cfg.Issuer,
		"sub": "user-123",
		"aud": "guild-client",
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	parsed, err := ParseAndValidateIDToken(cfg, validTok, time.Now())
	if err != nil || parsed.Subject != "user-123" {
		t.Fatalf("expected valid ID token, got parsed=%v err=%v", parsed, err)
	}

	wrongAudTok, _ := crypto.SignHS256JWT("key", map[string]any{
		"iss": cfg.Issuer,
		"sub": "user-123",
		"aud": "other-client",
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	if _, err := ParseAndValidateIDToken(cfg, wrongAudTok, time.Now()); err == nil {
		t.Fatal("expected wrong audience to fail")
	}

	expiredTok, _ := crypto.SignHS256JWT("key", map[string]any{
		"iss": cfg.Issuer,
		"sub": "user-123",
		"aud": "guild-client",
		"exp": time.Now().Add(-time.Minute).Unix(),
	})
	if _, err := ParseAndValidateIDToken(cfg, expiredTok, time.Now()); err == nil {
		t.Fatal("expected expired ID token to fail")
	}
}

func TestSecretFromPairingCode(t *testing.T) {
	sec, err := SecretFromPairingCode("g1|https://guild.example.com|aabbccdd00112233")
	if err != nil || sec != "aabbccdd00112233" {
		t.Fatalf("unexpected pairing secret: %q err=%v", sec, err)
	}
	if _, err := SecretFromPairingCode("bad-code"); err == nil {
		t.Fatal("expected malformed code to fail")
	}
	if _, err := SecretFromPairingCode("g1|https://guild.example.com|not-hex!"); err == nil {
		t.Fatal("expected non-hex secret to fail")
	}
}

func TestParseAccessTokenClaims(t *testing.T) {
	cfg := &config.OIDCConfig{
		Issuer:   "https://idp.example.com/realms/guild",
		ClientID: "guild-client",
	}
	now := time.Now()

	// Keycloak default roles scope places realm_access.roles in access_token.
	accessTok, _ := crypto.SignHS256JWT("key", map[string]any{
		"iss": cfg.Issuer,
		"sub": "user-123",
		"azp": "guild-client",
		"exp": now.Add(time.Hour).Unix(),
		"realm_access": map[string]any{
			"roles": []any{"offline_access", "guild-admin"},
		},
		"groups": []any{"/platform"},
	})
	claims := ParseAccessTokenClaims(cfg, accessTok, "user-123", now)
	if claims == nil {
		t.Fatal("expected valid access token claims")
	}
	if role := ExtractRole("realm_access.roles", "guild-admin", map[string]any{"sub": "user-123"}, claims, nil); role != "admin" {
		t.Fatalf("expected admin role from access_token realm_access.roles, got %q", role)
	}
	if groups, ok := ExtractGroups("groups", map[string]any{"sub": "user-123"}, claims, nil); !ok || !slices.Equal(groups, []string{"platform"}) {
		t.Fatalf("expected [platform] from access_token groups, got %v ok=%v", groups, ok)
	}

	// Opaque token, mismatched sub, mismatched azp, wrong issuer, or expired token -> nil.
	if got := ParseAccessTokenClaims(cfg, "opaque-access-token", "user-123", now); got != nil {
		t.Fatalf("expected nil for opaque token, got %v", got)
	}
	if got := ParseAccessTokenClaims(cfg, accessTok, "other-user", now); got != nil {
		t.Fatalf("expected nil for mismatched sub, got %v", got)
	}
	wrongAzp, _ := crypto.SignHS256JWT("key", map[string]any{
		"iss": cfg.Issuer,
		"sub": "user-123",
		"azp": "other-client",
		"exp": now.Add(time.Hour).Unix(),
	})
	if got := ParseAccessTokenClaims(cfg, wrongAzp, "user-123", now); got != nil {
		t.Fatalf("expected nil for mismatched azp, got %v", got)
	}
	expired, _ := crypto.SignHS256JWT("key", map[string]any{
		"iss": cfg.Issuer,
		"sub": "user-123",
		"azp": "guild-client",
		"exp": now.Add(-time.Minute).Unix(),
	})
	if got := ParseAccessTokenClaims(cfg, expired, "user-123", now); got != nil {
		t.Fatalf("expected nil for expired access token, got %v", got)
	}
}

func TestExtractBoolClaimWithPresenceDoesNotFallThroughFalse(t *testing.T) {
	userinfo := map[string]any{"email": "a@example.com", "email_verified": false}
	idToken := map[string]any{"email": "a@example.com", "email_verified": true}

	val, present := ExtractBoolClaimWithPresence("email_verified", userinfo, idToken)
	if !present || val {
		t.Fatalf("expected (false, true) without falling through to id_token, got (%v, %v)", val, present)
	}

	// When userinfo omits email_verified, falls through to id_token.
	userinfoNoKey := map[string]any{"email": "a@example.com"}
	val, present = ExtractBoolClaimWithPresence("email_verified", userinfoNoKey, idToken)
	if !present || !val {
		t.Fatalf("expected (true, true) from id_token when userinfo omits key, got (%v, %v)", val, present)
	}

	// Non-boolean value in first source is treated as present+false (no fallthrough).
	userinfoStr := map[string]any{"email_verified": "false"}
	val, present = ExtractBoolClaimWithPresence("email_verified", userinfoStr, idToken)
	if !present || val {
		t.Fatalf("expected (false, true) for non-bool claim in first source, got (%v, %v)", val, present)
	}

	// ExtractStringClaimWithSource returns the exact winning source map.
	gotEmail, src := ExtractStringClaimWithSource("", "email", userinfoNoKey, idToken)
	if gotEmail != "a@example.com" || &src == nil || src["email_verified"] != nil {
		t.Fatalf("expected email from userinfoNoKey, got email=%q src=%v", gotEmail, src)
	}
}
