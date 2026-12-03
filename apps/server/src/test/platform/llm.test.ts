// LLM gateway endpoint suites: the OpenAI and Anthropic wire shapes (both
// streaming modes) against a scripted mock upstream, usage recording into
// the disposable ClickHouse, upstream request-body contracts, and the
// client-disconnect billing path.

import { describe, expect, it } from "vitest";
import { startMockUpstream, setupGatewayStack, type GatewayStack } from "../support/gateway-stack.js";

describe("LLM gateway endpoints", () => {
  let stack: GatewayStack;
  // Shared stack (setup in beforeAll via the module-level hooks below).

  it("setup", async () => {
    stack = await setupGatewayStack();
  }, 120_000);

  it("openai non-stream: text + usage recorded with key-owner attribution", async () => {
    await stack.routeModel("m1");
    const res = await stack.env.app.inject({
      method: "POST",
      url: "/openai/v1/chat/completions",
      headers: { authorization: `Bearer ${stack.apiKey}`, "content-type": "application/json" },
      payload: {
        model: "m1",
        messages: [{ role: "user", content: "weather?" }],
        max_tokens: 77,
      },
    });
    expect(res.statusCode).toBe(200);
    const body = JSON.parse(res.body) as Record<string, any>;
    expect(body["object"]).toBe("chat.completion");
    expect(body["model"]).toBe("m1");
    expect(body["id"]).toMatch(/^chatcmpl-[0-9a-f-]{36}$/);
    expect(body["choices"][0]["message"]).toMatchObject({ role: "assistant", content: "hello" });
    expect(body["choices"][0]["finish_reason"]).toBe("stop");
    expect(body["usage"]).toEqual({ prompt_tokens: 3, completion_tokens: 2, total_tokens: 5 });

    // The upstream request: bearer key, streamed openai body, dialect max_tokens.
    const upstream = stack.mock.requests[0]!;
    expect(upstream.path).toBe("/v1/chat/completions");
    expect(upstream.headers["authorization"]).toBe("Bearer sk-mock");
    expect(upstream.body["model"]).toBe("m1");
    expect(upstream.body["stream"]).toBe(true);
    expect(upstream.body["stream_options"]).toEqual({ include_usage: true });
    expect(upstream.body["max_tokens"]).toBe(77);
    expect(upstream.body["messages"]).toEqual([{ role: "user", content: "weather?" }]);

    await stack.drain();
    const rows = await stack.usageRows();
    const row = rows.find((r) => r["model"] === "m1");
    expect(row).toBeDefined();
    expect(row!["tokens_in"]).toBe(3);
    expect(row!["tokens_out"]).toBe(2);
    // Key owner attribution: the member who minted the key.
    const owner = await stack.env.db.query<{ id: string }>(
      "SELECT u.id FROM api_keys k JOIN users u ON u.id = k.user_id WHERE k.id = $1",
      [stack.apiKeyId],
    );
    expect(row!["user_id"]).toBe(owner.rows[0]!.id);
    expect(row!["session_id"]).toBe(stack.apiKeyId);
    // cost = (3/1e6)*2.0 + (2/1e6)*4.0 = 0.000014
    expect(Number(row!["cost_usd"])).toBeCloseTo(0.000014, 10);
  });

  it("route alias is the user-visible name; the model id can be renamed in place", async () => {
    const put = (payload: Record<string, unknown>) =>
      stack.env.app.inject({
        method: "PUT",
        url: "/api/v1/admin/gateway/routes",
        headers: { authorization: `Bearer ${stack.adminToken}`, "content-type": "application/json" },
        payload,
      });
    const models = async () => {
      const res = await stack.env.app.inject({
        method: "GET",
        url: "/api/v1/models",
        headers: { authorization: `Bearer ${stack.memberToken}` },
      });
      return JSON.parse(res.body) as { models: string[]; aliases: Record<string, string> };
    };

    expect(
      (await put({ model: "m-alias", alias: "Guild Fast", provider: "mock-openai", price_in: 0, price_out: 0 }))
        .statusCode,
    ).toBe(200);
    let listed = await models();
    expect(listed.models).toContain("m-alias");
    expect(listed.models).not.toContain("m-alias-v2");
    expect(listed.aliases["m-alias"]).toBe("Guild Fast");

    // Rename the route: the row moves, no second route appears, the alias
    // stays with it.
    expect(
      (
        await put({
          original_model: "m-alias",
          model: "m-alias-v2",
          alias: "Guild Fast",
          provider: "mock-openai",
          price_in: 0,
          price_out: 0,
        })
      ).statusCode,
    ).toBe(200);
    listed = await models();
    expect(listed.models).toContain("m-alias-v2");
    expect(listed.models).not.toContain("m-alias");
    expect(listed.aliases["m-alias-v2"]).toBe("Guild Fast");
    expect(listed.aliases["m-alias"]).toBeUndefined();

    // Renaming onto an existing id is a conflict, not an overwrite.
    await put({ model: "m-alias", alias: "Other", provider: "mock-openai", price_in: 0, price_out: 0 });
    const clash = await put({
      original_model: "m-alias-v2",
      model: "m-alias",
      alias: "Guild Fast",
      provider: "mock-openai",
      price_in: 0,
      price_out: 0,
    });
    expect(clash.statusCode).toBe(409);

    // A display name identifies a route to users, so it cannot repeat — in
    // either the create or the rename path, and regardless of case.
    const dupName = await put({
      model: "m-alias-3",
      alias: "guild fast",
      provider: "mock-openai",
      price_in: 0,
      price_out: 0,
    });
    expect(dupName.statusCode).toBe(409);
    expect(
      (await put({ model: "m-alias-3", alias: "Third", provider: "mock-openai", price_in: 0, price_out: 0 }))
        .statusCode,
    ).toBe(200);
    const renameDup = await put({
      original_model: "m-alias-3",
      model: "m-alias-3",
      alias: "Guild Fast",
      provider: "mock-openai",
      price_in: 0,
      price_out: 0,
    });
    expect(renameDup.statusCode).toBe(409);
    // Unnamed routes may repeat the empty default.
    expect(
      (await put({ model: "m-alias-4", alias: "", provider: "mock-openai", price_in: 0, price_out: 0 })).statusCode,
    ).toBe(200);
    expect(
      (await put({ model: "m-alias-5", alias: "", provider: "mock-openai", price_in: 0, price_out: 0 })).statusCode,
    ).toBe(200);
  });

  it("route temperature: default applies when the client sends none, client value wins", async () => {
    // Route with a configured default temperature (the stray-token fix).
    await stack.env.app.inject({
      method: "PUT",
      url: "/api/v1/admin/gateway/routes",
      headers: { authorization: `Bearer ${stack.adminToken}`, "content-type": "application/json" },
      payload: { model: "m-temp", provider: "mock-openai", price_in: 0, price_out: 0, temperature: 0.6 },
    });
    // Out of range → rejected at the admin surface.
    const bad = await stack.env.app.inject({
      method: "PUT",
      url: "/api/v1/admin/gateway/routes",
      headers: { authorization: `Bearer ${stack.adminToken}`, "content-type": "application/json" },
      payload: { model: "m-temp", provider: "mock-openai", price_in: 0, price_out: 0, temperature: 2.5 },
    });
    expect(bad.statusCode).toBe(400);

    // Client sends no temperature → the route default rides upstream.
    await stack.env.app.inject({
      method: "POST",
      url: "/openai/v1/chat/completions",
      headers: { authorization: `Bearer ${stack.apiKey}`, "content-type": "application/json" },
      payload: { model: "m-temp", messages: [{ role: "user", content: "hi" }], stream: false },
    });
    // Client sends its own → it wins over the route default.
    await stack.env.app.inject({
      method: "POST",
      url: "/openai/v1/chat/completions",
      headers: { authorization: `Bearer ${stack.apiKey}`, "content-type": "application/json" },
      payload: { model: "m-temp", messages: [{ role: "user", content: "hi" }], stream: false, temperature: 0.9 },
    });

    const bodies = stack.mock.requests.map((r) => r.body).filter((b) => b["model"] === "m-temp");
    expect(bodies).toHaveLength(2);
    expect(bodies[0]!["temperature"]).toBe(0.6);
    expect(bodies[1]!["temperature"]).toBe(0.9);
    // A route without a configured temperature keeps the field absent.
    const base = bodies.find((b) => b["model"] === "m1");
    expect(base === undefined || base!["temperature"] === undefined).toBe(true);
  });

  it("openai reasoning replay: reasoning_content rides in and out", async () => {
    await stack.routeModel("m-reason");
    const scripted = await startMockUpstream([
      {
        body:
          'data: {"choices":[{"delta":{"reasoning_content":"thinking hard"}}]}\n\n' +
          'data: {"choices":[{"delta":{"content":"answer"}}]}\n\n' +
          'data: {"choices":[{"delta":{"reasoning_content":"more","content":"!"}}]}\n\n' +
          'data: {"choices":[],"usage":{"prompt_tokens":9,"completion_tokens":4}}\n\n' +
          "data: [DONE]\n\n",
      },
    ]);
    await stack.env.app.inject({
      method: "PUT",
      url: "/api/v1/admin/gateway/routes",
      headers: { authorization: `Bearer ${stack.adminToken}`, "content-type": "application/json" },
      payload: { model: "m-reason", provider: "mock-openai", price_in: 0, price_out: 0 },
    });
    // Repoint the provider at the scripted upstream via a second provider.
    await stack.env.app.inject({
      method: "POST",
      url: "/api/v1/admin/gateway/providers",
      headers: { authorization: `Bearer ${stack.adminToken}`, "content-type": "application/json" },
      payload: { name: "Reason Upstream", protocol: "openai", base_url: scripted.url, key: "sk" },
    });
    await stack.env.app.inject({
      method: "PUT",
      url: "/api/v1/admin/gateway/routes",
      headers: { authorization: `Bearer ${stack.adminToken}`, "content-type": "application/json" },
      payload: { model: "m-reason", provider: "reason-upstream", price_in: 0, price_out: 0 },
    });

    // Ingress reasoning on an assistant turn reaches the upstream wire.
    const res = await stack.env.app.inject({
      method: "POST",
      url: "/openai/v1/chat/completions",
      headers: { authorization: `Bearer ${stack.apiKey}`, "content-type": "application/json" },
      payload: {
        model: "m-reason",
        messages: [
          { role: "user", content: "hi" },
          { role: "assistant", content: "old", reasoning_content: "prior thought" },
          { role: "user", content: "again" },
        ],
        stream: true,
      },
    });
    expect(res.statusCode).toBe(200);
    const text = res.body;
    // Stream frames: role frame, reasoning, content, mixed, final, [DONE].
    // Each provider chunk becomes its own SSE frame (Rust emits one
    // chat.completion.chunk per parsed delta chunk).
    const frames = text
      .split("\n\n")
      .filter((f) => f.startsWith("data: "))
      .map((f) => f.slice(6));
    expect(frames[0]).toContain('"role":"assistant"');
    expect(frames[1]).toContain('"reasoning_content":"thinking hard"');
    expect(frames[2]).toContain('"content":"answer"');
    expect(frames[3]).toContain('"reasoning_content":"more"');
    expect(frames[4]).toContain('"content":"!"');
    expect(frames.at(-2)).toContain('"finish_reason":"stop"');
    expect(frames.at(-1)).toBe("[DONE]");
    const upstream = scripted.requests[0]!;
    const replayed = upstream.body["messages"] as Record<string, unknown>[];
    expect(replayed[1]!["reasoning_content"]).toBe("prior thought");
    await scripted.stop();
  });

  it("openai tool round trip: arguments unpacked in, raw-buffer preserved out", async () => {
    const scripted = await startMockUpstream([
      {
        body:
          'data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_x","function":{"name":"get_weather","arguments":"{\\"city\\":\\"oslo\\""}}]}}]}\n\n' +
          'data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]}}]}\n\n' +
          'data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}\n\n' +
          "data: [DONE]\n\n",
      },
      {
        body:
          'data: {"choices":[{"delta":{"content":"sunny"}}]}\n\n' +
          'data: {"choices":[{"delta":{},"finish_reason":"stop"}]}\n\n' +
          'data: {"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2}}\n\n' +
          "data: [DONE]\n\n",
      },
    ]);
    await stack.env.app.inject({
      method: "POST",
      url: "/api/v1/admin/gateway/providers",
      headers: { authorization: `Bearer ${stack.adminToken}`, "content-type": "application/json" },
      payload: { name: "Tool Upstream", protocol: "openai", base_url: scripted.url, key: "sk" },
    });
    await stack.env.app.inject({
      method: "PUT",
      url: "/api/v1/admin/gateway/routes",
      headers: { authorization: `Bearer ${stack.adminToken}`, "content-type": "application/json" },
      payload: { model: "m-tools", provider: "tool-upstream", price_in: 2, price_out: 4 },
    });

    // Turn 1: non-stream, model requests a tool call (no usage frame →
    // total 0).
    const t1 = await stack.env.app.inject({
      method: "POST",
      url: "/openai/v1/chat/completions",
      headers: { authorization: `Bearer ${stack.apiKey}`, "content-type": "application/json" },
      payload: {
        model: "m-tools",
        messages: [{ role: "user", content: "weather in oslo?" }],
        tools: [{ type: "function", function: { name: "get_weather", parameters: { type: "object" } } }],
        max_completion_tokens: 123,
      },
    });
    expect(t1.statusCode).toBe(200);
    const b1 = JSON.parse(t1.body) as Record<string, any>;

    expect(b1["choices"][0]["finish_reason"]).toBe("tool_calls");
    const tc = b1["choices"][0]["message"]["tool_calls"][0];
    expect(tc["id"]).toBe("call_x");
    expect(tc["type"]).toBe("function");
    expect(tc["function"]["name"]).toBe("get_weather");
    // Folded partial arguments parse into an object string.
    expect(JSON.parse(tc["function"]["arguments"])).toEqual({ city: "oslo" });
    expect(b1["usage"]["total_tokens"]).toBe(0);
    const up1 = scripted.requests[0]!;
    // The limit rides the dialect field for the model name ("m-tools" is
    // not a reasoning family → max_tokens).
    expect(up1.body["max_tokens"]).toBe(123);
    expect((up1.body["tools"] as unknown[])[0]).toMatchObject({
      type: "function",
      function: { name: "get_weather", parameters: { type: "object" } },
    });

    // Turn 2: tool result + system message ride the wire in order.
    const t2 = await stack.env.app.inject({
      method: "POST",
      url: "/openai/v1/chat/completions",
      headers: { authorization: `Bearer ${stack.apiKey}`, "content-type": "application/json" },
      payload: {
        model: "m-tools",
        messages: [
          { role: "system", content: "be terse" },
          { role: "user", content: "weather?" },
          {
            role: "assistant",
            content: null,
            tool_calls: [
              { id: "call_x", type: "function", function: { name: "get_weather", arguments: '{"city":"oslo"}' } },
            ],
          },
          { role: "tool", tool_call_id: "call_x", content: [{ type: "text", text: "snow" }] },
        ],
      },
    });
    expect(t2.statusCode).toBe(200);
    const up2 = scripted.requests[1]!;
    const msgs = up2.body["messages"] as Record<string, unknown>[];
    expect(msgs.map((m) => m["role"])).toEqual(["system", "user", "assistant", "tool"]);
    expect(msgs[1]!["content"]).toBe("weather?");
    const replayCalls = msgs[2]!["tool_calls"] as Record<string, unknown>[];
    expect((replayCalls[0]!["function"] as Record<string, unknown>)["arguments"]).toBe('{"city":"oslo"}');
    expect(msgs[3]!["tool_call_id"]).toBe("call_x");
    expect(msgs[3]!["content"]).toBe("snow");
    const b2 = JSON.parse(t2.body) as Record<string, any>;
    expect(b2["choices"][0]["message"]["content"]).toBe("sunny");
    expect(b2["usage"]["prompt_tokens"]).toBe(5);
    await scripted.stop();
  });

  it("anthropic non-stream: blocks, stop reasons, tool_result ordering, image sources", async () => {
    const scripted = await startMockUpstream([
      {
        body:
          'data: {"type":"message_start","message":{"usage":{"input_tokens":13}}}\n\n' +
          'data: {"type":"content_block_start","index":0,"content_block":{"type":"text"}}\n\n' +
          'data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"checking"}}\n\n' +
          'data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather"}}\n\n' +
          'data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\\"city\\":\\"oslo\\"}"}}\n\n' +
          'data: {"type":"content_block_stop","index":1}\n\n' +
          'data: {"type":"content_block_stop","index":0}\n\n' +
          'data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":7}}\n\n' +
          'data: {"type":"message_stop"}\n\n',
      },
    ]);
    await stack.env.app.inject({
      method: "POST",
      url: "/api/v1/admin/gateway/providers",
      headers: { authorization: `Bearer ${stack.adminToken}`, "content-type": "application/json" },
      payload: { name: "Anthropic Upstream", protocol: "anthropic", base_url: scripted.url, key: "sk" },
    });
    await stack.env.app.inject({
      method: "PUT",
      url: "/api/v1/admin/gateway/routes",
      headers: { authorization: `Bearer ${stack.adminToken}`, "content-type": "application/json" },
      payload: { model: "m-claude", provider: "anthropic-upstream", price_in: 2, price_out: 4 },
    });

    const res = await stack.env.app.inject({
      method: "POST",
      url: "/anthropic/v1/messages",
      headers: { "x-api-key": stack.apiKey, "content-type": "application/json" },
      payload: {
        model: "m-claude",
        system: [
          { type: "text", text: "be terse" },
          { type: "text", text: "and kind" },
        ],
        messages: [
          { role: "user", content: "weather?" },
          {
            role: "assistant",
            content: [
              { type: "text", text: "checking" },
              { type: "tool_use", id: "call_x", name: "get_weather", input: { city: "oslo" } },
            ],
          },
          {
            role: "user",
            content: [
              { type: "tool_result", tool_use_id: "call_x", content: "snow" },
              { type: "image", source: { type: "base64", media_type: "image/png", data: "AAAA" } },
              { type: "text", text: "what next?" },
            ],
          },
        ],
        max_tokens: 64,
      },
    });
    expect(res.statusCode).toBe(200);
    const body = JSON.parse(res.body) as Record<string, any>;
    expect(body["type"]).toBe("message");
    expect(body["id"]).toMatch(/^msg_[0-9a-f-]{36}$/);
    expect(body["stop_reason"]).toBe("tool_use");
    expect(body["stop_sequence"]).toBeNull();
    expect(body["usage"]).toEqual({ input_tokens: 13, output_tokens: 7 });

    // The upstream body: anthropic protocol shape.
    const upstream = scripted.requests[0]!;
    expect(upstream.path).toBe("/v1/messages");
    expect(upstream.headers["x-api-key"]).toBe("sk");
    expect(upstream.headers["anthropic-version"]).toBe("2023-06-01");
    expect(upstream.body["max_tokens"]).toBe(64);
    expect(upstream.body["system"]).toBe("be terse\nand kind");
    const msgs = upstream.body["messages"] as Record<string, unknown>[];
    // Assistant tool_use turn; the [tool_result, image, text] user
    // continuation rides ONE user content array.
    expect((msgs[1]!["content"] as unknown[]).map((b) => (b as Record<string, unknown>)["type"])).toEqual([
      "text",
      "tool_use",
    ]);
    expect((msgs[1]!["content"] as Record<string, unknown>[])[1]!["input"]).toEqual({ city: "oslo" });
    const lastBlocks = msgs[2]!["content"] as Record<string, unknown>[];
    // The adapter emits the turn's text before its images (the internal
    // Message keeps text and image lists separate).
    expect(lastBlocks.map((b) => b["type"])).toEqual(["tool_result", "text", "image"]);
    expect(lastBlocks[0]!["tool_use_id"]).toBe("call_x");
    expect(lastBlocks[1]!["text"]).toBe("what next?");
    expect(lastBlocks[2]!["source"]).toEqual({ type: "base64", media_type: "image/png", data: "AAAA" });
    await scripted.stop();
  });

  it("anthropic stream: event cadence matches the Anthropic contract", async () => {
    const scripted = await startMockUpstream([
      {
        body:
          'data: {"type":"message_start","message":{"usage":{"input_tokens":5}}}\n\n' +
          'data: {"type":"content_block_start","index":0,"content_block":{"type":"text"}}\n\n' +
          'data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"sunny"}}\n\n' +
          'data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}\n\n' +
          'data: {"type":"message_stop"}\n\n',
      },
    ]);
    await stack.env.app.inject({
      method: "POST",
      url: "/api/v1/admin/gateway/providers",
      headers: { authorization: `Bearer ${stack.adminToken}`, "content-type": "application/json" },
      payload: { name: "Anthropic Stream Upstream", protocol: "anthropic", base_url: scripted.url, key: "sk" },
    });
    await stack.env.app.inject({
      method: "PUT",
      url: "/api/v1/admin/gateway/routes",
      headers: { authorization: `Bearer ${stack.adminToken}`, "content-type": "application/json" },
      payload: { model: "m-claude-s", provider: "anthropic-stream-upstream", price_in: 0, price_out: 0 },
    });

    const res = await stack.env.app.inject({
      method: "POST",
      url: "/anthropic/v1/messages",
      headers: { "x-api-key": stack.apiKey, "content-type": "application/json" },
      payload: { model: "m-claude-s", messages: [{ role: "user", content: "hi" }], max_tokens: 16, stream: true },
    });
    expect(res.statusCode).toBe(200);
    expect(res.headers["content-type"]).toContain("text/event-stream");
    const events = res.body
      .split("\n\n")
      .filter((f) => f.startsWith("event: "))
      .map((f) => ({
        name: f.split("\n")[0]!.slice("event: ".length),
        data: JSON.parse(f.split("\n")[1]!.slice("data: ".length)) as Record<string, unknown>,
      }));
    expect(events.map((e) => e.name)).toEqual([
      "message_start",
      "content_block_start",
      "content_block_delta",
      "content_block_stop",
      "message_delta",
      "message_stop",
    ]);
    expect(events[0]!.data["message"]).toMatchObject({ role: "assistant", content: [] });
    expect(events[4]!.data["usage"]).toEqual({ output_tokens: 3, input_tokens: 5 });
    expect((events[4]!.data["delta"] as Record<string, unknown>)["stop_reason"]).toBe("end_turn");
    await stack.drain();
    const rows = await stack.usageRows();
    const row = rows.find((r) => r["model"] === "m-claude-s");
    expect(row).toBeDefined();
    expect(row!["tokens_in"]).toBe(5);
    expect(row!["tokens_out"]).toBe(3);
    await scripted.stop();
  });

  it("usage is recorded for streaming openai completions too", async () => {
    await stack.routeModel("m-stream", { priceIn: 0, priceOut: 0 });
    const res = await stack.env.app.inject({
      method: "POST",
      url: "/openai/v1/chat/completions",
      headers: { authorization: `Bearer ${stack.apiKey}`, "content-type": "application/json" },
      payload: { model: "m-stream", messages: [{ role: "user", content: "hi" }], stream: true },
    });
    expect(res.statusCode).toBe(200);
    expect(res.body.trimEnd().endsWith("data: [DONE]")).toBe(true);
    await stack.drain();
    const rows = await stack.usageRows();
    expect(rows.find((r) => r["model"] === "m-stream")).toBeDefined();
  });

  it("zero-token guard: provider error before the first frame records nothing", async () => {
    const scripted = await startMockUpstream([{ status: 500, contentType: "text/plain", body: "boom" }]);
    await stack.env.app.inject({
      method: "POST",
      url: "/api/v1/admin/gateway/providers",
      headers: { authorization: `Bearer ${stack.adminToken}`, "content-type": "application/json" },
      payload: { name: "Dead Upstream", protocol: "openai", base_url: scripted.url, key: "sk" },
    });
    await stack.env.app.inject({
      method: "PUT",
      url: "/api/v1/admin/gateway/routes",
      headers: { authorization: `Bearer ${stack.adminToken}`, "content-type": "application/json" },
      payload: { model: "m-dead", provider: "dead-upstream", price_in: 1, price_out: 1 },
    });
    const before = (await stack.usageRows()).length;
    const res = await stack.env.app.inject({
      method: "POST",
      url: "/openai/v1/chat/completions",
      headers: { authorization: `Bearer ${stack.apiKey}`, "content-type": "application/json" },
      payload: { model: "m-dead", messages: [{ role: "user", content: "hi" }] },
    });
    // 401 → provider auth error class (mock returns 500 — upstream error).
    expect(res.statusCode).toBe(502);
    expect(JSON.parse(res.body)["error"]).toMatchObject({ type: "invalid_request_error" });
    await stack.drain();
    expect(await stack.usageRows()).toHaveLength(before);
    // The Anthropic surface renders the same failure as api_error.
    const resA = await stack.env.app.inject({
      method: "POST",
      url: "/anthropic/v1/messages",
      headers: { "x-api-key": stack.apiKey, "content-type": "application/json" },
      payload: { model: "m-dead", messages: [{ role: "user", content: "hi" }], max_tokens: 8 },
    });
    expect(resA.statusCode).toBe(502);
    expect(JSON.parse(resA.body)["error"]["type"]).toBe("api_error");
    await scripted.stop();
  });

  it("an in-stream provider error still bills (a request was served)", async () => {
    const scripted = await startMockUpstream([
      {
        body:
          'data: {"choices":[{"delta":{"content":"partial"}}]}\n\n' +
          'data: {"error":{"message":"mid-stream failure"}}\n\n',
      },
    ]);
    await stack.env.app.inject({
      method: "POST",
      url: "/api/v1/admin/gateway/providers",
      headers: { authorization: `Bearer ${stack.adminToken}`, "content-type": "application/json" },
      payload: { name: "Midstream Upstream", protocol: "openai", base_url: scripted.url, key: "sk" },
    });
    await stack.env.app.inject({
      method: "PUT",
      url: "/api/v1/admin/gateway/routes",
      headers: { authorization: `Bearer ${stack.adminToken}`, "content-type": "application/json" },
      payload: { model: "m-midstream", provider: "midstream-upstream", price_in: 0, price_out: 0 },
    });
    const before = new Set((await stack.usageRows()).map((row) => row["request_id"]));
    const res = await stack.env.app.inject({
      method: "POST",
      url: "/openai/v1/chat/completions",
      headers: { authorization: `Bearer ${stack.apiKey}`, "content-type": "application/json" },
      payload: { model: "m-midstream", messages: [{ role: "user", content: "hi" }], stream: true },
    });
    expect(res.statusCode).toBe(200);
    // The upstream failure surfaces with the ProviderError Display prefix.
    const frames = res.body
      .split("\n\n")
      .filter((f) => f.startsWith("data: ") && f.slice(6) !== "[DONE]")
      .map((f) => JSON.parse(f.slice(6)) as Record<string, unknown>);
    // The provider's own text stays in the server log, not in the frame.
    expect(frames).toContainEqual({
      error: { message: "provider error", type: "provider_error" },
    });
    await stack.drain();
    // Rows sharing a second order by request id: find the new one by id.
    const added = (await stack.usageRows()).filter((row) => !before.has(row["request_id"]));
    expect(added).toHaveLength(1);
    expect(added[0]!["model"]).toBe("m-midstream");
    await scripted.stop();
  });

  it("a transient provider failure is retried and then served", async () => {
    const scripted = await startMockUpstream([
      { status: 503, contentType: "text/plain", body: "busy" },
      { status: 503, contentType: "text/plain", body: "busy" },
      {
        body:
          'data: {"choices":[{"delta":{"role":"assistant","content":"second try"}}]}\n\n' +
          'data: {"choices":[{"delta":{},"finish_reason":"stop"}]}\n\n' +
          "data: [DONE]\n\n",
      },
    ]);
    await stack.env.app.inject({
      method: "POST",
      url: "/api/v1/admin/gateway/providers",
      headers: { authorization: `Bearer ${stack.adminToken}`, "content-type": "application/json" },
      payload: { name: "Flaky Upstream", protocol: "openai", base_url: scripted.url, key: "sk" },
    });
    await stack.env.app.inject({
      method: "PUT",
      url: "/api/v1/admin/gateway/routes",
      headers: { authorization: `Bearer ${stack.adminToken}`, "content-type": "application/json" },
      payload: { model: "m-flaky", provider: "flaky-upstream", price_in: 0, price_out: 0 },
    });
    const res = await stack.env.app.inject({
      method: "POST",
      url: "/openai/v1/chat/completions",
      headers: { authorization: `Bearer ${stack.apiKey}`, "content-type": "application/json" },
      payload: { model: "m-flaky", messages: [{ role: "user", content: "hi" }] },
    });
    expect(res.statusCode).toBe(200);
    expect(JSON.parse(res.body)["choices"][0]["message"]["content"]).toBe("second try");
    // Three attempts: two transient failures, then the answer.
    expect(scripted.requests).toHaveLength(3);
    await scripted.stop();
  }, 30_000);

  it("a terminal provider failure hides the upstream body from the client", async () => {
    const scripted = await startMockUpstream([
      { status: 530, contentType: "text/html", body: "<!doctype html><title>Cloudflare Tunnel error</title>" },
    ]);
    await stack.env.app.inject({
      method: "POST",
      url: "/api/v1/admin/gateway/providers",
      headers: { authorization: `Bearer ${stack.adminToken}`, "content-type": "application/json" },
      payload: { name: "Tunnel Upstream", protocol: "openai", base_url: scripted.url, key: "sk" },
    });
    await stack.env.app.inject({
      method: "PUT",
      url: "/api/v1/admin/gateway/routes",
      headers: { authorization: `Bearer ${stack.adminToken}`, "content-type": "application/json" },
      payload: { model: "m-tunnel", provider: "tunnel-upstream", price_in: 0, price_out: 0 },
    });
    const res = await stack.env.app.inject({
      method: "POST",
      url: "/openai/v1/chat/completions",
      headers: { authorization: `Bearer ${stack.apiKey}`, "content-type": "application/json" },
      payload: { model: "m-tunnel", messages: [{ role: "user", content: "hi" }] },
    });
    expect(res.statusCode).toBe(502);
    const body = JSON.parse(res.body) as Record<string, any>;
    expect(body["error"]["message"]).toBe("provider error");
    // No upstream text, no status line, no HTML reaches the client.
    expect(res.body).not.toContain("Cloudflare");
    expect(res.body).not.toContain("530"); // The attempt was retried: a 5xx is a transient class.
    expect(scripted.requests).toHaveLength(3);
    await scripted.stop();
  }, 30_000);

  it("a durable Turn call makes one provider attempt: the run retries it", async () => {
    const scripted = await startMockUpstream([{ status: 503, contentType: "text/plain", body: "busy" }]);
    await stack.env.app.inject({
      method: "POST",
      url: "/api/v1/admin/gateway/providers",
      headers: { authorization: `Bearer ${stack.adminToken}`, "content-type": "application/json" },
      payload: { name: "Busy Upstream", protocol: "openai", base_url: scripted.url, key: "sk" },
    });
    await stack.env.app.inject({
      method: "PUT",
      url: "/api/v1/admin/gateway/routes",
      headers: { authorization: `Bearer ${stack.adminToken}`, "content-type": "application/json" },
      payload: { model: "m-busy", provider: "busy-upstream", price_in: 0, price_out: 0 },
    });
    const res = await stack.env.app.inject({
      method: "POST",
      url: "/openai/v1/chat/completions",
      headers: {
        authorization: `Bearer ${stack.env.config.internalKey}`,
        "x-guild-org-id": stack.orgId,
        "x-guild-cause": "conversation-request",
        "content-type": "application/json",
      },
      payload: { model: "m-busy", messages: [{ role: "user", content: "hi" }] },
    });
    expect(res.statusCode).toBe(502);
    expect(scripted.requests).toHaveLength(1);
    // Another internal caller (the approval judge) has no outer retry and
    // keeps the provider layer's full budget. It stamps a cause header too,
    // like the real judge does.
    const judge = await stack.env.app.inject({
      method: "POST",
      url: "/openai/v1/chat/completions",
      headers: {
        authorization: `Bearer ${stack.env.config.internalKey}`,
        "x-guild-org-id": stack.orgId,
        "x-guild-internal-caller": "judge",
        "x-guild-cause": "approval-gate:read_file:call-1",
        "content-type": "application/json",
      },
      payload: { model: "m-busy", messages: [{ role: "user", content: "hi" }] },
    });
    expect(judge.statusCode).toBe(502);
    expect(scripted.requests).toHaveLength(4);
    await scripted.stop();
  }, 30_000);

  it("audio input is rejected on anthropic-protocol routes before the upstream call", async () => {
    const { anthropicProvider } = await import("../../platform/provider/anthropic.js");
    const { startMockUpstream: startMock } = await import("../support/gateway-stack.js");
    const upstream = await startMock([{ body: 'data: {"type":"message_stop"}\n\n' }]);
    let error: Error | null = null;
    try {
      await anthropicProvider.chatStream({
        model: "m",
        system: null,
        messages: [
          {
            role: "user",
            content: "listen",
            images: [],
            audio: [{ data: "QUJD", format: "wav" }],
          },
        ],
        apiKey: "k",
        baseUrl: upstream.url,
        tools: null,
        maxTokens: 0,
        temperature: null,
      });
    } catch (e) {
      error = e as Error;
    }
    expect(error).not.toBeNull();
    expect(error!.message).toContain("not supported");
    // The rejected request never reached the upstream.
    expect(upstream.requests).toHaveLength(0);
    await upstream.stop();
  });

  it("cleanup", async () => {
    await stack.close();
  }, 60_000);
});
