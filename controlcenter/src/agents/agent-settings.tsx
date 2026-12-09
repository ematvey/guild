// The agent's Settings tab: the editable configuration for managers, the
// read-only configuration for everyone else.

import { useState } from "react";
import type { Viewer } from "./AgentPage";
import { Archive, ArchiveRestore, Download, Loader2, MoreHorizontal, Trash2 } from "lucide-react";
import { Button } from "@guild/ui/components/button";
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
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import { Input } from "@guild/ui/components/input";
import { Textarea } from "@guild/ui/components/textarea";
import {
  archiveAgent,
  deleteAgent,
  exportAgent,
  openAssistant,
  restoreAgent,
  updateAgent,
  type Agent,
} from "../../../client/src/views/agents/agents-api";
import { AccessPanel } from "../../../client/src/views/access/AccessPanel";
import { Section } from "../../../client/src/views/agents/agent-ui";

export function AgentSettings({
  agent,
  manage,
  viewer,
  onDeleted,
  onOpenChat,
}: {
  agent: Agent;
  manage: boolean;
  viewer: Viewer;
  onDeleted: () => void;
  onOpenChat?: (chatId: string) => void;
}) {
  const agentResources = (
    agent.resources && typeof agent.resources === "object" && !Array.isArray(agent.resources) ? agent.resources : {}
  ) as Record<string, unknown>;
  const rawAssistant = agentResources["assistant"];
  const initialAssistant =
    rawAssistant && typeof rawAssistant === "object" ? (rawAssistant as Record<string, unknown>) : {};
  const [assistant, setAssistant] = useState<Record<string, unknown>>(initialAssistant);
  const assistantEnabled = typeof assistant["enabled"] === "boolean" ? assistant["enabled"] : agent.is_personal;
  const [name, setName] = useState(agent.name);
  const [description, setDescription] = useState(agent.description);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [saved, setSaved] = useState(false);

  const save = async () => {
    setSaving(true);
    setError(null);
    setSaved(false);
    try {
      await updateAgent(agent.id, {
        name: name.trim(),
        description: description.trim(),
        resources: { ...agentResources, assistant },
      });
      setSaved(true);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not save the agent.");
    } finally {
      setSaving(false);
    }
  };

  if (!manage) {
    return (
      <div className="space-y-4">
        <Section title="Settings">
          <p className="text-sm text-muted-foreground">Only the owner or an admin can change this agent.</p>
        </Section>
        <ReadOnlyConfig agent={agent} />
      </div>
    );
  }

  return (
    <div className="space-y-4">
      <Section title="Agent inbox">
        <label className="flex items-center gap-2 text-sm">
          <input
            type="checkbox"
            checked={Boolean(assistantEnabled)}
            onChange={(e) => setAssistant({ ...assistant, enabled: e.target.checked })}
          />
          Enable inbox
        </label>
        <p className="mt-2 text-xs text-muted-foreground">Opens a dedicated conversation for this agent.</p>
        {assistantEnabled && (
          <>
            {!agent.is_personal && (
              <Button
                className="mt-3"
                variant="outline"
                disabled={onOpenChat === undefined}
                onClick={() => {
                  void openAssistant(agent.id)
                    .then(({ chat_id }) => onOpenChat?.(chat_id))
                    .catch((error: unknown) => setError(error instanceof Error ? error.message : String(error)));
                }}
              >
                Open assistant
              </Button>
            )}
            <p className="mt-3 text-xs text-muted-foreground">
              Shared agents use their granted integrations and do not support account impersonation. New integration
              grants start read-only.
            </p>
          </>
        )}
      </Section>
      <Section title="Agent configuration">
        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
          <label className="space-y-1.5">
            <span className="text-xs font-medium">Name</span>
            <Input value={name} maxLength={80} onChange={(e) => setName(e.target.value)} />
          </label>
          <label className="space-y-1.5 sm:col-span-2">
            <span className="text-xs font-medium">Description</span>
            <Textarea
              value={description}
              maxLength={500}
              rows={3}
              placeholder="What this agent does and who it is for."
              onChange={(e) => setDescription(e.target.value)}
            />
            <span className="text-xs text-muted-foreground">Members and admins read this when they pick an agent.</span>
          </label>
        </div>
        <div className="mt-4 space-y-2">
          <span className="text-xs font-medium">Access</span>
          <AccessPanel kind="agent" id={agent.id} />
        </div>
      </Section>

      {error !== null && (
        <p role="alert" className="text-sm text-destructive">
          {error}
        </p>
      )}
      <div className="flex items-center justify-end gap-2">
        {saved && <span className="text-xs text-muted-foreground">Saved.</span>}
        <Button size="sm" onClick={() => void save()} disabled={saving}>
          {saving && <Loader2 className="animate-spin" />}
          Save changes
        </Button>
      </div>

      <Section
        title="Danger zone"
        description={`Deleting starts a grace period. The default is 30 days; the org can change it.`}
      >
        <div className="flex flex-wrap items-center gap-2">
          <AgentActions agent={agent} manage={manage} onDeleted={onDeleted} />
          <span className="text-xs text-muted-foreground">Archive, restore, export or delete this agent.</span>
        </div>
        {agent.status === "deleting" && agent.purge_after && (
          <p className="mt-2 text-xs text-muted-foreground">
            Purge is scheduled after {new Date(agent.purge_after).toLocaleString()}.
          </p>
        )}
        <p className="mt-2 text-xs text-muted-foreground">
          Signed in as {viewer.email}. Owner and admin actions are audited.
        </p>
      </Section>
    </div>
  );
}

