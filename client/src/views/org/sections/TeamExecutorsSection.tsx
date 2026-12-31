// Control Center → Team Machines (`/org/executors`): manages non-personal
// headless machines (`guild-runner`) enrolled over outbound `/api/v1/ws` and
// assigned to Teams with `worktree` or `shared` isolation.

import { useCallback, useEffect, useState } from "react";
import {
  Add01Icon,
  Copy01Icon,
  Delete02Icon,
  Edit02Icon,
  ServerStack01Icon,
  Tick01Icon,
} from "@hugeicons/core-free-icons";
import { toast } from "sonner";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@guild/ui/components/alert-dialog";
import { Button } from "@guild/ui/components/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@guild/ui/components/dialog";
import { EmptyState } from "@guild/ui/components/empty-state";
import { FadeText } from "@guild/ui/components/fade-text";
import { Icon } from "@guild/ui/components/icon";
import { Input } from "@guild/ui/components/input";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import { PageHeader } from "../../../components/page-header";
import {
  createTeamEnrollmentToken,
  deleteTeamExecutor,
  listTeamExecutors,
  updateTeamExecutor,
  type TeamEnrollmentToken,
  type TeamExecutor,
} from "../../../lib/api/executors";
import { serverUrl } from "../../../lib/session";
import {
  setSyncedTeamExecutors,
  useSyncedTeamExecutors,
} from "../../../lib/workspace-sync-store";

function parseTeamsInput(raw: string): string[] {
  return raw
    .split(",")
    .map((s) => s.trim())
    .filter((s) => s.length > 0);
}

function buildEnrollCommand(token: string, pool: string): string {
  const origin = serverUrl().replace(/\/$/, "") || "https://guild.example.com";
  const lines = [
    "guild-runner enroll \\",
    `  --server ${origin} \\`,
    `  --token ${token} \\`,
  ];
  if (pool.trim() !== "") {
    lines.push(`  --pool ${pool.trim()} \\`);
  }
  lines.push("  --root /srv/repos:worktree");
  return lines.join("\n");
}

function executorDisplayName(ex: TeamExecutor): string {
  if (ex.label && ex.label.trim() !== "") return ex.label.trim();
  if (ex.device_name && ex.device_name.trim() !== "") return ex.device_name.trim();
  return ex.machine_id;
}

