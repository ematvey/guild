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
import type { SwarmPeer } from "../../lib/api/swarms";

export function RememberAnswer({ worker, answer }: { worker: SwarmPeer; answer: string }) {
  const me = useMemberProfile();
  const [open, setOpen] = useState(false);
  const [text, setText] = useState("");
  const [saving, setSaving] = useState(false);
  if (me?.role !== "admin") return null;
  const tooLong = new TextEncoder().encode(text.trim()).length > 16384;
  async function save() {
    if (!text.trim() || saving || tooLong) return;
    setSaving(true);
    try {
      if (!worker.profile_id) return;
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
        Save to agent memory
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
            className="min-h-36 w-full resize-y rounded-md border-0 bg-muted/50 p-3 text-sm outline-none"
            value={text}
            onChange={(e) => setText(e.target.value)}
            disabled={saving}
          />
          {tooLong && (
            <p role="alert" className="text-sm text-destructive">
              Shorten the note to 16 KB or less.
            </p>
          )}
          <AlertDialogFooter>
            <AlertDialogCancel disabled={saving}>Cancel</AlertDialogCancel>
            <Button disabled={saving || !text.trim() || tooLong} onClick={() => void save()}>
              Save to memory
            </Button>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </>
  );
}
