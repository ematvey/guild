import { afterEach, describe, expect, it, vi } from "vitest";
import {
  cachedAttachmentBlobUrl,
  clearAttachmentBlobCache,
  peekCachedAttachmentBlobUrl,
  retainCachedAttachmentBlobUrl,
  searchThreads,
} from "./chats";
import { request, requestResponse } from "./request";

vi.mock("./request", async (importOriginal) => {
  const actual = await importOriginal<typeof import("./request")>();
  return {
    ...actual,
    request: vi.fn(actual.request),
    requestResponse: vi.fn(async () => new Response(new Blob(["img"], { type: "image/png" }), { status: 200 })),
  };
});

describe("cachedAttachmentBlobUrl", () => {
  afterEach(() => {
    clearAttachmentBlobCache();
    vi.restoreAllMocks();
  });

  it("defers URL revocation while a retained consumer is mounted across >64 loads", async () => {
    let seq = 0;
    vi.spyOn(URL, "createObjectURL").mockImplementation(() => `blob:mock-${++seq}`);
    const revoke = vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => {});

    const releaseFirst = retainCachedAttachmentBlobUrl("att-0");
    const firstUrl = await cachedAttachmentBlobUrl("att-0");
    expect(firstUrl).toBe("blob:mock-1");

    // Load 65 more distinct attachments to force LRU eviction of att-0.
    for (let i = 1; i <= 65; i += 1) {
      await cachedAttachmentBlobUrl(`att-${i}`);
    }

    // att-0 is still retained by its mounted consumer, so its blob URL must stay alive.
    expect(revoke).not.toHaveBeenCalledWith(firstUrl);
    expect(peekCachedAttachmentBlobUrl("att-0")).toBe(firstUrl);

    // Force eviction again, then release the consumer: revocation happens only now.
    for (let i = 66; i <= 130; i += 1) {
      await cachedAttachmentBlobUrl(`att-${i}`);
    }
    expect(revoke).not.toHaveBeenCalledWith(firstUrl);
    releaseFirst();
    expect(revoke).toHaveBeenCalledWith(firstUrl);
  });

  it("revokes and discards an in-flight fetch that resolves after clearAttachmentBlobCache", async () => {
    let seq = 0;
    vi.spyOn(URL, "createObjectURL").mockImplementation(() => `blob:late-${++seq}`);
    const revoke = vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => {});

    let resolveFetch!: (res: Response) => void;
    vi.mocked(requestResponse).mockImplementationOnce(
      () =>
        new Promise<Response>((resolve) => {
          resolveFetch = resolve;
        }),
    );

    const pending = cachedAttachmentBlobUrl("att-secret");
    clearAttachmentBlobCache();
    resolveFetch(new Response(new Blob(["secret"], { type: "image/png" }), { status: 200 }));

    expect(await pending).toBeNull();
    expect(peekCachedAttachmentBlobUrl("att-secret")).toBeNull();
    expect(revoke).toHaveBeenCalledWith("blob:late-1");
  });
});

describe("searchThreads", () => {
  afterEach(() => {
    vi.clearAllMocks();
  });

  it("serializes query and filter params and forwards AbortSignal", async () => {
    const controller = new AbortController();
    vi.mocked(request).mockResolvedValueOnce({
      hits: [
        {
          chat_id: "c-1",
          chat_title: "Release notes",
          seq: 12,
          type: "user_message",
          ts: "2026-04-01T10:00:00Z",
          snippet: "Deploy PROJ-263",
          archived: false,
          project_id: "p-1",
        },
      ],
      truncated: false,
    });

    const res = await searchThreads("PROJ-263", {
      limit: 10,
      projectId: "p-1",
      after: "2026-03-01T00:00:00Z",
      before: "2026-05-01T00:00:00Z",
      signal: controller.signal,
    });

    expect(request).toHaveBeenCalledWith(
      "GET",
      "/api/v1/threads/search?q=PROJ-263&limit=10&project_id=p-1&after=2026-03-01T00%3A00%3A00Z&before=2026-05-01T00%3A00%3A00Z",
      undefined,
      { signal: controller.signal },
    );
    expect(res.hits).toHaveLength(1);
    expect(res.hits[0]?.chat_id).toBe("c-1");
    expect(res.truncated).toBe(false);
  });
});
