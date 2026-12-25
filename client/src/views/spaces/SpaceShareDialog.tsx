// Unified Sharing & Space Settings dialog backed by `/api/v1/access/space/{id}`
// and `PATCH /api/v1/spaces/{id}`: Access section (org-wide read toggle,
// searchable people & teams picker, read/edit roles, read-only view for non-managers)
// and Space behavior toggles (`auto_search`, `agent_writable`).

import { useEffect, useMemo, useState } from "react";
import {
  Delete02Icon,
  Globe02Icon,
  InformationCircleIcon,
  Loading02Icon,
  Robot01Icon,
  Search01Icon,
  SparklesIcon,
  UserAdd01Icon,
  UserMultiple02Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Avatar } from "@guild/ui/components/avatar";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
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
  getSpaceAccess,
  listSpaceAccessPeople,
  listSpaceAccessTeams,
  putSpaceAccess,
  updateSpace,
} from "../../lib/api/spaces";
import { AccessSummaryPill } from "./access-pill";

export interface SpaceShareDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  spaceId: string;
  spaceName: string;
  canManage?: boolean;
  autoSearch?: boolean;
  agentWritable?: boolean;
  accessSummary?: string;
  onSaved?: () => void;
}

function entryKey(e: AccessEntry): string {
  return `${e.subject_kind}:${e.subject_id ?? ""}`;
}

function summarizeEntries(entries: AccessEntry[]): string {
  if (entries.some((e) => e.subject_kind === "org")) {
    return "Everyone in org";
  }
  const teamCount = entries.filter((e) => e.subject_kind === "team").length;
  const userCount = entries.filter((e) => e.subject_kind === "user").length;
  if (teamCount === 0 && userCount === 0) return "Private";
  const parts: string[] = [];
  if (teamCount > 0) parts.push(`${teamCount} ${teamCount === 1 ? "team" : "teams"}`);
  if (userCount > 0) parts.push(`${userCount} ${userCount === 1 ? "person" : "people"}`);
  return parts.length > 0 ? `Shared · ${parts.join(", ")}` : "Shared";
}

function ToggleSwitch({
  checked,
  disabled,
  label,
  onToggle,
}: {
  checked: boolean;
  disabled: boolean;
  label: string;
  onToggle: () => void;
}) {
  return (
    <button
      type="button"
      role="switch"
      aria-checked={checked}
      aria-label={label}
      disabled={disabled}
      onClick={onToggle}
      className={`relative inline-flex h-5 w-9 shrink-0 cursor-pointer items-center rounded-full border border-transparent transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:cursor-not-allowed disabled:opacity-50 ${
        checked ? "bg-primary" : "bg-input"
      }`}
    >
      <span
        aria-hidden="true"
        className={`pointer-events-none block size-4 rounded-full shadow-xs transition-transform ${
          checked ? "translate-x-4 bg-primary-foreground" : "translate-x-0.5 bg-background"
        }`}
      />
    </button>
  );
}

