import { afterEach, describe, expect, it, vi } from "vitest";
import {
  cachedAttachmentBlobUrl,
  clearAttachmentBlobCache,
  peekCachedAttachmentBlobUrl,
  retainCachedAttachmentBlobUrl,
} from "./chats";
import { requestResponse } from "./request";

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
