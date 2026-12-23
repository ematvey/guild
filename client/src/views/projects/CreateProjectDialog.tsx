// Create-project dialog (spec §5): name + "Add a folder on <machine>".
// Folder sources for the local machine: a native folder dialog, or a WSL
// distro browsed in-app (the path specifier). Folders on other machines are
// browsed in-app too: the listing relays through the server to the
// machine's executor socket (read-only ops).

import { useEffect, useState, type FormEvent } from "react";
import { Cloud, HardDrive, Monitor, X as XIcon } from "@phosphor-icons/react";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@guild/ui/components/dialog";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { Input } from "@guild/ui/components/input";
import { Spinner } from "@guild/ui/components/spinner";
import { toast } from "sonner";
import { open as openDialog } from "@tauri-apps/plugin-dialog";
import { createProject, type Project } from "../../lib/api/projects";
import { listWslDistros, wslPrettyName, type Distro } from "../../lib/api/folders";
import type { MachineInfo } from "../../lib/api/machines";
import { PathSpecifier } from "./PathSpecifier";
import { RemotePathSpecifier } from "./RemotePathSpecifier";

type View = { kind: "sources" } | { kind: "browse"; distro: string } | { kind: "machine"; machine: MachineInfo };

export function CreateProjectDialog({
  open,
  onOpenChange,
  machines,
  localMachineId,
  hasEngine,
  projects,
  onCreated,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  machines: MachineInfo[] | null;
  localMachineId: string;
  hasEngine: boolean;
  /** The caller's project list — a picked folder that is already a project
   * opens it instead of creating a duplicate. */
  projects: Project[] | null;
  /** Called with the opened-or-created project (the caller selects it). */
  /** Optional: the server pushes the project list, so callers that only
   *  need the sidebar to update pass nothing. */
  onCreated?: (project: Project) => void;
}) {
  const [view, setView] = useState<View>({ kind: "sources" });
  const [distros, setDistros] = useState<Distro[] | null>(null);
  const [cloudName, setCloudName] = useState("");
  const [cloudDescription, setCloudDescription] = useState("");
  const [busy, setBusy] = useState(false);

  const localMachine = machines?.find((m) => m.machine_id === localMachineId);
  const localLabel = localMachine?.name ?? "this computer";
  const otherMachines = machines?.filter((m) => m.machine_id !== localMachineId) ?? [];

  // Entering a distro's browse view boots that distro (the listing needs
  // it) — the moment the pretty-name lookup can also run without starting
  // anything the user did not choose.
  useEffect(() => {
    if (view.kind !== "browse") return;
    const distro = view.distro;
    void wslPrettyName(distro)
      .then((pretty) => {
        if (!pretty) return;
        setDistros(
          (cur) => cur?.map((d) => (d.name === distro && !d.pretty_name ? { ...d, pretty_name: pretty } : d)) ?? cur,
        );
      })
      .catch(() => {});
  }, [view]);

  useEffect(() => {
    if (!open) {
      setView({ kind: "sources" });
      setDistros(null);
      setCloudName("");
      setCloudDescription("");
      return;
    }
    if (hasEngine) {
      void listWslDistros()
        .then(setDistros)
        .catch(() => setDistros([]));
    } else {
      setDistros([]);
    }
  }, [open, hasEngine]);

  /** The project already bound to this machine + folder, if any. Windows
   *  and WSL folder identity ignores case and trailing separators; Linux
   *  paths compare exactly. */
  const existingForMachine = (machineId: string) => {
    const pathKey =
      machineId === localMachineId
        ? (folder: string) => folder.replace(/\\+$/, "").toLowerCase()
        : (folder: string) => folder;
    return (folder: string): Project | null =>
      (projects ?? []).find((p) => p.machine_id === machineId && pathKey(p.folder) === pathKey(folder)) ?? null;
  };

  /** Choosing a folder commits immediately: an existing project opens, a
   * new one is created with the folder's basename as its name. */
  const commitFolder = async (folder: string, machineId: string = localMachineId) => {
    const existing = existingForMachine(machineId)(folder);
    if (existing) {
      onCreated?.(existing);
      onOpenChange(false);
      return;
    }
    setBusy(true);
    try {
      const project = await createProject({ folder, machine_id: machineId });
      onCreated?.(project);
      onOpenChange(false);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const commitCloudProject = async (e: FormEvent) => {
    e.preventDefault();
    const trimmed = cloudName.trim();
    if (!trimmed || busy) return;
    setBusy(true);
    try {
      const desc = cloudDescription.trim();
      const project = await createProject({
        name: trimmed,
        ...(desc ? { description: desc } : {}),
      });
      onCreated?.(project);
      onOpenChange(false);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  };

  const pickNativeFolder = async () => {
    const picked = await openDialog({ directory: true, multiple: false });
    if (typeof picked === "string") void commitFolder(picked);
  };

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="!flex max-h-[calc(100dvh-3rem)] max-w-[calc(100vw-2rem)] flex-col overflow-hidden sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>New project</DialogTitle>
          <DialogDescription>
            Create a cloud project with a shared workspace, or bind to a folder on a connected device.
          </DialogDescription>
        </DialogHeader>
        <div className="flex min-h-0 min-w-0 flex-1 flex-col gap-4">
          {view.kind === "machine" ? (
            <div className="flex min-h-40 min-w-0 flex-1 flex-col gap-2">
              <div className="flex items-center justify-between">
                <p className="text-sm font-medium">
                  Folder on <span className="font-mono">{view.machine.name}</span>
                </p>
                <Button
                  size="icon"
                  variant="ghost"
                  className="size-9 text-muted-foreground pointer-coarse:size-10"
                  onClick={() => setView({ kind: "sources" })}
                  title="Back to sources"
                >
                  <XIcon />
                </Button>
              </div>
              <RemotePathSpecifier
                machineId={view.machine.machine_id}
                existingFor={existingForMachine(view.machine.machine_id)}
                onConfirm={(f) =>
                  void commitFolder(f, view.kind === "machine" ? view.machine.machine_id : localMachineId)
                }
              />
            </div>
          ) : view.kind === "browse" ? (
            <div className="flex min-h-40 min-w-0 flex-1 flex-col gap-2">
              <div className="flex items-center justify-between">
                <p className="text-sm font-medium">
                  Folder in <span className="font-mono">{view.distro}</span>
                </p>
                <Button
                  size="icon"
                  variant="ghost"
                  className="size-9 text-muted-foreground pointer-coarse:size-10"
                  onClick={() => setView({ kind: "sources" })}
                  title="Back to sources"
                >
                  <XIcon />
                </Button>
              </div>
              <PathSpecifier
                distro={view.distro}
                existingFor={existingForMachine(localMachineId)}
                onConfirm={(f) => void commitFolder(f)}
              />
            </div>
          ) : (
            <div className="flex min-h-0 flex-col gap-4 overflow-y-auto pr-0.5">
              <form onSubmit={(e) => void commitCloudProject(e)} className="space-y-2">
                <div className="flex items-center gap-1.5 text-sm font-medium text-foreground">
                  <Cloud className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
                  <span>Cloud project</span>
                </div>
                <div className="space-y-2">
                  <div className="flex items-center gap-2">
                    <Input
                      autoFocus
                      value={cloudName}
                      onChange={(e) => setCloudName(e.target.value)}
                      placeholder="Project name"
                      aria-label="Project name"
                      disabled={busy}
                      className="h-9 flex-1 text-sm"
                    />
                    <Button type="submit" size="sm" disabled={!cloudName.trim() || busy} className="h-9 shrink-0">
                      {busy ? <Spinner className="size-3.5" /> : "Create project"}
                    </Button>
                  </div>
                  <Input
                    value={cloudDescription}
                    onChange={(e) => setCloudDescription(e.target.value)}
                    placeholder="Short description (optional)"
                    aria-label="Project description"
                    disabled={busy}
                    className="h-9 text-sm"
                  />
                </div>
                <p className="text-xs text-muted-foreground">
                  Includes a shared document workspace. Works on web, mobile, and desktop with no device required.
                </p>
              </form>

              <div className="border-t border-border pt-3">
                <p className="mb-2 text-sm font-medium text-muted-foreground">Or bind to a folder on a device</p>
                <div className="space-y-1.5">
                  {hasEngine && (
                    <button
                      type="button"
                      disabled={busy}
                      onClick={() => void pickNativeFolder()}
                      className="flex w-full items-center gap-2.5 rounded-lg border border-border bg-card px-3 py-2.5 text-left hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring disabled:opacity-50"
                    >
                      <Monitor className="size-4 shrink-0 text-muted-foreground" />
                      <FadeText className="block min-w-0 flex-1 text-sm font-medium">
                        This computer ({localLabel})
                      </FadeText>
                    </button>
                  )}
                  {(distros ?? []).map((d) => {
                    return (
                      <button
                        key={d.name}
                        type="button"
                        disabled={busy}
                        onClick={() => setView({ kind: "browse", distro: d.name })}
                        className="flex w-full items-center gap-2.5 rounded-lg border border-border bg-card px-3 py-2.5 text-left hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring disabled:opacity-50"
                      >
                        <span
                          className={`size-2 shrink-0 rounded-full ${d.running ? "bg-emerald-500" : "bg-muted-foreground/40"}`}
                          title={d.running ? "running" : "stopped"}
                        />
                        <HardDrive className="size-4 shrink-0 text-muted-foreground" />
                        <FadeText className="block min-w-0 flex-1 text-sm font-medium">
                          WSL: {d.name}
                          {d.pretty_name ? ` (${d.pretty_name})` : ""}
                        </FadeText>
                      </button>
                    );
                  })}
                  {distros === null && hasEngine && (
                    <div className="flex w-full items-center gap-2.5 rounded-md border border-border px-2.5 py-2 text-left text-muted-foreground">
                      <Spinner className="size-4 shrink-0" />
                      <span className="min-w-0 flex-1 text-sm">
                        Looking for WSL distros… (a cold WSL install can take a while to answer the first time)
                      </span>
                    </div>
                  )}
                  {distros !== null && distros.length === 0 && hasEngine && (
                    <p className="text-xs text-muted-foreground">No WSL distros found on {localLabel}.</p>
                  )}
                  {!hasEngine && otherMachines.length === 0 && (
                    <p className="text-xs text-muted-foreground">
                      Install Guild on your computer to bind projects to local folders.
                    </p>
                  )}
                  {otherMachines.map((m) => (
                    <button
                      key={m.machine_id}
                      type="button"
                      disabled={!m.connected || busy}
                      onClick={() => setView({ kind: "machine", machine: m })}
                      className={`flex w-full items-center gap-2.5 rounded-lg border border-border bg-card px-3 py-2.5 text-left hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring ${
                        m.connected ? "" : "opacity-50"
                      }`}
                      title={m.connected ? m.name : "Machine is offline"}
                    >
                      <span
                        className={`size-2 shrink-0 rounded-full ${m.connected ? "bg-emerald-500" : "bg-muted-foreground/40"}`}
                        title={m.connected ? "online" : "offline"}
                      />
                      <HardDrive className="size-4 shrink-0 text-muted-foreground" />
                      <span className="flex min-w-0 flex-1 flex-col gap-0.5">
                        <FadeText className="block text-sm font-medium leading-snug">{m.name}</FadeText>
                        {!m.connected && (
                          <FadeText className="block text-sm leading-snug text-muted-foreground">
                            Offline — start Guild on it
                          </FadeText>
                        )}
                      </span>
                    </button>
                  ))}
                </div>
              </div>
            </div>
          )}
        </div>
      </DialogContent>
    </Dialog>
  );
}