export function SpaceShareDialog({
  open,
  onOpenChange,
  spaceId,
  spaceName,
  canManage,
  autoSearch = true,
  agentWritable = false,
  accessSummary,
  onSaved,
}: SpaceShareDialogProps) {
  const [entries, setEntries] = useState<AccessEntry[]>([]);
  const [initialSig, setInitialSig] = useState("");
  const [accessCanEdit, setAccessCanEdit] = useState(false);
  const [people, setPeople] = useState<AccessPerson[]>([]);
  const [teams, setTeams] = useState<AccessTeam[]>([]);
  const [pickerQuery, setPickerQuery] = useState("");
  const [loading, setLoading] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  // Space behavior settings
  const [autoSearchDraft, setAutoSearchDraft] = useState(autoSearch);
  const [initialAutoSearch, setInitialAutoSearch] = useState(autoSearch);
  const [agentWritableDraft, setAgentWritableDraft] = useState(agentWritable);
  const [initialAgentWritable, setInitialAgentWritable] = useState(agentWritable);

  const serializeEntries = (rows: AccessEntry[]) =>
    JSON.stringify(
      rows
        .map((r) => ({ k: r.subject_kind, id: r.subject_id ?? "", l: r.level }))
        .sort((a, b) => `${a.k}:${a.id}`.localeCompare(`${b.k}:${b.id}`)),
    );

  useEffect(() => {
    if (!open || !spaceId) return;
    let dead = false;
    setLoading(true);
    setError(null);
    setPickerQuery("");
    setAutoSearchDraft(autoSearch);
    setInitialAutoSearch(autoSearch);
    setAgentWritableDraft(agentWritable);
    setInitialAgentWritable(agentWritable);

    Promise.all([
      getSpaceAccess(spaceId),
      listSpaceAccessPeople().catch(() => [] as AccessPerson[]),
      listSpaceAccessTeams().catch(() => [] as AccessTeam[]),
    ])
      .then(([access, peopleRows, teamRows]) => {
        if (dead) return;
        const rows = access.entries ?? [];
        setEntries(rows);
        setInitialSig(serializeEntries(rows));
        setAccessCanEdit(access.can_edit);
        setPeople(peopleRows);
        setTeams(teamRows);
      })
      .catch((err: unknown) => {
        if (!dead) setError(err instanceof Error ? err.message : "Could not load sharing settings.");
      })
      .finally(() => {
        if (!dead) setLoading(false);
      });

    return () => {
      dead = true;
    };
  }, [open, spaceId, autoSearch, agentWritable]);

  const effectiveCanManage = canManage !== undefined ? canManage && accessCanEdit : accessCanEdit;
  const hasOrgRead = entries.some((e) => e.subject_kind === "org");
  const namedEntries = useMemo(() => entries.filter((e) => e.subject_kind !== "org"), [entries]);
  const existingKeys = useMemo(() => new Set(entries.map(entryKey)), [entries]);

  const liveSummary = loading && accessSummary ? accessSummary : summarizeEntries(entries);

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

  const accessDirty = serializeEntries(entries) !== initialSig;
  const autoSearchDirty = autoSearchDraft !== initialAutoSearch;
  const agentWritableDirty = agentWritableDraft !== initialAgentWritable;
  const behaviorDirty = autoSearchDirty || agentWritableDirty;
  const isDirty = accessDirty || behaviorDirty;

  const toggleOrgAccess = () => {
    if (!effectiveCanManage || saving) return;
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
    if (!effectiveCanManage || !isDirty) return;
    setSaving(true);
    setError(null);
    try {
      if (accessDirty) {
        const updated = await putSpaceAccess(spaceId, entries);
        setEntries(updated.entries ?? []);
        setInitialSig(serializeEntries(updated.entries ?? []));
      }
      if (behaviorDirty) {
        await updateSpace(spaceId, {
          ...(autoSearchDirty ? { auto_search: autoSearchDraft } : {}),
          ...(agentWritableDirty ? { agent_writable: agentWritableDraft } : {}),
        });
        setInitialAutoSearch(autoSearchDraft);
        setInitialAgentWritable(agentWritableDraft);
      }
      onSaved?.();
      onOpenChange(false);
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : "Could not save space settings.");
    } finally {
      setSaving(false);
    }
  };

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="flex max-h-[88vh] w-[calc(100vw-2rem)] max-w-2xl flex-col gap-0 overflow-hidden p-0">
        <DialogHeader className="shrink-0 border-b border-border/70 px-5 py-4">
          <div className="flex flex-wrap items-center gap-2 pr-6">
            <DialogTitle className="min-w-0 text-base font-semibold">
              <FadeText>{`Share “${spaceName}”`}</FadeText>
            </DialogTitle>
            <AccessSummaryPill label={liveSummary} />
          </div>
          <DialogDescription className="text-sm">
            Manage who can browse, edit, and search this space, and how agents interact with it.
          </DialogDescription>
        </DialogHeader>

        {loading ? (
          <div className="flex items-center justify-center gap-2 py-12 text-sm text-muted-foreground">
            <Icon icon={Loading02Icon} className="size-4 animate-spin" />
            Loading sharing settings…
          </div>
        ) : (
          <div data-scrollable className="min-h-0 flex-1 space-y-5 overflow-y-auto px-5 py-4">
            {/* Read-only notice for non-managers */}
            {!effectiveCanManage && (
              <div className="flex items-start gap-2 rounded-lg border border-border bg-muted/35 px-3 py-2.5 text-sm text-muted-foreground">
                <Icon icon={InformationCircleIcon} className="mt-0.5 size-3.5 shrink-0 text-muted-foreground" />
                <span>
                  View-only access. Only the space owner and organization admins can change sharing or space behavior.
                </span>
              </div>
            )}

            {/* Access Section */}
            <section className="space-y-3">
              <div className="text-sm font-semibold uppercase tracking-wide text-muted-foreground">Access</div>

              {/* Everyone in the organization can read */}
              <div className="flex items-start justify-between gap-3 rounded-lg border border-border bg-muted/20 px-3.5 py-3 sm:items-center">
                <div className="flex min-w-0 items-center gap-2.5">
                  <div className="flex size-8 shrink-0 items-center justify-center rounded-md border border-border bg-background">
                    <Icon icon={Globe02Icon} className="size-4 text-muted-foreground" />
                  </div>
                  <div className="min-w-0">
                    <div className="text-sm font-medium text-foreground">Everyone in the organization can read</div>
                    <p className="text-sm text-muted-foreground">
                      All organization members can browse and search this space.
                    </p>
                  </div>
                </div>
                <ToggleSwitch
                  checked={hasOrgRead}
                  disabled={!effectiveCanManage || saving}
                  label="Everyone in the organization can read"
                  onToggle={toggleOrgAccess}
                />
              </div>

              {/* Search & Add People or Teams */}
              {effectiveCanManage && (
                <div className="space-y-2">
                  <div className="relative">
                    <Icon
                      icon={Search01Icon}
                      className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground"
                    />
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
                        <p className="px-2.5 py-2 text-sm text-muted-foreground">No matching people or teams.</p>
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
                                <Icon icon={UserMultiple02Icon} className="size-3.5 text-muted-foreground" />
                              </span>
                            ) : (
                              <Avatar
                                src={cand.avatarUrl}
                                name={cand.label}
                                email={cand.email}
                                className="size-6 text-sm"
                              />
                            )}
                            <span className="flex min-w-0 flex-1 flex-col gap-0.5">
                              <FadeText className="block text-sm font-medium leading-snug text-foreground">
                                {cand.label}
                              </FadeText>
                              {cand.email && cand.email.toLowerCase() !== cand.label.toLowerCase() && (
                                <FadeText className="block text-sm leading-snug text-muted-foreground">
                                  {cand.email}
                                </FadeText>
                              )}
                            </span>
                            <span className="inline-flex shrink-0 items-center gap-1 text-sm text-muted-foreground">
                              <Icon icon={UserAdd01Icon} className="size-3" />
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
                <div className="text-sm font-medium text-muted-foreground">People &amp; teams</div>
                {namedEntries.length === 0 ? (
                  <p className="rounded-lg border border-dashed border-border px-3.5 py-3.5 text-center text-sm text-muted-foreground">
                    {hasOrgRead
                      ? "No individual people or teams added. Everyone in the organization has read access."
                      : "Only the space owner and organization admins have access."}
                  </p>
                ) : (
                  <ul data-scrollable className="max-h-48 space-y-1.5 overflow-y-auto">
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
                                <Icon icon={UserMultiple02Icon} className="size-3.5 text-muted-foreground" />
                              </span>
                            ) : (
                              <Avatar
                                src={entry.subject_avatar_url}
                                name={entry.subject_label}
                                email={entry.subject_email}
                                className="size-6 text-sm"
                              />
                            )}
                            <div className="flex min-w-0 flex-1 flex-col gap-0.5">
                              <FadeText as="div" className="text-sm font-medium leading-snug text-foreground">
                                {entry.subject_label}
                              </FadeText>
                              {emailSubtitle && (
                                <FadeText as="div" className="text-sm leading-snug text-muted-foreground">
                                  {emailSubtitle}
                                </FadeText>
                              )}
                            </div>
                          </div>
                          <div className="flex shrink-0 items-center gap-1.5 pl-8 sm:pl-0">
                            {effectiveCanManage ? (
                              <>
                                <Select
                                  value={entry.level}
                                  disabled={saving}
                                  onValueChange={(value) => updateLevel(entry, value as AccessLevel)}
                                >
                                  <SelectTrigger className="h-8 w-auto min-w-32 shrink-0 whitespace-nowrap text-sm [&>span]:overflow-visible [&>span]:text-clip">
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
                                <Button
                                  type="button"
                                  variant="ghost"
                                  size="icon"
                                  className="size-8 shrink-0 text-muted-foreground hover:text-destructive pointer-coarse:size-10"
                                  aria-label={`Remove ${entry.subject_label}`}
                                  disabled={saving}
                                  onClick={() => removeEntry(entry)}
                                >
                                  <Icon icon={Delete02Icon} className="size-3.5" />
                                </Button>
                              </>
                            ) : (
                              <span className="shrink-0 whitespace-nowrap rounded-md border border-border bg-muted/40 px-2.5 py-1 text-sm font-medium text-muted-foreground">
                                {entry.level === "edit" ? "Can edit" : "Can read"}
                              </span>
                            )}
                          </div>
                        </li>
                      );
                    })}
                  </ul>
                )}
                <p className="pt-0.5 text-sm text-muted-foreground">
                  Editors can create, edit, and organize pages and files. Only the owner and organization admins can
                  change sharing.
                </p>
              </div>
            </section>

            {/* Space Behavior Section */}
            <section className="space-y-2.5 border-t border-border/70 pt-4">
              <div className="text-sm font-semibold uppercase tracking-wide text-muted-foreground">Space behavior</div>

              <div className="flex items-start justify-between gap-3 rounded-lg border border-border bg-muted/15 px-3.5 py-3">
                <div className="flex min-w-0 items-start gap-2.5">
                  <div className="mt-0.5 flex size-7 shrink-0 items-center justify-center rounded-md border border-border bg-background">
                    <Icon icon={SparklesIcon} className="size-3.5 text-muted-foreground" />
                  </div>
                  <div className="min-w-0">
                    <div className="text-sm font-medium text-foreground">Include in chat search by default</div>
                    <p className="mt-0.5 text-sm leading-relaxed text-muted-foreground">
                      Agents search this space automatically in chats. Turn off for reference archives that should only
                      be searched when @-mentioned.
                    </p>
                  </div>
                </div>
                <div className="pt-0.5">
                  <ToggleSwitch
                    checked={autoSearchDraft}
                    disabled={!effectiveCanManage || saving}
                    label="Include in chat search by default"
                    onToggle={() => setAutoSearchDraft((prev) => !prev)}
                  />
                </div>
              </div>

              <div className="flex items-start justify-between gap-3 rounded-lg border border-border bg-muted/15 px-3.5 py-3">
                <div className="flex min-w-0 items-start gap-2.5">
                  <div className="mt-0.5 flex size-7 shrink-0 items-center justify-center rounded-md border border-border bg-background">
                    <Icon icon={Robot01Icon} className="size-3.5 text-muted-foreground" />
                  </div>
                  <div className="min-w-0">
                    <div className="text-sm font-medium text-foreground">Allow agents to create &amp; edit pages</div>
                    <p className="mt-0.5 text-sm leading-relaxed text-muted-foreground">
                      When enabled, agents acting for members with Edit access can create and update Markdown pages
                      (every edit saves an immutable version).
                    </p>
                  </div>
                </div>
                <div className="pt-0.5">
                  <ToggleSwitch
                    checked={agentWritableDraft}
                    disabled={!effectiveCanManage || saving}
                    label="Allow agents to create and edit pages"
                    onToggle={() => setAgentWritableDraft((prev) => !prev)}
                  />
                </div>
              </div>
            </section>

            {error && (
              <p role="alert" className="text-sm text-destructive">
                {error}
              </p>
            )}
          </div>
        )}

        <DialogFooter className="shrink-0 border-t border-border/70 px-5 py-3">
          <Button type="button" variant="outline" size="sm" disabled={saving} onClick={() => onOpenChange(false)}>
            {effectiveCanManage ? "Cancel" : "Close"}
          </Button>
          {effectiveCanManage && (
            <Button type="button" size="sm" disabled={loading || saving || !isDirty} onClick={() => void handleSave()}>
              {saving && <Icon icon={Loading02Icon} className="size-3.5 animate-spin" />}
              Save changes
            </Button>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
