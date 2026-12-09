import { afterEach, describe, expect, it, vi } from "vitest";

describe("settings reads distinguish failures from defaults", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("getApproval rejects failed reads", async () => {
    const transport = await import("./approvals");
    vi.stubGlobal("localStorage", { getItem: () => null });
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response("unavailable", { status: 503 })),
    );
    await expect(transport.getApproval()).rejects.toThrow("503");
  });

});

describe("approval decisions", () => {
  afterEach(() => vi.unstubAllGlobals());

  it.each([
    ["call-123", "call-123"],
    ["call-123/c1", "call-123/c1"],
    ["call-123/../c1", "call-123%2F..%2Fc1"],
    ["call-123/./c1", "call-123%2F.%2Fc1"],
    ["call-123//c1", "call-123%2F%2Fc1"],
    ["call-123/c1?value#fragment", "call-123/c1%3Fvalue%23fragment"],
  ])("posts approval for %s using the expected URL", async (callId, approvalPath) => {
    const { postApproval } = await import("./approvals");
    vi.stubGlobal("localStorage", { getItem: () => null });
    const fetch = vi.fn(async () => new Response(JSON.stringify({ ok: true })));
    vi.stubGlobal("fetch", fetch);

    await expect(postApproval("chat-123", callId, true)).resolves.toEqual({ ok: true });
    expect(fetch).toHaveBeenCalledWith(
      `/api/v1/threads/chat-123/approvals/${approvalPath}`,
      expect.objectContaining({ method: "POST", body: JSON.stringify({ approved: true }) }),
    );
  });
});
