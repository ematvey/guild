// Gateway test stack: a disposable database with every migration applied
// (`guild_gateway_test_*` unless the suite names its own prefix), a
// disposable ClickHouse database on the same server (usage/quota tests), a
// scripted mock provider upstream, and a built app.

import { createTestDatabase, testSuffix } from "./postgres.js";
import { createServer, type Server, type IncomingMessage, type ServerResponse } from "node:http";
import { mkdtempSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import type pg from "pg";
import { buildApp } from "../../app.js";
import { loadConfig } from "../../config.js";
import {
  MIGRATIONS_DIR,
  TEST_ADMIN_URL,
  TEST_S3_ACCESS_KEY_ID,
  TEST_S3_SECRET_ACCESS_KEY,
  TEST_S3_URL,
} from "./platform-env.js";

const TEST_CLICKHOUSE_URL = process.env.GUILD_TEST_CLICKHOUSE_URL ?? "http://localhost:8123";
const TEST_CLICKHOUSE_USER = process.env.GUILD_TEST_CLICKHOUSE_USER ?? "ch_user";
const TEST_CLICKHOUSE_PASSWORD = process.env.GUILD_TEST_CLICKHOUSE_PASSWORD ?? "ch_test_pass";

export interface GatewayTestEnv {
  databaseName: string;
  clickhouseDatabase: string;
  /** Pool on the DISPOSABLE database (seeding/preparation). */
  db: pg.Pool;
  app: Awaited<ReturnType<typeof buildApp>>;
  config: ReturnType<typeof loadConfig>;
  cleanup(): Promise<void>;
}

/** Creates a disposable ClickHouse database and returns its name. */
async function createClickhouseDatabase(dbPrefix: string): Promise<string> {
  const name = `${dbPrefix}${testSuffix()}`;
  const res = await fetch(TEST_CLICKHOUSE_URL, {
    method: "POST",
    headers: {
      "X-ClickHouse-User": TEST_CLICKHOUSE_USER,
      "X-ClickHouse-Key": TEST_CLICKHOUSE_PASSWORD,
    },
    body: `CREATE DATABASE "${name}"`,
  });
  if (!res.ok) throw new Error(`clickhouse CREATE DATABASE failed: ${await res.text()}`);
  return name;
}

async function dropClickhouseDatabase(name: string): Promise<void> {
  try {
    await fetch(TEST_CLICKHOUSE_URL, {
      method: "POST",
      headers: {
        "X-ClickHouse-User": TEST_CLICKHOUSE_USER,
        "X-ClickHouse-Key": TEST_CLICKHOUSE_PASSWORD,
      },
      body: `DROP DATABASE IF EXISTS "${name}"`,
    });
  } catch {
    // cleanup is best-effort; the Postgres drop below is the important part
  }
}

export async function createGatewayTestEnv(
  withClickhouse = true,
  logLevel = "error",
  configOverrides: Record<string, string> = {},
  dbPrefix = "guild_gateway_test_",
): Promise<GatewayTestEnv> {
  const suffix = testSuffix();
  const database = await createTestDatabase(dbPrefix, { suffix });
  const databaseName = database.name;
  const databaseUrl = new URL(database.url);
  const dbPool = database.pool;

  const clickhouseDatabase = withClickhouse ? await createClickhouseDatabase(dbPrefix) : "guild";

  // The usage_events table: created eagerly in the disposable database with
  // the same DDL the sink issues on connect, before any seeded usage the
  // quota tests read.
  const { ClickhouseClient } = await import("../../platform/clickhouse.js");
  const ch = new ClickhouseClient({
    url: TEST_CLICKHOUSE_URL,
    database: clickhouseDatabase,
    user: TEST_CLICKHOUSE_USER,
    password: TEST_CLICKHOUSE_PASSWORD,
  });
  await ch.ensureUsageTable();

  const agentRoot = mkdtempSync(path.join(tmpdir(), "guild-gateway-agents-"));
  const config = loadConfig({
    GUILD_DATABASE_URL: databaseUrl.toString(),
    GUILD_MASTER_KEY_HEX: "22".repeat(32),
    GUILD_JWT_SECRET: "gateway-test-jwt-secret",
    GUILD_API_URL: "http://localhost:18080",
    GUILD_LOG_LEVEL: logLevel,
    GUILD_CLICKHOUSE_URL: TEST_CLICKHOUSE_URL,
    GUILD_CLICKHOUSE_DATABASE: clickhouseDatabase,
    GUILD_CLICKHOUSE_USER: TEST_CLICKHOUSE_USER,
    GUILD_CLICKHOUSE_PASSWORD: TEST_CLICKHOUSE_PASSWORD,
    GUILD_POOL_MAX: "5",
    GUILD_S3_URL: TEST_S3_URL,
    GUILD_S3_ACCESS_KEY_ID: TEST_S3_ACCESS_KEY_ID,
    GUILD_S3_SECRET_ACCESS_KEY: TEST_S3_SECRET_ACCESS_KEY,
    // Every chat is adopted by a personal agent, so coding tools write into
    // the agent workspace. A per-suite temp root keeps it writable.
    GUILD_AGENT_WORKSPACE_ROOT: agentRoot,
    GUILD_AGENT_WORKSPACE_WRITE_ROOT: agentRoot,
    // A retryable failure (a provider 404 wrapped as 502) otherwise costs
    // 2+4+8 seconds per occurrence. The policy is the same; only the delay
    // shrinks, so recovery tests observe the same transitions quickly.
    GUILD_RETRY_BASE_DELAY_MS: "20",
    ...configOverrides,
  });
  const app = await buildApp(config);
  // Canned model responses belong to explicitly submitted test work.
  // Coordination scenarios advance tick() themselves; background reflection
  // must not consume another scenario's scripted model response.

  let done = false;
  const cleanup = async (): Promise<void> => {
    if (done) return;
    done = true;
    await app.close();
    if (withClickhouse) await dropClickhouseDatabase(clickhouseDatabase);
    // A test that simulated a hard process stop may have ended the pool
    // already; the drop tolerates that.
    await database.drop().catch(async (error: unknown) => {
      if (!String(error).includes("Called end on pool more than once")) throw error;
    });
  };

  return {
    databaseName,
    clickhouseDatabase,
    db: dbPool,
    app,
    config,
    cleanup,
  };
}

// ---------- mock provider upstream ----------

export interface MockUpstreamRequest {
  path: string;
  headers: Record<string, string | string[] | undefined>;
  body: Record<string, unknown>;
}

export interface MockUpstream {
  url: string;
  requests: MockUpstreamRequest[];
  /** Replaces the response script (sequential tests install their next
   *  scenario; pending waits resolve with the new script). */
  setResponses(responses: MockUpstreamResponse[]): void;
  stop(): Promise<void>;
}

export interface MockUpstreamResponse {
  status?: number;
  contentType?: string;
  /** The whole body in one write, optionally generated when the request arrives. */
  body?: string | ((request: MockUpstreamRequest) => string | Promise<string>);
  /** Body pieces written with `chunkDelayMs` between them — a slow stream
   *  (the durable partial commits at most every 100 ms, so a fast mock
   *  never produces an in-flight partial). */
  chunks?: string[];
  chunkDelayMs?: number;
}

/** A scripted provider upstream: each POST to any path is answered with the
 *  next response (SSE bodies passed verbatim); request bodies are recorded.
 *  GETs (stray loopback probes) get a 404. */
export async function startMockUpstream(responses: MockUpstreamResponse[]): Promise<MockUpstream> {
  const requests: MockUpstreamRequest[] = [];
  let call = 0;
  const server: Server = createServer((req: IncomingMessage, res: ServerResponse) => {
    if (req.method !== "POST") {
      res.writeHead(404).end();
      return;
    }
    // A restart test closes the app mid-stream: the aborted fetch leaves a
    // dead socket under the writer — swallow its errors and stop early.
    res.on("error", () => {});
    req.on("error", () => {});
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", () => {
      const raw = Buffer.concat(chunks).toString("utf8");
      let body: Record<string, unknown>;
      try {
        body = JSON.parse(raw) as Record<string, unknown>;
      } catch {
        body = { raw };
      }
      const request = { path: req.url ?? "/", headers: req.headers, body };
      requests.push(request);
      const scripted = responses[Math.min(call, responses.length - 1)]!;
      call += 1;
      res.writeHead(scripted.status ?? 200, {
        "content-type": scripted.contentType ?? "text/event-stream",
      });
      if (scripted.chunks !== undefined) {
        const delay = scripted.chunkDelayMs ?? 150;
        let index = 0;
        const writeNext = (): void => {
          if (res.destroyed || index >= scripted.chunks!.length) {
            res.end();
            return;
          }
          res.write(scripted.chunks![index]!);
          index += 1;
          setTimeout(writeNext, delay);
        };
        writeNext();
        return;
      }
      const responseBody = scripted.body;
      if (typeof responseBody === "function") {
        void Promise.resolve().then(() => responseBody(request)).then(
          (body) => res.end(body),
          (error: Error) => res.destroy(error),
        );
      } else {
        res.end(responseBody);
      }
    });
  });
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  const address = server.address();
  if (address === null || typeof address === "string") throw new Error("mock upstream bind failed");
  const scripted: MockUpstreamResponse[] = responses;
  return {
    url: `http://127.0.0.1:${address.port}`,
    requests,
    setResponses(next: MockUpstreamResponse[]) {
      scripted.length = 0;
      scripted.push(...next);
      call = 0;
    },
    stop: () =>
      new Promise<void>((resolve) => {
        server.close(() => resolve());
      }),
  };
}

