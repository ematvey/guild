// Dispatches Guild tool calls over the paired Machine executor socket.

import type { MachineRequestFn } from "../hub/index.js";

/** The hub surface the dispatch registry needs (LiveHub in
 *  production; a test double implements the same members). */
export interface MachineDispatchHost {
  machineHolder(machineId: string): { conn_id: string; org_id: string } | null;
  sendMachineToolDispatch(
    machineId: string,
    orgId: string,
    msg: { type: "tool_dispatch"; chat_id: string; call_id: string; name: string; arguments: string; workdir?: string },
  ): boolean;
  sendMachineToolCancel(machineId: string, orgId: string, connectionId: string, callId: string): boolean;
  /** The control-plane request to a machine's executor socket (the skills
   *  fleet sync push) and the slot liveness the fan-out consults. */
  machineRequest: MachineRequestFn;
  machineOnline(machineId: string): boolean;
}

export interface MachineToolOutcome {
  content: string;
  is_error: boolean;
  meta: unknown;
  images: string[];
}

interface PendingTool {
  machineId: string;
  connectionId: string;
  orgId: string;
  settle: (outcome: MachineToolOutcome) => void;
}

export class MachineDispatch {
  /** call_id → pending tool (settle on the machine's tool_result frame,
   *  the dispatch timeout, or the machine slot dropping). */
  private pending = new Map<string, PendingTool>();
  private seq = 0;

  constructor(private readonly hub: MachineDispatchHost) {}

  /** Sends one tool-dispatch frame to the machine's executor socket and
   *  awaits its result. `offline` = no live slot or a
   *  dead sink; the call id is a fresh correlation id — the daemon echoes
   *  it verbatim. */
  async dispatch(
    opts: {
      machineId: string;
      orgId: string;
      chatId: string;
      name: string;
      args: Record<string, unknown>;
      workdir: string | null;
      timeoutMs: number;
    },
    signal?: AbortSignal,
  ): Promise<MachineToolOutcome> {
    signal?.throwIfAborted();
    const holder = this.hub.machineHolder(opts.machineId);
    if (holder === null || holder.org_id !== opts.orgId) {
      return { content: "machine offline", is_error: true, meta: null, images: [] };
    }
    this.seq += 1;
    const callId = `md${Date.now().toString(36)}${this.seq.toString(36)}`;
    let settle: PendingTool["settle"];
    const done = new Promise<MachineToolOutcome>((resolve) => {
      settle = resolve;
    });
    this.pending.set(callId, {
      machineId: opts.machineId,
      connectionId: holder.conn_id,
      orgId: opts.orgId,
      settle: settle!,
    });
    let timer: NodeJS.Timeout | undefined;
    const cancel = () => {
      this.hub.sendMachineToolCancel(opts.machineId, opts.orgId, holder.conn_id, callId);
      settle!({ content: "machine tool cancelled", is_error: true, meta: null, images: [] });
    };
    try {
      const sent = this.hub.sendMachineToolDispatch(opts.machineId, opts.orgId, {
        type: "tool_dispatch",
        chat_id: opts.chatId,
        call_id: callId,
        name: opts.name,
        arguments: JSON.stringify(opts.args),
        ...(opts.workdir !== null ? { workdir: opts.workdir } : {}),
      });
      if (!sent) {
        return { content: "machine offline", is_error: true, meta: null, images: [] };
      }
      signal?.addEventListener("abort", cancel, { once: true });
      if (signal?.aborted) cancel();
      const timeout = new Promise<MachineToolOutcome>((resolve) => {
        timer = setTimeout(() => {
          this.hub.sendMachineToolCancel(opts.machineId, opts.orgId, holder.conn_id, callId);
          resolve({
            content: `client tool ${opts.name} (${callId}) timed out after ${Math.round(opts.timeoutMs / 1000)}s: no client result arrived`,
            is_error: true,
            meta: null,
            images: [],
          });
        }, opts.timeoutMs);
        timer.unref?.();
      });
      return await Promise.race([done, timeout]);
    } finally {
      signal?.removeEventListener("abort", cancel);
      this.pending.delete(callId);
      clearTimeout(timer);
    }
  }

  /** Routes a machine's `tool_result` frame to its waiter (from the socket
   *  inbound path — the ctx.wsToolResult seam). Results from a connection
   *  that no longer holds the machine's slot, or unknown call ids, are
   *  dropped silently. */
  resolveToolResult(
    member: { conn_id: string; org_id: string },
    frame: { call_id: string; content: string; is_error: boolean; meta: unknown; images: string[] },
  ): boolean {
    const pending = this.pending.get(frame.call_id);
    if (!pending) return false;
    if (pending.connectionId !== member.conn_id || pending.orgId !== member.org_id) return false;
    this.pending.delete(frame.call_id);
    pending.settle({
      content: frame.content,
      is_error: frame.is_error,
      meta: frame.meta,
      images: frame.images,
    });
    return true;
  }

  /** The uncertain-execution sweep: pending
   *  dispatches of this machine whose recorded connection differs from the
   *  freshly connected one resolve as unknown-outcome errors — the result
   *  may have executed on the dead link, so retrying blind is unsafe. */
  reconcileMachine(machineId: string, connId: string): void {
    for (const [callId, pending] of this.pending) {
      if (pending.machineId !== machineId || pending.connectionId === connId) continue;
      this.pending.delete(callId);
      pending.settle({
        content:
          "Machine connection changed; execution outcome is unknown. Do not retry this action without checking its effects.",
        is_error: true,
        meta: null,
        images: [],
      });
    }
  }

  /** Every pending dispatch of one connection resolves when the slot
   *  unregisters (socket death → the watchers' unknown-outcome path). */
  unregisterConnection(connId: string): void {
    for (const [callId, pending] of this.pending) {
      if (pending.connectionId !== connId) continue;
      this.pending.delete(callId);
      pending.settle({
        content:
          "Machine connection changed; execution outcome is unknown. Do not retry this action without checking its effects.",
        is_error: true,
        meta: null,
        images: [],
      });
    }
  }
}

let dispatchForHost: WeakMap<MachineDispatchHost, MachineDispatch> | null = null;

/** The per-hub dispatch registry (hub-owned lifetime; one per process). */
export function machineDispatch(host: MachineDispatchHost): MachineDispatch {
  dispatchForHost ??= new WeakMap();
  let d = dispatchForHost.get(host);
  if (!d) {
    d = new MachineDispatch(host);
    dispatchForHost.set(host, d);
  }
  return d;
}
