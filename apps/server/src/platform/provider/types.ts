// Model provider abstraction (crates/guild-core/src/provider/mod.rs port):
// every supported provider conforms to either the OpenAI wire shape or the
// Anthropic wire shape. Route resolution keys off the wire protocol, never
// off the provider's display name.
//
// Message/ToolCall/ToolSpec/MessageAudio come from @guild/wire/rest, the
// hand-written TypeScript side of protocol/rest.schema.json — single source of
// truth, no hand mirrors.
import type { Message, MessageAudio, ToolCall, ToolSpec } from "@guild/wire/rest";

export type { MessageAudio, ToolCall, ToolSpec };

/** The internal model-facing message = protocol::api::Message. Optional
 *  fields are absent (not null) in payloads — serde defaults on the Rust
 *  side. */
export type InternalMessage = Message;

export function hasMedia(message: InternalMessage): boolean {
  return (message.images?.length ?? 0) > 0 || (message.audio?.length ?? 0) > 0;
}

/** One streamed piece of an assistant turn. */
export interface ChatChunk {
  textDelta: string;
  tokensIn?: number;
  tokensOut?: number;
  /** Usage-frame detail (OpenAI completion_tokens_details.reasoning_tokens). */
  reasoningTokens?: number;
}

export type ProviderChunk =
  | ({ kind: "text" } & ChatChunk)
  | ({ kind: "thinking" } & ChatChunk)
  | { kind: "toolCallDelta"; index: number; id?: string; name?: string; argumentsDelta: string }
  | { kind: "toolCallDone"; call: ToolCall }
  | { kind: "finished"; reason: string };

/** Provider-level failure. `message` is the whole text a client sees: it
 *  names the failure class and never carries an upstream body. `detail`
 *  keeps the operator's evidence (status line, upstream text head) for the
 *  server log and the trace row. */
export class ProviderError extends Error {
  constructor(
    public kind: "auth" | "rateLimited" | "upstream" | "stream",
    message: string,
    /** Operator detail; never sent to a client. */
    public detail = "",
    /** The same request may be attempted again: it failed before any frame
     *  was streamed, and the failure class is transient. */
    public transient = false,
    /** Provider-requested wait before the next attempt (Retry-After). */
    public retryAfterMs: number | null = null,
  ) {
    super(message);
  }

  static auth(detail = ""): ProviderError {
    return new ProviderError("auth", "provider auth failed (check org key)", detail);
  }

  static rateLimited(retryAfterMs: number | null = null, detail = "rate limited"): ProviderError {
    return new ProviderError("rateLimited", "provider rate limited", detail, true, retryAfterMs);
  }

  /** A failure the provider reported: an SSE error frame, or its own error
   *  text. The text stays in `detail`; the client reads the class. */
  static upstream(message: string): ProviderError {
    return new ProviderError("upstream", "provider error", message);
  }

  /** A request this server refuses to send (an unsupported input part).
   *  The text is ours, so it stays visible. */
  static rejected(message: string): ProviderError {
    return new ProviderError("upstream", message, message);
  }

  static stream(message: string): ProviderError {
    return new ProviderError("stream", `provider stream failed: ${message}`, message);
  }

  /** A non-2xx provider answer. The client reads the failure class only;
   *  the status line and the body head stay in `detail` for the server log.
   *  Transient classes (408, 409, 425, 429 and every 5xx) are retryable; a
   *  request rejection (4xx) is not. */
  static fromStatus(status: number, body: string, headers?: Headers): ProviderError {
    const detail = `status ${status}: ${bodyHead(body)}`;
    if (status === 401 || status === 403) return ProviderError.auth(detail);
    if (status === 429) return ProviderError.rateLimited(retryAfterMs(headers), detail);
    const transient = status === 408 || status === 409 || status === 425 || status >= 500;
    return new ProviderError("upstream", "provider error", detail, transient, retryAfterMs(headers));
  }
}

/** The operator's head of an upstream error body: a JSON or text body keeps
 *  its first line, an HTML page (a proxy's error page) is described, never
 *  pasted. */
export function bodyHead(body: string, maxChars = 300): string {
  const text = body.trim();
  if (text === "") return "(empty body)";
  if (text.startsWith("<")) return `(html body, ${text.length} chars)`;
  const line = text.split("\n", 1)[0]!.replace(/\s+/g, " ");
  return line.length > maxChars ? `${line.slice(0, maxChars)}…` : line;
}

/** A Retry-After header in milliseconds, either delta-seconds or an HTTP
 *  date. */
export function retryAfterMs(headers: Headers | undefined): number | null {
  const raw = headers?.get("retry-after")?.trim();
  if (raw === undefined || raw === "") return null;
  const seconds = Number(raw);
  const ms = Number.isFinite(seconds) ? seconds * 1000 : Date.parse(raw) - Date.now();
  return Number.isFinite(ms) && ms > 0 ? ms : null;
}

export interface ProviderRequest {
  model: string;
  system: string | null;
  messages: InternalMessage[];
  apiKey: string;
  baseUrl: string;
  tools: ToolSpec[] | null;
  /** Max output tokens per call. 0 = provider default. Anthropic requires
   *  an explicit max_tokens; routes configure it (migration 0035). */
  maxTokens: number;
  /** Sampling temperature. null = provider default. The route's configured
   *  temperature applies when the client sends none (migration 0072). */
  temperature: number | null;
  /** Attempts this call may make, the first included. A caller that retries
   *  the call itself (the in-app harness) asks for one. Absent = the
   *  provider layer's own bound. */
  attempts?: number;
}

export interface ModelProvider {
  /** Opens the provider's SSE chat stream. */
  chatStream(req: ProviderRequest): Promise<AsyncIterable<ProviderChunk | ProviderError>>;
}

/** Wire-protocol → provider implementation ("openai" | "anthropic"). */
export function forProtocol(protocol: string): ModelProvider | null {
  if (protocol === "openai") return openAiProvider;
  if (protocol === "anthropic") return anthropicProvider;
  return null;
}

import { openAiProvider } from "./openai.js";
import { anthropicProvider } from "./anthropic.js";
