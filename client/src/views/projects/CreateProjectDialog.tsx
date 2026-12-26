// Create-project dialog: creates a clean workstream with optional standalone
// Space links, local folder links, description, and standing instructions.

import { useEffect, useMemo, useState, type FormEvent } from "react";
import {
  Add01Icon,
  Folder01Icon,
  FolderAddIcon,
  Layers01Icon,
  Search01Icon,
  Tick02Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@guild/ui/components/dialog";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { Input } from "@guild/ui/components/input";
import { Textarea } from "@guild/ui/components/textarea";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { toast } from "sonner";
import { addMachineRoot, type MachineInfo } from "../../lib/api/machines";
import { createProject, type Project } from "../../lib/api/projects";
import { createSpace, listSpaces, type SpaceSummary } from "../../lib/api/spaces";
import { useMachines } from "../../lib/machines-store";
import { useSpaces } from "../spaces/spaces-store";
import { RemotePathSpecifier } from "./RemotePathSpecifier";

type SpaceMode = "existing" | "new";

type LocalRootChoice = {
  rootId: string;
  label: string;
  folder: string;
  machineName: string;
};

export function CreateProjectDialog({
  open,
  onOpenChange,
  onCreated,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  /** Called with the created project (optional: the server pushes the project list). */
  onCreated?: (project: Project) => void;
}) {
  const { spaces: liveSpaces, ready: spacesReady, canCreate: canCreateSpace } = useSpaces();
  const machines = useMachines();
  const [fallbackSpaces, setFallbackSpaces] = useState<SpaceSummary[] | null>(null);

  const [name, setName] = useState("");
  const [description, setDescription] = useState("");
  const [instructions, setInstructions] = useState("");
  const [spaceMode, setSpaceMode] = useState<SpaceMode>("existing");
  const [selectedSpaceIds, setSelectedSpaceIds] = useState<string[]>([]);
  const [spaceQuery, setSpaceQuery] = useState("");
  const [newSpaceName, setNewSpaceName] = useState("");
  const [newSpaceTouched, setNewSpaceTouched] = useState(false);
  const [newSpaceDesc, setNewSpaceDesc] = useState("");
  const [includeSpace, setIncludeSpace] = useState(true);
  const [includeLocalFolder, setIncludeLocalFolder] = useState(false);
  const [selectedRootIds, setSelectedRootIds] = useState<string[]>([]);
  const [newRoots, setNewRoots] = useState<LocalRootChoice[]>([]);
  const [folderBrowserOpen, setFolderBrowserOpen] = useState(false);
  const [addFolderMachineId, setAddFolderMachineId] = useState("");
  const [addingFolder, setAddingFolder] = useState(false);
  const [busy, setBusy] = useState(false);

  const standaloneSpaces = useMemo(() => {
    const src = spacesReady ? liveSpaces : (fallbackSpaces ?? liveSpaces);
    return src.filter((s) => s.kind === "standalone");
  }, [spacesReady, liveSpaces, fallbackSpaces]);

  useEffect(() => {
    if (!open || spacesReady) return;
    let cancelled = false;
    void listSpaces()
      .then((items) => {
        if (!cancelled) setFallbackSpaces(items);
      })
      .catch(() => {
        if (!cancelled) setFallbackSpaces([]);
      });
    return () => {
      cancelled = true;
    };
  }, [open, spacesReady]);

  useEffect(() => {
    if (!open) {
      setName("");
      setDescription("");
      setInstructions("");
      setSelectedSpaceIds([]);
      setSpaceQuery("");
      setNewSpaceName("");
      setNewSpaceTouched(false);
      setNewSpaceDesc("");
      setIncludeSpace(true);
      setIncludeLocalFolder(false);
      setSelectedRootIds([]);
      setNewRoots([]);
      setFolderBrowserOpen(false);
      setAddFolderMachineId("");
      setAddingFolder(false);
      return;
    }
    if (standaloneSpaces.length === 0 && canCreateSpace) {
      setSpaceMode("new");
    } else {
      setSpaceMode("existing");
    }
    setIncludeSpace(standaloneSpaces.length > 0 || canCreateSpace);
  }, [open, standaloneSpaces.length === 0, canCreateSpace]);

  const effectiveNewSpaceName = newSpaceTouched ? newSpaceName : name;

  const filteredSpaces = useMemo(() => {
    const q = spaceQuery.trim().toLowerCase();
    if (!q) return standaloneSpaces;
    return standaloneSpaces.filter(
      (s) => s.name.toLowerCase().includes(q) || (s.description ?? "").toLowerCase().includes(q),
    );
  }, [standaloneSpaces, spaceQuery]);

  const toggleSpace = (id: string) => {
    setSelectedSpaceIds((prev) => (prev.includes(id) ? prev.filter((x) => x !== id) : [...prev, id]));
  };

  const addableMachines = useMemo(() => (machines ?? []).filter((m) => m.connected), [machines]);
  const selectedAddMachine: MachineInfo | null = useMemo(
    () => addableMachines.find((m) => m.machine_id === addFolderMachineId) ?? addableMachines[0] ?? null,
    [addableMachines, addFolderMachineId],
  );
  const rootChoices = useMemo(() => {
    const byId = new Map<string, LocalRootChoice>();
    for (const machine of machines ?? []) {
      for (const root of machine.roots ?? []) {
        byId.set(root.id, {
          rootId: root.id,
          label: root.label || root.folder.split(/[\\/]/).filter(Boolean).pop() || "Local folder",
          folder: root.folder,
          machineName: machine.name,
        });
      }
    }
    for (const root of newRoots) {
      byId.set(root.rootId, root);
    }
    return [...byId.values()];
  }, [machines, newRoots]);

  const toggleRoot = (rootId: string) => {
    setSelectedRootIds((prev) => (prev.includes(rootId) ? prev.filter((id) => id !== rootId) : [...prev, rootId]));
  };

  const handleAddRoot = async (machine: MachineInfo, folder: string) => {
    if (addingFolder || busy) return;
    setAddingFolder(true);
    try {
      const { root } = await addMachineRoot(machine.machine_id, folder);
      const choice: LocalRootChoice = {
        rootId: root.id,
        label: root.label || folder,
        folder: root.folder,
        machineName: machine.name,
      };
      setNewRoots((prev) => [...prev.filter((r) => r.rootId !== root.id), choice]);
      setSelectedRootIds((prev) => (prev.includes(root.id) ? prev : [...prev, root.id]));
      setFolderBrowserOpen(false);
      toast.success(`Added folder on ${machine.name}`);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not add folder");
    } finally {
      setAddingFolder(false);
    }
  };

  const hasValidSpace =
    !includeSpace ||
    (spaceMode === "existing"
      ? selectedSpaceIds.length > 0
      : canCreateSpace && effectiveNewSpaceName.trim().length > 0);
  const hasValidLocalFolder = !includeLocalFolder || selectedRootIds.length > 0;
  const canSubmit = name.trim().length > 0 && hasValidSpace && hasValidLocalFolder && !busy;

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    const trimmed = name.trim();
    if (!trimmed || !hasValidSpace || !hasValidLocalFolder || busy) return;
    setBusy(true);
    try {
      let spaceIds = includeSpace ? selectedSpaceIds : [];
      if (includeSpace && spaceMode === "new") {
        const createdSpace = await createSpace({
          name: effectiveNewSpaceName.trim(),
          description: newSpaceDesc.trim() || undefined,
          visibility: "private",
          agent_writable: true,
        });
        spaceIds = [createdSpace.id];
      }
      const desc = description.trim();
      const instr = instructions.trim();
      const project = await createProject({
        name: trimmed,
        ...(desc ? { description: desc } : {}),
        ...(instr ? { instructions: instr } : {}),
        space_ids: spaceIds,
        local_folder_root_ids: includeLocalFolder ? selectedRootIds : [],
      });
      onCreated?.(project);
      onOpenChange(false);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-h-[calc(100dvh-2rem)] max-w-[calc(100vw-2rem)] overflow-y-auto sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>New project</DialogTitle>
          <DialogDescription>
            Group chats, linked Spaces, and standing instructions. Share with teammates anytime.
          </DialogDescription>
        </DialogHeader>
        <form onSubmit={(e) => void handleSubmit(e)} className="min-w-0 space-y-3.5">
          <div className="space-y-1.5">
            <label htmlFor="new-project-name" className="text-sm font-medium text-muted-foreground">
              Name
            </label>
            <Input
              id="new-project-name"
              autoFocus
              required
              maxLength={120}
              value={name}
              onChange={(e) => setName(e.target.value)}
              placeholder="e.g. Q3 Launch"
              disabled={busy}
              className="h-9 text-sm"
            />
          </div>
          <div className="space-y-1.5">
            <label htmlFor="new-project-desc" className="text-sm font-medium text-muted-foreground">
              Description
            </label>
            <Input
              id="new-project-desc"
              maxLength={500}
              value={description}
              onChange={(e) => setDescription(e.target.value)}
              placeholder="Short summary of this project (optional)"
              disabled={busy}
              className="h-9 text-sm"
            />
          </div>

          <div className="min-w-0 space-y-2 rounded-lg border border-border bg-muted/20 p-3">
            <div className="flex items-center justify-between gap-2">
              <label className="flex cursor-pointer items-center gap-2 text-sm font-medium text-muted-foreground">
                <input
                  type="checkbox"
                  checked={includeSpace}
                  disabled={busy || (standaloneSpaces.length === 0 && !canCreateSpace)}
                  onChange={(e) => setIncludeSpace(e.target.checked)}
                  className="size-4 shrink-0 rounded border-border accent-primary"
                />
                <Icon icon={Layers01Icon} className="size-3.5 shrink-0" aria-hidden="true" />
                <span>Space</span>
              </label>
              {includeSpace && (
                <div role="tablist" aria-label="Project space source" className="flex items-center gap-4 text-sm">
                  <button
                    type="button"
                    role="tab"
                    aria-selected={spaceMode === "existing"}
                    disabled={busy}
                    onClick={() => setSpaceMode("existing")}
                    className={`border-b-[1.5px] pb-0.5 transition-colors ${
                      spaceMode === "existing"
                        ? "border-foreground font-medium text-foreground"
                        : "border-transparent text-muted-foreground hover:text-foreground"
                    }`}
                  >
                    Choose existing
                  </button>
                  {canCreateSpace && (
                    <button
                      type="button"
                      role="tab"
                      aria-selected={spaceMode === "new"}
                      disabled={busy}
                      onClick={() => setSpaceMode("new")}
                      className={`inline-flex items-center gap-1 border-b-[1.5px] pb-0.5 transition-colors ${
                        spaceMode === "new"
                          ? "border-foreground font-medium text-foreground"
                          : "border-transparent text-muted-foreground hover:text-foreground"
                      }`}
                    >
                      <Icon icon={Add01Icon} className="size-3.5 shrink-0" aria-hidden="true" />
                      <span>New space</span>
                    </button>
                  )}
                </div>
              )}
            </div>

            {includeSpace &&
              (spaceMode === "existing" ? (
                <div className="space-y-2">
                  {standaloneSpaces.length > 5 && (
                    <div className="relative">
                      <Icon
                        icon={Search01Icon}
                        className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground"
                        aria-hidden="true"
                      />
                      <Input
                        value={spaceQuery}
                        onChange={(e) => setSpaceQuery(e.target.value)}
                        placeholder="Filter spaces…"
                        disabled={busy}
                        className="h-8 pl-8 text-sm"
                      />
                    </div>
                  )}
                  {standaloneSpaces.length === 0 ? (
                    <p className="py-2 text-sm text-muted-foreground">
                      {canCreateSpace
                        ? "No spaces yet. Switch to New space to create one."
                        : "No spaces are available to link yet."}
                    </p>
                  ) : filteredSpaces.length === 0 ? (
                    <p className="py-2 text-sm text-muted-foreground">No matching spaces.</p>
                  ) : (
                    <div
                      data-scrollable
                      className="max-h-40 divide-y divide-foreground/[0.06] overflow-y-auto rounded-lg border border-foreground/[0.08] bg-background/40"
                    >
                      {filteredSpaces.map((sp) => {
                        const checked = selectedSpaceIds.includes(sp.id);
                        return (
                          <button
                            key={sp.id}
                            type="button"
                            disabled={busy}
                            onClick={() => toggleSpace(sp.id)}
                            aria-pressed={checked}
                            className={`flex w-full items-center gap-2 px-2.5 py-2 text-left text-sm transition-colors hover:bg-accent/60 ${
                              checked ? "bg-foreground/[0.05]" : ""
                            }`}
                          >
                            <Icon
                              icon={Layers01Icon}
                              className="size-4 shrink-0 text-muted-foreground"
                              aria-hidden="true"
                            />
                            <FadeText className="min-w-0 flex-1 text-sm text-foreground" fadeWidth={12}>
                              {sp.name}
                            </FadeText>
                            <span className="shrink-0 text-sm text-muted-foreground">
                              {sp.document_count} {sp.document_count === 1 ? "doc" : "docs"}
                            </span>
                            <span className="inline-flex size-4 shrink-0 items-center justify-center">
                              {checked && (
                                <Icon icon={Tick02Icon} className="size-3.5 text-foreground" aria-hidden="true" />
                              )}
                            </span>
                          </button>
                        );
                      })}
                    </div>
                  )}
                  {standaloneSpaces.length > 0 && selectedSpaceIds.length === 0 && (
                    <p className="text-sm text-muted-foreground">
                      Select at least one space, or uncheck Space to create without one.
                    </p>
                  )}
                </div>
              ) : (
                <div className="space-y-2">
                  <Input
                    aria-label="New space name"
                    maxLength={120}
                    value={effectiveNewSpaceName}
                    onChange={(e) => {
                      setNewSpaceTouched(true);
                      setNewSpaceName(e.target.value);
                    }}
                    placeholder={name.trim() || "Space name"}
                    disabled={busy}
                    className="h-9 text-sm"
                  />
                  <Input
                    aria-label="New space description"
                    maxLength={300}
                    value={newSpaceDesc}
                    onChange={(e) => setNewSpaceDesc(e.target.value)}
                    placeholder="What belongs in this space (optional)"
                    disabled={busy}
                    className="h-9 text-sm"
                  />
                  <p className="text-sm text-muted-foreground">
                    Creates a private, agent-writable Space linked to this project.
                  </p>
                </div>
              ))}
          </div>

          <div className="min-w-0 space-y-2 rounded-lg border border-border bg-muted/20 p-3">
            <div className="flex items-center justify-between gap-2">
              <label className="flex cursor-pointer items-center gap-2 text-sm font-medium text-muted-foreground">
                <input
                  type="checkbox"
                  checked={includeLocalFolder}
                  disabled={busy}
                  onChange={(e) => setIncludeLocalFolder(e.target.checked)}
                  className="size-4 shrink-0 rounded border-border accent-primary"
                />
                <Icon icon={Folder01Icon} className="size-3.5 shrink-0" aria-hidden="true" />
                <span>Local folder</span>
              </label>
              <span className="text-sm text-muted-foreground">Private to you</span>
            </div>

            {includeLocalFolder &&
              (folderBrowserOpen ? (
                <div className="space-y-2">
                  <div className="flex items-center justify-between gap-2">
                    <span className="text-sm font-medium text-foreground">
                      Add folder
                      {selectedAddMachine && addableMachines.length === 1 ? ` on ${selectedAddMachine.name}` : ""}
                    </span>
                    <button
                      type="button"
                      disabled={addingFolder || busy}
                      onClick={() => setFolderBrowserOpen(false)}
                      className="text-sm text-muted-foreground transition-colors hover:text-foreground disabled:opacity-50"
                    >
                      Cancel
                    </button>
                  </div>
                  {addableMachines.length > 1 && (
                    <div className="flex items-center gap-2 text-sm">
                      <span className="shrink-0 text-muted-foreground">Device</span>
                      <Select value={selectedAddMachine?.machine_id ?? ""} onValueChange={setAddFolderMachineId}>
                        <SelectTrigger className="h-8 min-w-0 flex-1 text-sm">
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          {addableMachines.map((machine) => (
                            <SelectItem key={machine.machine_id} value={machine.machine_id} className="text-sm">
                              {machine.name}
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    </div>
                  )}
                  {selectedAddMachine ? (
                    <div className="flex h-72 w-full min-w-0 flex-col">
                      <RemotePathSpecifier
                        machineId={selectedAddMachine.machine_id}
                        os={selectedAddMachine.os}
                        onConfirm={(folder) => void handleAddRoot(selectedAddMachine, folder)}
                      />
                    </div>
                  ) : (
                    <p className="text-sm text-muted-foreground">
                      No connected device. Connect a device in Settings → Devices.
                    </p>
                  )}
                </div>
              ) : (
                <div className="space-y-2">
                  {rootChoices.length === 0 ? (
                    <p className="py-1 text-sm text-muted-foreground">No approved local folders yet.</p>
                  ) : (
                    <div
                      data-scrollable
                      className="max-h-40 divide-y divide-foreground/[0.06] overflow-y-auto rounded-lg border border-foreground/[0.08] bg-background/40"
                    >
                      {rootChoices.map((root) => {
                        const checked = selectedRootIds.includes(root.rootId);
                        return (
                          <button
                            key={root.rootId}
                            type="button"
                            disabled={busy}
                            onClick={() => toggleRoot(root.rootId)}
                            aria-pressed={checked}
                            className={`flex w-full items-center gap-2 px-2.5 py-2 text-left text-sm transition-colors hover:bg-accent/60 ${
                              checked ? "bg-foreground/[0.05]" : ""
                            }`}
                          >
                            <Icon
                              icon={Folder01Icon}
                              className="size-4 shrink-0 text-muted-foreground"
                              aria-hidden="true"
                            />
                            <FadeText className="min-w-0 flex-1 text-sm text-foreground" fadeWidth={12}>
                              {root.label}
                            </FadeText>
                            <span className="shrink-0 text-sm text-muted-foreground">{root.machineName}</span>
                            <span className="inline-flex size-4 shrink-0 items-center justify-center">
                              {checked && (
                                <Icon icon={Tick02Icon} className="size-3.5 text-foreground" aria-hidden="true" />
                              )}
                            </span>
                          </button>
                        );
                      })}
                    </div>
                  )}
                  <div className="flex items-center justify-between gap-2">
                    <button
                      type="button"
                      disabled={busy || addingFolder || addableMachines.length === 0}
                      onClick={() => {
                        setAddFolderMachineId(addableMachines[0]?.machine_id ?? "");
                        setFolderBrowserOpen(true);
                      }}
                      className="inline-flex items-center gap-1 text-sm text-muted-foreground transition-colors hover:text-foreground disabled:opacity-50"
                    >
                      <Icon icon={FolderAddIcon} className="size-3.5 shrink-0" aria-hidden="true" />
                      <span>New folder…</span>
                    </button>
                    {addableMachines.length === 0 && (
                      <span className="text-sm text-muted-foreground">No connected device</span>
                    )}
                  </div>
                  {selectedRootIds.length === 0 && (
                    <p className="text-sm text-muted-foreground">
                      Select at least one local folder, or uncheck Local folder.
                    </p>
                  )}
                </div>
              ))}
          </div>

          <div className="space-y-1.5">
            <label htmlFor="new-project-instructions" className="text-sm font-medium text-muted-foreground">
              Instructions
            </label>
            <Textarea
              id="new-project-instructions"
              rows={3}
              value={instructions}
              onChange={(e) => setInstructions(e.target.value)}
              placeholder="Standing guidance for agents in this project (optional)"
              disabled={busy}
              className="resize-none text-sm leading-relaxed"
            />
          </div>
          <div className="flex justify-end gap-2 pt-1">
            <Button type="button" variant="ghost" size="sm" onClick={() => onOpenChange(false)} disabled={busy}>
              Cancel
            </Button>
            <Button type="submit" size="sm" disabled={!canSubmit}>
              {busy ? "Creating…" : "Create project"}
            </Button>
          </div>
        </form>
      </DialogContent>
    </Dialog>
  );
}

/** Compact project picker dialog used to move an existing thread into or out of a Project. */
export function MoveToProjectDialog({
  open,
  onOpenChange,
  chatTitle,
  currentProjectId,
  projects,
  onSelect,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  chatTitle: string;
  currentProjectId: string | null;
  projects: readonly Project[];
  onSelect: (projectId: string | null) => Promise<void> | void;
}) {
  const [query, setQuery] = useState("");
  const [saving, setSaving] = useState(false);

  useEffect(() => {
    if (!open) {
      setQuery("");
      setSaving(false);
    }
  }, [open]);

  const filtered = useMemo(() => {
    const q = query.trim().toLowerCase();
    if (!q) return projects;
    return projects.filter((p) => p.name.toLowerCase().includes(q) || p.description?.toLowerCase().includes(q));
  }, [projects, query]);

  const choose = async (projectId: string | null) => {
    if (saving) return;
    if (projectId === currentProjectId) {
      onOpenChange(false);
      return;
    }
    setSaving(true);
    try {
      await onSelect(projectId);
      onOpenChange(false);
    } finally {
      setSaving(false);
    }
  };

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-w-[calc(100vw-2rem)] sm:max-w-sm">
        <DialogHeader>
          <DialogTitle>Move to project</DialogTitle>
          <DialogDescription>
            Choose a project for “{chatTitle || "New thread"}”. Project instructions and workspace docs apply on the
            next turn.
          </DialogDescription>
        </DialogHeader>
        {projects.length > 6 && (
          <div className="relative">
            <Icon
              icon={Search01Icon}
              className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground"
              aria-hidden="true"
            />
            <Input
              autoFocus
              value={query}
              onChange={(e) => setQuery(e.target.value)}
              placeholder="Filter projects…"
              className="h-8 pl-8 text-sm"
            />
          </div>
        )}
        <div data-scrollable className="-mx-1 max-h-64 space-y-0.5 overflow-y-auto px-1">
          <button
            type="button"
            disabled={saving}
            onClick={() => void choose(null)}
            className={`flex w-full items-center gap-2 rounded-lg px-2.5 py-2 text-left text-sm transition-colors hover:bg-accent ${
              currentProjectId === null ? "bg-foreground/[0.06]" : ""
            }`}
          >
            <span className="min-w-0 flex-1 text-foreground">No project</span>
            {currentProjectId === null && (
              <Icon icon={Tick02Icon} className="size-3.5 shrink-0 text-foreground" aria-hidden="true" />
            )}
          </button>
          {filtered.map((p) => {
            const selected = currentProjectId === p.id;
            return (
              <button
                key={p.id}
                type="button"
                disabled={saving}
                onClick={() => void choose(p.id)}
                className={`flex w-full items-center gap-2 rounded-lg px-2.5 py-2 text-left text-sm transition-colors hover:bg-accent ${
                  selected ? "bg-foreground/[0.06]" : ""
                }`}
              >
                <Icon icon={Folder01Icon} className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
                <div className="min-w-0 flex-1">
                  <FadeText className="text-sm text-foreground" fadeWidth={12}>
                    {p.name}
                  </FadeText>
                  {p.description && (
                    <FadeText className="text-sm text-muted-foreground" fadeWidth={12}>
                      {p.description}
                    </FadeText>
                  )}
                </div>
                {selected && (
                  <Icon icon={Tick02Icon} className="size-3.5 shrink-0 text-foreground" aria-hidden="true" />
                )}
              </button>
            );
          })}
          {filtered.length === 0 && (
            <p className="py-4 text-center text-sm text-muted-foreground">No matching projects.</p>
          )}
        </div>
      </DialogContent>
    </Dialog>
  );
}
