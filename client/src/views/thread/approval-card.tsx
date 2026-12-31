// The approval card: a tool call waiting for the user's decision. Presents a
// plain-English explanation of the action (and why the approval judge escalated
// it, when applicable), with raw tool arguments tucked behind a collapsible
// Details toggle.
import { useState } from "react";
import { ArrowDown01Icon, ArrowUp01Icon, ShieldAlertIcon, ShieldCheckIcon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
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
  const label = {
    pending: "Waiting for approval",
    approved: "Approved",
    denied: "Denied",
    expired: "Expired",
  }[status];
  return <span className={`shrink-0 text-sm font-medium ${cls}`}>{label}</span>;
}

function readArgString(args: Record<string, unknown> | null, ...keys: string[]): string | null {
  if (!args) return null;
  for (const k of keys) {
    const v = args[k];
    if (typeof v === "string" && v.trim()) return v.trim();
  }
  return null;
}

/** Readable client-side fallback explanation when a historical or un-summarized
 *  approval_request arrives without a server-provided summary. */
function fallbackActionSummary(
  name: string,
  parsedArgs: Record<string, unknown> | null,
  locationLabel: string | null,
): string {
  const where = locationLabel ? ` on ${locationLabel}` : "";
  const path = readArgString(parsedArgs, "path", "file_path", "file");
  const cwd = readArgString(parsedArgs, "cwd");
  switch (name) {
    case "machine_exec":
    case "project_exec":
    case "execute":
    case "exec":
    case "bash":
    case "shell":
      if (cwd && locationLabel) return `Run a shell command in ${cwd} on ${locationLabel}.`;
      if (cwd) return `Run a shell command in ${cwd}.`;
      return `Run a shell command${where}.`;
    case "machine_write":
    case "project_write":
      return path ? `Write to ${path}${where}.` : `Write a file${where}.`;
    case "machine_edit":
    case "project_edit":
      return path ? `Edit ${path}${where}.` : `Edit a file${where}.`;
    case "machine_read":
    case "project_read":
      return path ? `Read ${path}${where}.` : `Read a file${where}.`;
    case "app_call_function": {
      const app = readArgString(parsedArgs, "app", "app_slug", "slug");
      const fn = readArgString(parsedArgs, "fn", "function", "name");
      if (app && fn) return `Run ${fn} in ${app}.`;
      if (fn) return `Run app action ${fn}.`;
      if (app) return `Run an action in ${app}.`;
      return "Run an app action.";
    }
    default:
      return `Run ${toolDisplayName(name)}${where}.`;
  }
}

/// Collapsible approval card (design spec section F), styled like the tool
/// frames. Pending cards offer Approve/Deny wired to the approvals endpoint;
/// the buttons optimistically disable on click and the card flips to the
/// resolved status when the approval_resolved frame (or a thread reload)
/// confirms the decision.
export function ApprovalCard({ a, chatId }: { a: ApprovalBlock; chatId: string | null }) {
  // The optimistic click: it re-enables after 15 s if no answer settles it.
  const {
    value: acted,
    show: showActed,
    hold: holdActed,
    clear: clearActed,
  } = useTransient<null | "approved" | "denied">(null, 15_000);
  const [remote, setRemote] = useState<null | { status: "approved" | "denied" | "expired"; reason?: string }>(null);
  const [detailsOpen, setDetailsOpen] = useState(false);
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

  const actionExplanation = a.summary?.trim() || fallbackActionSummary(a.name, parsedArgs, locationLabel);
  const hasDetails = Boolean(
    commandLine !== null || (prettyArgs && prettyArgs.trim() !== "" && prettyArgs.trim() !== "{}"),
  );

  return (
    <Frame
      icon={
        settled && status !== "approved" ? (
          <Icon icon={ShieldAlertIcon} className="size-3 shrink-0 text-muted-foreground" />
        ) : (
          <Icon icon={ShieldCheckIcon} className="size-3 shrink-0 text-muted-foreground" />
        )
      }
      title={
        <>
          <span className="font-medium text-foreground/85">{toolDisplayName(a.name)}</span>
          {locationLabel && (
            <span className="ml-2 text-muted-foreground" title={locationTitle}>
              on {locationLabel}
            </span>
          )}
          {a.askedBy && <span className="ml-2 text-muted-foreground">for {a.askedBy}</span>}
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
      <div className="space-y-2.5">
        <p className="text-sm leading-relaxed text-foreground/95">{actionExplanation}</p>

        {a.judge?.reason && (
          <p className="text-sm leading-relaxed text-muted-foreground">
            <span className="font-medium text-foreground/75">Why it asked:</span> {a.judge.reason}
          </p>
        )}

        <div className="flex flex-wrap items-center justify-between gap-2 pt-0.5">
          {settled ? (
            status === "expired" ? (
              <p className="text-sm text-muted-foreground">
                Expired — the turn was no longer waiting for this approval.
              </p>
            ) : status === "denied" && (remote?.reason ?? a.reason) ? (
              <p className="text-sm text-muted-foreground">Denied: {remote?.reason ?? a.reason}</p>
            ) : status === "denied" ? (
              <p className="text-sm text-muted-foreground">Denied by user.</p>
            ) : (
              <p className="text-sm text-muted-foreground">Approved — the action was allowed to run.</p>
            )
          ) : chatId === null ? (
            <span />
          ) : (
            <div className="flex items-center gap-2">
              <Button size="sm" className="pointer-coarse:h-9" onClick={() => act(true)} disabled={busy}>
                Approve
              </Button>
              <Button
                size="sm"
                variant="outline"
                className="pointer-coarse:h-9"
                onClick={() => act(false)}
                disabled={busy}
              >
                Deny
              </Button>
              {busy && <span className="text-sm text-muted-foreground">Sending…</span>}
            </div>
          )}

          {hasDetails && (
            <button
              type="button"
              onClick={() => setDetailsOpen((open) => !open)}
              className="inline-flex items-center gap-1 rounded px-1.5 py-1 text-sm text-muted-foreground outline-none transition-colors hover:text-foreground focus:outline-none focus-visible:outline-none pointer-coarse:py-1.5"
              aria-expanded={detailsOpen}
            >
              <span>{detailsOpen ? "Hide details" : "Details"}</span>
              {detailsOpen ? (
                <Icon icon={ArrowUp01Icon} className="size-3 shrink-0" aria-hidden="true" />
              ) : (
                <Icon icon={ArrowDown01Icon} className="size-3 shrink-0" aria-hidden="true" />
              )}
            </button>
          )}
        </div>

        {detailsOpen && hasDetails && (
          <div className="space-y-2 rounded-lg border border-border/60 bg-muted/40 p-2.5">
            {commandLine !== null && (
              <pre
                data-scrollable
                className="overflow-x-auto whitespace-pre-wrap rounded-md bg-muted px-2.5 py-2 font-mono text-sm leading-relaxed text-foreground/90"
              >
                <span className="select-none text-muted-foreground/60">$ </span>
                {commandLine}
              </pre>
            )}
            <div className="space-y-1">
              <div className="font-mono text-sm text-muted-foreground">{a.name}</div>
              {prettyArgs && prettyArgs.trim() !== "" && prettyArgs.trim() !== "{}" && (
                <pre
                  data-scrollable
                  className="max-h-48 overflow-y-auto whitespace-pre-wrap font-mono text-sm text-muted-foreground"
                >
                  {prettyArgs}
                </pre>
              )}
            </div>
          </div>
        )}
      </div>
    </Frame>
  );
}
