import { useCallback, useEffect, useMemo, useState } from "react";
import { AlertCircle, Bot, CheckCircle2, RefreshCw, Search, Shield, User, Users, XCircle } from "lucide-react";
import { toast } from "sonner";
import { UserIdentity } from "@guild/ui/components/avatar";
import { Badge } from "@guild/ui/components/badge";
import { Button } from "@guild/ui/components/button";
import { EmptyState } from "@guild/ui/components/empty-state";
import { Input } from "@guild/ui/components/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import {
  getAccessTestDirectory,
  runAccessTest,
  type AccessTestDirectoryResponse,
  type AccessTestEvalResponse,
  type IntegrationRow,
} from "./gateway-api";

function personalStatusLabel(status: string): { label: string; tone: string } {
  switch (status) {
    case "connected":
      return { label: "Connected", tone: "text-emerald-700 dark:text-emerald-400" };
    case "all_connected":
      return { label: "All connected", tone: "text-emerald-700 dark:text-emerald-400" };
    case "partial":
      return { label: "Partially connected", tone: "text-amber-700 dark:text-amber-400" };
    case "expired":
      return { label: "Expired", tone: "text-destructive" };
    case "error":
      return { label: "Error", tone: "text-destructive" };
    case "not_applicable":
      return { label: "Not applicable", tone: "text-muted-foreground" };
    default:
      return { label: "Not connected", tone: "text-muted-foreground" };
  }
}

