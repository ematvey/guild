package auth

import (
	"slices"
	"testing"
	"time"

	"guild.dev/server/internal/config"
	"guild.dev/server/internal/crypto"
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
