// Share dialog for a Library backed by `/api/v1/access/library/{id}`:
// org-wide read toggle, searchable team & member picker, read/edit roles,
// and explicit Save.

import { useEffect, useMemo, useState } from "react";
import { Globe, Loader2, Search, Trash2, UserPlus, Users } from "lucide-react";
import { Avatar } from "@guild/ui/components/avatar";
import { Button } from "@guild/ui/components/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@guild/ui/components/dialog";
import { Input } from "@guild/ui/components/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import type { AccessEntry, AccessLevel, AccessPerson, AccessTeam } from "@guild/wire/rest";
import {
  getLibraryAccess,
  listLibraryAccessPeople,
  listLibraryAccessTeams,
  putLibraryAccess,
} from "../../lib/api/libraries";

export interface LibraryShareDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  libraryId: string;
  libraryName: string;
  onSaved?: () => void;
}

function entryKey(e: AccessEntry): string {
  return `${e.subject_kind}:${e.subject_id ?? ""}`;
}

export function LibraryShareDialog({ open, onOpenChange, libraryId, libraryName, onSaved }: LibraryShareDialogProps) {
  const [entries, setEntries] = useState<AccessEntry[]>([]);
  const [initialSig, setInitialSig] = useState("");
  const [canEdit, setCanEdit] = useState(false);
  const [people, setPeople] = useState<AccessPerson[]>([]);
  const [teams, setTeams] = useState<AccessTeam[]>([]);
  const [pickerQuery, setPickerQuery] = useState("");
  const [loading, setLoading] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const serializeEntries = (rows: AccessEntry[]) =>
    JSON.stringify(
      rows
        .map((r) => ({ k: r.subject_kind, id: r.subject_id ?? "", l: r.level }))
        .sort((a, b) => `${a.k}:${a.id}`.localeCompare(`${b.k}:${b.id}`)),
    );

  useEffect(() => {
    if (!open || !libraryId) return;
    let dead = false;
    setLoading(true);
    setError(null);
    setPickerQuery("");

    Promise.all([
      getLibraryAccess(libraryId),
      listLibraryAccessPeople().catch(() => [] as AccessPerson[]),
      listLibraryAccessTeams().catch(() => [] as AccessTeam[]),
    ])
      .then(([access, peopleRows, teamRows]) => {
        if (dead) return;
        const rows = access.entries ?? [];
        setEntries(rows);
        setInitialSig(serializeEntries(rows));
        setCanEdit(access.can_edit);
        setPeople(peopleRows);
        setTeams(teamRows);
      })
      .catch((err: unknown) => {
        if (!dead) setError(err instanceof Error ? err.message : "Could not load access settings.");
      })
      .finally(() => {
        if (!dead) setLoading(false);
      });

    return () => {
      dead = true;
    };
  }, [open, libraryId]);

  const hasOrgRead = entries.some((e) => e.subject_kind === "org");
  const namedEntries = useMemo(() => entries.filter((e) => e.subject_kind !== "org"), [entries]);
  const existingKeys = useMemo(() => new Set(entries.map(entryKey)), [entries]);

  const filteredCandidates = useMemo(() => {
    const q = pickerQuery.trim().toLowerCase();
    const teamMatches = teams
      .filter((t) => !existingKeys.has(`team:${t.id}`))
      .filter((t) => q === "" || t.label.toLowerCase().includes(q))
      .map((t) => ({
        kind: "team" as const,
        id: t.id,
        label: t.label,
        email: null as string | null,
        avatarUrl: null as string | null,
      }));
    const personMatches = people
      .filter((p) => !existingKeys.has(`user:${p.id}`))
      .filter((p) => q === "" || p.label.toLowerCase().includes(q) || (p.email ?? "").toLowerCase().includes(q))
      .map((p) => ({
        kind: "user" as const,
        id: p.id,
        label: p.label,
        email: p.email ?? null,
        avatarUrl: p.avatar_url ?? null,
      }));
    return [...teamMatches, ...personMatches].slice(0, 12);
  }, [teams, people, existingKeys, pickerQuery]);

  const isDirty = serializeEntries(entries) !== initialSig;

  const toggleOrgAccess = () => {
    if (!canEdit || saving) return;
    if (hasOrgRead) {
      setEntries((prev) => prev.filter((e) => e.subject_kind !== "org"));
    } else {
      setEntries((prev) => [
        {
          subject_kind: "org",
          subject_id: null,
          subject_label: "Everyone in the organization",
          level: "read",
        },
        ...prev,
      ]);
    }
  };

  const addCandidate = (cand: {
    kind: "team" | "user";
    id: string;
    label: string;
    email: string | null;
    avatarUrl: string | null;
  }) => {
    setEntries((prev) => [
      ...prev,
      {
        subject_kind: cand.kind,
        subject_id: cand.id,
        subject_label: cand.label,
        subject_email: cand.email,
        subject_avatar_url: cand.avatarUrl,
        level: "read",
      },
    ]);
    setPickerQuery("");
  };

  const updateLevel = (target: AccessEntry, level: AccessLevel) => {
    const key = entryKey(target);
    setEntries((prev) => prev.map((e) => (entryKey(e) === key ? { ...e, level } : e)));
  };

  const removeEntry = (target: AccessEntry) => {
    const key = entryKey(target);
    setEntries((prev) => prev.filter((e) => entryKey(e) !== key));
  };

  const handleSave = async () => {
    setSaving(true);
    setError(null);
    try {
      const updated = await putLibraryAccess(libraryId, entries);
      setEntries(updated.entries ?? []);
      setInitialSig(serializeEntries(updated.entries ?? []));
      onSaved?.();
      onOpenChange(false);
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : "Could not save access changes.");
    } finally {
      setSaving(false);
    }
  };

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="w-[calc(100vw-2rem)] max-w-lg">
        <DialogHeader>
          <DialogTitle>Share “{libraryName}”</DialogTitle>
          <DialogDescription>Choose who can browse, search, or edit documents in this library.</DialogDescription>
        </DialogHeader>

        {loading ? (
          <div className="flex items-center justify-center gap-2 py-8 text-sm text-muted-foreground">
            <Loader2 className="size-4 animate-spin" />
            Loading access…
          </div>
        ) : (
          <div className="space-y-4">
            {/* Organization-wide read toggle */}
            <div className="flex items-start justify-between gap-3 rounded-lg border border-border bg-muted/25 px-3.5 py-3 sm:items-center">
              <div className="flex min-w-0 items-center gap-2.5">
                <div className="flex size-8 shrink-0 items-center justify-center rounded-md bg-background border border-border">
                  <Globe className="size-4 text-muted-foreground" />
                </div>
                <div className="min-w-0">
                  <div className="text-sm font-medium text-foreground">Organization-wide read access</div>
                  <p className="text-xs text-muted-foreground">
                    Everyone in your organization can view and search this library.
                  </p>
                </div>
              </div>
              <button
                type="button"
                role="switch"
                aria-checked={hasOrgRead}
                aria-label="Organization-wide read access"
                disabled={!canEdit || saving}
                onClick={toggleOrgAccess}
                className={`relative inline-flex h-5 w-9 shrink-0 cursor-pointer items-center rounded-full border border-transparent transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:cursor-not-allowed disabled:opacity-50 ${
                  hasOrgRead ? "bg-primary" : "bg-input"
                }`}
              >
                <span
                  aria-hidden="true"
                  className={`pointer-events-none block size-4 rounded-full shadow-xs transition-transform ${
                    hasOrgRead ? "translate-x-4 bg-primary-foreground" : "translate-x-0.5 bg-background"
                  }`}
                />
              </button>
            </div>

            {/* Search & Add Teams or Members */}
            {canEdit && (
              <div className="space-y-2">
                <div className="relative">
                  <Search className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground" />
                  <Input
                    type="search"
                    value={pickerQuery}
                    disabled={saving}
                    onChange={(e) => setPickerQuery(e.target.value)}
                    placeholder="Add people or teams…"
                    aria-label="Search people or teams"
                    className="h-9 pl-8 text-sm"
                  />
                </div>
                {pickerQuery.trim() !== "" && (
                  <div
                    data-scrollable
                    className="max-h-44 overflow-y-auto rounded-lg border border-border bg-background p-1 shadow-xs"
                  >
                    {filteredCandidates.length === 0 ? (
                      <p className="px-2.5 py-2 text-xs text-muted-foreground">No matching people or teams.</p>
                    ) : (
                      filteredCandidates.map((cand) => (
                        <button
                          key={`${cand.kind}:${cand.id}`}
                          type="button"
                          onClick={() => addCandidate(cand)}
                          className="flex w-full items-center gap-2.5 rounded-md px-2.5 py-1.5 text-left text-sm transition-colors hover:bg-accent"
                        >
                          {cand.kind === "team" ? (
                            <span className="flex size-6 shrink-0 items-center justify-center rounded-full bg-muted">
                              <Users className="size-3.5 text-muted-foreground" />
                            </span>
                          ) : (
                            <Avatar
                              src={cand.avatarUrl}
                              name={cand.label}
                              email={cand.email}
                              className="size-6 text-2xs"
                            />
                          )}
                          <span className="min-w-0 flex-1">
                            <span className="block truncate text-sm font-medium text-foreground">{cand.label}</span>
                            {cand.email && cand.email.toLowerCase() !== cand.label.toLowerCase() && (
                              <span className="block truncate text-xs text-muted-foreground">{cand.email}</span>
                            )}
                          </span>
                          <span className="inline-flex items-center gap-1 text-2xs text-muted-foreground">
                            <UserPlus className="size-3" />
                            {cand.kind === "team" ? "Team" : "Member"}
                          </span>
                        </button>
                      ))
                    )}
                  </div>
                )}
              </div>
            )}

            {/* Explicit Grants List */}
            <div className="space-y-1.5">
              <div className="text-xs font-medium text-muted-foreground">People & teams with access</div>
              {namedEntries.length === 0 ? (
                <p className="rounded-lg border border-dashed border-border px-3.5 py-4 text-center text-xs text-muted-foreground">
                  {hasOrgRead
                    ? "No additional teams or editors added. Everyone in the org has read access."
                    : "Only the owner and admins can access this library."}
                </p>
              ) : (
                <ul data-scrollable className="max-h-56 space-y-1.5 overflow-y-auto">
                  {namedEntries.map((entry) => {
                    const emailSubtitle =
                      entry.subject_kind === "user" &&
                      entry.subject_email &&
                      entry.subject_email.trim().toLowerCase() !== entry.subject_label.trim().toLowerCase()
                        ? entry.subject_email.trim()
                        : null;
                    return (
                      <li
                        key={entryKey(entry)}
                        className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-border px-3 py-2 sm:flex-nowrap"
                      >
                        <div className="flex min-w-0 flex-1 items-center gap-2.5">
                          {entry.subject_kind === "team" ? (
                            <span className="flex size-6 shrink-0 items-center justify-center rounded-full bg-muted">
                              <Users className="size-3.5 text-muted-foreground" />
                            </span>
                          ) : (
                            <Avatar
                              src={entry.subject_avatar_url}
                              name={entry.subject_label}
                              email={entry.subject_email}
                              className="size-6 text-2xs"
                            />
                          )}
                          <div className="min-w-0 flex-1">
                            <div className="truncate text-sm font-medium text-foreground">{entry.subject_label}</div>
                            {emailSubtitle && (
                              <div className="truncate text-xs text-muted-foreground">{emailSubtitle}</div>
                            )}
                          </div>
                        </div>
                        <div className="flex shrink-0 items-center gap-1.5 pl-8 sm:pl-0">
                          <Select
                            value={entry.level}
                            disabled={!canEdit || saving}
                            onValueChange={(value) => updateLevel(entry, value as AccessLevel)}
                          >
                            <SelectTrigger className="h-8 w-28 shrink-0 text-xs">
                              <SelectValue />
                            </SelectTrigger>
                            <SelectContent>
                              <SelectItem value="read" className="text-sm">
                                Can read
                              </SelectItem>
                              <SelectItem value="edit" className="text-sm">
                                Can edit
                              </SelectItem>
                            </SelectContent>
                          </Select>
                          {canEdit && (
                            <Button
                              type="button"
                              variant="ghost"
                              size="icon"
                              className="size-8 shrink-0 text-muted-foreground hover:text-destructive pointer-coarse:size-10"
                              aria-label={`Remove ${entry.subject_label}`}
                              disabled={saving}
                              onClick={() => removeEntry(entry)}
                            >
                              <Trash2 className="size-3.5" />
                            </Button>
                          )}
                        </div>
                      </li>
                    );
                  })}
                </ul>
              )}
            </div>

            {error && (
              <p role="alert" className="text-xs text-destructive">
                {error}
              </p>
            )}
          </div>
        )}

        <DialogFooter>
          <Button type="button" variant="outline" size="sm" disabled={saving} onClick={() => onOpenChange(false)}>
            Cancel
          </Button>
          {canEdit && (
            <Button type="button" size="sm" disabled={loading || saving || !isDirty} onClick={handleSave}>
              {saving && <Loader2 className="size-3.5 animate-spin" />}
              Save
            </Button>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
