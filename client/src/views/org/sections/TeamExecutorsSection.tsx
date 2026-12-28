// Control Center → Team Executors (`/org/executors`): manages non-personal
// headless runners (`guild-runner`) enrolled over outbound `/api/v1/ws` and
// assigned to Teams with `worktree` or `shared` isolation.

import { useState } from "react";
import { Add01Icon, Copy01Icon, ServerStack01Icon, Tick01Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@guild/ui/components/dialog";
import { EmptyState } from "@guild/ui/components/empty-state";
import { PageHeader } from "../../../components/page-header";

const ENROLL_COMMAND = `guild-runner enroll \\
  --server https://guild.example.com \\
  --token <enrollment-token> \\
  --pool eng-linux \\
  --root /srv/repos:worktree`;

export function TeamExecutorsSection() {
  const [enrollOpen, setEnrollOpen] = useState(false);
  const [copied, setCopied] = useState(false);

  const handleCopy = async () => {
    try {
      await navigator.clipboard.writeText(ENROLL_COMMAND);
      setCopied(true);
      setTimeout(() => setCopied(false), 2000);
    } catch {
      // Clipboard unavailable in non-secure contexts.
    }
  };

  return (
    <div className="space-y-6">
      <PageHeader
        title="Team Executors"
        description="Non-personal headless runners (guild-runner) that connect outbound over /api/v1/ws and serve team channels and threads with worktree or shared root isolation."
        actions={
          <Button type="button" size="sm" onClick={() => setEnrollOpen(true)}>
            <Icon icon={Add01Icon} className="size-4" aria-hidden="true" />
            Enrollment token
          </Button>
        }
      />

      {/* Executors table */}
      <div className="overflow-x-auto rounded-lg border border-border/60">
        <table className="w-full border-collapse text-left text-sm">
          <thead>
            <tr className="border-b border-border/60 text-xs font-medium text-muted-foreground">
              <th className="px-4 py-2.5 font-medium">Runner / Pool</th>
              <th className="px-4 py-2.5 font-medium">Team</th>
              <th className="px-4 py-2.5 font-medium">Roots &amp; Isolation</th>
              <th className="px-4 py-2.5 font-medium">Exec policy</th>
              <th className="px-4 py-2.5 font-medium">Status</th>
            </tr>
          </thead>
          <tbody>
            <tr>
              <td colSpan={5} className="p-0">
                <EmptyState
                  icon={ServerStack01Icon}
                  title="No team executors connected"
                  hint="Enroll a headless guild-runner host on a build box, VPC devbox, or GPU server to run shared team workloads without personal machines."
                  action={
                    <Button type="button" variant="outline" size="sm" onClick={() => setEnrollOpen(true)}>
                      <Icon icon={Add01Icon} className="size-4" aria-hidden="true" />
                      Enrollment token
                    </Button>
                  }
                />
              </td>
            </tr>
          </tbody>
        </table>
      </div>

      {/* Enrollment instructions dialog */}
      <Dialog open={enrollOpen} onOpenChange={setEnrollOpen}>
        <DialogContent className="max-w-lg">
          <DialogHeader>
            <DialogTitle>Enroll a Team Executor</DialogTitle>
            <DialogDescription>
              Run guild-runner as an unprivileged service user on the target host. It dials out over WebSocket to{" "}
              <code className="font-mono text-xs text-foreground">/api/v1/ws</code> — no inbound ports required.
            </DialogDescription>
          </DialogHeader>

          <div className="space-y-4">
            <div className="space-y-1.5">
              <div className="flex items-center justify-between">
                <span className="text-xs font-medium text-muted-foreground">Enrollment command</span>
                <Button type="button" variant="ghost" size="sm" onClick={() => void handleCopy()} className="h-7 px-2">
                  <Icon icon={copied ? Tick01Icon : Copy01Icon} className="size-3.5" aria-hidden="true" />
                  {copied ? "Copied" : "Copy"}
                </Button>
              </div>
              <pre className="overflow-x-auto rounded-lg border border-border/60 bg-muted/40 p-3 font-mono text-xs leading-relaxed text-foreground">
                {ENROLL_COMMAND}
              </pre>
            </div>

            <div className="space-y-1.5 text-xs text-muted-foreground">
              <p>
                <span className="font-medium text-foreground">worktree</span> · Provisions an isolated git worktree per
                thread so concurrent runs share caches without clobbering each other.
              </p>
              <p>
                <span className="font-medium text-foreground">shared</span> · Direct read-only or ops access to the
                configured root directory.
              </p>
            </div>
          </div>

          <DialogFooter>
            <Button type="button" variant="outline" size="sm" onClick={() => setEnrollOpen(false)}>
              Done
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}
