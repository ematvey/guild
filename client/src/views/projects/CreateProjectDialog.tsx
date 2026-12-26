// Create-project dialog: creates a clean workstream. The first choice picks
// where the project works (Cloud Space or local folder); the picker opens in
// a second dialog after that choice.

import { useEffect, useMemo, useState, type FormEvent } from "react";
import { Folder01Icon, Layers01Icon, Search01Icon, Tick02Icon } from "@hugeicons/core-free-icons";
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
import { LinkPickerList } from "./LinkPicker";
import { RemotePathSpecifier } from "./RemotePathSpecifier";

type PickerKind = "space" | "folder";

type LocalRootChoice = {
  rootId: string;
  label: string;
  folder: string;
  machineName: string;
};

type NewSpaceDraft = {
  name: string;
  description: string;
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
  const [busy, setBusy] = useState(false);
  const [picker, setPicker] = useState<PickerKind | null>(null);
  const [spaceQuery, setSpaceQuery] = useState("");
  const [folderQuery, setFolderQuery] = useState("");
  const [selectedSpaceId, setSelectedSpaceId] = useState<string | null>(null);
  const [newSpaceDraft, setNewSpaceDraft] = useState<NewSpaceDraft | null>(null);
  const [spaceNewOpen, setSpaceNewOpen] = useState(false);
  const [newSpaceName, setNewSpaceName] = useState("");
  const [newSpaceTouched, setNewSpaceTouched] = useState(false);
  const [newSpaceDesc, setNewSpaceDesc] = useState("");
  const [selectedRootId, setSelectedRootId] = useState<string | null>(null);
  const [newRoots, setNewRoots] = useState<LocalRootChoice[]>([]);
  const [folderBrowserOpen, setFolderBrowserOpen] = useState(false);
  const [addFolderMachineId, setAddFolderMachineId] = useState("");
  const [addingFolder, setAddingFolder] = useState(false);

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
    if (open) return;
    setName("");
    setDescription("");
    setInstructions("");
    setPicker(null);
    setSpaceQuery("");
    setFolderQuery("");
    setSelectedSpaceId(null);
    setNewSpaceDraft(null);
    setSpaceNewOpen(false);
    setNewSpaceName("");
    setNewSpaceTouched(false);
    setNewSpaceDesc("");
    setSelectedRootId(null);
    setNewRoots([]);
    setFolderBrowserOpen(false);
    setAddFolderMachineId("");
    setAddingFolder(false);
  }, [open]);

  const effectiveNewSpaceName = newSpaceTouched ? newSpaceName : name;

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

  const selectedSpace = selectedSpaceId ? (standaloneSpaces.find((s) => s.id === selectedSpaceId) ?? null) : null;
  const selectedRoot = selectedRootId ? (rootChoices.find((r) => r.rootId === selectedRootId) ?? null) : null;
  const hasSource = Boolean(selectedSpace || newSpaceDraft || selectedRoot);
  const canSubmit = name.trim().length > 0 && hasSource && !busy;

  const openPicker = (kind: PickerKind) => {
    setSpaceQuery("");
    setFolderQuery("");
    setSpaceNewOpen(false);
    setFolderBrowserOpen(false);
    setPicker(kind);
  };

  const closePicker = () => {
    if (addingFolder || busy) return;
    setPicker(null);
    setSpaceQuery("");
    setFolderQuery("");
    setSpaceNewOpen(false);
    setFolderBrowserOpen(false);
  };

  const chooseSpace = (spaceId: string) => {
    setSelectedSpaceId(spaceId);
    setNewSpaceDraft(null);
    setPicker(null);
    setSpaceNewOpen(false);
  };

  const selectNewSpace = () => {
    const trimmed = effectiveNewSpaceName.trim();
    if (!trimmed) return;
    setNewSpaceDraft({ name: trimmed, description: newSpaceDesc.trim() });
    setSelectedSpaceId(null);
    setPicker(null);
    setSpaceNewOpen(false);
  };

  const chooseRoot = (rootId: string) => {
    setSelectedRootId(rootId);
    setPicker(null);
    setFolderBrowserOpen(false);
  };

  const handleAddRoot = async (machine: MachineInfo, folder: string) => {
    if (addingFolder || busy) return null;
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
      setSelectedRootId(root.id);
      setFolderBrowserOpen(false);
      toast.success(`Added folder on ${machine.name}`);
      return choice;
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not add folder");
      return null;
    } finally {
      setAddingFolder(false);
    }
  };

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    const trimmed = name.trim();
    if (!trimmed || !hasSource || busy) return;
    setBusy(true);
    try {
      let spaceIds: string[] = [];
      if (selectedSpace) {
        spaceIds = [selectedSpace.id];
      } else if (newSpaceDraft) {
        const createdSpace = await createSpace({
          name: newSpaceDraft.name,
          description: newSpaceDraft.description || undefined,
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
        local_folder_root_ids: selectedRoot ? [selectedRoot.rootId] : [],
      });
      onCreated?.(project);
      onOpenChange(false);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  };

  const cloudSelected = Boolean(selectedSpace || newSpaceDraft);

  return (
    <>
      <Dialog
        open={open}
        onOpenChange={(next) => {
          if (!next && !busy) onOpenChange(false);
        }}
      >
        <DialogContent className="max-h-[calc(100dvh-2rem)] max-w-[calc(100vw-2rem)] overflow-y-auto sm:max-w-xl">
          <DialogHeader>
            <DialogTitle>New project</DialogTitle>
            <DialogDescription>
              Name the project and choose where it works. You can add the other source later.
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

            <div className="min-w-0 space-y-2">
              <div className="text-sm font-medium text-muted-foreground">Where it works</div>
              <div className="grid min-w-0 grid-cols-1 gap-3 sm:grid-cols-2">
                <button
                  type="button"
                  disabled={busy}
                  onClick={() => openPicker("space")}
                  className={`flex min-h-32 min-w-0 flex-col items-start gap-1.5 rounded-xl border p-3.5 text-left transition-colors ${
                    cloudSelected
                      ? "border-foreground/25 bg-foreground/[0.05]"
                      : "border-border bg-muted/20 hover:border-foreground/20 hover:bg-muted/30"
                  }`}
                >
                  <span className="flex w-full items-center justify-between gap-2">
                    <span className="inline-flex items-center gap-2 text-sm font-medium text-foreground">
                      <Icon icon={Layers01Icon} className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
                      Cloud
                    </span>
                    {cloudSelected && (
                      <Icon icon={Tick02Icon} className="size-3.5 shrink-0 text-foreground" aria-hidden="true" />
                    )}
                  </span>
                  <span className="text-sm leading-snug text-muted-foreground">
                    Use a Space stored on Guild. Share it with teammates.
                  </span>
                  {cloudSelected ? (
                    <div className="mt-auto flex min-w-0 items-baseline gap-1.5 pt-2 text-sm">
                      <FadeText className="min-w-0 text-foreground" fadeWidth={12}>
                        {newSpaceDraft ? newSpaceDraft.name : selectedSpace?.name}
                      </FadeText>
                      <span className="shrink-0 text-muted-foreground">
                        {newSpaceDraft
                          ? "New Space"
                          : `${selectedSpace?.document_count ?? 0} ${
                              selectedSpace?.document_count === 1 ? "doc" : "docs"
                            }`}
                      </span>
                    </div>
                  ) : (
                    <span className="mt-auto pt-2 text-sm text-muted-foreground">Choose a Space →</span>
                  )}
                </button>

                <button
                  type="button"
                  disabled={busy}
                  onClick={() => openPicker("folder")}
                  className={`flex min-h-32 min-w-0 flex-col items-start gap-1.5 rounded-xl border p-3.5 text-left transition-colors ${
                    selectedRoot
                      ? "border-foreground/25 bg-foreground/[0.05]"
                      : "border-border bg-muted/20 hover:border-foreground/20 hover:bg-muted/30"
                  }`}
                >
                  <span className="flex w-full items-center justify-between gap-2">
                    <span className="inline-flex items-center gap-2 text-sm font-medium text-foreground">
                      <Icon icon={Folder01Icon} className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
                      Local folder
                    </span>
                    {selectedRoot && (
                      <Icon icon={Tick02Icon} className="size-3.5 shrink-0 text-foreground" aria-hidden="true" />
                    )}
                  </span>
                  <span className="text-sm leading-snug text-muted-foreground">
                    Use a folder on your device. Private to you.
                  </span>
                  {selectedRoot ? (
                    <div className="mt-auto flex min-w-0 items-baseline gap-1.5 pt-2 text-sm">
                      <FadeText className="min-w-0 text-foreground" fadeWidth={12}>
                        {selectedRoot.label}
                      </FadeText>
                      <span className="shrink-0 text-muted-foreground">{selectedRoot.machineName}</span>
                    </div>
                  ) : (
                    <span className="mt-auto pt-2 text-sm text-muted-foreground">Choose a folder →</span>
                  )}
                </button>
              </div>
              {!hasSource && (
                <p className="text-sm text-muted-foreground">Choose a Space or a local folder to continue.</p>
              )}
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

      <Dialog
        open={picker !== null}
        onOpenChange={(next) => {
          if (!next) closePicker();
        }}
      >
        <DialogContent className="max-h-[calc(100dvh-2rem)] max-w-[calc(100vw-2rem)] overflow-y-auto sm:max-w-lg">
          {picker === "space" && (
            <>
              <DialogHeader>
                <DialogTitle>Choose a Space</DialogTitle>
                <DialogDescription>
                  A Space is shared knowledge stored on Guild. You can share it with teammates later.
                </DialogDescription>
              </DialogHeader>
              {spaceNewOpen ? (
                <div className="space-y-3">
                  <button
                    type="button"
                    disabled={busy}
                    onClick={() => setSpaceNewOpen(false)}
                    className="text-sm text-muted-foreground underline-offset-2 transition-colors hover:text-foreground hover:underline"
                  >
                    Choose an existing space
                  </button>
                  <div className="space-y-1.5">
                    <label htmlFor="new-space-name-picker" className="text-sm font-medium text-muted-foreground">
                      Name
                    </label>
                    <Input
                      id="new-space-name-picker"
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
                  </div>
                  <div className="space-y-1.5">
                    <label htmlFor="new-space-desc-picker" className="text-sm font-medium text-muted-foreground">
                      Description
                    </label>
                    <Input
                      id="new-space-desc-picker"
                      aria-label="New space description"
                      maxLength={300}
                      value={newSpaceDesc}
                      onChange={(e) => setNewSpaceDesc(e.target.value)}
                      placeholder="What belongs in this space (optional)"
                      disabled={busy}
                      className="h-9 text-sm"
                    />
                  </div>
                  <div className="flex justify-end gap-2 pt-1">
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      onClick={() => setSpaceNewOpen(false)}
                      disabled={busy}
                    >
                      Back
                    </Button>
                    <Button
                      type="button"
                      size="sm"
                      onClick={selectNewSpace}
                      disabled={!effectiveNewSpaceName.trim() || busy}
                    >
                      Use this space
                    </Button>
                  </div>
                </div>
              ) : (
                <>
                  <LinkPickerList
                    options={standaloneSpaces.map((sp) => ({
                      id: sp.id,
                      label: sp.name,
                      meta: `${sp.document_count} ${sp.document_count === 1 ? "doc" : "docs"}`,
                      kind: "space",
                      searchText: `${sp.name} ${sp.description ?? ""}`,
                    }))}
                    query={spaceQuery}
                    onQueryChange={setSpaceQuery}
                    placeholder="Filter spaces…"
                    searchLabel="Filter spaces"
                    selectedIds={selectedSpaceId ? [selectedSpaceId] : []}
                    onPick={chooseSpace}
                    autoFocusSearch
                    emptyText={
                      canCreateSpace ? "No spaces yet. Add a new space below." : "No spaces are available to link yet."
                    }
                    noMatchText="No matching spaces."
                    noun="spaces"
                    newLabel="New space"
                    onNew={() => setSpaceNewOpen(true)}
                    newDisabled={spacesReady && !canCreateSpace}
                    newHint={spacesReady && !canCreateSpace ? "Not available" : undefined}
                  />
                  <div className="flex justify-end gap-2 pt-1">
                    {selectedSpaceId && (
                      <Button
                        type="button"
                        variant="ghost"
                        size="sm"
                        onClick={() => {
                          setSelectedSpaceId(null);
                          closePicker();
                        }}
                      >
                        Clear selection
                      </Button>
                    )}
                    <Button type="button" variant="ghost" size="sm" onClick={closePicker}>
                      Cancel
                    </Button>
                  </div>
                </>
              )}
            </>
          )}

          {picker === "folder" && (
            <>
              <DialogHeader>
                <DialogTitle>Choose a local folder</DialogTitle>
                <DialogDescription>
                  A local folder is a folder on your device. Its path stays private to you, and only your chats can work
                  in it.
                </DialogDescription>
              </DialogHeader>
              {folderBrowserOpen ? (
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
                      Choose existing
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
                        onConfirm={(folder) =>
                          void handleAddRoot(selectedAddMachine, folder).then((added) => {
                            if (added) setPicker(null);
                          })
                        }
                      />
                    </div>
                  ) : (
                    <p className="text-sm text-muted-foreground">
                      No connected device. Connect a device in Settings → Devices.
                    </p>
                  )}
                  <div className="flex justify-end gap-2 pt-1">
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      onClick={() => setFolderBrowserOpen(false)}
                      disabled={addingFolder || busy}
                    >
                      Back
                    </Button>
                  </div>
                </div>
              ) : (
                <>
                  <LinkPickerList
                    options={rootChoices.map((root) => ({
                      id: root.rootId,
                      label: root.label,
                      meta: root.machineName,
                      kind: "folder",
                      searchText: `${root.label} ${root.machineName} ${root.folder}`,
                    }))}
                    query={folderQuery}
                    onQueryChange={setFolderQuery}
                    placeholder="Filter folders…"
                    searchLabel="Filter local folders"
                    selectedIds={selectedRootId ? [selectedRootId] : []}
                    onPick={chooseRoot}
                    autoFocusSearch
                    emptyText="No approved local folders yet. Add a new folder below."
                    noMatchText="No matching folders."
                    noun="folders"
                    newLabel="New folder"
                    onNew={() => {
                      setAddFolderMachineId(addableMachines[0]?.machine_id ?? "");
                      setFolderBrowserOpen(true);
                    }}
                    newDisabled={busy || addingFolder || addableMachines.length === 0}
                    newHint={addableMachines.length === 0 ? "No connected device" : undefined}
                  />
                  <div className="flex justify-end gap-2 pt-1">
                    {selectedRootId && (
                      <Button
                        type="button"
                        variant="ghost"
                        size="sm"
                        onClick={() => {
                          setSelectedRootId(null);
                          closePicker();
                        }}
                      >
                        Clear selection
                      </Button>
                    )}
                    <Button type="button" variant="ghost" size="sm" onClick={closePicker}>
                      Cancel
                    </Button>
                  </div>
                </>
              )}
            </>
          )}
        </DialogContent>
      </Dialog>
    </>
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
