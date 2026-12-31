//! McpSection — the user's own MCP servers: a data table with add, and a
//! detail page (addressed /settings/mcp/<id>) with the editable form,
//! header key/value editor (values write-only — the API returns masked
//! previews only), the tool list, the enable toggle, and
//! delete with confirm.

import { useEffect, useMemo, useState } from "react";
import type { ColumnDef } from "@tanstack/react-table";
import type { SectionDetailProps } from "../section-nav";
import { rowDetailCodec } from "../section-nav";
import { cacheEpochChanged, currentCacheEpoch, updateCached, useCachedGet } from "../use-cached-api";
import { openExternal } from "../../../lib/open-external";
import { createStore } from "../../../lib/store";
import {
  createMcpServer,
  completeMcpOAuth,
  startMcpOAuth,
  deleteMcpServer,
  mcpServerToolsPath,
  revokeGuildMcpClient,
  SETTINGS_PATHS,
  updateMcpServer,
  type GuildMcpClient,
  type GuildMcpServerInfo,
} from "../../../lib/api/settings";
import { Add01Icon, ArrowRight01Icon, Copy01Icon, Delete02Icon, Plug01Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { toast } from "sonner";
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
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@guild/ui/components/dialog";
import { DataTable } from "@guild/ui/components/data-table";
import { Input } from "@guild/ui/components/input";
import { SkeletonRows, SkeletonForm } from "@guild/ui/components/skeleton";
import { PageHeader } from "../../../components/page-header";
import { Field } from "../components/field";
import { EmptyState } from "@guild/ui/components/empty-state";
import { FadeText } from "@guild/ui/components/fade-text";
import { useGuildMcpServerClients } from "../mcp-server-store";

interface HeaderPreview {
  name: string;
  masked: string;
}

interface ServerRow {
  id: string;
  name: string;
  url: string;
  enabled: boolean;
  oauth?: boolean;
  created_at: string;
  updated_at: string;
  headers: HeaderPreview[];
}

interface ProbeResult {
  ok: boolean;
  tools?: { name: string; description: string }[];
  error?: string;
}

/** The last probe's tool count per server id — the list's tool-count
 *  column reads it; a fresh probe updates it, a save drops it. Sign-out
 *  resets it (createStore). */
const toolCountsStore = createStore<Record<string, number>>({});

function setToolCount(serverId: string, count: number | undefined): void {
  toolCountsStore.update((prev) => {
    const next = { ...prev };
    if (count === undefined) delete next[serverId];
    else next[serverId] = count;
    return next;
  });
}

function formatDay(iso: string): string {
  return iso.slice(0, 10);
}

function ToolCount({ serverId }: { serverId: string }) {
  const count = toolCountsStore.use((counts) => counts[serverId]);
  return <span className="text-sm text-muted-foreground">{count === undefined ? "—" : `${count}`}</span>;
}

function StatusBadge({ enabled }: { enabled: boolean }) {
  return (
    <span className="inline-flex items-center gap-1.5 text-sm text-muted-foreground">
      <span className={`inline-block size-1.5 rounded-full ${enabled ? "bg-emerald-500" : "bg-muted-foreground/40"}`} />
      {enabled ? "enabled" : "disabled"}
    </span>
  );
}

/** One header editor row (key + write-only value). */
interface HeaderDraft {
  key: string;
  value: string;
}

function HeaderEditor({
  rows,
  previews,
  onChange,
}: {
  rows: HeaderDraft[];
  previews?: HeaderPreview[];
  onChange: (rows: HeaderDraft[]) => void;
}) {
  return (
    <div className="space-y-2">
      {rows.map((row, i) => (
        <div key={i} className="flex items-center gap-2">
          <Input
            className="w-48"
            placeholder="Header name"
            value={row.key}
            onChange={(e) => onChange(rows.map((r, j) => (j === i ? { ...r, key: e.target.value } : r)))}
          />
          <Input
            className="flex-1"
            type="password"
            placeholder={previews?.[i]?.masked ?? "value (write-only)"}
            value={row.value}
            onChange={(e) => onChange(rows.map((r, j) => (j === i ? { ...r, value: e.target.value } : r)))}
          />
          <Button variant="ghost" size="sm" onClick={() => onChange(rows.filter((_, j) => j !== i))}>
            <Icon icon={Delete02Icon} className="size-4" />
          </Button>
        </div>
      ))}
      <Button variant="outline" size="sm" onClick={() => onChange([...rows, { key: "", value: "" }])}>
        <Icon icon={Add01Icon} className="mr-1 size-3" /> Add header
      </Button>
    </div>
  );
}

function headersPayload(rows: HeaderDraft[]): Record<string, string> | undefined {
  const out: Record<string, string> = {};
  for (const r of rows) {
    if (r.key.trim() !== "" && r.value !== "") out[r.key.trim()] = r.value;
  }
  return Object.keys(out).length === 0 ? undefined : out;
}

export default function McpSection({ detail = null, onDetailChange }: SectionDetailProps) {
  const list = useCachedGet<{ servers: ServerRow[] }>(SETTINGS_PATHS.mcpServers);
  const rows = list.data?.servers ?? null;
  const reload = list.reload;

  const columns = useMemo<ColumnDef<ServerRow, any>[]>(
    () => [
      {
        accessorKey: "name",
        header: "Server",
        cell: ({ row }) => (
          <div className="flex min-w-0 items-center gap-3">
            <Icon icon={Plug01Icon} className="size-4 shrink-0 text-muted-foreground" />
            <FadeText className="font-medium">{row.original.name}</FadeText>
          </div>
        ),
      },
      {
        accessorKey: "url",
        header: "URL",
        cell: ({ row }) => (
          <FadeText className="block max-w-[320px] font-mono text-sm text-muted-foreground">
            {row.original.url}
          </FadeText>
        ),
      },
      {
        id: "status",
        header: "Status",
        cell: ({ row }) => <StatusBadge enabled={row.original.enabled} />,
      },
      {
        id: "tools",
        header: "Tools",
        cell: ({ row }) => <ToolCount serverId={row.original.id} />,
      },
      {
        accessorKey: "created_at",
        header: "Created",
        cell: ({ row }) => <span className="text-sm text-muted-foreground">{formatDay(row.original.created_at)}</span>,
      },
    ],
    [],
  );

  const view = rowDetailCodec.parse(detail);
  const open = (id: string | null) => onDetailChange(rowDetailCodec.format(id));

  if (view !== null && view !== "new" && view !== "authorize") {
    if (rows === null) {
      if (list.error)
        return (
          <p role="alert" className="text-sm text-destructive">
            {list.error}
          </p>
        );
      return (
        <div className="space-y-2">
          <SkeletonForm />
        </div>
      );
    }
    const server = rows.find((r) => r.id === view);
    if (!server) {
      return (
        <div>
          <PageHeader title="MCP servers" back={{ label: "MCP servers", onClick: () => open(null) }} />
          <p className="text-sm text-muted-foreground">This server no longer exists.</p>
        </div>
      );
    }
    return <McpDetail key={server.id} server={server} onChanged={reload} onBack={() => open(null)} />;
  }

  return (
    <div>
      <PageHeader
        title="MCP servers"
        description="Tools from your enabled MCP servers are available in your chats."
        actions={
          <Button size="sm" onClick={() => open("new")}>
            <Icon icon={Add01Icon} className="mr-1 size-4" /> Add server
          </Button>
        }
      />
      <GuildMcpServerBlock />
      {rows === null ? (
        list.error ? (
          <p className="text-sm text-destructive">{list.error}</p>
        ) : (
          <div className="space-y-2">
            <SkeletonRows rows={1} />
            <SkeletonRows rows={1} />
          </div>
        )
      ) : rows.length === 0 ? (
        <EmptyState
          icon={Plug01Icon}
          title="No MCP servers yet"
          hint="Add a streamable-HTTP MCP server; its tools are discovered per turn and declared to the model."
          action={
            <Button size="sm" onClick={() => open("new")}>
              <Icon icon={Add01Icon} className="mr-1 size-4" /> Add server
            </Button>
          }
        />
      ) : (
        <DataTable columns={columns} data={rows} onRowClick={(row) => open(row.id)} />
      )}
      <AddServerDialog
        open={view === "new" || view === "authorize"}
        authorizing={view === "authorize"}
        onOpenChange={(isOpen) => open(isOpen ? "new" : null)}
        onAuthorize={() => open("authorize")}
        onCreated={(server, probe) => {
          const { id } = server;
          updateCached<{ servers: ServerRow[] }>(SETTINGS_PATHS.mcpServers, (current) => ({
            servers: [...current.servers, server],
          }));
          if (probe) {
            setToolCount(id, probe.tools?.length);
          }
          reload();
          open(id);
        }}
      />
    </div>
  );
}

function GuildMcpServerBlock() {
  const info = useCachedGet<GuildMcpServerInfo>(SETTINGS_PATHS.guildMcpServer);
  const pushedClients = useGuildMcpServerClients();
  const data = info.data;
  const [revoking, setRevoking] = useState<string | null>(null);

  const copy = async (value: string, message: string) => {
    try {
      await navigator.clipboard.writeText(value);
      toast.success(message);
    } catch {
      toast.error("Could not copy to clipboard");
    }
  };

  const revoke = async (client: GuildMcpClient) => {
    setRevoking(client.id);
    try {
      await revokeGuildMcpClient(client.id);
      toast.success("Client revoked", { description: client.client_name });
    } catch (e) {
      toast.error("Could not revoke client", { description: e instanceof Error ? e.message : String(e) });
    } finally {
      setRevoking(null);
    }
  };

  const snippet = data ? JSON.stringify({ mcpServers: { guild: { type: "http", url: data.endpoint_url } } }) : "";
  const clients = pushedClients.clients ?? data?.clients ?? [];

  return (
    <section className="mb-6 rounded-lg border border-border">
      <div className="border-b border-border px-4 py-2 text-sm font-medium">Guild MCP server</div>
      {data === null ? (
        info.error ? (
          <p role="alert" className="px-4 py-3 text-sm text-destructive">
            {info.error}
          </p>
        ) : (
          <div className="px-4 py-3">
            <SkeletonRows rows={2} />
          </div>
        )
      ) : (
        <div className="space-y-4 px-4 py-3">
          <div className="space-y-1.5">
            <div className="text-sm font-medium">Endpoint</div>
            <div className="flex items-center gap-2">
              <FadeText className="min-w-0 flex-1 font-mono text-sm text-muted-foreground" title={data.endpoint_url}>
                {data.endpoint_url}
              </FadeText>
              <Button
                variant="ghost"
                size="sm"
                aria-label="Copy endpoint URL"
                onClick={() => void copy(data.endpoint_url, "Endpoint URL copied")}
              >
                <Icon icon={Copy01Icon} className="size-3.5" />
              </Button>
            </div>
          </div>
          <div className="space-y-1.5">
            <div className="flex items-center justify-between gap-2">
              <span className="text-sm font-medium">Generic MCP client config</span>
              <Button
                variant="ghost"
                size="sm"
                aria-label="Copy generic client config"
                onClick={() => void copy(snippet, "Client config copied")}
              >
                <Icon icon={Copy01Icon} className="mr-1 size-3.5" /> Copy
              </Button>
            </div>
            <pre className="whitespace-pre-wrap break-all rounded-md border border-border bg-muted/30 px-3 py-2 font-mono text-sm text-muted-foreground">
              {snippet}
            </pre>
          </div>
          <p className="text-sm text-muted-foreground">
            Clients authenticate with Guild OAuth: the client opens a browser and you approve access.
          </p>
          <div className="space-y-2">
            <div className="text-sm font-medium">Connected clients</div>
            {clients.length === 0 ? (
              <p className="text-sm text-muted-foreground">No external clients are connected.</p>
            ) : (
              <ul className="divide-y divide-border rounded-md border border-border">
                {clients.map((client) => (
                  <li key={client.id} className="flex items-center justify-between gap-3 px-3 py-2">
                    <div className="min-w-0">
                      <FadeText className="text-sm font-medium" title={client.client_name}>
                        {client.client_name}
                      </FadeText>
                      <span className="text-sm text-muted-foreground">
                        Last used {client.last_used_at ? formatDay(client.last_used_at) : "never"}
                      </span>
                    </div>
                    <Button
                      variant="outline"
                      size="sm"
                      disabled={revoking === client.id}
                      onClick={() => void revoke(client)}
                    >
                      Revoke
                    </Button>
                  </li>
                ))}
              </ul>
            )}
          </div>
        </div>
      )}
    </section>
  );
}

function AddServerDialog({
  open,
  authorizing,
  onOpenChange,
  onAuthorize,
  onCreated,
}: {
  open: boolean;
  authorizing: boolean;
  onOpenChange: (open: boolean) => void;
  onAuthorize: () => void;
  onCreated: (server: ServerRow, probe?: ProbeResult) => void;
}) {
  const [url, setUrl] = useState("");
  const [headers, setHeaders] = useState<HeaderDraft[]>([]);
  const [busy, setBusy] = useState(false);

  const [authorizationUrl, setAuthorizationUrl] = useState<string | null>(null);
  const [completion, setCompletion] = useState("");
  const [manual, setManual] = useState(false);

  const reset = () => {
    setAuthorizationUrl(null);
    setCompletion("");
    setManual(false);
    setUrl("");
    setHeaders([]);
  };

  const createServer = async (url: string) => {
    return createMcpServer<{ server: ServerRow; probe?: ProbeResult }>({
      url,
      headers: manual ? headersPayload(headers) : undefined,
    });
  };

  const finish = async () => {
    const epoch = currentCacheEpoch();
    setBusy(true);
    try {
      if (authorizing) {
        const { server, probe: verified } = await completeMcpOAuth<{ server: ServerRow; probe: ProbeResult }>(
          completion.trim(),
        );
        if (cacheEpochChanged(epoch)) return;
        toast.success("MCP server connected", { description: server.name });
        reset();
        onCreated(server, verified);
        return;
      }
      const parsed = new URL(url);
      if (!manual && parsed.protocol === "https:") {
        const result = await startMcpOAuth({ url: parsed.href });
        if (cacheEpochChanged(epoch)) return;
        if (result.authorizationUrl !== null) {
          setAuthorizationUrl(result.authorizationUrl);
          onAuthorize();
          openExternal(result.authorizationUrl, { link: true });
          return;
        }
      }
      const { server, probe: verified } = await createServer(parsed.href);
      if (cacheEpochChanged(epoch)) return;
      toast.success("MCP server added", { description: server.name });
      reset();
      onCreated(server, verified);
    } catch (e) {
      toast.error("Could not add server", { description: e instanceof Error ? e.message : String(e) });
    } finally {
      setBusy(false);
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(v) => {
        if (!v) reset();
        onOpenChange(v);
      }}
    >
      <DialogContent>
        <DialogHeader>
          <DialogTitle>Add MCP server</DialogTitle>
          <DialogDescription>
            A streamable-HTTP MCP server. Private/loopback IP addresses are rejected unless the server allows them.
          </DialogDescription>
        </DialogHeader>
        <div className="space-y-4">
          {!authorizing ? (
            <>
              <Field label="URL" hint="HTTP or HTTPS MCP endpoint.">
                <Input
                  value={url}
                  onChange={(e) => setUrl(e.target.value)}
                  placeholder="https://mcp.example.test/mcp"
                />
              </Field>
              <label className="flex items-center gap-2 text-sm">
                <input type="checkbox" checked={manual} onChange={(event) => setManual(event.target.checked)} />
                Configure connection manually
              </label>
              {manual && (
                <Field label="Headers" hint="Optional for servers that allow anonymous access.">
                  <HeaderEditor rows={headers} onChange={setHeaders} />
                </Field>
              )}
            </>
          ) : (
            <div className="space-y-2">
              <p role="status" className="text-sm">
                Authorize in your browser, then paste the one-time code here.
              </p>
              {authorizationUrl !== null && (
                <Button variant="outline" onClick={() => openExternal(authorizationUrl, { link: true })}>
                  Open authorization page
                </Button>
              )}
              <Field label="One-time code">
                <Input value={completion} onChange={(event) => setCompletion(event.target.value)} autoComplete="off" />
              </Field>
            </div>
          )}
          <div className="flex justify-end">
            <Button disabled={busy || (authorizing ? completion.trim() === "" : url.trim() === "")} onClick={finish}>
              {authorizing ? "Finish connecting" : "Connect"}
            </Button>
          </div>
        </div>
      </DialogContent>
    </Dialog>
  );
}

function McpDetail({ server, onChanged, onBack }: { server: ServerRow; onChanged: () => void; onBack: () => void }) {
  const [name, setName] = useState(server.name);
  const [url, setUrl] = useState(server.url);
  const [enabled, setEnabled] = useState(server.enabled);
  const [headers, setHeaders] = useState<HeaderDraft[]>([]);
  const { data: probe, error, reload } = useCachedGet<ProbeResult>(mcpServerToolsPath(server.id));
  useEffect(() => {
    setName(server.name);
    setUrl(server.url);
    setEnabled(server.enabled);
    setHeaders([]);
  }, [server.id]);
  useEffect(() => {
    setEnabled(server.enabled);
  }, [server.enabled]);
  useEffect(() => {
    if (probe !== null) setToolCount(server.id, probe.ok ? probe.tools?.length : undefined);
  }, [probe, server.id]);
  const [busy, setBusy] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [deleteOpen, setDeleteOpen] = useState(false);

  const isDirty = name !== server.name || url !== server.url || headers.length > 0;

  const revert = () => {
    setName(server.name);
    setUrl(server.url);
    setHeaders([]);
  };

  const toggleEnabled = async (nextEnabled: boolean) => {
    const prev = enabled;
    setEnabled(nextEnabled);
    setBusy(true);
    try {
      await updateMcpServer(server.id, { enabled: nextEnabled });
      toast.success(nextEnabled ? "Enabled" : "Disabled", { description: server.name });
      onChanged();
    } catch (e) {
      setEnabled(prev);
      toast.error("Update failed", { description: e instanceof Error ? e.message : String(e) });
    } finally {
      setBusy(false);
    }
  };

  const save = async () => {
    setBusy(true);
    try {
      await updateMcpServer(server.id, {
        name,
        url,
        ...(headers.length > 0 ? { headers: headersPayload(headers) } : {}),
      });
      setHeaders([]);
      reload();
      toast.success("Saved", { description: name });
      onChanged();
    } catch (e) {
      toast.error("Save failed", { description: e instanceof Error ? e.message : String(e) });
    } finally {
      setBusy(false);
    }
  };

  const remove = async () => {
    if (deleting) return;
    setDeleting(true);
    try {
      await deleteMcpServer(server.id);
      setDeleteOpen(false);
      toast.success("MCP server deleted", { description: server.name });
      onChanged();
      onBack();
    } catch (e) {
      toast.error("Delete failed", { description: e instanceof Error ? e.message : String(e) });
    } finally {
      setDeleting(false);
    }
  };

  return (
    <div>
      <PageHeader
        title={server.name}
        back={{ label: "MCP servers", onClick: onBack }}
        description={
          <FadeText className="block " title={server.url}>
            {server.url}
          </FadeText>
        }
        actions={
          <div className="flex items-center gap-2">
            <label className="flex items-center gap-2 text-sm">
              <input
                type="checkbox"
                className="size-4 accent-foreground"
                checked={enabled}
                disabled={busy}
                onChange={(e) => {
                  void toggleEnabled(e.target.checked);
                }}
              />
              <span className="text-muted-foreground">Enabled</span>
            </label>
            <Button variant="destructive" size="sm" onClick={() => setDeleteOpen(true)}>
              <Icon icon={Delete02Icon} className="mr-1 size-4" /> Delete
            </Button>
          </div>
        }
      />
      <div className="space-y-4">
        <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
          <Field label="Name" hint="Use lowercase letters, numbers, underscores or hyphens.">
            <Input value={name} onChange={(e) => setName(e.target.value)} />
          </Field>
          <Field label="URL">
            <Input value={url} disabled={server.oauth} onChange={(e) => setUrl(e.target.value)} />
          </Field>
        </div>
        {!server.oauth && (
          <Field
            label="Headers"
            hint={
              server.headers.length > 0
                ? `Stored: ${server.headers.map((h) => `${h.name}=${h.masked}`).join(", ")} — leave empty to keep them.`
                : "Optional; values are encrypted at rest and write-only."
            }
          >
            <HeaderEditor rows={headers} previews={server.headers} onChange={setHeaders} />
          </Field>
        )}
        <div className="flex justify-end gap-2">
          {isDirty && (
            <Button variant="outline" size="sm" disabled={busy} onClick={revert}>
              Revert
            </Button>
          )}
          <Button size="sm" disabled={busy || !isDirty} onClick={() => void save()}>
            Save changes
          </Button>
        </div>

        <div className="rounded-lg border border-border">
          <div className="border-b border-border px-4 py-2 text-sm font-medium">Tools</div>
          {error || probe?.ok === false ? (
            <p role="alert" className="break-words px-4 py-3 text-sm text-destructive">
              {error ?? probe?.error}
            </p>
          ) : probe === null ? (
            <p role="status" className="px-4 py-3 text-sm text-muted-foreground">
              Loading tools…
            </p>
          ) : (probe.tools?.length ?? 0) === 0 ? (
            <p className="px-4 py-3 text-sm text-muted-foreground">The server declares no tools.</p>
          ) : (
            <ul className="divide-y divide-border">
              {probe.tools?.map((tool) => (
                <li key={tool.name} className="min-w-0 px-4 py-2">
                  <FadeText as="div" className="font-mono text-sm" title={tool.name}>
                    {tool.name}
                  </FadeText>
                  {tool.description && (
                    <details name={`mcp-tools-${server.id}`} className="group">
                      <summary className="flex cursor-pointer list-none items-start gap-1.5 rounded-sm text-sm text-muted-foreground hover:text-foreground focus-visible:outline focus-visible:outline-ring [&::-webkit-details-marker]:hidden">
                        <Icon
                          icon={ArrowRight01Icon}
                          aria-hidden="true"
                          className="mt-0.5 size-3.5 shrink-0 group-open:rotate-90"
                        />
                        <FadeText className="min-w-0 group-open:whitespace-pre-wrap group-open:break-words">
                          {tool.description}
                        </FadeText>
                      </summary>
                    </details>
                  )}
                </li>
              ))}
            </ul>
          )}
        </div>
      </div>

      <AlertDialog
        open={deleteOpen}
        onOpenChange={(open) => {
          if (!deleting) setDeleteOpen(open);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete {server.name}?</AlertDialogTitle>
            <AlertDialogDescription>Its tools stop being offered in your chats immediately.</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deleting}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={deleting}
              onClick={(e) => {
                e.preventDefault();
                void remove();
              }}
            >
              {deleting ? "Deleting…" : "Delete"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
