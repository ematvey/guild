import type { JsonValue } from "@earendil-works/chord";

/** A turn submitted into a chat's conversation. The HTTP routes assemble
 *  it after authorizing the Member. */
export interface SubmitTurnInput {
  orgId: string;
  /** The command id (turn_commands row): the submission's request id, so a
   *  retried dispatch cannot double-admit. */
  requestId: string;
  /** Composed user turn content (typed message + inlined attachment text). */
  content: string;
  /** Model-facing image parts (data URIs), when the route supports them. */
  images: { mimeType: string; data: string }[];
  model: string | null;
  /** Requested placement when the conversation is busy: "steer" places the
   *  input after the current tool round and joins the running turn;
   *  absent (and "queue") is the default follow-up — the input waits for
   *  the turn's final boundary and starts the next run. */
  sendMode?: "queue" | "steer";
  /** Records an inbox message without starting a model turn. */
  passive?: boolean;
  /** The machine turn's client-assembled skills index (the combined
   *  section's local portion); browser/server turns send none. */
  skillsIndex?: string;
  /** The desktop's project instruction chain (global config-dir file plus
   *  the project's AGENTS.md chain); browser/server turns send none. */
  agentsMd?: string;
  /** Place the input as this entry instead of `pi.user` (a child result, a
   *  posted turn); the transcript row is projected from it. */
  entry?: { kind: string; data?: JsonValue };
}
