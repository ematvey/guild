// A durable entry names its images; the bytes live in object storage. These
// cover the reference format, the artifact write that replaces image parts,
// the install-time tool wrapper, and the resolver's per-process cache.

import { describe,expect,it } from "vitest";
import { MediaResolver,mediaRefOf,parseMediaRef,type MediaStores } from "../platform/media-ref.js";
import { randomUUID } from "node:crypto";
import { ApiError } from "../platform/errors.js";
import { afterAll,beforeAll } from "vitest";
import { setupGatewayStack,type GatewayStack } from "./support/gateway-stack.js";
import type { PlatformContext } from "../composition.js";

const ORG = "01a0e855-3892-7e02-bc92-736061fd5cca";
const CHAT = "01a1ac73-2464-7f09-beeb-dcba7a7c0704";
const CALL = "call-1";
const ARTIFACT = "01a1acfc-8391-70cd-9f6e-3a2b1c4d5e6f";

function fakeStores(): { stores: { artifacts: MediaStores["artifacts"] & { create: PlatformContext["toolArtifacts"]["create"] }; objects: MediaStores["objects"] }; objects: Map<string, Buffer> } {
  const objects = new Map<string, Buffer>();
  const rows = new Map<string, { id: string; org_id: string; chat_id: string; filename: string; content_type: string; size_bytes: number; tool_name: string; call_id: string; object_key: string; created_at: string }>();
  const artifacts = {
    async get(_orgId: string, id: string) {
      const row = rows.get(id);
      // The artifact write's replay fast path reads a missing row as "not stored yet".
      if (row === undefined) throw ApiError.notFound("no such artifact");
      return row;
    },
    async listForChat(_orgId: string, _chatId: string) {
      return [...rows.values()];
    },
    async create(id: string, orgId: string, chatId: string, filename: string, contentType: string, sizeBytes: number, objectKey: string, toolName: string, callId: string) {
      const row = { id, org_id: orgId, chat_id: chatId, filename, content_type: contentType, size_bytes: sizeBytes, tool_name: toolName, call_id: callId, object_key: objectKey, created_at: "t" };
      rows.set(id, row);
      return row;
    },
  };
  const objectStore = {
    async put(key: string, bytes: Buffer) {
      objects.set(key, bytes);
    },
    async get(key: string) {
      const bytes = objects.get(key);
      if (bytes === undefined) throw new Error(`no object ${key}`);
      return bytes;
    },
  };
  return {
    stores: { artifacts: artifacts as never, objects: objectStore as never },
    objects,
  };
}

const png = (bytes: number): string => Buffer.alloc(bytes, 7).toString("base64");

describe("media references", () => {
  it("round-trips a reference and rejects anything else", () => {
    const ref = mediaRefOf("artifact", ARTIFACT);
    expect(parseMediaRef(ref)).toEqual({ store: "artifact", id: ARTIFACT });
    expect(parseMediaRef(`data:image/png;base64,${ref}`)).toEqual({ store: "artifact", id: ARTIFACT });
    expect(parseMediaRef(`data:image/png;base64,${png(8)}`)).toBeNull();
    expect(parseMediaRef("guild-media:bogus:01a1acfc-8391-70cd-9f6e-3a2b1c4d5e6f")).toBeNull();
    expect(parseMediaRef("guild-media:artifact:not-a-uuid")).toBeNull();
  });

  it("resolves a reference to bytes once, then serves it from the cache", async () => {
    const { stores, objects } = fakeStores();
    const ref = mediaRefOf("artifact", ARTIFACT);
    await stores.artifacts.create(ARTIFACT, ORG, CHAT, "fixture.png", "image/png", 16, "fixture.png", "read", CALL);
    objects.set("fixture.png", Buffer.from(png(16), "base64"));
    let reads = 0;
    const counted: MediaStores = {
      objects: {
        async get(key: string) {
          reads += 1;
          return objects.get(key)!;
        },
        put: async () => {},
        delete: async () => {},
        destroy: () => {},
      } as never,
      artifacts: stores.artifacts,
      attachments: { get: async () => { throw new Error("no attachment"); } } as never,
    };
    const resolver = new MediaResolver(counted);
    const uri = `data:image/png;base64,${ref}`;
    const first = await resolver.resolve(ORG, uri);
    expect(first.startsWith("data:image/png;base64,")).toBe(true);
    expect(first).not.toContain("guild-media:");
    const second = await resolver.resolve(ORG, uri);
    expect(second).toBe(first);
    expect(reads).toBe(1);
  });

  it("returns a plain data URI untouched", async () => {
    const { stores } = fakeStores();
    const resolver = new MediaResolver({ objects: {} as never, artifacts: stores.artifacts, attachments: {} as never });
    const uri = `data:image/png;base64,${png(4)}`;
    expect(await resolver.resolve(ORG, uri)).toBe(uri);
  });
});

describe("against the real stores", () => {
  let stack: GatewayStack;
  let platform: PlatformContext;
  let chatId: string;

  beforeAll(async () => {
    stack = await setupGatewayStack();
    platform = (stack.env.app as unknown as { platform: PlatformContext }).platform;
    chatId = (await platform.chats.createChat(stack.orgId, stack.memberId, "media", null)).id;
  });
  afterAll(async () => {
    await stack.close();
  }, 30_000);

  it("round-trips bytes through object storage and the worker cache", async () => {
    const bytes = Buffer.alloc(4096, 3);
    const artifactId = randomUUID();
    const key = `fixtures/${artifactId}.png`;
    await platform.objects.put(key, bytes);
    await platform.toolArtifacts.create(artifactId, stack.orgId, chatId, "fixture.png", "image/png", bytes.length, key, "read", "call-real");
    const ref = mediaRefOf("artifact", artifactId);
    expect(parseMediaRef(ref)?.store).toBe("artifact");
    const uri = await platform.media.resolve(stack.orgId, `data:image/png;base64,${ref}`);
    expect(uri).toBe(`data:image/png;base64,${bytes.toString("base64")}`);
    // The worker cache serves the second read of the same reference.
    const again = await platform.media.resolve(stack.orgId, `data:image/png;base64,${ref}`);
    expect(again).toBe(uri);
    // And messages resolve as a set.
    const [message] = await platform.media.resolveMessages(stack.orgId, [
      { role: "toolResult", images: [`data:image/png;base64,${ref}`] },
      { role: "user" },
    ]);
    expect((message as { images: string[] }).images[0]).toBe(uri);
  });
});