/** A kagent stream whose final Task holds the committed response. */
export function kagentAnswer(text: string): MockUpstreamResponse {
  return {
    body({ body }) {
      const message = (body.params as { message?: { messageId: string; contextId?: string } })?.message;
      if (body.method !== "SendStreamingMessage" || !message) {
        throw new Error("Expected a kagent SendStreamingMessage request");
      }
      const contextId = message.contextId ?? crypto.randomUUID();
      const taskId = crypto.randomUUID();
      const artifact = { artifactId: crypto.randomUUID(), parts: [{ text }] };
      const task = { id: taskId, contextId };
      const frame = (result: object) => "data: " + JSON.stringify({ jsonrpc: "2.0", id: body.id, result }) + "\n\n";
      return frame({ task: { ...task, status: { state: "TASK_STATE_WORKING" } } })
        + frame({ artifactUpdate: { taskId, contextId, artifact } })
        + frame({ task: { ...task, status: { state: "TASK_STATE_COMPLETED" }, artifacts: [artifact] } });
    },
  };
}

// ---------- shared test setup ----------

export const TEST_PASSWORD = "m2-test-Pw1!";

export interface GatewayStack {
  env: GatewayTestEnv;
  orgId: string;
  adminEmail: string;
  adminToken: string;
  memberToken: string;
  /** Plaintext gateway API key owned by the member. */
  apiKey: string;
  apiKeyId: string;
  adminId: string;
  memberId: string;
  mock: MockUpstream;
  routeModel(model: string, alias?: string): Promise<void>;
  /** Inserts a usage event directly into the disposable ClickHouse. */
  seedUsage(opts: {
    model: string;
    costUsd: number;
    tokensIn?: number;
    tokensOut?: number;
    /** Row count (aggregate replays need exact request counts). */
    rows?: number;
    provider?: string;
  }): Promise<void>;
  /** Waits for the app's pending usage and trace inserts to land. */
  drain(): Promise<void>;
  usageRows(): Promise<Record<string, unknown>[]>;
  close(): Promise<void>;
}

