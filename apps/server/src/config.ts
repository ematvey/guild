// Env-driven configuration (GUILD_* variables; the compose stack reads them
// from config.env): bind address, Postgres, ClickHouse, S3, secrets, the
// sandbox runner, and the runtime tunables.

import type { RemoteImagesPolicy } from "@guild/wire/types";
import path from "node:path";
import { createRequire } from "node:module";

const serverManifest = createRequire(import.meta.url)("../package.json");
export const GUILD_TS_SERVER_VERSION: string = serverManifest.version;

export interface OidcProviderConfig {
  issuer: string;
  clientId: string;
  clientSecret: string;
  mcpExchange?: { audience: string; scope?: string; gatewayKey?: string };
  mcpApprovals?: { origin: string; key: string; tools: ReadonlyMap<string, string> };
}

export function oidcProviderKey(provider: OidcProviderConfig): string {
  return JSON.stringify([provider.issuer, provider.clientId]);
}

export interface KagentConfig {
  url: string;
  personalAgent: string;
  managedAgent?: { target: string; harness: string; modelConfig: string; organizationMcpServer?: string; organizationMcpUrl?: string; machineTools?: string; machineWriteTools?: string; filesPolicy?: string; filesOrigin?: string };
  hostedFilesOrigin?: string;
  titleModel?: { url: string; model: string };
  agents: ReadonlyMap<string, string>;
}

export function hostedFilesOriginFor(config: KagentConfig, agent: string): string | undefined {
  const managed = config.managedAgent;
  return (managed && (agent === managed.target || agent.startsWith(managed.target + "-"))
    ? managed.filesOrigin : undefined) ?? config.hostedFilesOrigin;
}

export interface Config {
  oidc?: OidcProviderConfig;
  mcpGateway?: string;
  remoteImages: RemoteImagesPolicy;
  kagent: KagentConfig;
  hindsight?: { url: string; apiKey?: string };
  /** Version baked into this server image, including temporary develop stamps. */
  serverVersion: string;
  serverCommit?: string;
  /** Address the Fastify server binds, e.g. 0.0.0.0:8080 (GUILD_BIND_ADDR). */
  bindHost: string;
  bindPort: number;
  /** pino log level (GUILD_LOG_LEVEL). */
  logLevel: string;
  /** Guild Postgres (GUILD_DATABASE_URL). */
  databaseUrl: string;
  /** 64 hex chars = 32-byte AES-256-GCM master key for stored secrets
   *  (GUILD_MASTER_KEY_HEX). */
  masterKeyHex: string;
  /** HS256 secret for the OIDC login-flow state token (GUILD_JWT_SECRET). */
  jwtSecret: string;
  /** S3-compatible object storage (GUILD_S3_URL, bucket, credentials). */
  s3Url: string;
  s3Bucket: string;
  s3AccessKeyId: string;
  s3SecretAccessKey: string;
  /** API base other components call back to (GUILD_API_URL) — shapes the
   *  OIDC redirect_uri and post-login app redirect. */
  apiUrl: string;
  /** Public GitHub repository that supplies signed desktop releases. */
  releaseRepository: string | null;
  /** ClickHouse HTTP interface (GUILD_CLICKHOUSE_URL/DATABASE/USER/PASSWORD)
   *  — usage_events sink and usage/quota queries. Empty user = no auth. */
  clickhouseUrl: string;
  clickhouseDatabase: string;
  clickhouseUser: string;
  clickhousePassword: string;
  /** Loopback URL used by the Skill runtime (GUILD_SELF_BASE_URL). */
  selfBaseUrl: string;
  /** Upstream Faro receiver for browser telemetry proxying (/faro/collect)
   *  (GUILD_FARO_URL). Empty disables the endpoint. */
  faroUrl: string;
  /** Directory the web UI bundle is served from (GUILD_WEB_DIST; default
   *  apps/desktop/dist next to the server package). Null = no dist
   *  directory configured — pages answer with the 503 hint. */
  webDistDir: string | null;
  controlDistDir: string | null;
  /** Platform Postgres pool cap (GUILD_POOL_MAX, default 10). Test
   *  harnesses set it lower so the shared dev server's connection budget
   *  fits several suites. */
  poolMax: number;
  /** Enables the paired-Machine project_execute tool (GUILD_ALLOW_SHELL_TOOLS=1). */
  allowShellTools: boolean;
  /** Machine-tool dispatch deadline (GUILD_CLIENT_TOOL_TIMEOUT_MS, default
   *  5 min). */
  clientToolTimeoutMs: number;
  /** Exec-policy base rules file (GUILD_EXEC_POLICY_RULES). Default: the
   *  bundled assets/exec_policy_base.rules. */
  execPolicyRulesPath: string | null;
  /** OTLP content capture. Set GUILD_TRACE_PAYLOADS=0 to export attributes without message or tool content. */
  tracePayloads: boolean;
  otlpTraceEndpoint?: string;
  otlpTraceUserEmail?: boolean;
  /** How often an active OIDC user's IdP link is replayed to ask the
   *  provider whether the account still exists
   *  (GUILD_IDP_RECHECK_SECONDS, default 900; 0 disables the recheck). */
  idpRecheckSeconds: number;
  /** Deepest agent-tree node a spawn may create (GUILD_AGENT_MAX_DEPTH,
   *  default 3). A root thread has depth 0. */
  agentMaxDepth: number;
  /** Most child threads one node may own (GUILD_AGENT_MAX_CHILDREN,
   *  default 16). Children are counted per thread node, not per run. */
  agentMaxChildrenPerNode: number;
}

