import { afterEach, describe, expect, it, vi } from "vitest";
import { openAiProvider } from "../../platform/provider/openai.js";
import { anthropicProvider } from "../../platform/provider/anthropic.js";
import type { ProviderChunk, ProviderError, ProviderRequest } from "../../platform/provider/types.js";

const request: ProviderRequest = {
  model: "m1",
  system: null,
  messages: [{ role: "user", content: "hello" }],
  apiKey: "k",
  baseUrl: "http://provider.test",
  tools: null,
  maxTokens: 0,
  temperature: null,
};

async function collect(
  stream: AsyncIterable<ProviderChunk | ProviderError>,
): Promise<(ProviderChunk | ProviderError)[]> {
  const items: (ProviderChunk | ProviderError)[] = [];
  for await (const item of stream) items.push(item);
  return items;
}

/** A body that yields its frames only when `release()` is called. */
function gatedStream(frames: string[]): { body: ReadableStream<Uint8Array>; release(): void } {
  const encoder = new TextEncoder();
  let open: (() => void) | null = null;
  const opened = new Promise<void>((resolve) => {
    open = resolve;
  });
  const body = new ReadableStream<Uint8Array>({
    async start(controller) {
      await opened;
      for (const frame of frames) controller.enqueue(encoder.encode(frame));
      controller.close();
    },
  });
  return { body, release: () => open?.() };
}

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe("provider responses", () => {
  it("accepts OpenAI response headers after 60 seconds", async () => {
    vi.useFakeTimers();
    const gate = gatedStream([
      'data: {"choices":[{"delta":{"content":"hi"},"finish_reason":null}]}\n\n',
      'data: {"choices":[{"delta":{},"finish_reason":"stop"}]}\n\n',
      "data: [DONE]\n\n",
    ]);
    vi.stubGlobal(
      "fetch",
      (_url: string, init: RequestInit) =>
        new Promise<Response>((resolve, reject) => {
          const timer = setTimeout(() => resolve(new Response(gate.body)), 61_000);
          init.signal?.addEventListener(
            "abort",
            () => {
              clearTimeout(timer);
              reject(init.signal?.reason);
            },
            { once: true },
          );
        }),
    );
    const pending = openAiProvider.chatStream(request);
    await vi.advanceTimersByTimeAsync(61_000);
    // The call opens on its first frame, so the body is released before the
    // stream is handed back.
    gate.release();
    const stream = await pending;
    const items = await collect(stream);
    expect(items.some((item) => item.kind === "text")).toBe(true);
    expect(items.some((item) => item.kind === "finished")).toBe(true);
  });

  it("accepts Anthropic response headers after 60 seconds", async () => {
    vi.useFakeTimers();
    const gate = gatedStream([
      'data: {"type":"message_start","message":{"usage":{"input_tokens":1}}}\n\n',
      'data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}\n\n',
      'data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}\n\n',
      'data: {"type":"message_stop"}\n\n',
    ]);
    vi.stubGlobal(
      "fetch",
      (_url: string, init: RequestInit) =>
        new Promise<Response>((resolve, reject) => {
          const timer = setTimeout(() => resolve(new Response(gate.body)), 61_000);
          init.signal?.addEventListener(
            "abort",
            () => {
              clearTimeout(timer);
              reject(init.signal?.reason);
            },
            { once: true },
          );
        }),
    );
    const pending = anthropicProvider.chatStream(request);
    await vi.advanceTimersByTimeAsync(61_000);
    gate.release();
    const stream = await pending;
    const items = await collect(stream);
    expect(items.some((item) => item.kind === "finished")).toBe(true);
  });
});
