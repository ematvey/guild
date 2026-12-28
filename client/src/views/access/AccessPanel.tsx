// The access panel: one item's list of who may reach it and how. Agents and
// Apps use this one element; `kind` names the item's route and `id` the item.
// The org entry is read-only, because sharing with everyone never hands out
// management.

import { useEffect, useState } from "react";
import { Delete02Icon, Globe02Icon, UserIcon, UserMultiple02Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Avatar, UserIdentity } from "@guild/ui/components/avatar";
import { Button } from "@guild/ui/components/button";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import type { AccessEntry, AccessLevel, AccessPerson, AccessTeam } from "@guild/wire/rest";
import { getAccess, listAccessPeople, listAccessTeams, putAccess, type AccessKind } from "./access-api";
import { FadeText } from "@guild/ui/components/fade-text";
import { Spinner } from "@guild/ui/components/spinner";

const KIND_NOUN: Record<AccessKind, string> = {
  agent: "agent",
  app: "app",
  project: "project",
  channel: "channel",
};

function SubjectIcon({ entry }: { entry: AccessEntry }) {
  if (entry.subject_kind === "org") return <Icon icon={Globe02Icon} className="size-4 text-muted-foreground" />;
  if (entry.subject_kind === "team") return <Icon icon={UserMultiple02Icon} className="size-4 text-muted-foreground" />;
  return (
    <Avatar
      src={entry.subject_avatar_url}
      name={entry.subject_label}
      email={entry.subject_email}
      className="size-6 text-2xs"
    />
  );
}

/** One row of the list: who, at which level, and the way out. */
function EntryRow({
  entry,
  disabled,
  onLevel,
  onRemove,
}: {
  entry: AccessEntry;
  disabled: boolean;
  onLevel: (level: AccessLevel) => void;
  onRemove: () => void;
}) {
  const emailSubtitle =
    entry.subject_kind === "user" &&
    entry.subject_email &&
    entry.subject_email.trim() !== "" &&
    entry.subject_email.trim().toLowerCase() !== entry.subject_label.trim().toLowerCase()
      ? entry.subject_email.trim()
      : null;

  return (
    <li className="flex items-center gap-2.5 rounded-md border border-border px-3 py-2.5">
      <SubjectIcon entry={entry} />
      <div className="min-w-0 flex-1">
        <FadeText as="div" className="text-sm font-medium leading-tight">
          {entry.subject_label}
        </FadeText>
        {emailSubtitle !== null && (
          <FadeText as="div" className="mt-0.5 text-sm leading-tight text-muted-foreground">
            {emailSubtitle}
          </FadeText>
        )}
      </div>
      {entry.subject_kind === "org" ? (
        <span className="text-sm text-muted-foreground">can read</span>
      ) : (
        <Select value={entry.level} onValueChange={(value) => onLevel(value as AccessLevel)} disabled={disabled}>
          <SelectTrigger className="h-8 w-32 shrink-0">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="read">Can read</SelectItem>
            <SelectItem value="edit">Can edit</SelectItem>
          </SelectContent>
        </Select>
      )}
      <Button
        type="button"
        variant="ghost"
        size="icon"
        aria-label={`Remove ${entry.subject_label}`}
        disabled={disabled}
        onClick={onRemove}
      >
        <Icon icon={Delete02Icon} className="size-4" />
      </Button>
    </li>
  );
}

