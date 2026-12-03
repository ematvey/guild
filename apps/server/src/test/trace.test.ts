import { createServer } from "node:http";
import type { AddressInfo } from "node:net";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { setupGatewayStack, type GatewayStack } from "./support/gateway-stack.js";
import { waitFor } from "./support/wait.js";
import { TraceStore } from "../platform/trace.js";
import { ClickhouseClient } from "../platform/clickhouse.js";

const TEST_TIMEOUT = 120_000;

let stack: GatewayStack;
let port: number;
const orgAuth = (token: string): Record<string, string> => ({
  authorization: `Bearer ${token}`,
  "content-type": "application/json",
});

beforeAll(async () => {
  // Pre-allocate the loopback port the harness's selfBaseUrl needs (the
  // judge fetches the app itself).
  const probe = createServer();
  await new Promise<void>((resolve) => probe.listen(0, "127.0.0.1", resolve));
  port = (probe.address() as AddressInfo).port;
  await new Promise<void>((resolve, reject) =>
    probe.close((error) => (error === undefined ? resolve() : reject(error))),
  );
  stack = await setupGatewayStack(
    {
      GUILD_SELF_BASE_URL: `http://127.0.0.1:${port}`,
      GUILD_ALLOW_SHELL_TOOLS: "1",
    },
    { dbPrefix: "guild_trace_test" },
  );
  await stack.env.app.listen({ port, host: "127.0.0.1" });
  await stack.routeModel("trace-model");
}, 60_000);

afterAll(async () => {
  await stack.close();
}, 30_000);

function chClient(): ClickhouseClient {
  return new ClickhouseClient({
    url: stack.env.config.clickhouseUrl,
    database: stack.env.clickhouseDatabase,
    user: stack.env.config.clickhouseUser,
    password: stack.env.config.clickhousePassword,
  });
}

async function rows(table: string, where: string): Promise<Record<string, unknown>[]> {
  return chClient().query(`SELECT * FROM ${table} WHERE ${where}`);
}

/** The rows matching `where` once at least `min` have landed and every
 *  trace write in flight at that point has settled (a run mirror starts its
 *  write only after reading its context, so the count is polled first). */
async function drainedCount(table: string, where: string, min: number): Promise<Record<string, unknown>[]> {
  const trace = stack.env.app.platform.trace;
  await waitFor(
    async () => {
      await trace.idle();
      return (await rows(table, where)).length >= min;
    },
    30_000,
    50,
  );
  await trace.idle();
  return rows(table, where);
}

describe("call analytics", () => {
  it("keeps counts, errors and cost without a second copy of trace content", async () => {
    const sink = new TraceStore(chClient(), true);
    const run = crypto.randomUUID();
    const chat = crypto.randomUUID();
    const base = {
      trace_id: run, run_id: run, org_id: stack.orgId, session_id: chat,
      start_time: new Date(), end_time: new Date(), name: "example",
    };
    await sink.recordSpan({
      ...base, span_id: crypto.randomUUID(), span_type: "llm",
      tokens_in: 10, tokens_out: 5, cost_usd: 0.01, input: "example input", output: "example output",
    });
    await sink.recordSpan({
      ...base, span_id: crypto.randomUUID(), span_type: "tool", status: "error", error: "example error",
    });
    expect((await sink.sessionTotals(stack.orgId, [chat])).get(chat)).toEqual({
      calls: 1, tool_calls: 1, tokens_in: 10, tokens_out: 5, cost_usd: 0.01, errors: 1,
    });
    const names = (await chClient().query("SHOW TABLES")).map((row) => row.name);
    expect(names).not.toContain("agent_traces");
    expect(names).not.toContain("llm_payloads");
    const columns = (await chClient().query("DESCRIBE TABLE agent_spans")).map((row) => row.name);
    expect(columns).not.toContain("input");
    expect(columns).not.toContain("output");
  });

  it("keeps an attributed model call in per-conversation analytics", async () => {
    const chat = crypto.randomUUID();
    const run = crypto.randomUUID();
    const response = await stack.env.app.inject({
      method: "POST",
      url: "/openai/v1/chat/completions",
      headers: {
        ...orgAuth(stack.env.config.internalKey!),
        "x-guild-org-id": stack.orgId,
        "x-guild-chat-id": chat,
        "x-guild-run-id": run,
      },
      payload: { model: "trace-model", messages: [{ role: "user", content: "hello" }] },
    });
    expect(response.statusCode).toBe(200);
    const trace = stack.env.app.platform.trace;
    await trace.idle();
    expect(await trace.callCounts(stack.orgId, run)).toMatchObject({ call_count: 1 });
    expect((await trace.sessionTotals(stack.orgId, [chat])).get(chat)).toMatchObject({ calls: 1 });
  });

  it(
    "internal-caller requests are skipped by the gateway",
    async () => {
      const judgeReqId = crypto.randomUUID();
      await stack.env.app.inject({
        method: "POST",
        url: "/openai/v1/chat/completions",
        headers: {
          authorization: `Bearer ${stack.env.config.internalKey}`,
          "x-guild-org-id": stack.orgId,
          "content-type": "application/json",
          "x-guild-internal-caller": "judge",
          "x-guild-request-id": judgeReqId,
        },
        payload: { model: "trace-model", messages: [{ role: "user", content: "internal" }] },
      });
      // The non-streaming call records usage and its trace before replying;
      // idle() also settles any write it left in flight.
      await stack.env.app.platform.trace.idle();
      const spans = await rows("agent_spans", `org_id = toUUID('${stack.orgId}')`);
      expect(spans.some((span) => span["span_id"] === judgeReqId)).toBe(false);
      const usage = await stack.usageRows();
      expect(usage.some((row) => row["request_id"] === judgeReqId)).toBe(true);
    },
    TEST_TIMEOUT,
  );

  it(
    "a public key's trace headers are ignored: its call is traced under its own request id",
    async () => {
      const pinnedId = crypto.randomUUID();
      const foreignRun = crypto.randomUUID();
      const res = await stack.env.app.inject({
        method: "POST",
        url: "/openai/v1/chat/completions",
        headers: {
          authorization: `Bearer ${stack.apiKey}`,
          "content-type": "application/json",
          "x-guild-internal-caller": "judge",
          "x-guild-request-id": pinnedId,
          "x-guild-run-id": foreignRun,
          "x-guild-chat-id": crypto.randomUUID(),
        },
        payload: { model: "trace-model", messages: [{ role: "user", content: "public" }] },
      });
      expect(res.statusCode).toBe(200);
      const requestId = String(res.headers["x-guild-request-id"]);
      expect(requestId).not.toBe(pinnedId);
      const spans = await drainedCount(
        "agent_spans",
        `org_id = toUUID('${stack.orgId}') AND span_id = toUUID('${requestId}')`,
        1,
      );
      expect(spans).toHaveLength(1);
      expect(spans[0]!["trace_id"]).not.toBe(foreignRun);
      expect(spans[0]!["session_id"] ?? null).toBeNull();
      const usage = await stack.usageRows();
      expect(usage.some((row) => row["request_id"] === pinnedId)).toBe(false);
    },
    TEST_TIMEOUT,
  );

});
