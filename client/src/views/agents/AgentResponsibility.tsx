import { useEffect, useState } from "react";
import { Button } from "@guild/ui/components/button";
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
    <section aria-label="Responsibilities" className="space-y-3 text-xs">
      <div className="flex flex-wrap items-center gap-3">
        <span className="font-medium text-muted-foreground">Sponsor</span>
        {isAdmin ? (
          <select
            aria-label="Sponsor"
            value={sponsor}
            onChange={(e) => onSponsor(e.target.value)}
            className="min-w-0 max-w-full bg-background text-foreground"
          >
            <option value="">Unassigned</option>
            {sponsor && !people.some((p) => p.id === sponsor) && <option value={sponsor}>{currentName}</option>}
            {people.map((p) => (
              <option key={p.id} value={p.id}>
                {p.label}
              </option>
            ))}
          </select>
        ) : (
          <span>{sponsor ? currentName : "Unassigned"}</span>
        )}
      </div>
      <p className="text-muted-foreground">
        The sponsor oversees this agent. Each run uses the permissions of its executing identity.
      </p>
      {isAdmin && profile && (
        <p className="text-muted-foreground">
          Team access · {profile.allowed_teams?.length ? profile.allowed_teams.join(", ") : "All teams"} ·{" "}
          {profile.available_in_work ? "Available in Work" : "Hidden from Work"}
        </p>
      )}
      {profile && (
        <div className="space-y-2">
          <div className="flex items-center justify-between gap-3">
            <span className="font-medium text-muted-foreground">Your schedules</span>
            <button
              type="button"
              className="text-muted-foreground hover:text-foreground"
              onClick={() => navigateInternalPath(`/routines/${encodeURIComponent(profile.id)}`)}
            >
              Manage routines
            </button>
          </div>
          {!schedules ? (
            <p className="text-muted-foreground">Loading schedules…</p>
          ) : schedules.length === 0 ? (
            <p className="text-muted-foreground">No scheduled runs for this agent.</p>
          ) : (
            <>
              {schedules.map((row) => (
                <div key={row.id} className="flex items-center gap-3">
                  <button
                    type="button"
                    onClick={() =>
                      navigateInternalPath(`/routines/${encodeURIComponent(profile.id)}/${encodeURIComponent(row.id)}`)
                    }
                    className="min-w-0 flex-1 text-left"
                  >
                    <FadeText className="font-medium">{row.name}</FadeText>
                    <span className="text-muted-foreground">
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
                    onClick={() => void toggle(row.id, row.enabled)}
                  >
                    {row.enabled ? "Pause" : "Resume"}
                  </Button>
                </div>
              ))}
              <p className="text-muted-foreground">Pausing a schedule leaves active runs in progress.</p>
            </>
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
        <div className="max-h-64 space-y-2 overflow-y-auto">
          <p className="text-muted-foreground">
            {isAdmin ? "Agent settings and your schedules" : "Your schedules"} · Snapshot when opened
          </p>
          {!rows.length && <p>No recorded changes.</p>}
          {rows.map((row) => (
            <div key={row.revision} className="break-words">
              <time className="text-muted-foreground" dateTime={row.changed_at}>
                {new Date(row.changed_at).toLocaleString()}
              </time>{" "}
              · {row.summary}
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