export const DEFAULT_BIND_ADDR = "0.0.0.0:8080";
export const DEFAULT_LOG_LEVEL = "info";
export const DEFAULT_DATABASE_URL = "postgres://guild:guild@localhost:5432/guild";
export const DEFAULT_S3_URL = "http://localhost:9000";
export const DEFAULT_S3_BUCKET = "guild";
export const DEFAULT_S3_ACCESS_KEY_ID = "minioadmin";
export const DEFAULT_S3_SECRET_ACCESS_KEY = "minioadmin";
export const DEFAULT_API_URL = "http://localhost:8080";
export const DEFAULT_CLICKHOUSE_URL = "http://localhost:8123";
export const DEFAULT_CLICKHOUSE_DATABASE = "guild";
export const DEFAULT_FARO_URL = "http://host.docker.internal:12347/collect";

/** The web UI dist directory the server serves the SPA from. Conventional
 *  default: apps/desktop/dist, one level up from apps/server. */
export function defaultWebDistDir(): string | null {
  return path.resolve(process.cwd(), "../desktop/dist");
}

function parseBindAddr(addr: string): { host: string; port: number } {
  // Split at the last colon: works for 0.0.0.0:8080 and [::]:8080.
  const idx = addr.lastIndexOf(":");
  if (idx === -1) throw new Error(`GUILD_BIND_ADDR: missing port in "${addr}"`);
  const host = addr.slice(0, idx);
  const portStr = addr.slice(idx + 1);
  const port = Number(portStr);
  if (!host) throw new Error(`GUILD_BIND_ADDR: missing host in "${addr}"`);
  if (!Number.isInteger(port) || port < 1 || port > 65535) {
    throw new Error(`GUILD_BIND_ADDR: invalid port "${portStr}"`);
  }
  return { host, port };
}

function parseUrl(raw: string, label: string): string {
  try {
    const url = new URL(raw);
    if (url.protocol !== "http:" && url.protocol !== "https:") {
      throw new Error(`must be http(s), got "${url.protocol}"`);
    }
    return url.origin;
  } catch {
    throw new Error(`${label}: not a valid URL: "${raw}"`);
  }
}

