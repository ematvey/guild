// The provider failure path: how a non-2xx answer is classified, when an
// attempt is repeated, and what the transcript says about a failed run.

import { describe, expect, it } from "vitest";
import { ProviderError } from "../../platform/provider/types.js";
import { withProviderRetry } from "../../platform/provider/retry.js";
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
