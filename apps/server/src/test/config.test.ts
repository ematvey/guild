import path from "node:path";
import { describe, expect, it } from "vitest";
import {
  DEFAULT_BIND_ADDR,
  DEFAULT_FARO_URL,
  DEFAULT_LOG_LEVEL,
  GUILD_TS_SERVER_VERSION,
  loadConfig,
} from "../config.js";

describe("loadConfig", () => {
  it("loads OIDC from complete deployment settings and preserves issuer paths", () => {
    const base = { GUILD_MASTER_KEY_HEX: "00".repeat(32), GUILD_JWT_SECRET: "test-secret" };
    expect(loadConfig(base).oidc).toBeUndefined();
    expect(() => loadConfig({ ...base, GUILD_OIDC_ISSUER: "https://idp.example.test" })).toThrow(/OIDC requires/);
    const env = {
      ...base,
      GUILD_OIDC_ISSUER: "https://idp.example.test/realms/example/",
      GUILD_OIDC_CLIENT_ID: "guild",
      GUILD_OIDC_CLIENT_SECRET: "fixture-secret",
    };
    expect(loadConfig(env).oidc).toEqual({
      issuer: "https://idp.example.test/realms/example",
      clientId: "guild",
      clientSecret: "fixture-secret",
    });
    expect(() => loadConfig({ ...env, GUILD_OIDC_ISSUER: "http://idp.example.test" })).toThrow(/HTTPS issuer/);
  });

  it("validates the deployment remote-image policy", () => {
    const base = { GUILD_MASTER_KEY_HEX: "00".repeat(32), GUILD_JWT_SECRET: "test-secret" };
    expect(loadConfig({ ...base, GUILD_REMOTE_IMAGES: "never" }).remoteImages).toBe("never");
    expect(() => loadConfig({ ...base, GUILD_REMOTE_IMAGES: "sometimes" })).toThrow(/GUILD_REMOTE_IMAGES/);
  });

  it("validates deployment-owned kagent mappings", () => {
    const base = { GUILD_MASTER_KEY_HEX: "00".repeat(32), GUILD_JWT_SECRET: "test-secret" };
    const id = "00000000-0000-4000-8000-000000000001";
    const cfg = loadConfig({ ...base, GUILD_KAGENT_AGENTS: JSON.stringify({ [id]: "kagent/specialist" }) });
    expect(cfg.kagent.agents.get(id)).toBe("kagent/specialist");
    expect(() => loadConfig({ ...base, GUILD_KAGENT_AGENTS: JSON.stringify({ [id]: "https://example.test" }) })).toThrow(/Agent IDs/);
  });

  it("allows deployments to opt out of OTLP email enrichment", () => {
    const cfg = loadConfig({
      GUILD_MASTER_KEY_HEX: "00".repeat(32),
      GUILD_JWT_SECRET: "s",
      GUILD_OTLP_TRACE_USER_EMAIL: "0",
    });
    expect(cfg.otlpTraceUserEmail).toBe(false);
  });

  it("uses defaults on empty env", () => {
    const cfg = loadConfig({ GUILD_MASTER_KEY_HEX: "00".repeat(32), GUILD_JWT_SECRET: "s" });
    expect(cfg).toEqual({
      kagent: { url: "http://kagent-controller.kagent.svc.cluster.local:8083", personalAgent: "kagent/guild-assistant", agents: new Map() },
      remoteImages: "auto",
      serverVersion: GUILD_TS_SERVER_VERSION,
      bindHost: "0.0.0.0",
      bindPort: 8080,
      logLevel: "info",
      databaseUrl: "postgres://guild:guild@localhost:5432/guild",
      masterKeyHex: "00".repeat(32),
      jwtSecret: "s",
      s3Url: "http://localhost:9000",
      s3Bucket: "guild",
      s3AccessKeyId: "minioadmin",
      s3SecretAccessKey: "minioadmin",
      apiUrl: "http://localhost:8080",
      releaseRepository: null,
      clickhouseUrl: "http://localhost:8123",
      clickhouseDatabase: "guild",
      clickhouseUser: "",
      clickhousePassword: "",
      internalKey: null,
      selfBaseUrl: "http://127.0.0.1:8080",
      faroUrl: DEFAULT_FARO_URL,
      webDistDir: path.resolve(process.cwd(), "../desktop/dist"),
      controlDistDir: path.resolve(process.cwd(), "../control-center/dist"),
      poolMax: 10,
      dataDir: path.resolve("./data"),
      agentWorkspaceRoot: "/workspaces",
      agentWorkspaceWriteRoot: "/workspaces",
      allowShellTools: false,
      sandbox: { mode: "inprocess-unsafe" },
      approvalTimeoutMs: 300_000,
      clientToolTimeoutMs: 300_000,
      retryBaseDelayMs: 2_000,
      idpRecheckSeconds: 900,
      execPolicyRulesPath: null,
      tracePayloads: true,
      otlpTraceUserEmail: true,
      sandboxRoot: "/tmp/guild-sandboxes",
      agentsScheduler: false,
      agentMaxDepth: 3,
      agentMaxChildrenPerNode: 16,
    });
    expect(DEFAULT_BIND_ADDR).toBe("0.0.0.0:8080");
    expect(DEFAULT_LOG_LEVEL).toBe("info");
  });

  it("refuses a numeric setting that is not a positive integer", () => {
    const base = { GUILD_MASTER_KEY_HEX: "00".repeat(32), GUILD_JWT_SECRET: "s" };
    for (const name of [
      "GUILD_POOL_MAX",
      "GUILD_APPROVAL_TIMEOUT_MS",
      "GUILD_CLIENT_TOOL_TIMEOUT_MS",
      "GUILD_RETRY_BASE_DELAY_MS",
    ]) {
      for (const value of ["abc", "0", "-5", "2.5"]) {
        expect(() => loadConfig({ ...base, [name]: value }), `${name}=${value}`).toThrow(name);
      }
    }
    expect(loadConfig({ ...base, GUILD_POOL_MAX: "7", GUILD_APPROVAL_TIMEOUT_MS: "" })).toMatchObject({
      poolMax: 7,
      approvalTimeoutMs: 300_000,
    });
  });

  it("reads the IdP recheck interval, where zero means off", () => {
    const base = { GUILD_MASTER_KEY_HEX: "00".repeat(32), GUILD_JWT_SECRET: "s" };
    expect(loadConfig({ ...base, GUILD_IDP_RECHECK_SECONDS: "0" }).idpRecheckSeconds).toBe(0);
    expect(loadConfig({ ...base, GUILD_IDP_RECHECK_SECONDS: "60" }).idpRecheckSeconds).toBe(60);
    expect(loadConfig(base).idpRecheckSeconds).toBe(900);
    for (const value of ["abc", "-5", "2.5"]) {
      expect(() => loadConfig({ ...base, GUILD_IDP_RECHECK_SECONDS: value }), value).toThrow(
        "GUILD_IDP_RECHECK_SECONDS",
      );
    }
  });

  it("resolves the sandbox mode", () => {
    const base = { GUILD_MASTER_KEY_HEX: "11".repeat(32), GUILD_JWT_SECRET: "s" };
    const runner = loadConfig({
      ...base,
      GUILD_SANDBOX_RUNNER_URL: "http://sandbox-runner:8090/",
      GUILD_SANDBOX_RUNNER_TOKEN: "t".repeat(32),
    });
    expect(runner.sandbox).toEqual({
      mode: "runner",
      runnerUrl: "http://sandbox-runner:8090",
      runnerToken: "t".repeat(32),
    });
    expect(runner.allowShellTools).toBe(true);
    expect(
      loadConfig({
        ...base,
        GUILD_SANDBOX_RUNNER_URL: "http://r:1",
        GUILD_SANDBOX_RUNNER_TOKEN: "t".repeat(32),
        GUILD_ALLOW_SHELL_TOOLS: "0",
      }).allowShellTools,
    ).toBe(false);
    expect(() => loadConfig({ ...base, NODE_ENV: "production" })).toThrow(/GUILD_SANDBOX/);
    expect(() => loadConfig({ ...base, NODE_ENV: "production", GUILD_SANDBOX: "inprocess-unsafe" })).toThrow(/refused/);
    expect(() => loadConfig({ ...base, GUILD_SANDBOX_RUNNER_URL: "http://r:1" })).toThrow(/TOKEN/);
    expect(() => loadConfig({ ...base, GUILD_SANDBOX: "yolo" })).toThrow(/GUILD_SANDBOX/);
  });

  it("captures trace payloads unless GUILD_TRACE_PAYLOADS=0", () => {
    const base = { GUILD_MASTER_KEY_HEX: "11".repeat(32), GUILD_JWT_SECRET: "s" };
    expect(loadConfig(base).tracePayloads).toBe(true);
    expect(loadConfig({ ...base, GUILD_TRACE_PAYLOADS: "0" }).tracePayloads).toBe(false);
    expect(loadConfig({ ...base, GUILD_TRACE_PAYLOADS: "1" }).tracePayloads).toBe(true);
  });

  it("reads GUILD_BIND_ADDR and GUILD_LOG_LEVEL", () => {
    const cfg = loadConfig({
      GUILD_BIND_ADDR: "127.0.0.1:9090",
      GUILD_LOG_LEVEL: "debug",
      GUILD_MASTER_KEY_HEX: "11".repeat(32),
      GUILD_JWT_SECRET: "s",
    });
    expect(cfg.bindHost).toBe("127.0.0.1");
    expect(cfg.bindPort).toBe(9090);
    expect(cfg.logLevel).toBe("debug");
    expect(
      loadConfig({
        GUILD_MASTER_KEY_HEX: "11".repeat(32),
        GUILD_JWT_SECRET: "s",
        GUILD_AGENT_WORKSPACE_ROOT: "/mnt/agents",
      }).agentWorkspaceRoot,
    ).toBe("/mnt/agents");
  });

  it("parses IPv6-style bind addrs ([::]:8080)", () => {
    const cfg = loadConfig({
      GUILD_BIND_ADDR: "[::]:8080",
      GUILD_MASTER_KEY_HEX: "00".repeat(32),
      GUILD_JWT_SECRET: "s",
    });
    expect(cfg.bindHost).toBe("[::]");
    expect(cfg.bindPort).toBe(8080);
  });

  it("rejects invalid bind addrs", () => {
    expect(() => loadConfig({ GUILD_BIND_ADDR: "no-port" })).toThrow(/missing port/);
    expect(() => loadConfig({ GUILD_BIND_ADDR: ":8080" })).toThrow(/missing host/);
    expect(() => loadConfig({ GUILD_BIND_ADDR: "0.0.0.0:99999" })).toThrow(/invalid port/);
  });

  it("requires the master key and JWT secret, and validates the key", () => {
    expect(() => loadConfig({})).toThrow(/GUILD_MASTER_KEY_HEX/);
    expect(() => loadConfig({ GUILD_MASTER_KEY_HEX: "00".repeat(32) })).toThrow(/GUILD_JWT_SECRET/);
    expect(() => loadConfig({ GUILD_MASTER_KEY_HEX: "zz".repeat(32), GUILD_JWT_SECRET: "s" })).toThrow(/64 hex chars/);
    expect(() => loadConfig({ GUILD_MASTER_KEY_HEX: "00".repeat(31), GUILD_JWT_SECRET: "s" })).toThrow(/64 hex chars/);
  });

  it("normalizes GUILD_API_URL (trailing slash stripped)", () => {
    expect(
      loadConfig({
        GUILD_MASTER_KEY_HEX: "00".repeat(32),
        GUILD_JWT_SECRET: "s",
        GUILD_API_URL: "https://api.example.com/",
      }).apiUrl,
    ).toBe("https://api.example.com");
  });
});
