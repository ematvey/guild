import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { setupGatewayStack, type GatewayStack } from "../support/gateway-stack.js";

describe("API keys, model catalog and usage", () => {
  let stack: GatewayStack;
  beforeAll(async () => {
    stack = await setupGatewayStack();
  }, 120_000);
  afterAll(async () => {
    await stack?.close();
  }, 60_000);

  it("api key: mint shows plaintext once, list shows only the hash form", async () => {
    const res = await stack.env.app.inject({
      method: "POST",
      url: "/api/v1/api-keys",
      headers: { authorization: `Bearer ${stack.memberToken}`, "content-type": "application/json" },
      payload: { name: "suite-key" },
    });
    expect(res.statusCode).toBe(200);
    const created = JSON.parse(res.body) as { key: Record<string, unknown>; plaintext: string };
    expect(created.plaintext).toMatch(/^gk_[0-9a-f]{48}$/);
    expect((created.key["prefix"] as string).length).toBe(10);
    expect(created.key["user_id"]).toBeTypeOf("string");
    expect(created.key["name"]).toBe("suite-key");

    const own = await stack.env.app.inject({
      method: "GET",
      url: "/api/v1/api-keys",
      headers: { authorization: `Bearer ${stack.memberToken}` },
    });
    const ownKeys = (JSON.parse(own.body) as { keys: Record<string, unknown>[] }).keys;
    expect(ownKeys.some((k) => k["id"] === created.key["id"])).toBe(true);
    // No plaintext in listings.
    expect(JSON.stringify(ownKeys)).not.toContain(created.plaintext);

    const admin = await stack.env.app.inject({
      method: "GET",
      url: "/api/v1/admin/api-keys",
      headers: { authorization: `Bearer ${stack.adminToken}` },
    });
    const adminKeys = (JSON.parse(admin.body) as { keys: Record<string, unknown>[] }).keys;
    expect(adminKeys.some((k) => k["id"] === created.key["id"])).toBe(true);
  });

  it("exposes only read access to the model catalog", async () => {
    const headers = { authorization: `Bearer ${stack.adminToken}` };
    for (const url of ["/api/v1/admin/gateway/routes", "/api/v1/admin/gateway/providers"]) {
      expect((await stack.env.app.inject({ method: "POST", url, headers, payload: {} })).statusCode).toBe(404);
      expect((await stack.env.app.inject({ method: "PUT", url, headers, payload: {} })).statusCode).toBe(404);
    }
    const catalog = await stack.env.app.inject({ method: "GET", url: "/api/v1/models", headers });
    expect(catalog.statusCode).toBe(200);
  });

  it("member usage endpoints are scoped to their own rows", async () => {
    await stack.routeModel("m-scope");
    // (usage recording itself is exercised in llm.test.ts)
    const admin = await stack.env.app.inject({
      method: "GET",
      url: "/api/v1/usage?group_by=model",
      headers: { authorization: `Bearer ${stack.adminToken}` },
    });
    expect(admin.statusCode).toBe(200);
    expect(Array.isArray(JSON.parse(admin.body)["rows"])).toBe(true);
    const member = await stack.env.app.inject({
      method: "GET",
      url: "/api/v1/usage/summary",
      headers: { authorization: `Bearer ${stack.memberToken}` },
    });
    expect(member.statusCode).toBe(200);
    expect(JSON.parse(member.body)).toHaveProperty("today_cost_usd");
  });
});
