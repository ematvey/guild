// Modal dialog to create a new multiplayer channel (name, optional topic,
// and Org-wide vs Private visibility).

import { useEffect, useState, type FormEvent } from "react";
import { Globe02Icon, LockIcon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@guild/ui/components/dialog";
import { Input } from "@guild/ui/components/input";
import { Textarea } from "@guild/ui/components/textarea";
import { toast } from "sonner";
import { createChannel, type ChannelSummary } from "../../lib/api/channels";
import { upsertChannelSummary } from "./channels-store";

type CreateVisibility = "org" | "private";

export function CreateChannelDialog({
  open,
  onOpenChange,
  onCreated,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onCreated?: (channel: ChannelSummary) => void;
}) {
  const [name, setName] = useState("");
  const [topic, setTopic] = useState("");
  const [visibility, setVisibility] = useState<CreateVisibility>("org");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (!open) {
      setName("");
      setTopic("");
      setVisibility("org");
      setBusy(false);
      setError(null);
    }
  }, [open]);

  const trimmedName = name.trim().replace(/^#+/, "");
  const canSubmit = trimmedName.length > 0 && !busy;

  const handleSubmit = async (event: FormEvent) => {
    event.preventDefault();
    if (!canSubmit) return;
    setBusy(true);
    setError(null);
    try {
      const channel = await createChannel({
        name: trimmedName,
        ...(topic.trim() !== "" ? { topic: topic.trim() } : {}),
        access:
          visibility === "org"
            ? [{ subject_kind: "org", subject_id: null, level: "read" }]
            : [],
      });
      upsertChannelSummary(channel);
      onOpenChange(false);
      onCreated?.(channel);
    } catch (err) {
      const msg = err instanceof Error ? err.message : "Could not create channel.";
      setError(msg);
      toast.error(msg);
    } finally {
      setBusy(false);
    }
  };

  return (
    <Dialog open={open} onOpenChange={(next) => !busy && onOpenChange(next)}>
      <DialogContent className="max-w-md">
        <DialogHeader>
          <DialogTitle>Create a channel</DialogTitle>
          <DialogDescription>
            Channels bring people together around a topic or team.
          </DialogDescription>
        </DialogHeader>
        <form onSubmit={(e) => void handleSubmit(e)} className="space-y-4">
          <div className="space-y-1.5">
            <label htmlFor="create-channel-name" className="text-sm font-medium text-foreground">
              Name
            </label>
            <div className="flex items-center rounded-md border border-border bg-background px-2.5">
              <span className="select-none text-sm text-muted-foreground">#</span>
              <Input
                id="create-channel-name"
                autoFocus
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder="engineering"
                disabled={busy}
                className="border-0 bg-transparent px-1.5 shadow-none outline-none focus-visible:ring-0"
              />
            </div>
          </div>

          <div className="space-y-1.5">
            <label htmlFor="create-channel-topic" className="text-sm font-medium text-foreground">
              Topic <span className="font-normal text-muted-foreground">(optional)</span>
            </label>
            <Textarea
              id="create-channel-topic"
              value={topic}
              onChange={(e) => setTopic(e.target.value)}
              placeholder="What is this channel about?"
              rows={2}
              disabled={busy}
              className="resize-none outline-none focus-visible:ring-0"
            />
          </div>

          <div className="space-y-1.5">
            <span className="text-sm font-medium text-foreground">Visibility</span>
            <div className="grid grid-cols-2 gap-2" role="radiogroup" aria-label="Channel visibility">
              <button
                type="button"
                role="radio"
                aria-checked={visibility === "org"}
                disabled={busy}
                onClick={() => setVisibility("org")}
                className={`flex items-start gap-2.5 rounded-md border px-3 py-2.5 text-left transition-colors ${
                  visibility === "org"
                    ? "border-foreground/30 bg-accent/60 text-foreground"
                    : "border-border bg-background text-muted-foreground hover:bg-accent/30 hover:text-foreground"
                }`}
              >
                <Icon icon={Globe02Icon} className="mt-0.5 size-4 shrink-0" aria-hidden="true" />
                <span className="min-w-0">
                  <span className="block text-sm font-medium text-foreground">Org-wide</span>
                  <span className="block text-xs text-muted-foreground">Everyone in the org</span>
                </span>
              </button>
              <button
                type="button"
                role="radio"
                aria-checked={visibility === "private"}
                disabled={busy}
                onClick={() => setVisibility("private")}
                className={`flex items-start gap-2.5 rounded-md border px-3 py-2.5 text-left transition-colors ${
                  visibility === "private"
                    ? "border-foreground/30 bg-accent/60 text-foreground"
                    : "border-border bg-background text-muted-foreground hover:bg-accent/30 hover:text-foreground"
                }`}
              >
                <Icon icon={LockIcon} className="mt-0.5 size-4 shrink-0" aria-hidden="true" />
                <span className="min-w-0">
                  <span className="block text-sm font-medium text-foreground">Private</span>
                  <span className="block text-xs text-muted-foreground">Invited members only</span>
                </span>
              </button>
            </div>
          </div>

          {error !== null && (
            <p role="alert" className="text-sm text-destructive">
              {error}
            </p>
          )}

          <div className="flex justify-end gap-2 pt-1">
            <Button type="button" variant="ghost" size="sm" disabled={busy} onClick={() => onOpenChange(false)}>
              Cancel
            </Button>
            <Button type="submit" size="sm" disabled={!canSubmit}>
              {busy ? "Creating…" : "Create channel"}
            </Button>
          </div>
        </form>
      </DialogContent>
    </Dialog>
  );
}