function requireEnv(env: NodeJS.ProcessEnv, name: string): string {
  const value = env[name];
  if (value === undefined || value === "") {
    throw new Error(`missing required env var ${name}`);
  }
  return value;
}

function parseMasterKey(raw: string): string {
  if (!/^[0-9a-fA-F]{64}$/.test(raw)) {
    throw new Error("GUILD_MASTER_KEY_HEX must be 64 hex chars");
  }
  return raw.toLowerCase();
}

/** Values the example config ships. They are public, so a production deploy
 *  that still carries one has a known secret. */
const PLACEHOLDER_SECRETS = new Set([
  "0".repeat(64),
  "change-me",
  "change-me-internal-key",
]);

function rejectPlaceholder(value: string, label: string, production: boolean): void {
  if (production && PLACEHOLDER_SECRETS.has(value)) {
    throw new Error(`${label} is still the example placeholder; generate a real secret`);
  }
}

function parseOidcProvider(env: NodeJS.ProcessEnv): OidcProviderConfig | undefined {
  const issuer = env.GUILD_OIDC_ISSUER?.trim();
  const clientId = env.GUILD_OIDC_CLIENT_ID?.trim();
  const clientSecret = env.GUILD_OIDC_CLIENT_SECRET;
  const audience = env.GUILD_CORPORATE_MCP_AUDIENCE?.trim();
  const scope = env.GUILD_CORPORATE_MCP_SCOPE?.trim();
  const gatewayKey = env.GUILD_CORPORATE_MCP_GATEWAY_KEY;
  if ((audience || scope || gatewayKey) && (!issuer || !audience || (gatewayKey && !/^[A-Za-z0-9_-]{43,128}$/.test(gatewayKey)))) {
    throw new Error("MCP delegation requires an OIDC provider and audience. A configured gateway key must be base64url");
  }

  const approvalUrl = env.GUILD_CORPORATE_APPROVAL_ORIGIN?.trim();
  const approvalKey = env.GUILD_CORPORATE_APPROVAL_KEY;
  const approvalTools = env.GUILD_CORPORATE_APPROVAL_TOOLS;
  const tools = new Map<string, string>();
  if (approvalUrl || approvalKey || approvalTools) {
    if (!audience || !gatewayKey || !approvalUrl || !approvalKey || !approvalTools
        || !/^[A-Za-z0-9_-]{43,128}$/.test(approvalKey)) {
      throw new Error("Corporate approvals require MCP exchange, an HTTPS origin, a key and tool bindings");
    }
    const origin = new URL(approvalUrl);
    if (origin.protocol !== "https:" || origin.username || origin.password || origin.search || origin.hash || origin.pathname !== "/") {
      throw new Error("GUILD_CORPORATE_APPROVAL_ORIGIN must be an HTTPS origin");
    }
    const bindings: unknown = JSON.parse(approvalTools);
    if (!bindings || typeof bindings !== "object" || Array.isArray(bindings)) {
      throw new Error("GUILD_CORPORATE_APPROVAL_TOOLS must map kagent Agent and tool names to connector target and tool");
    }
    for (const [binding, target] of Object.entries(bindings)) {
      if (!/^[a-z0-9.-]+\/[a-z0-9.-]+:[A-Za-z0-9_.-]+$/.test(binding)
          || typeof target !== "string" || !/^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/.test(target)) {
        throw new Error("Invalid corporate approval tool binding");
      }
      tools.set(binding, target);
    }
    if (!tools.size) throw new Error("Corporate approvals require at least one tool binding");
  }

  if (!issuer && !clientId && !clientSecret) return undefined;
  if (!issuer || !clientId || !clientSecret) {
    throw new Error("OIDC requires GUILD_OIDC_ISSUER, GUILD_OIDC_CLIENT_ID and GUILD_OIDC_CLIENT_SECRET");
  }
  const url = new URL(issuer);
  const loopback = ["localhost", "127.0.0.1", "[::1]"].includes(url.hostname);
  if ((url.protocol !== "https:" && !(url.protocol === "http:" && loopback))
      || url.username || url.password || url.hash || url.search) {
    throw new Error("GUILD_OIDC_ISSUER must be an HTTPS issuer URL (HTTP is allowed on loopback)");
  }
  return { issuer: issuer.replace(/\/+$/, ""), clientId, clientSecret,
    ...(audience ? { mcpExchange: { audience, scope, gatewayKey: gatewayKey || undefined } } : {}),
    ...(approvalUrl && approvalKey ? { mcpApprovals: { origin: new URL(approvalUrl).origin, key: approvalKey, tools } } : {}) };
}

