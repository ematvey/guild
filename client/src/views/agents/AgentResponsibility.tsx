import { useEffect, useState } from "react";
import { Button } from "@guild/ui/components/button";
import { Select, SelectTrigger, SelectValue, SelectContent, SelectItem } from "@guild/ui/components/select";
import { FadeText } from "@guild/ui/components/fade-text";
import type { AccessPerson } from "@guild/wire/rest";
import { toast } from "sonner";
import { listSpaceAccessPeople } from "../../lib/api/spaces";
import { navigateInternalPath } from "../channels/ChannelMentions";
import { responsibilityHistory, type ResponsibilityChange, type ProfileRow } from "../org/runtime/runtime-api";
import { pauseMemberRoutine, resumeMemberRoutine } from "./agents-api";
import { useMemberRoutines } from "./agents-store";
import { scheduleLabel, isAutoPaused } from "./AgentRoutines";

export function AgentResponsibility({
  profile,
  isAdmin,
  sponsor,
  onSponsor,
  defaultProfileId,
}: {
  profile: ProfileRow | null;
  isAdmin: boolean;
  sponsor: string;
  onSponsor: (id: string) => void;
  defaultProfileId?: string;
}) {
  const [people, setPeople] = useState<AccessPerson[]>([]);
  const [busy, setBusy] = useState<string | null>(null);
  const routines = useMemberRoutines();
  useEffect(() => {
    if (!isAdmin) return;
    let active = true;
    void listSpaceAccessPeople().then(
      (rows) => {
        if (active) setPeople(rows);
      },
      () => {
        if (active) toast.error("Could not load sponsors.");
      },
    );
    return () => {
      active = false;
    };
  }, [isAdmin]);
  const schedules = routines?.filter((row) => profile && (row.profile_id || defaultProfileId) === profile.id);
  const currentName = people.find((p) => p.id === sponsor)?.label || profile?.sponsor_name || "Sponsor unavailable";
  async function toggle(id: string, enabled: boolean) {
    setBusy(id);
    try {
      await (enabled ? pauseMemberRoutine(id) : resumeMemberRoutine(id));
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not update schedule.");
    } finally {
      setBusy(null);
    }
  }
  return (
    <section aria-label="Responsibilities" className="min-w-0 space-y-3 border-b border-border/40 pb-4 text-sm">
      <div>
        <div className="flex min-w-0 items-center justify-between gap-4">
          <span className="font-medium">Sponsor</span>
          {isAdmin ? (
            <Select value={sponsor || "none"} onValueChange={(id) => onSponsor(id === "none" ? "" : id)}>
              <SelectTrigger
                aria-label="Sponsor"
                className="h-8 w-auto min-w-0 border-0 px-1.5 shadow-none hover:bg-accent/50"
              >
                <SelectValue>{sponsor ? currentName : "Unassigned"}</SelectValue>
              </SelectTrigger>
              <SelectContent className="max-h-72 max-w-[min(22rem,90vw)]">
                <SelectItem value="none">Unassigned</SelectItem>
                {sponsor && !people.some((person) => person.id === sponsor) && (
                  <SelectItem disabled value={sponsor}>
                    {currentName}
                  </SelectItem>
                )}
                {people.map((person) => (
                  <SelectItem key={person.id} value={person.id} textValue={person.label}>
                    <span className="[overflow-wrap:anywhere]">{person.label}</span>
                    {person.email && person.email !== person.label && (
                      <span className="block text-muted-foreground [overflow-wrap:anywhere]">{person.email}</span>
                    )}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          ) : (
            <FadeText>{sponsor ? currentName : "Unassigned"}</FadeText>
          )}
        </div>
        <p className="text-muted-foreground">
          The sponsor oversees this agent. Assigning a sponsor doesn’t change who can run it or which tools it can use.
        </p>
      </div>
      {isAdmin && profile && (
        <div className="flex items-baseline justify-between gap-3">
          <span className="shrink-0 font-medium">Team access</span>
          <span className="min-w-0 break-words text-right text-muted-foreground">
            {profile.allowed_teams?.length ? profile.allowed_teams.join(", ") : "All teams"}
          </span>
        </div>
      )}
      {profile && (
        <div className="space-y-2 border-t border-border/40 pt-3">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <span className="font-medium">Your schedules</span>
            <button
              type="button"
              className="text-muted-foreground hover:text-foreground"
              onClick={() => navigateInternalPath(`/routines/${encodeURIComponent(profile.id)}`)}
            >
              Manage schedules
            </button>
          </div>
          {!schedules ? (
            <p className="text-muted-foreground">Loading schedules…</p>
          ) : schedules.length === 0 ? (
            <p className="text-muted-foreground">No scheduled runs for this agent.</p>
          ) : (
            schedules.map((row) => (
              <div key={row.id} className="flex items-center gap-3">
                <button
                  type="button"
                  onClick={() =>
                    navigateInternalPath(`/routines/${encodeURIComponent(profile.id)}/${encodeURIComponent(row.id)}`)
                  }
                  className="min-w-0 flex-1 rounded-md py-1 text-left hover:bg-accent/50"
                >
                  <FadeText className="font-medium">{row.name}</FadeText>
                  <span className="block break-words text-muted-foreground">
                    {scheduleLabel(row)}
                    {!row.enabled ? (isAutoPaused(row) ? " · Paused after failures" : " · Paused") : ""}
                    {row.next_run_at && row.enabled ? ` · Next ${new Date(row.next_run_at).toLocaleString()}` : ""}
                  </span>
                </button>
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  disabled={busy !== null}
                  title={row.enabled ? "Pause future runs. Active runs continue." : "Resume scheduled runs"}
                  onClick={() => void toggle(row.id, row.enabled)}
                >
                  {row.enabled ? "Pause" : "Resume"}
                </Button>
              </div>
            ))
          )}
        </div>
      )}
      {profile && <ChangeHistory key={profile.id} profileId={profile.id} isAdmin={isAdmin} />}
    </section>
  );
}

function ChangeHistory({ profileId, isAdmin }: { profileId: string; isAdmin: boolean }) {
  const [rows, setRows] = useState<ResponsibilityChange[] | null>(null);
  const [loading, setLoading] = useState(false);
  const [more, setMore] = useState(false);
  async function load(before?: number) {
    setLoading(true);
    try {
      const result = await responsibilityHistory(profileId, before);
      setRows((previous) => (before ? [...(previous ?? []), ...result] : result));
      setMore(result.length === 25);
    } catch {
      toast.error("Could not open change history.");
    } finally {
      setLoading(false);
    }
  }
  return (
    <div className="space-y-2">
      <button
        type="button"
        disabled={loading}
        aria-expanded={rows !== null}
        onClick={() => (rows ? setRows(null) : void load())}
        className="text-muted-foreground hover:text-foreground"
      >
        {loading ? "Loading changes…" : rows ? "Hide change history" : "Change history"}
      </button>
      {rows && (
        <div className="space-y-2 border-l border-border/50 pl-3">
          <p className="text-muted-foreground">{isAdmin ? "Agent settings and your schedules" : "Your schedules"}</p>
          {!rows.length && <p>No recorded changes.</p>}
          {rows.map((row) => (
            <div key={row.revision} className="break-words">
              <time className="block text-xs text-muted-foreground" dateTime={row.changed_at}>
                {new Date(row.changed_at).toLocaleString()}
              </time>
              {row.summary}
            </div>
          ))}
          {more && (
            <button type="button" disabled={loading} onClick={() => void load(rows.at(-1)?.revision)}>
              Older changes
            </button>
          )}
        </div>
      )}
    </div>
  );
}
