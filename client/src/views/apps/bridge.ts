// The client's side of the App bridge. The App's page runs in a frame with an
// opaque origin and no network; it reaches Guild only by `postMessage`, and
// this module answers. A message counts only when it comes from that frame's
// window. Apps may only invoke safe read-only tools — never confirmation dialogs.

import type { CallResult, ViewerFunction } from "./apps-api";

/** A message from the page: `hello` once the bridge script ran, `call` for
 *  one safe data function. */
export type PageMessage =
  | { guild: 1; op: "hello" }
  | { guild: 1; op: "call"; id: number; name: string; params: unknown };

/** Reads a page message; null for anything else. */
export function parsePageMessage(data: unknown): PageMessage | null {
  if (data === null || typeof data !== "object") return null;
  const m = data as Record<string, unknown>;
  if (m["guild"] !== 1) return null;
  if (m["op"] === "hello") return { guild: 1, op: "hello" };
  if (m["op"] === "call" && typeof m["id"] === "number" && typeof m["name"] === "string") {
    return { guild: 1, op: "call", id: m["id"], name: m["name"], params: m["params"] ?? {} };
  }
  return null;
}

/** What the page's `guild.callRaw` resolves with: the tool's text, the text
 *  parsed as JSON when it is JSON (else the text), and the tool's meta. */
export interface PageResult {
  data: unknown;
  text: string;
  meta: unknown;
}

export function pageResult(content: string, meta: unknown): PageResult {
  let data: unknown = content;
  const trimmed = content.trimStart();
  if (trimmed.startsWith("{") || trimmed.startsWith("[")) {
    try {
      data = JSON.parse(content);
    } catch {
      data = content;
    }
  }
  return { data, text: content, meta };
}

/** The facts the page gets on `hello`. Only what the page needs: its
 *  functions' names, descriptions and parameters. */
export function initMessage(
  app: { id: string; name: string; version: number },
  functions: ViewerFunction[],
  theme: "light" | "dark",
) {
  return {
    guild: 1,
    op: "init",
    app,
    theme,
    functions: functions.map((fn) => ({
      name: fn.name,
      description: fn.description,
      params: fn.params,
      available: fn.available,
      confirm: false,
    })),
  };
}

export interface CallDeps {
  functions: ViewerFunction[];
  call(name: string, params: unknown): Promise<CallResult>;
}

/** Answers one `call`: safe read-only functions run directly without
 *  confirmation dialogs; unavailable or non-read functions fail closed. */
export async function answerCall(
  message: Extract<PageMessage, { op: "call" }>,
  deps: CallDeps,
): Promise<{ guild: 1; id: number; ok: boolean; result?: PageResult; error?: string }> {
  const fail = (error: string) => ({ guild: 1 as const, id: message.id, ok: false, error });
  const fn = deps.functions.find((item) => item.name === message.name);
  if (fn === undefined) return fail(`this app has no function "${message.name}"`);
  if (!fn.available) return fail(fn.reason ?? `${fn.name} is not available to you`);
  if (fn.confirm || (fn.class !== null && fn.class !== "read")) {
    return fail("apps may only invoke safe read-only tools");
  }
  try {
    const result = await deps.call(fn.name, message.params);
    if (!result.ok) return fail(result.error);
    return { guild: 1, id: message.id, ok: true, result: pageResult(result.content, result.meta) };
  } catch (error) {
    return fail(error instanceof Error ? error.message : String(error));
  }
}

/** The request a function makes: the method and path of a raw API tool, or
 *  the integration/tool pair. */
export function requestLine(fn: ViewerFunction): string {
  const method = fn.args["method"];
  const path = fn.args["path"];
  if (typeof path === "string") return `${typeof method === "string" ? method.toUpperCase() : "GET"} ${path}`;
  return `${fn.integration}/${fn.tool}`;
}
