// Create-project dialog: creates a clean workstream with its own workspace
// documents, optional description, and optional standing instructions. Paired
// devices and allowed local folders live in Settings → Devices.

import { useEffect, useMemo, useState, type FormEvent } from "react";
import { Check, Folder, MagnifyingGlass } from "@phosphor-icons/react";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@guild/ui/components/dialog";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { Input } from "@guild/ui/components/input";
import { Textarea } from "@guild/ui/components/textarea";
import { toast } from "sonner";
import { createProject, type Project } from "../../lib/api/projects";
import type { MachineInfo } from "../../lib/api/machines";

export function CreateProjectDialog({
  open,
  onOpenChange,
  onCreated,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  machines?: MachineInfo[] | null;
  localMachineId?: string;
  hasEngine?: boolean;
  projects?: Project[] | null;
  /** Called with the created project (optional: the server pushes the project list). */
  onCreated?: (project: Project) => void;
}) {
  const [name, setName] = useState("");
  const [description, setDescription] = useState("");
  const [instructions, setInstructions] = useState("");
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    if (!open) {
      setName("");
      setDescription("");
      setInstructions("");
    }
  }, [open]);

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    const trimmed = name.trim();
    if (!trimmed || busy) return;
    setBusy(true);
    try {
      const desc = description.trim();
      const instr = instructions.trim();
      const project = await createProject({
        name: trimmed,
        ...(desc ? { description: desc } : {}),
        ...(instr ? { instructions: instr } : {}),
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
      <DialogContent className="max-w-[calc(100vw-2rem)] sm:max-w-md">
        <DialogHeader>
          <DialogTitle>New project</DialogTitle>
          <DialogDescription>
            Group chats, workspace documents, and standing instructions. Share with teammates anytime.
          </DialogDescription>
        </DialogHeader>
        <form onSubmit={(e) => void handleSubmit(e)} className="space-y-3.5">
          <div className="space-y-1.5">
            <label htmlFor="new-project-name" className="text-xs font-medium text-muted-foreground">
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
            <label htmlFor="new-project-desc" className="text-xs font-medium text-muted-foreground">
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
          <div className="space-y-1.5">
            <label htmlFor="new-project-instructions" className="text-xs font-medium text-muted-foreground">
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
            <Button type="submit" size="sm" disabled={!name.trim() || busy}>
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
            <MagnifyingGlass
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
            {currentProjectId === null && <Check className="size-3.5 shrink-0 text-foreground" aria-hidden="true" />}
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
                <Folder className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
                <div className="min-w-0 flex-1">
                  <FadeText className="text-sm text-foreground" fadeWidth={12}>
                    {p.name}
                  </FadeText>
                  {p.description && (
                    <FadeText className="text-xs text-muted-foreground" fadeWidth={12}>
                      {p.description}
                    </FadeText>
                  )}
                </div>
                {selected && <Check className="size-3.5 shrink-0 text-foreground" aria-hidden="true" />}
              </button>
            );
          })}
          {filtered.length === 0 && (
            <p className="py-4 text-center text-xs text-muted-foreground">No matching projects.</p>
          )}
        </div>
      </DialogContent>
    </Dialog>
  );
}
