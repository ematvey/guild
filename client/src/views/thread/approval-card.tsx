// The approval card: a tool call waiting for the user's decision. Pending
// cards offer Approve/Deny wired to the approvals endpoint.
import { useState } from "react";
import { ShieldWarning, ShieldCheck } from "@phosphor-icons/react";
import { Button } from "@guild/ui/components/button";
import { Frame } from "../frame";
import { postApproval } from "../../lib/api/approvals";
import { useMachines } from "../../lib/machines-store";
import { useTransient } from "../../lib/use-transient";
import type { ApprovalBlock } from "../../lib/thread-reducer";
import { toolDisplayName } from "./tool-text";
import { FadeText } from "@guild/ui/components/fade-text";

/// Status text on approval cards (mirrors the tool-frame status palette).
function ApprovalPill({ status }: { status: "pending" | "approved" | "denied" | "expired" }) {
  const cls = {
    pending: "text-amber-600 dark:text-amber-400",
    approved: "text-emerald-600 dark:text-emerald-400",
    denied: "text-destructive",
    expired: "text-muted-foreground",
  }[status];
  return <span className={`shrink-0 text-sm font-medium ${cls}`}>{status}</span>;
}

/// Collapsible approval card (design spec section F), styled like the tool
/// frames. Pending cards offer Approve/Deny wired to the approvals endpoint;
/// the buttons optimistically disable on click and the card flips to the
/// resolved pill when the approval_resolved frame (or a thread reload)
/// confirms the decision. A settled response (recorded decision echoed, or
/// the call journaled expired) settles the card directly from the POST —
/// no frame is coming for those paths. A click whose POST hangs or lands
/// during the gate's own settle re-enables after 15 s so it can be retried;
/// retries are idempotent (the endpoint echoes the recorded decision).
export function ApprovalCard({ a, chatId }: { a: ApprovalBlock; chatId: string | null }) {
  // The optimistic click: it re-enables after 15 s if no answer settles it.
  const {
    value: acted,
    show: showActed,
    hold: holdActed,
    clear: clearActed,
  } = useTransient<null | "approved" | "denied">(null, 15_000);
  const [remote, setRemote] = useState<null | { status: "approved" | "denied" | "expired"; reason?: string }>(null);
  const status = remote?.status ?? a.status;
  const settled = status !== "pending";
  const busy = !settled && acted !== null;
  const act = (approved: boolean) => {
    if (acted || settled || !chatId) return;
    showActed(approved ? "approved" : "denied");
    void postApproval(chatId, a.callId, approved, approved ? undefined : "denied by user")
      .then((r) => {
        holdActed();
        if (r.settled) {
          setRemote({
            status: r.expired ? "expired" : r.approved ? "approved" : "denied",
            reason: r.reason ?? undefined,
          });
          clearActed();
        }
        // settled=false: the gate took the decision and is journaling it —
        // the resolved frame (or a reload) lands the pill; keep the
        // optimistic state until then.
      })
      .catch(() => clearActed());
  };
  const machines = useMachines();
  let parsedArgs: Record<string, unknown> | null = null;
  let prettyArgs = a.args;
  try {
    const raw = JSON.parse(a.args);
    if (raw && typeof raw === "object" && !Array.isArray(raw)) {
      parsedArgs = raw as Record<string, unknown>;
    }
    prettyArgs = JSON.stringify(raw, null, 2);
  } catch {
    /* keep the raw arguments string */
  }
  // Resolve friendly "Machine / Folder" name when a dynamic machine_* call carries root_id.
  let locationLabel: string | null = null;
  let locationTitle: string | undefined;
  const rootId = typeof parsedArgs?.root_id === "string" ? parsedArgs.root_id : null;
  if (rootId) {
    for (const m of machines ?? []) {
      const root = m.roots?.find((r) => r.id === rootId);
      if (root) {
        locationLabel = `${m.name} / ${root.label}`;
        locationTitle = `${m.name}: ${root.folder}`;
        break;
      }
    }
    if (parsedArgs && locationLabel) {
      const { root_id: _omitted, ...rest } = parsedArgs;
      prettyArgs = JSON.stringify({ location: locationLabel, ...rest }, null, 2);
    }
  }
  // Shell-like tools get a terminal-style command line instead of the raw
  // JSON argument dump.
  let commandLine: string | null = null;
  if (
    a.name === "execute" ||
    a.name === "exec" ||
    a.name === "bash" ||
    a.name === "shell" ||
    a.name === "project_exec" ||
    a.name === "machine_exec"
  ) {
    const cmd = parsedArgs?.command ?? parsedArgs?.cmd ?? parsedArgs?.script;
    if (typeof cmd === "string" && cmd) commandLine = cmd;
  }
  return (
    <Frame
      icon={
        settled && status !== "approved" ? (
          <ShieldWarning className="size-3 shrink-0 text-muted-foreground" />
        ) : (
          <ShieldCheck className="size-3 shrink-0 text-muted-foreground" />
        )
      }
      title={
        <>
          <span className="font-medium text-foreground/80">{toolDisplayName(a.name)}</span>
          {locationLabel && (
            <span className="ml-2 text-muted-foreground" title={locationTitle}>
              on {locationLabel}
            </span>
          )}
          <span className="ml-2 text-muted-foreground">{a.askedBy ? `approval for ${a.askedBy}` : "approval"}</span>
        </>
      }
      badge={
        <>
          {a.reason && settled && status !== "expired" && (
            <FadeText className="hidden max-w-40 text-muted-foreground sm:inline">{a.reason}</FadeText>
          )}
          <ApprovalPill
            status={
              settled
                ? (status as "approved" | "denied" | "expired")
                : busy
                  ? (acted as "approved" | "denied")
                  : "pending"
            }
          />
        </>
      }
      defaultOpen={status === "pending"}
    >
      <div className="space-y-2">
        {commandLine !== null ? (
          <pre className="overflow-x-auto whitespace-pre-wrap rounded-lg bg-muted px-3 py-2.5 text-sm leading-relaxed">
            <span className="select-none text-muted-foreground/60">$ </span>
            {commandLine}
          </pre>
        ) : (
          prettyArgs && (
            <pre className="max-h-40 overflow-y-auto whitespace-pre-wrap rounded-md bg-muted p-2 text-muted-foreground">
              {prettyArgs}
            </pre>
          )
        )}
        {a.judge?.reason && (
          <p className="rounded-md border border-border bg-muted/60 px-2.5 py-2 text-muted-foreground">
            <span className="font-medium text-foreground/70">Approval judge:</span> {a.judge.reason}
          </p>
        )}
        {settled ? (
          status === "expired" ? (
            <p className="text-muted-foreground">expired — the turn was no longer waiting for this approval</p>
          ) : status === "denied" && (remote?.reason ?? a.reason) ? (
            <p className="text-muted-foreground">denied: {remote?.reason ?? a.reason}</p>
          ) : status === "denied" ? (
            <p className="text-muted-foreground">denied by user</p>
          ) : (
            <p className="text-muted-foreground">approved — the tool was allowed to run</p>
          )
        ) : chatId === null ? null : (
          <div className="flex items-center gap-2">
            <Button size="sm" onClick={() => act(true)} disabled={busy}>
              Approve
            </Button>
            <Button size="sm" variant="outline" onClick={() => act(false)} disabled={busy}>
              Deny
            </Button>
            {busy && <span className="text-muted-foreground">sending…</span>}
          </div>
        )}
      </div>
    </Frame>
  );
}
