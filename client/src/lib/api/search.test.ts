import { beforeEach, describe, expect, it, vi } from "vitest";
import { searchGlobal } from "./search";
import { request } from "./request";

vi.mock("./request", () => ({
  request: vi.fn(),
}));

describe("searchGlobal", () => {
  beforeEach(() => {
    vi.mocked(request).mockReset();
  });

  it("short-circuits blank queries without calling the server", async () => {
    const res = await searchGlobal("   ");
    expect(request).not.toHaveBeenCalled();
    expect(res).toEqual({ query: "", hits: [], counts: {}, truncated: false });
  });

  it("serializes query, types, limit and forwards AbortSignal", async () => {
    const controller = new AbortController();
    vi.mocked(request).mockResolvedValueOnce({
      query: "grafana",
      hits: [
        {
          kind: "connection",
          id: "grafana",
          title: "Grafana",
          subtitle: "Shared",
          score: 5,
          meta: { connection_kind: "integration", slug: "grafana", scope: "shared" },
        },
      ],
      counts: { connection: 1 },
      truncated: false,
    });

    const res = await searchGlobal(" grafana ", {
      types: ["chat", "connection"],
      limit: 12,
      signal: controller.signal,
    });

    expect(request).toHaveBeenCalledWith(
      "GET",
      "/api/v1/search?q=grafana&types=chat%2Cconnection&limit=12",
      undefined,
      { signal: controller.signal },
    );
    expect(res.hits).toHaveLength(1);
    expect(res.hits[0]?.id).toBe("grafana");
    expect(res.counts.connection).toBe(1);
    expect(res.truncated).toBe(false);
  });
});