export function AccessTesterTab({ row }: { row: IntegrationRow }) {
  const [directory, setDirectory] = useState<AccessTestDirectoryResponse | null>(null);
  const [loadingDir, setLoadingDir] = useState(true);
  const [dirError, setDirError] = useState<string | null>(null);

  const [mode, setMode] = useState<"user" | "team">("user");
  const [subjectQuery, setSubjectQuery] = useState("");
  const [selectedUserId, setSelectedUserId] = useState<string>("");
  const [selectedTeam, setSelectedTeam] = useState<string>("");

  const [result, setResult] = useState<AccessTestEvalResponse | null>(null);
  const [testing, setTesting] = useState(false);
  const [toolFilter, setToolFilter] = useState("");
  const [toolStatusFilter, setToolStatusFilter] = useState<"all" | "allowed" | "blocked">("all");

  const loadDirectory = useCallback(async () => {
    setLoadingDir(true);
    setDirError(null);
    try {
      const dir = await getAccessTestDirectory(row.name);
      setDirectory(dir);
      setSelectedUserId((prev) => (prev && dir.users.some((u) => u.id === prev) ? prev : (dir.users[0]?.id ?? "")));
      setSelectedTeam((prev) => (prev && dir.teams.some((t) => t.name === prev) ? prev : (dir.teams[0]?.name ?? "")));
    } catch (e) {
      setDirError(e instanceof Error ? e.message : String(e));
    } finally {
      setLoadingDir(false);
    }
  }, [row.name]);

  useEffect(() => {
    void loadDirectory();
  }, [loadDirectory]);

  const filteredUsers = useMemo(() => {
    const q = subjectQuery.trim().toLowerCase();
    const list = directory?.users ?? [];
    if (!q) return list;
    return list.filter((u) =>
      `${u.display_name ?? ""} ${u.email} ${u.role} ${(u.teams ?? []).join(" ")} ${(u.oidc_roles ?? []).join(" ")}`
        .toLowerCase()
        .includes(q),
    );
  }, [directory, subjectQuery]);

  const filteredTeams = useMemo(() => {
    const q = subjectQuery.trim().toLowerCase();
    const list = directory?.teams ?? [];
    if (!q) return list;
    return list.filter((t) => t.name.toLowerCase().includes(q));
  }, [directory, subjectQuery]);

  // Keep current selection valid when filtering the dropdown.
  const activeUserId = useMemo(() => {
    if (selectedUserId && filteredUsers.some((u) => u.id === selectedUserId)) return selectedUserId;
    return filteredUsers[0]?.id ?? "";
  }, [filteredUsers, selectedUserId]);

  const activeUser = useMemo(
    () => filteredUsers.find((u) => u.id === activeUserId) ?? null,
    [filteredUsers, activeUserId],
  );

  const activeTeamName = useMemo(() => {
    if (selectedTeam && filteredTeams.some((t) => t.name === selectedTeam)) return selectedTeam;
    return filteredTeams[0]?.name ?? "";
  }, [filteredTeams, selectedTeam]);

  const executeTest = useCallback(async () => {
    if (mode === "user" && !activeUserId) {
      setResult(null);
      return;
    }
    if (mode === "team" && !activeTeamName) {
      setResult(null);
      return;
    }
    setTesting(true);
    try {
      const res = await runAccessTest(row.name, mode === "user" ? { user_id: activeUserId } : { team: activeTeamName });
      setResult(res);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
      setResult(null);
    } finally {
      setTesting(false);
    }
  }, [row.name, mode, activeUserId, activeTeamName]);

  useEffect(() => {
    if (!loadingDir && directory) {
      void executeTest();
    }
  }, [loadingDir, directory, executeTest]);

  const filteredTools = useMemo(() => {
    const q = toolFilter.trim().toLowerCase();
    return (result?.tools ?? []).filter((t) => {
      if (toolStatusFilter === "allowed" && !t.allowed) return false;
      if (toolStatusFilter === "blocked" && t.allowed) return false;
      if (!q) return true;
      return `${t.name} ${t.class} ${t.winning_connection ?? ""} ${t.reason}`.toLowerCase().includes(q);
    });
  }, [result, toolFilter, toolStatusFilter]);

  if (loadingDir && directory === null) {
    return <SkeletonRows rows={4} />;
  }

  if (dirError) {
    return (
      <div
        role="alert"
        className="flex items-center gap-2 rounded-md border border-destructive/40 bg-destructive/10 px-3.5 py-2.5 text-xs text-destructive"
      >
        <AlertCircle className="size-4 shrink-0" />
        <span>{dirError}</span>
      </div>
    );
  }

  const allowedCount = (result?.tools ?? []).filter((t) => t.allowed).length;
  const totalTools = (result?.tools ?? []).length;
  const pStatus = result ? personalStatusLabel(result.personal_status) : null;

  return (
    <div className="space-y-6">
      {/* Selector bar */}
      <div className="space-y-3 rounded-lg border border-border bg-card p-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div>
            <h2 className="text-sm font-semibold text-foreground">Interactive Access Tester</h2>
            <p className="text-xs text-muted-foreground">
              Simulate exactly which connection wins and which tools are allowed for any member or identity provider
              team.
            </p>
          </div>
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => void executeTest()}
            disabled={testing || (!activeUserId && mode === "user") || (!activeTeamName && mode === "team")}
          >
            <RefreshCw className={`size-3.5 ${testing ? "animate-spin" : ""}`} /> Re-evaluate
          </Button>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <div className="inline-flex rounded-md bg-muted p-0.5 text-xs">
            <button
              type="button"
              onClick={() => {
                setMode("user");
                setSubjectQuery("");
              }}
              className={`inline-flex items-center gap-1.5 rounded px-2.5 py-1 font-medium transition-colors ${
                mode === "user"
                  ? "bg-background text-foreground shadow-xs"
                  : "text-muted-foreground hover:text-foreground"
              }`}
            >
              <User className="size-3.5" /> Test user
            </button>
            <button
              type="button"
              onClick={() => {
                setMode("team");
                setSubjectQuery("");
              }}
              className={`inline-flex items-center gap-1.5 rounded px-2.5 py-1 font-medium transition-colors ${
                mode === "team"
                  ? "bg-background text-foreground shadow-xs"
                  : "text-muted-foreground hover:text-foreground"
              }`}
            >
              <Users className="size-3.5" /> Test team
            </button>
          </div>

          <div className="relative min-w-[180px] flex-1 sm:max-w-xs">
            <Search className="pointer-events-none absolute left-2.5 top-2.5 size-3.5 text-muted-foreground" />
            <Input
              value={subjectQuery}
              onChange={(e) => setSubjectQuery(e.target.value)}
              placeholder={mode === "user" ? "Filter users by name, email, role…" : "Filter teams…"}
              className="h-8 pl-8 text-xs"
            />
          </div>

          {mode === "user" ? (
            <div className="min-w-[220px] flex-1 sm:max-w-sm">
              <Select value={activeUserId} onValueChange={setSelectedUserId} disabled={filteredUsers.length === 0}>
                <SelectTrigger className="h-8 text-xs [&>span]:flex [&>span]:min-w-0 [&>span]:items-center">
                  <SelectValue placeholder={filteredUsers.length === 0 ? "No matching users" : "Select a user"}>
                    {activeUser && (
                      <UserIdentity
                        name={activeUser.display_name}
                        email={activeUser.email}
                        avatarUrl={activeUser.avatar_url}
                        size="xs"
                        inline
                      />
                    )}
                  </SelectValue>
                </SelectTrigger>
                <SelectContent>
                  {filteredUsers.map((u) => (
                    <SelectItem key={u.id} value={u.id}>
                      <UserIdentity name={u.display_name} email={u.email} avatarUrl={u.avatar_url} size="xs" inline />
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
          ) : (
            <div className="min-w-[220px] flex-1 sm:max-w-sm">
              <Select value={activeTeamName} onValueChange={setSelectedTeam} disabled={filteredTeams.length === 0}>
                <SelectTrigger className="h-8 text-xs">
                  <SelectValue placeholder={filteredTeams.length === 0 ? "No matching teams" : "Select a team"} />
                </SelectTrigger>
                <SelectContent>
                  {filteredTeams.map((t) => (
                    <SelectItem key={t.id} value={t.name}>
                      {t.name} ({t.member_count} {t.member_count === 1 ? "member" : "members"})
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
          )}
        </div>
      </div>

      {!result ? (
        <EmptyState
          icon={Shield}
          title={mode === "user" ? "No users available to test" : "No teams available to test"}
          hint={
            mode === "user"
              ? "Users appear here once members sign in to this organization."
              : "Teams appear here once identity provider groups are synchronized."
          }
        />
      ) : (
        <>
          {/* Subject context card */}
          <div className="grid gap-4 rounded-lg border border-border bg-card p-4 text-xs sm:grid-cols-2">
            <div className="space-y-2">
              <div className="font-medium text-muted-foreground">
                {result.subject_type === "user" ? "Member identity & roles" : "Team roles"}
              </div>
              {result.subject_type === "user" && result.user && (
                <div className="flex flex-wrap items-center gap-2.5">
                  <UserIdentity
                    name={result.user.display_name}
                    email={result.user.email}
                    avatarUrl={result.user.avatar_url}
                    size="md"
                  />
                  <Badge variant={result.user.role === "admin" ? "default" : "outline"}>{result.user.role}</Badge>
                </div>
              )}
              {result.subject_type === "team" && result.team && (
                <div className="flex flex-wrap items-center gap-2">
                  <span className="text-sm font-medium text-foreground">{result.team.name}</span>
                  <Badge variant="outline">
                    {result.team.member_count} {result.team.member_count === 1 ? "member" : "members"}
                  </Badge>
                </div>
              )}

              <div className="space-y-1">
                <div className="text-[11px] text-muted-foreground">
                  {result.subject_type === "team"
                    ? "Synced identity provider roles across members"
                    : "Synced identity provider roles"}
                </div>
                {(result.roles ?? []).length === 0 ? (
                  <span className="text-muted-foreground">None</span>
                ) : (
                  <div className="flex flex-wrap gap-1">
                    {result.roles.map((role) => (
                      <code
                        key={role}
                        className="rounded border border-border bg-muted/60 px-1.5 py-0.5 font-mono text-[11px] text-foreground"
                      >
                        {role}
                      </code>
                    ))}
                  </div>
                )}
              </div>

              {result.subject_type === "team" && result.common_roles && result.common_roles.length > 0 && (
                <div className="space-y-1">
                  <div className="text-[11px] text-muted-foreground">Roles held by every team member</div>
                  <div className="flex flex-wrap gap-1">
                    {result.common_roles.map((role) => (
                      <code
                        key={role}
                        className="rounded border border-emerald-500/30 bg-emerald-500/10 px-1.5 py-0.5 font-mono text-[11px] text-emerald-700 dark:text-emerald-400"
                      >
                        {role}
                      </code>
                    ))}
                  </div>
                </div>
              )}
            </div>

            <div className="space-y-2.5">
              <div>
                <div className="text-[11px] text-muted-foreground">Teams</div>
                {(result.teams ?? []).length === 0 ? (
                  <span className="text-muted-foreground">None</span>
                ) : (
                  <div className="mt-1 flex flex-wrap gap-1">
                    {result.teams.map((t) => (
                      <Badge key={t} variant="secondary">
                        {t}
                      </Badge>
                    ))}
                  </div>
                )}
              </div>

              <div className="grid grid-cols-2 gap-3 pt-1">
                <div>
                  <div className="text-[11px] text-muted-foreground">Onboarding</div>
                  <div className="mt-0.5 flex flex-wrap items-center gap-1.5">
                    {result.onboarding_required ? (
                      <Badge variant="destructive" className="text-[11px]">
                        Required
                      </Badge>
                    ) : (
                      <span className="text-muted-foreground">Optional</span>
                    )}
                    {result.onboarding_required_teams && result.onboarding_required_teams.length > 0 && (
                      <span className="text-muted-foreground">({result.onboarding_required_teams.join(", ")})</span>
                    )}
                  </div>
                </div>

                <div>
                  <div className="text-[11px] text-muted-foreground">Personal connection</div>
                  <div className={`mt-0.5 font-medium ${pStatus?.tone ?? ""}`}>{pStatus?.label ?? "—"}</div>
                  {result.member_summary && (
                    <div className="mt-0.5 text-[11px] text-muted-foreground">
                      {result.member_summary.connected}/{result.member_summary.total} connected ·{" "}
                      {result.member_summary.missing} missing
                    </div>
                  )}
                </div>
              </div>
            </div>
          </div>

          {/* Connection resolution (priority order) */}
          <div className="space-y-2">
            <h3 className="text-sm font-semibold text-foreground">Connection resolution (priority order)</h3>
            {(result.connections ?? []).length === 0 ? (
              <p className="rounded-lg border border-border bg-card px-4 py-3 text-xs text-muted-foreground">
                No Personal or Shared connections configured on this integration yet.
              </p>
            ) : (
              <div className="overflow-x-auto rounded-lg border border-border bg-card">
                <table className="w-full text-left text-xs">
                  <thead className="border-b border-border bg-muted/40 text-muted-foreground">
                    <tr>
                      <th className="px-3 py-2 font-medium">Priority</th>
                      <th className="px-3 py-2 font-medium">Connection</th>
                      <th className="px-3 py-2 font-medium">Ceiling &amp; audience</th>
                      <th className="px-3 py-2 font-medium">Evaluation</th>
                      <th className="px-3 py-2 font-medium">Reason</th>
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-border">
                    {result.connections.map((c, idx) => (
                      <tr key={`${c.kind}:${c.name}`} className={c.is_winner ? "bg-emerald-500/5" : undefined}>
                        <td className="whitespace-nowrap px-3 py-2.5 font-mono text-muted-foreground">#{idx + 1}</td>
                        <td className="px-3 py-2.5">
                          <div className="flex flex-wrap items-center gap-1.5">
                            <Badge variant={c.kind === "personal" ? "default" : "outline"} className="text-[11px]">
                              {c.kind === "personal" ? "Personal" : "Shared"}
                            </Badge>
                            <span className="font-medium text-foreground">{c.label || c.name}</span>
                            {c.kind === "shared" && (
                              <code className="rounded bg-muted px-1 py-0.5 font-mono text-[11px] text-muted-foreground">
                                {c.name}
                              </code>
                            )}
                            {c.allow_autonomous && (
                              <Badge variant="outline" className="gap-1 text-[11px]">
                                <Bot className="size-3" /> Auto
                              </Badge>
                            )}
                          </div>
                        </td>
                        <td className="px-3 py-2.5">
                          <div className="flex flex-wrap items-center gap-1.5">
                            <Badge variant="secondary" className="text-[11px]">
                              {c.ceiling}
                            </Badge>
                            {c.audience_mode === "roles" && c.effective_roles?.length > 0 ? (
                              c.effective_roles.map((r) => (
                                <code
                                  key={r}
                                  className="rounded bg-muted px-1 py-0.5 font-mono text-[11px] text-muted-foreground"
                                >
                                  {r}
                                </code>
                              ))
                            ) : (
                              <span className="text-muted-foreground">{c.audience_mode}</span>
                            )}
                          </div>
                        </td>
                        <td className="whitespace-nowrap px-3 py-2.5">
                          <div className="flex flex-wrap items-center gap-1.5">
                            {c.is_winner && (
                              <Badge className="bg-emerald-600 text-[11px] text-white hover:bg-emerald-600">
                                Winner ({c.winning_tool_count})
                              </Badge>
                            )}
                            {!c.enabled ? (
                              <Badge variant="outline" className="text-[11px] text-muted-foreground">
                                Disabled
                              </Badge>
                            ) : c.qualified ? (
                              <span className="inline-flex items-center gap-1 text-emerald-700 dark:text-emerald-400">
                                <CheckCircle2 className="size-3.5" /> Qualified
                              </span>
                            ) : (
                              <span className="inline-flex items-center gap-1 text-muted-foreground">
                                <XCircle className="size-3.5" /> Blocked
                              </span>
                            )}
                            {c.admin_override && (
                              <Badge variant="outline" className="text-[11px]">
                                Admin override
                              </Badge>
                            )}
                          </div>
                        </td>
                        <td className="px-3 py-2.5 font-mono text-[11px] text-muted-foreground">{c.reason || "—"}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </div>

          {/* Effective tools */}
          <div className="space-y-2">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <h3 className="text-sm font-semibold text-foreground">
                Effective tools ({allowedCount}/{totalTools} allowed)
              </h3>
              <div className="flex flex-wrap items-center gap-2">
                <div className="inline-flex rounded-md bg-muted p-0.5 text-xs">
                  {(["all", "allowed", "blocked"] as const).map((st) => (
                    <button
                      key={st}
                      type="button"
                      onClick={() => setToolStatusFilter(st)}
                      className={`rounded px-2 py-0.5 capitalize transition-colors ${
                        toolStatusFilter === st
                          ? "bg-background font-medium text-foreground shadow-xs"
                          : "text-muted-foreground hover:text-foreground"
                      }`}
                    >
                      {st}
                    </button>
                  ))}
                </div>
                <Input
                  value={toolFilter}
                  onChange={(e) => setToolFilter(e.target.value)}
                  placeholder="Filter tools…"
                  className="h-7 w-44 text-xs"
                />
              </div>
            </div>

            {totalTools === 0 ? (
              <p className="rounded-lg border border-border bg-card px-4 py-3 text-xs text-muted-foreground">
                No tools discovered yet. Probe the integration first to evaluate tool-level access.
              </p>
            ) : filteredTools.length === 0 ? (
              <p className="rounded-lg border border-border bg-card px-4 py-3 text-xs text-muted-foreground">
                No tools match the current filter.
              </p>
            ) : (
              <div className="overflow-x-auto rounded-lg border border-border bg-card">
                <table className="w-full text-left text-xs">
                  <thead className="border-b border-border bg-muted/40 text-muted-foreground">
                    <tr>
                      <th className="px-3 py-2 font-medium">Tool</th>
                      <th className="px-3 py-2 font-medium">Class</th>
                      <th className="px-3 py-2 font-medium">Access</th>
                      <th className="px-3 py-2 font-medium">Winning connection</th>
                      <th className="px-3 py-2 font-medium">Reason</th>
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-border">
                    {filteredTools.map((tl) => (
                      <tr key={tl.name}>
                        <td className="px-3 py-2 font-mono font-medium text-foreground">
                          <div className="flex flex-wrap items-center gap-1.5">
                            <span>{tl.name}</span>
                            {tl.always_ask && (
                              <Badge variant="outline" className="text-[10px]">
                                always ask
                              </Badge>
                            )}
                          </div>
                        </td>
                        <td className="whitespace-nowrap px-3 py-2">
                          <Badge variant="secondary" className="font-mono text-[11px]">
                            {tl.class}
                          </Badge>
                        </td>
                        <td className="whitespace-nowrap px-3 py-2">
                          {tl.allowed ? (
                            <span className="inline-flex items-center gap-1 font-medium text-emerald-700 dark:text-emerald-400">
                              <CheckCircle2 className="size-3.5" /> Allowed
                            </span>
                          ) : (
                            <span className="inline-flex items-center gap-1 text-muted-foreground">
                              <XCircle className="size-3.5" /> Blocked
                            </span>
                          )}
                        </td>
                        <td className="whitespace-nowrap px-3 py-2">
                          {tl.winning_connection ? (
                            <Badge variant="outline" className="font-mono text-[11px]">
                              {tl.winning_connection}
                            </Badge>
                          ) : (
                            <span className="text-muted-foreground">—</span>
                          )}
                        </td>
                        <td className="px-3 py-2 font-mono text-[11px] text-muted-foreground">{tl.reason || "—"}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </div>
        </>
      )}
    </div>
  );
}
