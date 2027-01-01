import { useState } from "react";
import { toast } from "sonner";
import { Button } from "@guild/ui/components/button";
import {
  AlertDialog,
  AlertDialogContent,
  AlertDialogTitle,
  AlertDialogHeader,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogCancel,
} from "@guild/ui/components/alert-dialog";
import { previousMemoryRevision, type AgentMemoryFile, type MemoryRevision } from "../org/runtime/runtime-api";

export function MemoryReview({ file, onRestore }: { file: AgentMemoryFile; onRestore: (content: string) => void }) {
  const [previous, setPrevious] = useState<MemoryRevision | null>(null);
  const [busy, setBusy] = useState(false);
  const [oldest, setOldest] = useState(false);
  async function load(before?: number) {
    setBusy(true);
    try {
      const result = await previousMemoryRevision(file.profile_id, file.id, before);
      if (result.previous) {
        setPrevious(result.previous);
        setOldest(false);
      } else if (before) setOldest(true);
      else toast.info("This note has no earlier versions.");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not load memory history.");
    } finally {
      setBusy(false);
    }
  }
  return (
    <>
      <Button
        type="button"
        variant="ghost"
        size="sm"
        disabled={busy}
        onClick={() => void load()}
        className="h-6 px-2 text-sm"
      >
        History
      </Button>
      <AlertDialog
        open={!!previous}
        onOpenChange={(open) => {
          if (!open) setPrevious(null);
        }}
      >
        <AlertDialogContent className="max-h-[90dvh] max-w-2xl overflow-y-auto">
          <AlertDialogHeader>
            <AlertDialogTitle className="break-words">Review {file.path}</AlertDialogTitle>
            <AlertDialogDescription>
              Restore a version to your draft. Other people will see it only after you save.
            </AlertDialogDescription>
          </AlertDialogHeader>
          {previous && (
            <div className="grid max-h-80 grid-cols-1 gap-4 overflow-auto sm:grid-cols-2">
              {[
                { label: "Previous", version: previous },
                { label: "Current", version: file },
              ].map(({ label, version }) => (
                <section className="min-w-0" key={label}>
                  <h3 className="text-sm font-medium">{label}</h3>
                  <p className="mb-2 break-words text-sm text-muted-foreground">
                    {version.updated_by} · {new Date(version.updated_at).toLocaleString()}
                  </p>
                  <pre className="whitespace-pre-wrap [overflow-wrap:anywhere] text-sm">{version.content}</pre>
                </section>
              ))}
            </div>
          )}
          <AlertDialogFooter>
            <Button
              variant="ghost"
              type="button"
              disabled={oldest || busy}
              onClick={() => void load(previous?.revision)}
            >
              {oldest ? "Oldest version" : "Earlier version"}
            </Button>
            <AlertDialogCancel disabled={busy}>Cancel</AlertDialogCancel>
            <Button
              type="button"
              disabled={busy || !previous || previous.content === file.content}
              onClick={() => {
                if (previous) onRestore(previous.content);
                setPrevious(null);
              }}
            >
              Restore to draft
            </Button>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </>
  );
}