/** Full stack with disposable stores, members, and a scripted kagent endpoint. */
export async function setupGatewayStack(
  configOverrides: Record<string, string> = {},
  opts: { dbPrefix?: string; logLevel?: string } = {},
): Promise<GatewayStack> {
  const mock = await startMockUpstream([kagentAnswer("hello")]);
  const env = await createGatewayTestEnv(
    true, opts.logLevel ?? "error", { GUILD_KAGENT_URL: mock.url, ...configOverrides }, opts.dbPrefix,
  ).catch(async (error: unknown) => {
    await mock.stop();
    throw error;
  });
  const db = env.db;
  const orgId = crypto.randomUUID();
  const adminEmail = `gateway-admin-${testSuffix()}@example.test`;
  const memberEmail = `gateway-member-${testSuffix()}@example.test`;
  await db.query("INSERT INTO orgs (id, name) VALUES ($1, 'gateway test org')", [orgId]);
  // Seed users with argon2 hashes computed through the platform crypto
  // (same algorithm login verify uses).
  const { hashPassword } = await import("../../platform/crypto.js");
  const hash = await hashPassword(TEST_PASSWORD);
  const adminId = crypto.randomUUID();
  const memberId = crypto.randomUUID();
  await db.query(
    "INSERT INTO users (id, org_id, email, password_hash, role, identity_type) VALUES " +
      "($1, $2, $3, $4, 'admin', 'managed'), ($5, $2, $6, $4, 'member', 'managed')",
    [adminId, orgId, adminEmail, hash, memberId, memberEmail],
  );
  const adminToken = await login(env, adminEmail);
  const memberToken = await login(env, memberEmail);

  // Mint the gateway API key for the member.
  const keyRes = await env.app.inject({
    method: "POST",
    url: "/api/v1/api-keys",
    headers: { authorization: `Bearer ${memberToken}`, "content-type": "application/json" },
    payload: { name: "m2-test" },
  });
  if (keyRes.statusCode !== 200) throw new Error(`api key mint failed: ${keyRes.body}`);
  const keyBody = JSON.parse(keyRes.body) as { key: { id: string }; plaintext: string };

  const stack: GatewayStack = {
    env,
    orgId,
    adminEmail,
    adminToken,
    memberToken,
    apiKey: keyBody.plaintext,
    apiKeyId: keyBody.key.id,
    adminId,
    memberId,
    mock,
    async routeModel(model, alias = "") {
      await env.db.query(
        `INSERT INTO model_routes (org_id, model, alias, provider, price_per_mtok_in_usd, price_per_mtok_out_usd)
         VALUES ($1, $2, $3, 'fixture', 0, 0)
         ON CONFLICT (org_id, model) DO UPDATE SET alias = EXCLUDED.alias`,
        [orgId, model, alias],
      );
      await env.db.query("SELECT pg_notify('guild_models', $1)", [JSON.stringify({ org_id: orgId })]);
    },
    async seedUsage(opts) {
      // Direct insert into the disposable ClickHouse database (same
      // columns the Rust UsageRow writes).
      const count = opts.rows ?? 1;
      const lines: string[] = [];
      for (let i = 0; i < count; i += 1) {
        lines.push(
          JSON.stringify({
            ts: new Date().toISOString().slice(0, 19).replace("T", " "),
            org_id: orgId,
            user_id: memberId,
            team_id: null,
            session_id: crypto.randomUUID(),
            model: opts.model,
            provider: opts.provider ?? "mock-openai",
            tokens_in: opts.tokensIn ?? 1000,
            tokens_out: opts.tokensOut ?? 1000,
            cost_usd: opts.costUsd,
            request_id: crypto.randomUUID(),
          }),
        );
      }
      const res = await fetch(`${TEST_CLICKHOUSE_URL}/?database=${env.clickhouseDatabase}`, {
        method: "POST",
        headers: {
          "X-ClickHouse-User": TEST_CLICKHOUSE_USER,
          "X-ClickHouse-Key": TEST_CLICKHOUSE_PASSWORD,
          "content-type": "text/plain; charset=utf-8",
        },
        body: `INSERT INTO usage_events FORMAT JSONEachRow\n${lines.join("\n")}`,
      });
      if (!res.ok) throw new Error(`usage seed failed: ${await res.text()}`);
    },
    async drain() {
      // The usage and trace sinks' fire-and-forget inserts settle; ClickHouse
      // inserts are synchronous, so the rows are readable after.
      const { platform } = env.app;
      await Promise.all([platform.usage.idle(), platform.trace.idle()]);
    },
    async usageRows() {
      const res = await fetch(`${TEST_CLICKHOUSE_URL}/?database=${env.clickhouseDatabase}`, {
        method: "POST",
        headers: {
          "X-ClickHouse-User": TEST_CLICKHOUSE_USER,
          "X-ClickHouse-Key": TEST_CLICKHOUSE_PASSWORD,
        },
        body: `SELECT * FROM usage_events WHERE org_id = toUUID('${orgId}') ORDER BY ts, request_id FORMAT JSONEachRow`,
      });
      const text = await res.text();
      return text
        .trim()
        .split("\n")
        .filter((l) => l !== "")
        .map((l) => JSON.parse(l) as Record<string, unknown>);
    },
    async close() {
      await env.cleanup().finally(() => mock.stop());
    },
  };
  return stack;
}

async function login(env: GatewayTestEnv, email: string): Promise<string> {
  const res = await env.app.inject({
    method: "POST",
    url: "/api/v1/auth/login",
    headers: { "content-type": "application/json" },
    payload: { email, password: TEST_PASSWORD },
  });
  if (res.statusCode !== 200) throw new Error(`login failed: ${res.body}`);
  return (JSON.parse(res.body) as { token: string }).token;
}

// The platform env's migration dir and admin URL, for suites built on
// this stack.
export { MIGRATIONS_DIR, TEST_ADMIN_URL };