export function ReadOnlyConfig({ agent }: { agent: Agent }) {
  return (
    <Section title="Configuration">
      <dl className="space-y-2 text-sm">
        <div className="flex justify-between gap-2">
          <dt className="text-muted-foreground">Name</dt>
          <dd>{agent.name}</dd>
        </div>
        {agent.description ? (
          <div>
            <dt className="text-muted-foreground">Description</dt>
            <dd className="mt-0.5">{agent.description}</dd>
          </div>
        ) : null}
        <div className="flex justify-between gap-2">
          <dt className="text-muted-foreground">Access</dt>
          <dd>
            {agent.visibility === "org"
              ? "Everyone in the org"
              : agent.team_ids.length > 0
                ? "Shared with teams"
                : "Only you"}
          </dd>
        </div>
      </dl>
    </Section>
  );
}

export function AgentActions({ agent, manage, onDeleted }: { agent: Agent; manage: boolean; onDeleted: () => void }) {
  const [busy, setBusy] = useState(false);
  const [confirmOpen, setConfirmOpen] = useState(false);
  const [exporting, setExporting] = useState(false);
  const archived = agent.status === "archived" || agent.status === "deleting";
  const act = async (fn: () => Promise<unknown>) => {
    setBusy(true);
    try {
      await fn();
    } finally {
      setBusy(false);
    }
  };
  const remove = async () => {
    setBusy(true);
    try {
      await deleteAgent(agent.id);
      onDeleted();
    } finally {
      setBusy(false);
    }
  };
  const download = async () => {
    setExporting(true);
    try {
      await downloadAgentExport(agent);
    } finally {
      setExporting(false);
    }
  };
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button
          variant="ghost"
          size="icon"
          className="pointer-coarse:size-10"
          aria-label="Agent actions"
          disabled={busy}
        >
          {busy ? <Loader2 className="animate-spin" /> : <MoreHorizontal />}
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="min-w-44">
        {manage && (
          <>
            {archived ? (
              <DropdownMenuItem onSelect={() => void act(() => restoreAgent(agent.id))}>
                <ArchiveRestore className="size-4" />
                Restore agent
              </DropdownMenuItem>
            ) : (
              <DropdownMenuItem onSelect={() => void act(() => archiveAgent(agent.id))}>
                <Archive className="size-4" />
                Archive agent
              </DropdownMenuItem>
            )}
            <DropdownMenuSeparator />
            <DropdownMenuItem onSelect={() => void download()} disabled={exporting}>
              <Download className="size-4" />
              {exporting ? "Preparing export…" : "Export data"}
            </DropdownMenuItem>
            <DropdownMenuItem className="text-destructive focus:text-destructive" onSelect={() => setConfirmOpen(true)}>
              <Trash2 className="size-4" />
              Delete agent
            </DropdownMenuItem>
          </>
        )}
        {!manage && <DropdownMenuItem disabled>Owner or admin only</DropdownMenuItem>}
      </DropdownMenuContent>
      <AlertDialog open={confirmOpen} onOpenChange={setConfirmOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete {agent.name}?</AlertDialogTitle>
            <AlertDialogDescription>
              The agent stops now and disappears from the directory. Its threads and runs stay recoverable during the
              organization&apos;s grace period (30 days by default); after that they are purged. Download an export
              first if you need the definitions and run history.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <Button variant="outline" onClick={() => void download()} disabled={exporting}>
              <Download />
              {exporting ? "Preparing…" : "Download export"}
            </Button>
            <AlertDialogAction
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
              onClick={() => void remove()}
            >
              Delete agent
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </DropdownMenu>
  );
}

async function downloadAgentExport(agent: Agent): Promise<void> {
  const bundle = await exportAgent(agent.id);
  const blob = new Blob([JSON.stringify(bundle, null, 2)], {
    type: "application/json",
  });
  const url = URL.createObjectURL(blob);
  const anchor = document.createElement("a");
  anchor.href = url;
  anchor.download = `${agent.name.replace(/[^a-z0-9-_]+/gi, "-").toLowerCase()}-export.json`;
  anchor.click();
  URL.revokeObjectURL(url);
}