export function TeamExecutorsSection() {
  const [executors, setExecutors] = useState<TeamExecutor[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [togglingId, setTogglingId] = useState<string | null>(null);

  // Enrollment token dialog state
  const [enrollOpen, setEnrollOpen] = useState(false);
  const [enrollPool, setEnrollPool] = useState("");
  const [enrollTeams, setEnrollTeams] = useState("");
  const [enrollAllowChannels, setEnrollAllowChannels] = useState(true);
  const [enrollTtl, setEnrollTtl] = useState("60");
  const [generatingToken, setGeneratingToken] = useState(false);
  const [generatedToken, setGeneratedToken] = useState<TeamEnrollmentToken | null>(null);
  const [copied, setCopied] = useState(false);

  // Edit dialog state
  const [editing, setEditing] = useState<TeamExecutor | null>(null);
  const [editLabel, setEditLabel] = useState("");
  const [editPool, setEditPool] = useState("");
  const [editTeams, setEditTeams] = useState("");
  const [editAllowChannels, setEditAllowChannels] = useState(false);
  const [editMaxRuns, setEditMaxRuns] = useState("4");
  const [editPolicy, setEditPolicy] = useState("default");
  const [savingEdit, setSavingEdit] = useState(false);

  // Delete confirmation state
  const [deleting, setDeleting] = useState<TeamExecutor | null>(null);
  const [deletingBusy, setDeletingBusy] = useState(false);

  const syncedExecutors = useSyncedTeamExecutors();

  const loadExecutors = useCallback(async () => {
    try {
      const list = await listTeamExecutors();
      setSyncedTeamExecutors(list);
      setExecutors(list);
      setError(null);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to load team machines");
      setExecutors((prev) => prev ?? []);
    }
  }, []);

  useEffect(() => {
    if (syncedExecutors !== null) {
      setExecutors(syncedExecutors);
      setError(null);
      return;
    }
    void loadExecutors();
  }, [syncedExecutors, loadExecutors]);

  const openEnrollDialog = () => {
    setGeneratedToken(null);
    setCopied(false);
    setEnrollOpen(true);
  };

  const handleGenerateToken = async (e: React.FormEvent) => {
    e.preventDefault();
    setGeneratingToken(true);
    try {
      const ttl = Number.parseInt(enrollTtl, 10);
      const tok = await createTeamEnrollmentToken({
        pool: enrollPool.trim(),
        allowed_teams: parseTeamsInput(enrollTeams),
        allow_channels: enrollAllowChannels,
        ttl_minutes: Number.isFinite(ttl) && ttl > 0 ? ttl : 60,
      });
      setGeneratedToken(tok);
      setCopied(false);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Failed to generate enrollment token");
    } finally {
      setGeneratingToken(false);
    }
  };

  const handleCopyCommand = async () => {
    if (!generatedToken) return;
    try {
      await navigator.clipboard.writeText(buildEnrollCommand(generatedToken.token, enrollPool));
      setCopied(true);
      setTimeout(() => setCopied(false), 2000);
    } catch {
      toast.error("Clipboard unavailable in this browser context");
    }
  };

  const handleToggleChannels = async (ex: TeamExecutor) => {
    setTogglingId(ex.machine_id);
    try {
      const updated = await updateTeamExecutor(ex.machine_id, {
        allow_channels: !ex.allow_channels,
      });
      setExecutors((prev) =>
        prev ? prev.map((item) => (item.machine_id === updated.machine_id ? updated : item)) : prev,
      );
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Failed to update channel access");
    } finally {
      setTogglingId(null);
    }
  };

  const openEditDialog = (ex: TeamExecutor) => {
    setEditing(ex);
    setEditLabel(ex.label ?? ex.device_name ?? "");
    setEditPool(ex.pool);
    setEditTeams(ex.allowed_teams.join(", "));
    setEditAllowChannels(ex.allow_channels);
    setEditMaxRuns(String(ex.max_concurrent_runs));
    setEditPolicy(ex.exec_policy_name || "default");
  };

  const handleSaveEdit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!editing) return;
    const maxRuns = Number.parseInt(editMaxRuns, 10);
    if (!Number.isFinite(maxRuns) || maxRuns < 1 || maxRuns > 128) {
      toast.error("Max concurrent runs must be between 1 and 128");
      return;
    }
    const policy = editPolicy.trim();
    if (!policy) {
      toast.error("Exec policy name is required");
      return;
    }
    setSavingEdit(true);
    try {
      const updated = await updateTeamExecutor(editing.machine_id, {
        label: editLabel.trim(),
        pool: editPool.trim(),
        allowed_teams: parseTeamsInput(editTeams),
        allow_channels: editAllowChannels,
        max_concurrent_runs: maxRuns,
        exec_policy_name: policy,
      });
      setExecutors((prev) =>
        prev ? prev.map((item) => (item.machine_id === updated.machine_id ? updated : item)) : prev,
      );
      setEditing(null);
      toast.success("Machine updated");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Failed to update machine");
    } finally {
      setSavingEdit(false);
    }
  };

  const handleConfirmDelete = async () => {
    if (!deleting) return;
    setDeletingBusy(true);
    try {
      await deleteTeamExecutor(deleting.machine_id);
      setExecutors((prev) => (prev ? prev.filter((item) => item.machine_id !== deleting.machine_id) : prev));
      setDeleting(null);
      toast.success("Machine removed");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Failed to remove machine");
    } finally {
      setDeletingBusy(false);
    }
  };

  return (
    <div className="space-y-6">
      <PageHeader
        title="Team Machines"
        description="Non-personal headless machines (guild-runner) that connect outbound over /api/v1/ws and serve team channels and threads with worktree or shared root isolation."
        actions={
          <Button type="button" size="sm" onClick={openEnrollDialog}>
            <Icon icon={Add01Icon} className="size-4" aria-hidden="true" />
            Enrollment token
          </Button>
        }
      />

      {error && (
        <p role="alert" className="text-sm text-destructive">
          {error}
        </p>
      )}

      {executors === null ? (
        <SkeletonRows rows={3} />
      ) : (
        <div data-scrollable className="overflow-x-auto rounded-lg border border-border/60">
          <table className="w-full border-collapse text-left text-sm">
            <thead>
              <tr className="border-b border-border/60 text-xs font-medium text-muted-foreground">
                <th className="px-4 py-2.5 font-medium">Machine / Pool</th>
                <th className="px-4 py-2.5 font-medium">Teams &amp; Channels</th>
                <th className="px-4 py-2.5 font-medium">Roots &amp; Isolation</th>
                <th className="px-4 py-2.5 font-medium">Exec policy</th>
                <th className="px-4 py-2.5 font-medium">Status</th>
                <th className="px-4 py-2.5 text-right font-medium">Actions</th>
              </tr>
            </thead>
            <tbody>
              {executors.length === 0 ? (
                <tr>
                  <td colSpan={6} className="p-0">
                    <EmptyState
                      icon={ServerStack01Icon}
                      title="No team machines connected"
                      hint="Enroll a headless guild-runner host on a build box, VPC devbox, or GPU server to run shared team workloads without personal machines."
                      action={
                        <Button type="button" variant="outline" size="sm" onClick={openEnrollDialog}>
                          <Icon icon={Add01Icon} className="size-4" aria-hidden="true" />
                          Enrollment token
                        </Button>
                      }
                    />
                  </td>
                </tr>
              ) : (
                executors.map((ex) => {
                  const displayName = executorDisplayName(ex);
                  return (
                    <tr key={ex.machine_id} className="border-b border-border/40 last:border-b-0">
                      <td className="max-w-56 px-4 py-3 align-top">
                        <div className="flex items-start gap-2.5">
                          <Icon
                            icon={ServerStack01Icon}
                            className="mt-0.5 size-4 shrink-0 text-muted-foreground"
                            aria-hidden="true"
                          />
                          <div className="min-w-0 flex-1">
                            <FadeText className="font-medium text-foreground" title={displayName}>
                              {displayName}
                            </FadeText>
                            <FadeText
                              className="text-xs text-muted-foreground"
                              title={[ex.pool || "default pool", ex.os].filter(Boolean).join(" · ")}
                            >
                              {[ex.pool || "default pool", ex.os].filter(Boolean).join(" · ")}
                            </FadeText>
                          </div>
                        </div>
                      </td>

                      <td className="max-w-52 px-4 py-3 align-top">
                        <FadeText
                          className="text-sm text-foreground"
                          title={ex.allowed_teams.length > 0 ? ex.allowed_teams.join(", ") : "All teams"}
                        >
                          {ex.allowed_teams.length > 0 ? ex.allowed_teams.join(", ") : "All teams"}
                        </FadeText>
                        <button
                          type="button"
                          disabled={togglingId === ex.machine_id}
                          onClick={() => void handleToggleChannels(ex)}
                          className="mt-0.5 text-xs text-muted-foreground transition-colors hover:text-foreground disabled:opacity-50"
                        >
                          {ex.allow_channels ? "Channels enabled" : "Channels disabled"}
                        </button>
                      </td>

                      <td className="max-w-64 px-4 py-3 align-top">
                        {ex.roots.length === 0 ? (
                          <span className="text-xs text-muted-foreground">No roots configured</span>
                        ) : (
                          <div className="space-y-1">
                            {ex.roots.map((root) => (
                              <FadeText
                                key={root.id}
                                className="font-mono text-xs text-muted-foreground"
                                title={`${root.folder} (${root.isolation_mode || "shared"})`}
                              >
                                <span className="text-foreground">{root.folder}</span>
                                <span aria-hidden="true"> · </span>
                                <span>{root.isolation_mode || "shared"}</span>
                              </FadeText>
                            ))}
                          </div>
                        )}
                      </td>

                      <td className="px-4 py-3 align-top text-xs text-muted-foreground">
                        <span className="text-foreground">{ex.exec_policy_name || "default"}</span>
                        <span aria-hidden="true"> · </span>
                        <span className="tabular-nums">max {ex.max_concurrent_runs}</span>
                      </td>

                      <td className="px-4 py-3 align-top whitespace-nowrap">
                        <span className="inline-flex items-center gap-1.5 text-xs">
                          <span
                            aria-hidden="true"
                            className={`size-2 rounded-full ${
                              ex.online ? "bg-emerald-500" : "bg-muted-foreground/40"
                            }`}
                          />
                          <span className={ex.online ? "text-foreground" : "text-muted-foreground"}>
                            {ex.online ? "Online" : "Offline"}
                          </span>
                        </span>
                      </td>

                      <td className="px-4 py-3 text-right align-top whitespace-nowrap">
                        <div className="inline-flex items-center gap-1">
                          <Button
                            type="button"
                            variant="ghost"
                            size="sm"
                            aria-label={`Edit ${displayName}`}
                            onClick={() => openEditDialog(ex)}
                            className="h-7 px-2"
                          >
                            <Icon icon={Edit02Icon} className="size-3.5" aria-hidden="true" />
                          </Button>
                          <Button
                            type="button"
                            variant="ghost"
                            size="sm"
                            aria-label={`Delete ${displayName}`}
                            onClick={() => setDeleting(ex)}
                            className="h-7 px-2 text-muted-foreground hover:text-destructive"
                          >
                            <Icon icon={Delete02Icon} className="size-3.5" aria-hidden="true" />
                          </Button>
                        </div>
                      </td>
                    </tr>
                  );
                })
              )}
            </tbody>
          </table>
        </div>
      )}

      {/* Enrollment token generation dialog */}
      <Dialog open={enrollOpen} onOpenChange={setEnrollOpen}>
        <DialogContent className="max-w-lg">
          <DialogHeader>
            <DialogTitle>Enroll a Team Machine</DialogTitle>
            <DialogDescription>
              Generate a one-time enrollment token and run guild-runner as an unprivileged service user on the target
              host. It dials out over WebSocket to{" "}
              <code className="font-mono text-xs text-foreground">/api/v1/ws</code> — no inbound ports required.
            </DialogDescription>
          </DialogHeader>

          {!generatedToken ? (
            <form onSubmit={(e) => void handleGenerateToken(e)} className="space-y-4">
              <div className="space-y-1.5">
                <label htmlFor="enroll-pool" className="text-xs font-medium text-muted-foreground">
                  Pool name
                </label>
                <Input
                  id="enroll-pool"
                  placeholder="eng-linux"
                  value={enrollPool}
                  onChange={(e) => setEnrollPool(e.target.value)}
                />
              </div>

              <div className="space-y-1.5">
                <label htmlFor="enroll-teams" className="text-xs font-medium text-muted-foreground">
                  Allowed teams (comma-separated, leave blank for all)
                </label>
                <Input
                  id="enroll-teams"
                  placeholder="eng, platform"
                  value={enrollTeams}
                  onChange={(e) => setEnrollTeams(e.target.value)}
                />
              </div>

              <div className="flex items-center justify-between gap-4">
                <label className="flex items-center gap-2 text-sm text-foreground">
                  <input
                    type="checkbox"
                    checked={enrollAllowChannels}
                    onChange={(e) => setEnrollAllowChannels(e.target.checked)}
                    className="size-4 rounded border-border"
                  />
                  Allow channel runs
                </label>

                <div className="flex items-center gap-2">
                  <label htmlFor="enroll-ttl" className="text-xs text-muted-foreground">
                    Expires (min)
                  </label>
                  <Input
                    id="enroll-ttl"
                    type="number"
                    min={5}
                    max={10080}
                    value={enrollTtl}
                    onChange={(e) => setEnrollTtl(e.target.value)}
                    className="w-24"
                  />
                </div>
              </div>

              <DialogFooter>
                <Button type="button" variant="outline" size="sm" onClick={() => setEnrollOpen(false)}>
                  Cancel
                </Button>
                <Button type="submit" size="sm" disabled={generatingToken}>
                  {generatingToken ? "Generating…" : "Generate token"}
                </Button>
              </DialogFooter>
            </form>
          ) : (
            <div className="space-y-4">
              <div className="space-y-1.5">
                <div className="flex items-center justify-between">
                  <span className="text-xs font-medium text-muted-foreground">Enrollment command</span>
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    onClick={() => void handleCopyCommand()}
                    className="h-7 px-2"
                  >
                    <Icon icon={copied ? Tick01Icon : Copy01Icon} className="size-3.5" aria-hidden="true" />
                    {copied ? "Copied" : "Copy"}
                  </Button>
                </div>
                <pre data-scrollable className="overflow-x-auto rounded-lg border border-border/60 bg-muted/40 p-3 font-mono text-xs leading-relaxed text-foreground">
                  {buildEnrollCommand(generatedToken.token, enrollPool)}
                </pre>
                <p className="text-xs text-muted-foreground">
                  This token is shown once and expires at{" "}
                  <span className="text-foreground">{new Date(generatedToken.expires_at).toLocaleString()}</span>.
                </p>
              </div>

              <div className="space-y-1.5 text-xs text-muted-foreground">
                <p>
                  <span className="font-medium text-foreground">worktree</span> · Provisions an isolated git worktree
                  per thread so concurrent runs share caches without clobbering each other.
                </p>
                <p>
                  <span className="font-medium text-foreground">shared</span> · Direct read-only or ops access to the
                  configured root directory.
                </p>
              </div>

              <DialogFooter>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  onClick={() => {
                    setEnrollOpen(false);
                    void loadExecutors();
                  }}
                >
                  Done
                </Button>
              </DialogFooter>
            </div>
          )}
        </DialogContent>
      </Dialog>

      {/* Edit Team Machine dialog */}
      <Dialog open={editing !== null} onOpenChange={(open) => !open && setEditing(null)}>
        <DialogContent className="max-w-lg">
          <DialogHeader>
            <DialogTitle>Edit Team Machine</DialogTitle>
            <DialogDescription>
              Update pool routing, team access, concurrency limits, and execution policy for this machine.
            </DialogDescription>
          </DialogHeader>

          <form onSubmit={(e) => void handleSaveEdit(e)} className="space-y-4">
            <div className="space-y-1.5">
              <label htmlFor="edit-label" className="text-xs font-medium text-muted-foreground">
                Display label
              </label>
              <Input
                id="edit-label"
                placeholder="Build Box A"
                value={editLabel}
                onChange={(e) => setEditLabel(e.target.value)}
              />
            </div>

            <div className="space-y-1.5">
              <label htmlFor="edit-pool" className="text-xs font-medium text-muted-foreground">
                Pool
              </label>
              <Input
                id="edit-pool"
                placeholder="eng-linux"
                value={editPool}
                onChange={(e) => setEditPool(e.target.value)}
              />
            </div>

            <div className="space-y-1.5">
              <label htmlFor="edit-teams" className="text-xs font-medium text-muted-foreground">
                Allowed teams (comma-separated, leave blank for all)
              </label>
              <Input
                id="edit-teams"
                placeholder="eng, platform"
                value={editTeams}
                onChange={(e) => setEditTeams(e.target.value)}
              />
            </div>

            <div className="grid grid-cols-2 gap-3">
              <div className="space-y-1.5">
                <label htmlFor="edit-policy" className="text-xs font-medium text-muted-foreground">
                  Exec policy
                </label>
                <Input
                  id="edit-policy"
                  placeholder="default"
                  value={editPolicy}
                  onChange={(e) => setEditPolicy(e.target.value)}
                />
              </div>

              <div className="space-y-1.5">
                <label htmlFor="edit-max-runs" className="text-xs font-medium text-muted-foreground">
                  Max concurrent runs
                </label>
                <Input
                  id="edit-max-runs"
                  type="number"
                  min={1}
                  max={128}
                  value={editMaxRuns}
                  onChange={(e) => setEditMaxRuns(e.target.value)}
                />
              </div>
            </div>

            <label className="flex items-center gap-2 text-sm text-foreground">
              <input
                type="checkbox"
                checked={editAllowChannels}
                onChange={(e) => setEditAllowChannels(e.target.checked)}
                className="size-4 rounded border-border"
              />
              Allow channel runs
            </label>

            <DialogFooter>
              <Button type="button" variant="outline" size="sm" onClick={() => setEditing(null)}>
                Cancel
              </Button>
              <Button type="submit" size="sm" disabled={savingEdit}>
                {savingEdit ? "Saving…" : "Save changes"}
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>

      {/* Delete confirmation dialog */}
      <AlertDialog open={deleting !== null} onOpenChange={(open) => !open && setDeleting(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Remove team machine?</AlertDialogTitle>
            <AlertDialogDescription>
              {deleting ? executorDisplayName(deleting) : "This machine"} will be disconnected immediately and removed
              from the organization registry along with its configured roots.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deletingBusy}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={deletingBusy}
              onClick={(e) => {
                e.preventDefault();
                void handleConfirmDelete();
              }}
            >
              {deletingBusy ? "Removing…" : "Remove machine"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
