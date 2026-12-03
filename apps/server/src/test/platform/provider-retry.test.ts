// The provider failure path: how a non-2xx answer is classified, when an
// attempt is repeated, and what the transcript says about a failed run.

import { describe, expect, it } from "vitest";
import { ProviderError } from "../../platform/provider/types.js";
import { providerAnswer, withProviderRetry } from "../../platform/provider/retry.js";
import { createServer, type Server } from "node:http";
import { failureText } from "../../chats/conversation-events.js";

describe("provider failure classification", () => {
  it("a 5xx answer is transient, and its body stays out of the message", () => {
    const html = "<!doctype html><title>Cloudflare Tunnel error</title>";
    const error = ProviderError.fromStatus(530, html);
    expect(error.message).toBe("provider error");
    expect(error.detail).toBe(`status 530: (html body, ${html.length} chars)`);
    expect(error.transient).toBe(true);
  });

  it("a request rejection is not retried", () => {
    const error = ProviderError.fromStatus(400, '{"detail":"bad model"}');
    expect(error.transient).toBe(false);
    expect(error.detail).toBe('status 400: {"detail":"bad model"}');
  });

  it("a rate limit is transient and carries the provider's Retry-After", () => {
    const error = ProviderError.fromStatus(429, "", new Headers({ "retry-after": "2" }));
    expect(error.kind).toBe("rateLimited");
    expect(error.transient).toBe(true);
    expect(error.retryAfterMs).toBe(2_000);
    expect(error.detail).toBe("status 429: (empty body)");
  });

  it("keeps the status line for auth failures", () => {
    const error = ProviderError.fromStatus(401, '{"error":"bad key"}');
    expect(error.message).toBe("provider auth failed (check org key)");
    expect(error.detail).toBe('status 401: {"error":"bad key"}');
    expect(error.transient).toBe(false);
  });

  it("a long text body keeps only its first line", () => {
    const error = ProviderError.fromStatus(503, `line one\n${"x".repeat(500)}`);
    expect(error.detail).toBe("status 503: line one");
  });
});

describe("provider attempt retry", () => {
  const policy = { attempts: 3, baseDelayMs: 1, sleep: async () => {} };

  it("repeats a transient failure and returns the later answer", async () => {
    let calls = 0;
    const answer = await withProviderRetry(async () => {
      calls += 1;
      if (calls < 3) throw ProviderError.fromStatus(503, "busy");
      return "served";
    }, policy);
    expect(answer).toBe("served");
    expect(calls).toBe(3);
  });

  it("stops after the last attempt", async () => {
    let calls = 0;
    await expect(
      withProviderRetry(async () => {
        calls += 1;
        throw ProviderError.fromStatus(503, "busy");
      }, policy),
    ).rejects.toBeInstanceOf(ProviderError);
    expect(calls).toBe(3);
  });

  it("stops at once when the provider asks for a wait past the ceiling", async () => {
    let calls = 0;
    await expect(
      withProviderRetry(
        async () => {
          calls += 1;
          throw ProviderError.fromStatus(429, "slow down", new Headers({ "retry-after": "120" }));
        },
        { ...policy, maxWaitMs: 10_000 },
      ),
    ).rejects.toBeInstanceOf(ProviderError);
    expect(calls).toBe(1);
  });

  it("does not repeat a request rejection", async () => {
    let calls = 0;
    await expect(
      withProviderRetry(async () => {
        calls += 1;
        throw ProviderError.fromStatus(400, "bad");
      }, policy),
    ).rejects.toBeInstanceOf(ProviderError);
    expect(calls).toBe(1);
  });
});

describe("provider answer opening", () => {
  /** A server whose next `statuses.length` answers follow the script; a 200
   *  answer streams the frames it was given. */
  async function upstream(script: { status: number; frames?: string[] }[]): Promise<{ url: string; server: Server }> {
    let call = 0;
    const server = createServer((req, res) => {
      req.resume();
      req.on("end", () => {
        const step = script[Math.min(call, script.length - 1)]!;
        call += 1;
        res.writeHead(step.status, { "content-type": "text/event-stream" });
        for (const frame of step.frames ?? []) res.write(frame);
        res.end();
      });
    });
    await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
    const address = server.address();
    if (address === null || typeof address === "string") throw new Error("bind failed");
    return { url: `http://127.0.0.1:${address.port}`, server };
  }

  const frames = async function* (res: Response): AsyncIterable<string> {
    for await (const chunk of res.body as unknown as AsyncIterable<Uint8Array>) {
      yield Buffer.from(chunk).toString("utf8");
    }
  };

  it("repeats a 200 answer that closed before its first frame", async () => {
    const { url, server } = await upstream([{ status: 200 }, { status: 200, frames: ["data: hello\n\n"] }]);
    try {
      const answer = await providerAnswer(url, { method: "POST" }, frames);
      const seen: string[] = [];
      for await (const frame of answer) seen.push(frame);
      expect(seen).toEqual(["data: hello\n\n"]);
    } finally {
      server.close();
    }
  });

  it("keeps a Retry-After that arrived with the 200 headers", async () => {
    const seen: (number | null)[] = [];
    const server = createServer((req, res) => {
      req.resume();
      req.on("end", () => {
        res.writeHead(200, { "content-type": "text/event-stream", "retry-after": "30" });
        res.end();
      });
    });
    await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
    const address = server.address();
    if (address === null || typeof address === "string") throw new Error("bind failed");
    try {
      await expect(
        providerAnswer(`http://127.0.0.1:${address.port}`, { method: "POST" }, frames, 1).catch((error: unknown) => {
          seen.push(error instanceof ProviderError ? error.retryAfterMs : null);
          throw error;
        }),
      ).rejects.toBeInstanceOf(ProviderError);
      expect(seen).toEqual([30_000]);
    } finally {
      server.close();
    }
  });

  it("does not repeat a failure after the first frame", async () => {
    const { url, server } = await upstream([{ status: 200, frames: ["data: one\n\n"] }]);
    try {
      const answer = await providerAnswer(url, { method: "POST" }, frames);
      const seen: string[] = [];
      for await (const frame of answer) seen.push(frame);
      expect(seen).toEqual(["data: one\n\n"]);
    } finally {
      server.close();
    }
  });
});

describe("failed generation transcript text", () => {
  it("names the provider failure instead of repeating its wire error", () => {
    expect(failureText('502: {"error":{"message":"provider error","type":"provider_error"}}')).toBe(
      "Cannot reach the model provider. Please try again later.",
    );
  });

  it("says it is retrying while the run is still going", () => {
    expect(failureText('502: {"error":{"message":"provider error"}}', true)).toBe(
      "Cannot reach the model provider. Retrying…",
    );
  });

  it("keeps a detail the user can act on", () => {
    expect(failureText("model is not available")).toBe("model is not available");
  });
});
