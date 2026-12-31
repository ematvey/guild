// Modal dialog to create a new multiplayer channel (name, optional topic,
// and Org-wide, Team/Group, or Private access).

import { useEffect, useState, type FormEvent } from "react";
import { Globe02Icon, LockIcon, Tick02Icon, UserMultiple02Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@guild/ui/components/dialog";
import { Input } from "@guild/ui/components/input";
import { Textarea } from "@guild/ui/components/textarea";
import type { AccessTeam } from "@guild/wire/rest";
import { toast } from "sonner";
import { listAccessTeams } from "../access/access-api";
import { createChannel, type ChannelAccessInput, type ChannelSummary } from "../../lib/api/channels";
import { upsertChannelSummary } from "./channels-store";

type CreateVisibility = "org" | "teams" | "private";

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
  const [teams, setTeams] = useState<AccessTeam[]>([]);
  const [teamsLoaded, setTeamsLoaded] = useState(false);
  const [selectedTeamIds, setSelectedTeamIds] = useState<string[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (!open) {
      setName("");
      setTopic("");
      setVisibility("org");
      setSelectedTeamIds([]);
      setBusy(false);
      setError(null);
      return;
    }
    let cancelled = false;
    void listAccessTeams()
      .then((rows) => {
        if (cancelled) return;
        setTeams(rows);
        setTeamsLoaded(true);
      })
      .catch(() => {
        if (!cancelled) setTeamsLoaded(true);
      });
    return () => {
      cancelled = true;
    };
  }, [open]);

  const toggleTeam = (teamId: string) => {
    setSelectedTeamIds((prev) => (prev.includes(teamId) ? prev.filter((id) => id !== teamId) : [...prev, teamId]));
  };

  const trimmedName = name.trim().replace(/^#+/, "");
  const canSubmit = trimmedName.length > 0 && !busy && (visibility !== "teams" || selectedTeamIds.length > 0);

  const handleSubmit = async (event: FormEvent) => {
    event.preventDefault();
    if (!canSubmit) return;
    setBusy(true);
    setError(null);
    try {
      let access: ChannelAccessInput[] = [];
      if (visibility === "org") {
        access = [{ subject_kind: "org", subject_id: null, level: "read" }];
      } else if (visibility === "teams") {
        access = selectedTeamIds.map((teamId) => ({
          subject_kind: "team" as const,
          subject_id: teamId,
          level: "edit" as const,
        }));
      }
      const channel = await createChannel({
        name: trimmedName,
        ...(topic.trim() !== "" ? { topic: topic.trim() } : {}),
        access,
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
          <DialogDescription>Channels bring people together around a topic or group.</DialogDescription>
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
            <span className="text-sm font-medium text-foreground">Access</span>
            <div className="grid grid-cols-3 gap-2" role="radiogroup" aria-label="Channel access">
              <button
                type="button"
                role="radio"
                aria-checked={visibility === "org"}
                disabled={busy}
                onClick={() => setVisibility("org")}
                className={`flex flex-col items-start gap-1 rounded-md border px-2.5 py-2 text-left transition-colors ${
                  visibility === "org"
                    ? "border-foreground/30 bg-accent/60 text-foreground"
                    : "border-border bg-background text-muted-foreground hover:bg-accent/30 hover:text-foreground"
                }`}
              >
                <Icon icon={Globe02Icon} className="size-4 shrink-0" aria-hidden="true" />
                <span className="text-sm font-medium text-foreground">Org-wide</span>
                <span className="text-xs text-muted-foreground">Everyone</span>
              </button>
              <button
                type="button"
                role="radio"
                aria-checked={visibility === "teams"}
                disabled={busy}
                onClick={() => setVisibility("teams")}
                className={`flex flex-col items-start gap-1 rounded-md border px-2.5 py-2 text-left transition-colors ${
                  visibility === "teams"
                    ? "border-foreground/30 bg-accent/60 text-foreground"
                    : "border-border bg-background text-muted-foreground hover:bg-accent/30 hover:text-foreground"
                }`}
              >
                <Icon icon={UserMultiple02Icon} className="size-4 shrink-0" aria-hidden="true" />
                <span className="text-sm font-medium text-foreground">Groups</span>
                <span className="text-xs text-muted-foreground">Assigned teams</span>
              </button>
              <button
                type="button"
                role="radio"
                aria-checked={visibility === "private"}
                disabled={busy}
                onClick={() => setVisibility("private")}
                className={`flex flex-col items-start gap-1 rounded-md border px-2.5 py-2 text-left transition-colors ${
                  visibility === "private"
                    ? "border-foreground/30 bg-accent/60 text-foreground"
                    : "border-border bg-background text-muted-foreground hover:bg-accent/30 hover:text-foreground"
                }`}
              >
                <Icon icon={LockIcon} className="size-4 shrink-0" aria-hidden="true" />
                <span className="text-sm font-medium text-foreground">Private</span>
                <span className="text-xs text-muted-foreground">Invite only</span>
              </button>
            </div>
          </div>

          {visibility === "teams" && (
            <div className="space-y-1.5">
              <span className="text-sm font-medium text-foreground">Assign to groups</span>
              {!teamsLoaded ? (
                <p className="text-sm text-muted-foreground">Loading groups…</p>
              ) : teams.length === 0 ? (
                <p className="text-sm text-muted-foreground">No synced groups available yet.</p>
              ) : (
                <div
                  data-scrollable
                  className="max-h-40 space-y-0.5 overflow-y-auto rounded-md border border-border p-1"
                >
                  {teams.map((team) => {
                    const selected = selectedTeamIds.includes(team.id);
                    return (
                      <button
                        key={team.id}
                        type="button"
                        disabled={busy}
                        onClick={() => toggleTeam(team.id)}
                        aria-pressed={selected}
                        className={`flex h-8 w-full items-center justify-between gap-2 rounded px-2 text-left text-sm transition-colors ${
                          selected
                            ? "bg-accent/70 font-medium text-foreground"
                            : "text-muted-foreground hover:bg-accent/40 hover:text-foreground"
                        }`}
                      >
                        <FadeText className="min-w-0 flex-1">{team.label}</FadeText>
                        {selected && (
                          <Icon icon={Tick02Icon} className="size-4 shrink-0 text-foreground" aria-hidden="true" />
                        )}
                      </button>
                    );
                  })}
                </div>
              )}
            </div>
          )}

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
