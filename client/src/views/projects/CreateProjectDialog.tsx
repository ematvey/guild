// Create-project dialog: creates a clean workstream with its own workspace
// documents, optional description, and optional standing instructions. Paired
// devices and allowed local folders live in Settings → Devices.

import { useEffect, useState, type FormEvent } from "react";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@guild/ui/components/dialog";
import { Button } from "@guild/ui/components/button";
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
