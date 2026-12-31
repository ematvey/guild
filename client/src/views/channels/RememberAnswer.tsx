import { useState } from "react";
import { toast } from "sonner";
import { Button } from "@guild/ui/components/button";
import {
  AlertDialog,
  AlertDialogContent,
  AlertDialogTitle,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogCancel,
} from "@guild/ui/components/alert-dialog";
import { useMemberProfile } from "../../lib/profile-store";
import { upsertProfileMemoryFile } from "../org/runtime/runtime-api";
import type { TaskSwarmMember } from "../../lib/api/channel-tasks";

export function RememberAnswer({ worker, answer }: { worker: TaskSwarmMember; answer: string }) {
  const me = useMemberProfile();
  const [open, setOpen] = useState(false);
  const [text, setText] = useState("");
  const [saving, setSaving] = useState(false);
  if (me?.role !== "admin") return null;
  async function save() {
    if (!text.trim() || saving) return;
    setSaving(true);
    try {
      await upsertProfileMemoryFile(worker.profile_id, {
        path: `guidance-${crypto.randomUUID()}.md`,
        title: text.trim().split("\n")[0]!.slice(0, 100),
        content: text.trim(),
      });
      toast.success("Saved to agent memory");
      setOpen(false);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : "Unable to save memory");
    } finally {
      setSaving(false);
    }
  }
  return (
    <>
      <span className="text-muted-foreground/75"> · </span>
      <button
        type="button"
        className="text-xs text-muted-foreground hover:text-foreground"
        onClick={() => {
          setText(answer);
          setOpen(true);
        }}
      >
        Remember for future Tasks
      </button>
      <AlertDialog
        open={open}
        onOpenChange={(v) => {
          if (!saving) setOpen(v);
        }}
      >
        <AlertDialogContent>
          <AlertDialogTitle>Save guidance for {worker.profile_label || worker.profile_slug}</AlertDialogTitle>
          <AlertDialogDescription>
            Everyone with access to this agent can read the note. Remove private details before saving. Only the text
            below is shared.
          </AlertDialogDescription>
          <textarea
            aria-label="Shared guidance"
            className="min-h-36 resize-y bg-muted p-3 text-sm"
            value={text}
            onChange={(e) => setText(e.target.value)}
            disabled={saving}
          />
          <AlertDialogFooter>
            <AlertDialogCancel disabled={saving}>Cancel</AlertDialogCancel>
            <Button
              disabled={saving || !text.trim() || new TextEncoder().encode(text.trim()).length > 16384}
              onClick={() => void save()}
            >
              Save to memory
            </Button>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </>
  );
}
