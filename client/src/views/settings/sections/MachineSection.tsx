//! Machines section of the settings window: the durable registry of paired
//! executor machines and their Member-approved local root folders. Agents can
//! dynamically inspect and work inside approved folders on any online machine
//! across chats, governed by approval mode and static exec policy.

import { useState } from "react";
import { Cpu, Folder, FolderPlus, Plus, X } from "@phosphor-icons/react";
import { open as openDialog } from "@tauri-apps/plugin-dialog";
import { SkeletonForm } from "@guild/ui/components/skeleton";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@guild/ui/components/dialog";
import { toast } from "sonner";
import { addMachineRoot, deauthorizeMachine, removeMachineRoot, type MachineInfo } from "../../../lib/api/machines";
import { machineId as localEngineMachineId } from "../../../lib/machine-rpc";
import { useMachines } from "../../../lib/machines-store";
import { relativeTime } from "../../../lib/relative-time";
import { HAS_ENGINE } from "../../../lib/session";
import { PageHeader } from "../../../components/page-header";
import { RemotePathSpecifier } from "../../projects/RemotePathSpecifier";

export function MachineSection({ onSetupDevice }: { onSetupDevice?: () => void }) {
  // The registry is shared app state: the member socket sends the rows and
  // patches the connected flag and approved roots live without refetching.
  const machines = useMachines();
  const [target, setTarget] = useState<MachineInfo | null>(null);
  const [browsingMachine, setBrowsingMachine] = useState<MachineInfo | null>(null);
  const [working, setWorking] = useState(false);
  const [addingRoot, setAddingRoot] = useState(false);
  const localMachineId = HAS_ENGINE ? localEngineMachineId() : "";

  const confirm = async () => {
    if (target === null || working) return;
    setWorking(true);
    try {
      await deauthorizeMachine(target.machine_id);
      toast.success("Machine deauthorized");
      setTarget(null);
    } catch (e) {
      toast.error("Deauthorize failed", { description: (e as Error).message });
    } finally {
      setWorking(false);
    }
  };

  const commitRoot = async (machine: MachineInfo, folder: string) => {
    if (addingRoot) return;
    setAddingRoot(true);
    try {
      await addMachineRoot(machine.machine_id, folder);
      setBrowsingMachine(null);
      toast.success(`Added folder on ${machine.name}`);
    } catch (e) {
      toast.error("Could not add folder", { description: (e as Error).message });
    } finally {
      setAddingRoot(false);
    }
  };

  const handleAddFolder = async (machine: MachineInfo) => {
    if (HAS_ENGINE && machine.machine_id === localMachineId) {
      try {
        const picked = await openDialog({ directory: true, multiple: false });
        if (typeof picked === "string") {
          await commitRoot(machine, picked);
        }
        return;
      } catch {
        // Fall back to in-app remote folder browser if native dialog fails.
      }
    }
    setBrowsingMachine(machine);
  };

  const handleRemoveRoot = async (machine: MachineInfo, rootId: string) => {
    try {
      await removeMachineRoot(machine.machine_id, rootId);
      toast.success("Folder removed");
    } catch (e) {
      toast.error("Could not remove folder", { description: (e as Error).message });
    }
  };

  return (
    <div className="space-y-4">
      <PageHeader
        inlineActions
        title="Devices"
        description="Connect computers and choose local folders that agents can access in your chats."
        actions={
          onSetupDevice && (
            <Button
              variant="ghost"
              size="icon"
              className="size-8"
              aria-label="Set up a device"
              title="Set up a device"
              onClick={onSetupDevice}
            >
              <Plus />
            </Button>
          )
        }
      />
      {machines === null ? (
        <SkeletonForm />
      ) : machines.length === 0 ? (
        <p className="rounded-lg border border-border bg-card p-3 text-sm text-muted-foreground">
          No devices connected. Set up a device to install Guild or pair an existing installation.
        </p>
      ) : (
        <div className="divide-y divide-border border-y border-border">
          {machines.map((m) => {
            const meta = [m.os, m.app_version, m.last_ip].filter(Boolean).join(", ");
            const roots = m.roots ?? [];
            const canPickFolder = m.connected || (HAS_ENGINE && m.machine_id === localMachineId);
            return (
              <div key={m.machine_id} className="space-y-2 py-3 text-sm">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex min-w-0 flex-1 items-center gap-2">
                    {m.connected ? (
                      <span className="inline-flex size-2 shrink-0 rounded-full bg-emerald-500" />
                    ) : (
                      <span className="size-2 shrink-0 rounded-full bg-muted-foreground/40" />
                    )}
                    <Cpu className="size-3.5 shrink-0 text-muted-foreground" />
                    <span className="min-w-0 flex-1">
                      <span className="flex flex-wrap items-baseline gap-x-2">
                        <span className="min-w-0 break-words font-medium text-foreground">{m.name}</span>
                        {!m.connected && (
                          <span className="shrink-0 text-xs text-muted-foreground">
                            last seen {relativeTime(m.last_seen_at)}
                          </span>
                        )}
                      </span>
                      {!m.connected && meta && (
                        <span className="mt-0.5 block break-words text-xs text-muted-foreground">{meta}</span>
                      )}
                    </span>
                  </div>
                  <div className="flex shrink-0 items-center gap-2 pl-3">
                    {canPickFolder && (
                      <Button
                        type="button"
                        variant="ghost"
                        size="sm"
                        disabled={addingRoot}
                        className="h-7 gap-1.5 text-xs text-muted-foreground hover:text-foreground"
                        onClick={() => void handleAddFolder(m)}
                      >
                        <FolderPlus className="size-3.5" />
                        <span>Add folder</span>
                      </Button>
                    )}
                    <span className="text-xs text-muted-foreground">{m.connected ? "connected" : ""}</span>
                    <Button
                      variant="ghost"
                      size="sm"
                      className="h-7 text-xs text-destructive"
                      onClick={() => setTarget(m)}
                    >
                      Deauthorize
                    </Button>
                  </div>
                </div>

                {/* Approved local folders on this device */}
                <div className="pl-6">
                  {roots.length > 0 ? (
                    <div className="space-y-1">
                      {roots.map((r) => (
                        <div
                          key={r.id}
                          className="group flex items-center justify-between gap-2 rounded-lg px-2 py-1 text-xs hover:bg-foreground/[0.04]"
                        >
                          <div className="flex min-w-0 flex-1 items-center gap-2">
                            <Folder className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                            <span className="shrink-0 font-medium text-foreground">{r.label}</span>
                            <FadeText className="min-w-0 flex-1 font-mono text-muted-foreground" fadeWidth={14}>
                              {r.folder}
                            </FadeText>
                          </div>
                          <button
                            type="button"
                            onClick={() => void handleRemoveRoot(m, r.id)}
                            aria-label={`Remove ${r.label}`}
                            title={`Remove ${r.label}`}
                            className="inline-flex size-5 shrink-0 items-center justify-center rounded text-muted-foreground opacity-0 transition-opacity hover:bg-foreground/[0.08] hover:text-foreground group-hover:opacity-100 focus-visible:opacity-100"
                          >
                            <X className="size-3" />
                          </button>
                        </div>
                      ))}
                    </div>
                  ) : (
                    <p className="px-2 text-xs text-muted-foreground/75">
                      No allowed folders yet. Add a folder to let agents access local files on {m.name}.
                    </p>
                  )}
                </div>
              </div>
            );
          })}
        </div>
      )}

      <Dialog open={browsingMachine !== null} onOpenChange={(open) => !open && setBrowsingMachine(null)}>
        <DialogContent className="!flex max-h-[calc(100dvh-3rem)] max-w-[calc(100vw-2rem)] flex-col overflow-hidden sm:max-w-lg">
          <DialogHeader>
            <DialogTitle>Add folder on {browsingMachine?.name}</DialogTitle>
            <DialogDescription>
              Choose a folder on {browsingMachine?.name} that agents may inspect and work in across your chats.
            </DialogDescription>
          </DialogHeader>
          {browsingMachine && (
            <div className="flex min-h-64 min-w-0 flex-1 flex-col">
              <RemotePathSpecifier
                machineId={browsingMachine.machine_id}
                onConfirm={(folder) => void commitRoot(browsingMachine, folder)}
              />
            </div>
          )}
        </DialogContent>
      </Dialog>

      <Dialog open={target !== null} onOpenChange={(open) => !open && setTarget(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Deauthorize {target?.name}?</DialogTitle>
            <DialogDescription>
              The machine is removed from this list and its app is signed out. Chats that ran there continue on the
              server. A machine with projects bound to it refuses — delete those projects first.
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setTarget(null)}>
              Cancel
            </Button>
            <Button variant="destructive" disabled={working} onClick={() => void confirm()}>
              {working ? "Deauthorizing…" : "Deauthorize"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}
