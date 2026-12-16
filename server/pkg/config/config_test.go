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

func TestLoadSubstrateConfig(t *testing.T) {
	cfg, err := LoadFrom(mapLookup(baseEnv()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Substrate.Atespace != DefaultAtespace {
		t.Fatalf("unexpected atespace: %q", cfg.Substrate.Atespace)
	}
	if cfg.Substrate.WorkerPoolName != DefaultWorkerPoolName || cfg.Substrate.WorkerPoolNamespace != DefaultWorkerPoolNS {
		t.Fatalf("unexpected worker pool: %+v", cfg.Substrate)
	}
	if cfg.Substrate.ActorJWTIssuer != DefaultActorJWTIssuer || cfg.Substrate.ActorJWTJWKSURL != DefaultActorJWTJWKSURL || cfg.Substrate.ActorJWTAudience != DefaultActorJWTAudience {
		t.Fatalf("unexpected actor jwt defaults: %+v", cfg.Substrate)
	}
	if cfg.Substrate.GuildInternalHost != DefaultGuildInternalHost || cfg.Substrate.GuildInternalPort != DefaultGuildInternalPort {
		t.Fatalf("unexpected internal host/port: %+v", cfg.Substrate)
	}
	if cfg.Substrate.GuildGatewayHost != DefaultGuildGatewayHost || cfg.Substrate.GuildGatewayPort != DefaultGuildGatewayPort {
		t.Fatalf("unexpected gateway host/port: %+v", cfg.Substrate)
	}

	env := baseEnv()
	env["GUILD_SUBSTRATE_API_ADDR"] = "dns:///api.ate-system.svc:443"
	env["GUILD_SUBSTRATE_ROUTER_ADDR"] = "atenet-router.ate-system.svc:443"
	env["GUILD_SUBSTRATE_CLIENT_CERT_FILE"] = "/run/podidentity.podcert.ate.dev/credential-bundle.pem"
	env["GUILD_SUBSTRATE_SERVER_CA_FILE"] = "/run/servicedns.podcert.ate.dev/trust-bundle.pem"
	env["GUILD_HARNESS_GENERAL_IMAGE"] = "ghcr.io/guild/harness-general@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	env["GUILD_HARNESS_PRIME_IMAGE"] = "ghcr.io/guild/harness-prime@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	env["GUILD_DEFAULT_MODEL_ROUTE"] = "claude-sonnet-4-5"
	cfg2, err := LoadFrom(mapLookup(env))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg2.Substrate.APIAddr != "dns:///api.ate-system.svc:443" ||
		cfg2.Substrate.ActorJWTCAFile != "/run/servicedns.podcert.ate.dev/trust-bundle.pem" ||
		cfg2.Substrate.DefaultModelRoute != "claude-sonnet-4-5" {
		t.Fatalf("unexpected substrate config: %+v", cfg2.Substrate)
	}
}

func TestRestateRuntimeConfig(t *testing.T) {
	env := baseEnv()
	env["GUILD_RESTATE_INGRESS_URL"] = "http://restate.example.test/"
	env["GUILD_WORKER_INTERNAL_URL"] = "http://worker.example.test/"
	env["GUILD_GATEWAY_INTERNAL_KEY"] = "gateway-fixture"
	env["GUILD_HARNESS_GENERAL_IMAGE"] = "registry.example.test/general"

	cfg, err := LoadFrom(mapLookup(env))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RestateIngressURL != "http://restate.example.test" || cfg.WorkerInternalURL != "http://worker.example.test" {
		t.Fatalf("unexpected Restate endpoints: %q, %q", cfg.RestateIngressURL, cfg.WorkerInternalURL)
	}
	if cfg.InternalKey != env["GUILD_GATEWAY_INTERNAL_KEY"] || cfg.SandboxImage != env["GUILD_HARNESS_GENERAL_IMAGE"] {
		t.Fatal("missing Restate compatibility defaults")
	}

	env["GUILD_INTERNAL_KEY"] = "worker-fixture"
	env["GUILD_SANDBOX_IMAGE"] = "registry.example.test/sandbox"
	cfg, err = LoadFrom(mapLookup(env))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.InternalKey != env["GUILD_INTERNAL_KEY"] || cfg.SandboxImage != env["GUILD_SANDBOX_IMAGE"] {
		t.Fatal("Restate configuration did not override compatibility defaults")
	}
}
