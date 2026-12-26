//! Machines section of the settings window: the durable registry of paired
//! executor machines and their Member-approved local root folders. Agents can
//! dynamically inspect and work inside approved folders on any online machine
//! across chats, governed by approval mode and static exec policy.

import { useState } from "react";
import {
  Add01Icon,
  Cancel01Icon,
  CpuIcon,
  Folder01Icon,
  FolderAddIcon,
  PencilEdit01Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { open as openDialog } from "@tauri-apps/plugin-dialog";
import { SkeletonForm } from "@guild/ui/components/skeleton";
import { Button } from "@guild/ui/components/button";
import { Input } from "@guild/ui/components/input";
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
import {
  addMachineRoot,
  deauthorizeMachine,
  removeMachineRoot,
  renameMachine,
  type MachineInfo,
} from "../../../lib/api/machines";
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
  const [renameTarget, setRenameTarget] = useState<MachineInfo | null>(null);
  const [renameValue, setRenameValue] = useState("");
  const [renaming, setRenaming] = useState(false);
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

  const openRename = (machine: MachineInfo) => {
    setRenameValue(machine.name);
    setRenameTarget(machine);
  };

  const commitRename = async () => {
    const trimmed = renameValue.trim();
    if (!renameTarget || !trimmed || renaming) return;
    if (trimmed === renameTarget.name) {
      setRenameTarget(null);
      return;
    }
    setRenaming(true);
    try {
      await renameMachine(renameTarget.machine_id, trimmed);
      toast.success(`Renamed device to "${trimmed}"`);
      setRenameTarget(null);
    } catch (e) {
      toast.error("Rename failed", { description: (e as Error).message });
    } finally {
      setRenaming(false);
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
              <Icon icon={Add01Icon} />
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
            const osText = [m.os, m.os_version].filter(Boolean).join(" ");
            const params = [
              m.device_name ? `Device name: ${m.device_name}` : "",
              osText,
              m.app_version ? `Guild ${m.app_version}` : "",
              m.last_ip,
            ]
              .filter(Boolean)
              .join(" · ");
            const roots = m.roots ?? [];
            const canPickFolder = m.connected || (HAS_ENGINE && m.machine_id === localMachineId);
            return (
              <div key={m.machine_id} className="group space-y-2.5 py-3.5 text-sm">
                <div className="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between">
                  <div className="flex min-w-0 items-center justify-between gap-2 sm:flex-1 sm:justify-start">
                    <div className="flex min-w-0 items-center gap-2">
                      {m.connected ? (
                        <span className="inline-flex size-2 shrink-0 rounded-full bg-emerald-500" />
                      ) : (
                        <span className="size-2 shrink-0 rounded-full bg-muted-foreground/40" />
                      )}
                      <Icon icon={CpuIcon} className="size-3.5 shrink-0 text-muted-foreground" />
                      <FadeText className="min-w-0 font-medium text-foreground" fadeWidth={12}>
                        {m.name}
                      </FadeText>
                      <button
                        type="button"
                        onClick={() => openRename(m)}
                        aria-label={`Rename ${m.name}`}
                        title="Rename device"
                        className="inline-flex size-6 shrink-0 items-center justify-center rounded-md text-muted-foreground/70 opacity-100 transition-opacity hover:bg-foreground/[0.06] hover:text-foreground sm:opacity-0 sm:group-hover:opacity-100 focus:opacity-100 pointer-coarse:size-8 pointer-coarse:opacity-100"
                      >
                        <Icon icon={PencilEdit01Icon} className="size-3.5" aria-hidden="true" />
                      </button>
                    </div>
                    <span className="shrink-0 text-sm text-muted-foreground sm:hidden">
                      {m.connected ? "connected" : `last seen ${relativeTime(m.last_seen_at)}`}
                    </span>
                    {!m.connected && (
                      <span className="hidden shrink-0 text-sm text-muted-foreground sm:inline">
                        last seen {relativeTime(m.last_seen_at)}
                      </span>
                    )}
                  </div>
                  <div className="flex shrink-0 flex-wrap items-center gap-1.5 pl-4 sm:gap-2 sm:pl-3">
                    {canPickFolder && (
                      <Button
                        type="button"
                        variant="ghost"
                        size="sm"
                        disabled={addingRoot}
                        className="h-8 gap-1.5 px-2 text-sm text-muted-foreground hover:text-foreground sm:h-7 pointer-coarse:h-9"
                        onClick={() => void handleAddFolder(m)}
                      >
                        <Icon icon={FolderAddIcon} className="size-3.5" />
                        <span>Add folder</span>
                      </Button>
                    )}
                    <span className="hidden text-sm text-muted-foreground sm:inline">
                      {m.connected ? "connected" : ""}
                    </span>
                    <Button
                      variant="ghost"
                      size="sm"
                      className="h-8 px-2 text-sm text-destructive sm:h-7 pointer-coarse:h-9"
                      onClick={() => setTarget(m)}
                    >
                      Deauthorize
                    </Button>
                  </div>
                </div>
                {params && (
                  <span className="block break-words pl-5 text-sm text-muted-foreground sm:pl-6">{params}</span>
                )}

                {/* Approved local folders on this device */}
                <div className="pl-3 sm:pl-6">
                  {roots.length > 0 ? (
                    <div className="space-y-1">
                      {roots.map((r) => (
                        <div
                          key={r.id}
                          className="group flex items-start justify-between gap-2 rounded-lg px-2 py-1.5 text-sm hover:bg-foreground/[0.04] sm:items-center sm:py-1"
                        >
                          <div className="flex min-w-0 flex-1 items-start gap-2 sm:items-center">
                            <Icon
                              icon={Folder01Icon}
                              className="mt-0.5 size-3.5 shrink-0 text-muted-foreground sm:mt-0"
                              aria-hidden="true"
                            />
                            <div className="flex min-w-0 flex-1 flex-col gap-0.5 sm:flex-row sm:items-center sm:gap-2">
                              <span className="shrink-0 font-medium text-foreground">{r.label}</span>
                              <FadeText className="min-w-0 flex-1 font-mono text-muted-foreground" fadeWidth={14}>
                                {r.folder}
                              </FadeText>
                            </div>
                          </div>
                          <button
                            type="button"
                            onClick={() => void handleRemoveRoot(m, r.id)}
                            aria-label={`Remove ${r.label}`}
                            title={`Remove ${r.label}`}
                            className="inline-flex size-6 shrink-0 items-center justify-center rounded text-muted-foreground opacity-100 transition-opacity hover:bg-foreground/[0.08] hover:text-foreground sm:size-5 sm:opacity-0 sm:group-hover:opacity-100 focus-visible:opacity-100 pointer-coarse:size-8 pointer-coarse:opacity-100"
                          >
                            <Icon icon={Cancel01Icon} className="size-3.5 sm:size-3" />
                          </button>
                        </div>
                      ))}
                    </div>
                  ) : (
                    <p className="px-2 text-sm text-muted-foreground/75">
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
                os={browsingMachine.os}
                onConfirm={(folder) => void commitRoot(browsingMachine, folder)}
              />
            </div>
          )}
        </DialogContent>
      </Dialog>

      <Dialog
        open={renameTarget !== null}
        onOpenChange={(open) => {
          if (!open && !renaming) setRenameTarget(null);
        }}
      >
        <DialogContent className="max-w-[calc(100vw-2rem)] sm:max-w-md">
          <DialogHeader>
            <DialogTitle>Rename device</DialogTitle>
            <DialogDescription>
              Set a display name for this device. The device name stays visible in the device preview.
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-1.5">
            <label htmlFor="machine-rename-input" className="text-sm font-medium text-muted-foreground">
              Name
            </label>
            <Input
              id="machine-rename-input"
              autoFocus
              maxLength={120}
              value={renameValue}
              onChange={(e) => setRenameValue(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter") {
                  e.preventDefault();
                  void commitRename();
                }
              }}
              disabled={renaming}
              className="h-9 text-sm"
            />
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setRenameTarget(null)} disabled={renaming}>
              Cancel
            </Button>
            <Button
              disabled={!renameValue.trim() || renameValue.trim() === renameTarget?.name || renaming}
              onClick={() => void commitRename()}
            >
              {renaming ? "Renaming…" : "Rename"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={target !== null} onOpenChange={(open) => !open && setTarget(null)}>
        <DialogContent className="max-w-[calc(100vw-2rem)] sm:max-w-md">
          <DialogHeader>
            <DialogTitle>Deauthorize {target?.name}?</DialogTitle>
            <DialogDescription>
              This device and its allowed folders are removed from your list and its app is signed out. Your projects
              and chats remain untouched.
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