export function AccessPanel({ kind, id, disabled = false }: { kind: AccessKind; id: string; disabled?: boolean }) {
  const [entries, setEntries] = useState<AccessEntry[] | null>(null);
  const [canEdit, setCanEdit] = useState(false);
  const [people, setPeople] = useState<AccessPerson[]>([]);
  const [teams, setTeams] = useState<AccessTeam[]>([]);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    let dead = false;
    setEntries(null);
    setError(null);
    getAccess(kind, id)
      .then((list) => {
        if (dead) return;
        setEntries(list.entries);
        setCanEdit(list.can_edit);
      })
      .catch((e: unknown) => {
        if (!dead) setError(e instanceof Error ? e.message : String(e));
      });
    void listAccessPeople()
      .then((rows) => {
        if (!dead) setPeople(rows);
      })
      .catch(() => setPeople([]));
    void listAccessTeams()
      .then((rows) => {
        if (!dead) setTeams(rows);
      })
      .catch(() => setTeams([]));
    return () => {
      dead = true;
    };
  }, [kind, id]);

  const editable = canEdit && !disabled;

  /** Writes the whole list: the server replaces what it had. */
  const save = async (next: AccessEntry[]) => {
    const before = entries;
    setEntries(next);
    setBusy(true);
    setError(null);
    try {
      const list = await putAccess(kind, id, next);
      setEntries(list.entries);
    } catch (e) {
      setEntries(before);
      setError(e instanceof Error ? e.message : "Could not save the access list.");
    } finally {
      setBusy(false);
    }
  };

  const addOrg = () =>
    void save([
      ...(entries ?? []),
      {
        subject_kind: "org",
        subject_id: null,
        subject_label: "Everyone in the org",
        level: "read",
      },
    ]);
  const addTeam = (teamId: string) => {
    const team = teams.find((row) => row.id === teamId);
    if (team === undefined) return;
    void save([
      ...(entries ?? []),
      {
        subject_kind: "team",
        subject_id: team.id,
        subject_label: team.label,
        level: "read",
      },
    ]);
  };
  const addPerson = (personId: string) => {
    const person = people.find((row) => row.id === personId);
    if (person === undefined) return;
    void save([
      ...(entries ?? []),
      {
        subject_kind: "user",
        subject_id: person.id,
        subject_label: person.label,
        subject_email: person.email ?? null,
        subject_avatar_url: person.avatar_url ?? null,
        level: "read",
      },
    ]);
  };
  const setLevel = (target: AccessEntry, level: AccessLevel) =>
    void save((entries ?? []).map((entry) => (entry === target ? { ...entry, level } : entry)));
  const remove = (target: AccessEntry) => void save((entries ?? []).filter((entry) => entry !== target));

  const hasOrg = (entries ?? []).some((entry) => entry.subject_kind === "org");
  const named = new Set((entries ?? []).map((entry) => entry.subject_id));
  const teamChoices = teams.filter((team) => !named.has(team.id));
  const peopleChoices = people.filter((person) => !named.has(person.id));

  return (
    <div className="space-y-2.5">
      {entries === null ? (
        <p className="text-sm text-muted-foreground">Loading…</p>
      ) : entries.length === 0 ? (
        <p className="rounded-md border border-dashed border-border px-3 py-3 text-sm text-muted-foreground">
          Only you can open this {KIND_NOUN[kind]}.
        </p>
      ) : (
        <ul className="space-y-1.5">
          {entries.map((entry) => (
            <EntryRow
              key={`${entry.subject_kind}:${entry.subject_id ?? ""}`}
              entry={entry}
              disabled={!editable || busy}
              onLevel={(level) => setLevel(entry, level)}
              onRemove={() => remove(entry)}
            />
          ))}
        </ul>
      )}
      {editable && entries !== null && (
        <div className="flex flex-wrap items-center gap-1.5">
          {!hasOrg && (
            <Button type="button" variant="outline" size="sm" onClick={addOrg} disabled={busy}>
              <Icon icon={Globe02Icon} /> Everyone in the org
            </Button>
          )}
          {teamChoices.length > 0 && (
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button type="button" variant="outline" size="sm" disabled={busy}>
                  <Icon icon={UserMultiple02Icon} /> Add a team
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="start" className="max-h-72 overflow-y-auto">
                {teamChoices.map((team) => (
                  <DropdownMenuItem
                    key={team.id}
                    onSelect={(event) => {
                      event.preventDefault();
                      addTeam(team.id);
                    }}
                  >
                    {team.label}
                  </DropdownMenuItem>
                ))}
              </DropdownMenuContent>
            </DropdownMenu>
          )}
          {peopleChoices.length > 0 && (
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button type="button" variant="outline" size="sm" disabled={busy}>
                  <Icon icon={UserIcon} /> Add a person
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="start" className="max-h-72 max-w-80 overflow-y-auto">
                {peopleChoices.map((person) => (
                  <DropdownMenuItem
                    key={person.id}
                    onSelect={(event) => {
                      event.preventDefault();
                      addPerson(person.id);
                    }}
                  >
                    <UserIdentity name={person.label} email={person.email} avatarUrl={person.avatar_url} size="xs" />
                  </DropdownMenuItem>
                ))}
              </DropdownMenuContent>
            </DropdownMenu>
          )}
          {busy && <Spinner className="size-4 text-muted-foreground" />}
        </div>
      )}
      {error !== null && (
        <p role="alert" className="text-sm text-destructive">
          {error}
        </p>
      )}
    </div>
  );
}
