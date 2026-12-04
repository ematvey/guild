// The generated thread title: one short model call, then a clean and
// bounded label. The reply is not trusted as prose.

import type { KagentConfig } from "../config.js";
import { deriveTitleFromMessage } from "../agents/store.js";

/** One short model call names a fresh thread. The reply is not trusted as
 *  prose: it is cleaned and bounded by `deriveTitleFromMessage`. */
export const TITLE_SYSTEM =
  "You name conversations. Reply with a title of 3 to 6 words in the language of the user's message. " +
  "Return only the title: no quotes, no trailing punctuation, no explanation.";

/** The model's title line, stripped of wrappers a chat model may add. */
export function cleanGeneratedTitle(raw: string): string {
  const line =
    raw
      .split(/\r?\n/)
      .map((part) => part.trim())
      .find((part) => part !== "") ?? "";
  const stripped = line
    .replace(/^title\s*:\s*/i, "")
    .replace(/^["'`“”]+|["'`“”]+$/g, "")
    .replace(/[.;:,]+$/, "")
    .trim();
  return deriveTitleFromMessage(stripped);
}

/** The thread's name: the model's line, or — when the call yielded nothing
 *  usable (a reasoning model that spent its whole budget thinking, or an
 *  empty reply) — the head of the user's first message. */
export function resolveGeneratedTitle(raw: string, firstMessage: string): string {
  const generated = cleanGeneratedTitle(raw);
  return generated !== "" ? generated : deriveTitleFromMessage(firstMessage);
}


export async function generateThreadTitle(
  firstMessage: string, gateway: KagentConfig["titleModel"], signal: AbortSignal,
): Promise<string> {
  if (!gateway || signal.aborted) return deriveTitleFromMessage(firstMessage);

  const response = await fetch(gateway.url, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      model: gateway.model,
      messages: [
        { role: "system", content: TITLE_SYSTEM },
        { role: "user", content: firstMessage.slice(0, 2_000) },
      ],
      max_tokens: 256,
    }),
    redirect: "error",
    signal: AbortSignal.any([signal, AbortSignal.timeout(12_000)]),
  });
  if (!response.ok) {
    await response.body?.cancel();
    throw new Error(`Title gateway returned HTTP ${response.status}`);
  }
  const body = (await response.json()) as { choices?: { message?: { content?: unknown } }[] };
  const text = body.choices?.[0]?.message?.content;
  return resolveGeneratedTitle(typeof text === "string" ? text : "", firstMessage);
}
