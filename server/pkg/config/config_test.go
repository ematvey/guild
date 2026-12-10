package config

import (
	"strings"
	"testing"
)

func baseEnv() map[string]string {
	return map[string]string{
		"GUILD_DATABASE_URL":   "postgres://guild:guild@localhost:5432/guild",
		"GUILD_MASTER_KEY_HEX": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"GUILD_JWT_SECRET":     "super-secret-jwt-key-for-tests",
	}
}

func mapLookup(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := LoadFrom(mapLookup(baseEnv()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.BindAddr != DefaultBindAddr || cfg.BindPort != 8080 {
		t.Fatalf("unexpected bind addr: %s (%d)", cfg.BindAddr, cfg.BindPort)
	}
	if cfg.OIDCRolesClaim != "realm_access.roles" {
		t.Fatalf("unexpected roles claim: %q", cfg.OIDCRolesClaim)
	}
	if cfg.OIDCAdminRole != "guild-admin" {
		t.Fatalf("unexpected admin role: %q", cfg.OIDCAdminRole)
	}
	if cfg.OIDCGroupsClaim != "groups" {
		t.Fatalf("unexpected groups claim: %q", cfg.OIDCGroupsClaim)
	}
	if cfg.OrgName != "Guild" {
		t.Fatalf("unexpected org name: %q", cfg.OrgName)
	}
	if cfg.RemoteImages != RemoteImagesAuto {
		t.Fatalf("unexpected remote images: %q", cfg.RemoteImages)
	}
	if !cfg.TracePayloads || !cfg.OTLPTraceUserEmail {
		t.Fatalf("expected trace payloads and email enabled by default")
	}
}

func TestLoadMissingRequired(t *testing.T) {
	for _, key := range []string{"GUILD_DATABASE_URL", "GUILD_JWT_SECRET", "GUILD_MASTER_KEY_HEX"} {
		env := baseEnv()
		delete(env, key)
		if _, err := LoadFrom(mapLookup(env)); err == nil || !strings.Contains(err.Error(), key) {
			t.Fatalf("expected error mentioning %s, got %v", key, err)
		}
	}
}

func TestLoadPartialOIDCFails(t *testing.T) {
	env := baseEnv()
	env["GUILD_OIDC_ISSUER"] = "https://idp.example.com/realms/guild"
	if _, err := LoadFrom(mapLookup(env)); err == nil {
		t.Fatal("expected partial OIDC config to fail")
	}

	env["GUILD_OIDC_CLIENT_ID"] = "guild-client"
	if _, err := LoadFrom(mapLookup(env)); err == nil {
		t.Fatal("expected missing client secret to fail")
	}

	env["GUILD_OIDC_CLIENT_SECRET"] = "client-secret"
	cfg, err := LoadFrom(mapLookup(env))
	if err != nil {
		t.Fatalf("expected valid OIDC config, got %v", err)
	}
	if cfg.OIDC == nil || cfg.OIDC.Issuer != "https://idp.example.com/realms/guild" {
		t.Fatalf("unexpected OIDC config: %+v", cfg.OIDC)
	}
}

func TestLoadPlaceholderSecretsRejectedUnlessDevMode(t *testing.T) {
	env := baseEnv()
	env["GUILD_JWT_SECRET"] = "change-me"
	if _, err := LoadFrom(mapLookup(env)); err == nil {
		t.Fatal("expected placeholder JWT secret to be rejected in non-dev mode")
	}
	env["GUILD_DEV_MODE"] = "1"
	if _, err := LoadFrom(mapLookup(env)); err != nil {
		t.Fatalf("expected placeholder allowed in dev mode, got %v", err)
	}
}
