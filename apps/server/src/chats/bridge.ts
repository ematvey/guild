import type { StreamWireEvent } from "../hub/protocol.js";

export interface LiveBuffers {
  /** Unpersisted streaming buffers of the current generation attempt (the
   *  ThreadState frame's text/thinking fields; empty when idle). */
  text: string;
  thinking: string;
}

/** The live generation fan-out the member-socket feed implements: the
 *  bridge's model deltas and terminals leave the process as live_frame
 *  frames. */
export interface GenerationStreamSink {
  /** Registers the chat's active generation identity — the command id the
   *  turn ack carries as generation_id. Untracked runs keep an already-open
   *  identity. */
  open(chatId: string, generationId: string): void;
  /** One StreamEvent inside the chat's open generation. */
  event(chatId: string, event: StreamWireEvent): void;
  /** The chat's streaming buffers moved — the feed's view republish poll
   *  must capture. */
  dirty(chatId: string): void;
  /** Mirrors unpersisted buffers across a worker boundary without publishing a full view. */
  buffers?(chatId: string, buffers: LiveBuffers): void;
  /** The generation ended. */
  close(chatId: string): void;
}