function parseKagentConfig(env: NodeJS.ProcessEnv): KagentConfig {
  const name = "[a-z0-9](?:[-a-z0-9.]*[a-z0-9])?";
  const endpoint = new RegExp(`^${name}/${name}$`);
  const target = env.GUILD_KAGENT_MANAGED_AGENT?.trim();
  const harness = env.GUILD_KAGENT_HARNESS?.trim();
  const modelConfig = env.GUILD_KAGENT_MODEL_CONFIG?.trim();
  const organizationMcpServer = env.GUILD_KAGENT_ORGANIZATION_MCP_SERVER?.trim() || undefined;
  const organizationMcpRaw = env.GUILD_KAGENT_ORGANIZATION_MCP_URL?.trim();
  const organizationMcpUrl = organizationMcpRaw ? new URL(organizationMcpRaw) : undefined;
  if (organizationMcpUrl && (!["http:", "https:"].includes(organizationMcpUrl.protocol)
      || organizationMcpUrl.username || organizationMcpUrl.password || organizationMcpUrl.search || organizationMcpUrl.hash)) {
    throw new Error("GUILD_KAGENT_ORGANIZATION_MCP_URL must be an HTTP(S) MCP endpoint");
  }
  const machineTools = env.GUILD_KAGENT_MANAGED_MACHINE_TOOLS?.trim() || undefined;
  const machineWriteTools = env.GUILD_KAGENT_MANAGED_MACHINE_WRITE_TOOLS?.trim() || undefined;
  const filesPolicy = env.GUILD_KAGENT_MANAGED_FILES_POLICY?.trim() || undefined;
  const filesOrigin = env.GUILD_KAGENT_MANAGED_FILES_ORIGIN?.trim() || undefined;
  const localName = new RegExp(`^${name}$`);
  if (target && (!endpoint.test(target) || !harness || !localName.test(harness) ||
      !modelConfig || !localName.test(modelConfig) || (organizationMcpServer && !localName.test(organizationMcpServer)))) {
    throw new Error("Managed kagent Agent requires a namespace/name target and local Harness and ModelConfig names");
  }
  const personalAgent = target || env.GUILD_KAGENT_PERSONAL_AGENT?.trim() || "kagent/guild-assistant";
  if (!endpoint.test(personalAgent)) throw new Error("GUILD_KAGENT_PERSONAL_AGENT must be namespace/name");
  const configured: unknown = JSON.parse(env.GUILD_KAGENT_AGENTS || "{}");
  if (!configured || typeof configured !== "object" || Array.isArray(configured)) {
    throw new Error("GUILD_KAGENT_AGENTS must map Guild Agent IDs to kagent namespace/name");
  }
  const agents = new Map<string, string>();
  for (const [id, agent] of Object.entries(configured)) {
    if (!/^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/.test(id) || typeof agent !== "string" || !endpoint.test(agent)) {
      throw new Error("GUILD_KAGENT_AGENTS must map canonical Guild Agent IDs to kagent namespace/name");
    }
    agents.set(id, agent);
  }
  const legacyFilesOrigin = env.GUILD_HOSTED_FILES_ORIGIN?.trim();
  const titleUrl = env.GUILD_TITLE_MODEL_URL?.trim();
  const titleModel = env.GUILD_TITLE_MODEL?.trim();
  if (!!titleUrl !== !!titleModel) throw new Error("Title generation requires GUILD_TITLE_MODEL_URL and GUILD_TITLE_MODEL");
  const completionUrl = titleUrl ? new URL(titleUrl) : undefined;
  if (completionUrl && (!["http:", "https:"].includes(completionUrl.protocol) || completionUrl.username
      || completionUrl.password || completionUrl.search || completionUrl.hash)) {
    throw new Error("GUILD_TITLE_MODEL_URL must be an HTTP(S) chat-completions URL");
  }
  return {
    url: parseUrl(env.GUILD_KAGENT_URL || "http://kagent-controller.kagent.svc.cluster.local:8083", "GUILD_KAGENT_URL"),
    personalAgent,
    agents,
    ...(target && harness && modelConfig ? { managedAgent: { target, harness, modelConfig, organizationMcpServer,
      organizationMcpUrl: organizationMcpUrl?.href,
      machineTools, machineWriteTools, filesPolicy, filesOrigin } } : {}),
    ...(legacyFilesOrigin ? { hostedFilesOrigin: parseUrl(legacyFilesOrigin, "GUILD_HOSTED_FILES_ORIGIN") } : {}),
    ...(completionUrl && titleModel ? { titleModel: { url: completionUrl.href, model: titleModel } } : {}),
  };
}

export function loadConfig(env: NodeJS.ProcessEnv = process.env): Config {
  const bind = parseBindAddr(env.GUILD_BIND_ADDR ?? DEFAULT_BIND_ADDR);
  const clickhouseUrl = parseUrl(env.GUILD_CLICKHOUSE_URL ?? DEFAULT_CLICKHOUSE_URL, "GUILD_CLICKHOUSE_URL");
  const masterKeyHex = parseMasterKey(requireEnv(env, "GUILD_MASTER_KEY_HEX"));
  const jwtSecret = requireEnv(env, "GUILD_JWT_SECRET");
  const production = env.NODE_ENV === "production";
  rejectPlaceholder(masterKeyHex, "GUILD_MASTER_KEY_HEX", production);
  rejectPlaceholder(jwtSecret, "GUILD_JWT_SECRET", production);
  const apiUrl = (env.GUILD_API_URL ?? DEFAULT_API_URL).replace(/\/+$/, "");
  const selfBaseUrl = parseUrl(env.GUILD_SELF_BASE_URL ?? `http://127.0.0.1:${bind.port}`, "GUILD_SELF_BASE_URL");
  const faroUrl = env.GUILD_FARO_URL ?? DEFAULT_FARO_URL;
  const webDistDir =
    env.GUILD_WEB_DIST === undefined || env.GUILD_WEB_DIST === "" ? defaultWebDistDir() : env.GUILD_WEB_DIST;
  const allowShellTools = env.GUILD_ALLOW_SHELL_TOOLS === "1";
  const clientToolTimeoutMs = positiveInt(env, "GUILD_CLIENT_TOOL_TIMEOUT_MS", 300_000);
  const poolMax = positiveInt(env, "GUILD_POOL_MAX", 10);
  const tracePayloads = env.GUILD_TRACE_PAYLOADS !== "0";
  const remoteImages = env.GUILD_REMOTE_IMAGES ?? "auto";
  if (remoteImages !== "auto" && remoteImages !== "click" && remoteImages !== "never") {
    throw new Error("GUILD_REMOTE_IMAGES must be auto, click or never");
  }

  return {
    oidc: parseOidcProvider(env),
    mcpGateway: env.GUILD_MCP_GATEWAY_URL
      ? parseUrl(env.GUILD_MCP_GATEWAY_URL, "GUILD_MCP_GATEWAY_URL")
      : undefined,
    remoteImages,
    kagent: parseKagentConfig(env),
    hindsight: env.GUILD_HINDSIGHT_URL ? {
      url: parseUrl(env.GUILD_HINDSIGHT_URL, "GUILD_HINDSIGHT_URL"),
      apiKey: env.GUILD_HINDSIGHT_API_KEY || undefined,
    } : undefined,
    serverVersion: GUILD_TS_SERVER_VERSION,
    serverCommit: serverManifest.guildBuildCommit,
    faroUrl,
    webDistDir,
    controlDistDir: env.GUILD_CONTROL_DIST || path.resolve(process.cwd(), "../control-center/dist"),
    selfBaseUrl,
    clickhouseUrl,
    clickhouseDatabase: env.GUILD_CLICKHOUSE_DATABASE ?? DEFAULT_CLICKHOUSE_DATABASE,
    clickhouseUser: env.GUILD_CLICKHOUSE_USER ?? "",
    clickhousePassword: env.GUILD_CLICKHOUSE_PASSWORD ?? "",
    bindHost: bind.host,
    bindPort: bind.port,
    logLevel: env.GUILD_LOG_LEVEL ?? DEFAULT_LOG_LEVEL,
    databaseUrl: env.GUILD_DATABASE_URL ?? DEFAULT_DATABASE_URL,
    masterKeyHex,
    jwtSecret,
    s3Url: env.GUILD_S3_URL ?? DEFAULT_S3_URL,
    s3Bucket: env.GUILD_S3_BUCKET ?? DEFAULT_S3_BUCKET,
    s3AccessKeyId: env.GUILD_S3_ACCESS_KEY_ID ?? DEFAULT_S3_ACCESS_KEY_ID,
    s3SecretAccessKey: env.GUILD_S3_SECRET_ACCESS_KEY ?? DEFAULT_S3_SECRET_ACCESS_KEY,
    apiUrl,
    releaseRepository: env.GUILD_RELEASE_REPOSITORY || null,
    poolMax,
    allowShellTools,
    clientToolTimeoutMs,
    idpRecheckSeconds: nonNegativeInt(env, "GUILD_IDP_RECHECK_SECONDS", 900),
    execPolicyRulesPath: env.GUILD_EXEC_POLICY_RULES || null,
    tracePayloads,
    otlpTraceUserEmail: env.GUILD_OTLP_TRACE_USER_EMAIL !== "0",
    otlpTraceEndpoint: env.OTEL_EXPORTER_OTLP_TRACES_ENDPOINT?.trim() ||
      (env.OTEL_EXPORTER_OTLP_ENDPOINT?.trim().replace(/\/+$/, "") || undefined)?.concat("/v1/traces"),
    agentMaxDepth: positiveInt(env, "GUILD_AGENT_MAX_DEPTH", 3),
    agentMaxChildrenPerNode: positiveInt(env, "GUILD_AGENT_MAX_CHILDREN", 16),
  };
}

/** A positive integer env setting; unset or empty takes `fallback`, and
 *  anything else that is not a positive integer refuses to start. */
function positiveInt(env: NodeJS.ProcessEnv, name: string, fallback: number): number {
  const raw = env[name];
  if (raw === undefined || raw === "") return fallback;
  const value = Number(raw);
  if (!Number.isInteger(value) || value < 1) {
    throw new Error(`${name} must be a positive integer, got "${raw}"`);
  }
  return value;
}

/** A non-negative integer env setting; unset or empty takes `fallback`.
 *  Zero is a value ("off"), not an error. */
function nonNegativeInt(env: NodeJS.ProcessEnv, name: string, fallback: number): number {
  const raw = env[name];
  if (raw === undefined || raw === "") return fallback;
  const value = Number(raw);
  if (!Number.isInteger(value) || value < 0) {
    throw new Error(`${name} must be a non-negative integer, got "${raw}"`);
  }
  return value;
}
