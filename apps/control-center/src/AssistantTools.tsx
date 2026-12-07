import { useEffect, useState } from "react";
import { Check, ChevronDown, Network, Plug, RefreshCw, Server, ShieldCheck } from "lucide-react";
import { Badge } from "@guild/ui/components/badge";
import { Button } from "@guild/ui/components/button";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuLabel, DropdownMenuSeparator, DropdownMenuTrigger } from "@guild/ui/components/dropdown-menu";
import { Input } from "@guild/ui/components/input";
import { PageHeader } from "../../desktop/src/components/page-header";
import { getAssistantToolCatalog, setAssistantTools, type inspectAssistant } from "../../desktop/src/lib/api/settings";

type Agent = Awaited<ReturnType<typeof inspectAssistant>>;
const GUILD_TOOLS = "guild:tools";

type CatalogEntry = Awaited<ReturnType<typeof getAssistantToolCatalog>>["servers"][number];

function serverTitle(name: string, source?: string) {
  if (name === GUILD_TOOLS) return "Guild tools";
  if (source === "Agent Gateway") return "Organization tools";
  return name;
}

type AgentSection = "tools" | "overview" | "hooks";

export function AssistantTabs({ view, onChange }: { view: AgentSection; onChange: (view: AgentSection) => void }) {
  const tabs = [{ id: "tools", label: "Tools" }, { id: "overview", label: "Overview" }, { id: "hooks", label: "Hooks" }] as const;
  return (
    <nav aria-label="Agent sections" className="mb-5 flex gap-4 border-b border-border">
      {tabs.map(({ id, label }) => (
        <button key={id} type="button" aria-current={id === view ? "page" : undefined}
          onClick={id === view ? undefined : () => onChange(id)}
          className="border-b-2 border-transparent px-1 pb-2 pt-1 text-sm text-muted-foreground hover:text-foreground aria-[current=page]:border-primary aria-[current=page]:font-semibold aria-[current=page]:text-foreground">
          {label}
        </button>
      ))}
    </nav>
  );
}

export function AssistantTools({ agent, server, onOpenServer, onBack, onSectionChange, onSaved }: {
  agent: Agent;
  server: string | null;
  onOpenServer: (server?: string) => void;
  onBack: () => void;
  onSectionChange: (view: AgentSection) => void;
  onSaved: (agent: Agent) => void;
}) {
  const [catalog, setCatalog] = useState<CatalogEntry[]>([]);
  const [version, setVersion] = useState(0);
  const [discovering, setDiscovering] = useState(true);
  const [discoveryError, setDiscoveryError] = useState("");

  useEffect(() => {
    let active = true;
    void getAssistantToolCatalog().then(
      ({ servers }) => { if (active) setCatalog(servers); },
      (cause: unknown) => { if (active) setDiscoveryError(String(cause)); },
    ).finally(() => { if (active) setDiscovering(false); });
    return () => { active = false; };
  }, [version]);

  const bindings = agent.tools.flatMap(({ mcp }) => mcp?.server?.name && !agent.guildToolServers.includes(mcp.server.name)
    ? [{ ...mcp, name: mcp.server.name }] : []);
  if (agent.guildTools.length && agent.guildProvisioned) bindings.push({
    name: GUILD_TOOLS, server: { name: GUILD_TOOLS }, tools: agent.guildTools,
  });
  const names = [...new Set([...bindings.map(({ name }) => name), ...catalog.map(({ name }) => name)])]
    .filter((name) => agent.guildProvisioned || name !== GUILD_TOOLS);
  const entries = names.map((name) => {
    const entry = catalog.find((item) => item.name === name);
    const attached = bindings.filter((binding) => binding.name === name);
    return { name, entry, attached, title: entry?.tools || attached.length ? serverTitle(name, entry?.source) : name };
  });
  const selected = entries.find(({ name }) => name === (server ?? GUILD_TOOLS));

  return (
    <section>
      <PageHeader title={agent.displayName ?? agent.target} description="Choose the tools this Agent can use."
        back={{ label: "Agents", onClick: onBack }}
        actions={<Button size="sm" variant="outline" disabled={discovering} onClick={() => {
            setDiscoveryError("");
            setDiscovering(true);
            setVersion((value) => value + 1);
          }}><RefreshCw className={discovering ? "animate-spin" : undefined} /> {discovering ? "Refreshing…" : "Refresh catalog"}</Button>} />
      <AssistantTabs view="tools" onChange={onSectionChange} />
      {discoveryError && <p role="alert" className="mb-4 text-sm text-destructive">{discoveryError}</p>}
      {!agent.guildProvisioned && <p className="mb-4 text-sm text-muted-foreground">This Agent’s tool bindings are managed in kagent.</p>}
      <div className="mb-4 flex flex-wrap items-center gap-2.5">
        <span className="text-sm font-medium">Tool source</span>
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button size="sm" variant="outline" aria-label="Tool source" disabled={!entries.length} className="max-w-full justify-between">
              <span className="truncate">{selected?.title ?? (discovering ? "Loading sources…" : "Select a source")}</span>
              <ChevronDown />
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="start" className="max-h-[60vh] w-72 overflow-y-auto">
            {(["Attached", "Available", "Discovery unavailable"] as const).map((group) => {
              const rows = entries.filter(({ attached, entry }) =>
                (attached.length ? "Attached" : entry?.tools != null ? "Available" : "Discovery unavailable") === group)
                .sort((a, b) => a.title.localeCompare(b.title));
              if (!rows.length) return null;
              return <div key={group}>
                {group !== "Attached" && <DropdownMenuSeparator />}
                <DropdownMenuLabel className="text-xs text-muted-foreground">{group}</DropdownMenuLabel>
                {rows.map(({ name, title, entry, attached }) => {
                  const Icon = name === GUILD_TOOLS ? Plug : entry?.source === "Agent Gateway" ? Network : Server;
                  const count = attached.reduce((total, item) => total + (item.tools?.length ?? 0), 0);
                  const status = attached.length
                    ? attached.some(({ tools }) => !tools?.length) ? "All tools attached" : `${count} attached`
                    : entry?.tools ? `${entry.tools.length} tools` : "Catalog unavailable";
                  return <DropdownMenuItem key={name} role="menuitemradio" aria-checked={selected?.name === name}
                    onSelect={() => onOpenServer(name)}>
                    <Icon className="size-4 shrink-0 text-muted-foreground" />
                    <span className="min-w-0 flex-1">
                      <span className="block truncate font-medium">{title}</span>
                      <span className="block text-xs text-muted-foreground">{status}{entry ? ` · ${entry.source}` : ""}</span>
                    </span>
                    {selected?.name === name && <Check className="size-4 shrink-0" />}
                  </DropdownMenuItem>;
                })}
              </div>;
            })}
          </DropdownMenuContent>
        </DropdownMenu>
      </div>
      {selected ? (
        <ServerTools key={selected.name} agent={agent} name={selected.name} title={selected.title}
          entry={selected.entry} bindings={selected.attached} onSaved={onSaved} discovering={discovering} />
      ) : (
        <p className="console-panel px-5 py-6 text-sm text-muted-foreground">
          {discovering ? "Loading tool sources…" : entries.length ? "Select a tool source to see its tools." : "No tool sources found."}
        </p>
      )}
      <p className="mt-4 text-xs text-muted-foreground">
        Attached tools come from the AgentTemplate. Catalogs come from kagent discovery and the configured Agent Gateway endpoint.
      </p>
    </section>
  );
}

function ServerTools({ agent, name, title, entry, bindings, onSaved, discovering }: {
  agent: Agent;
  name: string;
  title: string;
  entry?: CatalogEntry;
  bindings: NonNullable<Agent["tools"][number]["mcp"]>[];
  onSaved: (agent: Agent) => void;
  discovering: boolean;
}) {
  const [draft, setDraft] = useState<Set<string>>();
  const [filter, setFilter] = useState("");
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const [saved, setSaved] = useState(false);
  const available = entry?.tools ?? [];
  const attached = bindings.some(({ tools }) => !tools?.length) ? available.map((tool) => tool.name)
    : [...new Set(bindings.flatMap(({ tools }) => tools ?? []))];
  const chosen = draft ?? new Set(attached);
  const editable = agent.guildProvisioned && bindings.length <= 1 && entry?.tools != null;
  const changed = chosen.size !== attached.length || attached.some((tool) => !chosen.has(tool));
  const known = new Set(available.map(({ name }) => name));
  const tools = [...available, ...attached.filter((name) => !known.has(name)).map((name) => ({ name, description: "Missing from the current catalog", requireApproval: false }))]
    .filter(({ name, description }) => `${name} ${description ?? ""}`.toLowerCase().includes(filter.trim().toLowerCase()));

  return (
    <div className="console-panel">
      <div className="console-panel-heading flex flex-wrap items-start gap-3">
        <span className="flex size-10 shrink-0 items-center justify-center rounded-lg bg-muted text-foreground">
          {name === GUILD_TOOLS ? <Plug className="size-5" /> : entry?.source === "Agent Gateway" ? <Network className="size-5" /> : <Server className="size-5" />}
        </span>
        <div className="min-w-0 flex-1">
          <h2 className="break-words">{title}</h2>
          <p className="break-words text-xs font-normal text-muted-foreground">{name === GUILD_TOOLS ? "Project access on a paired machine" : title === name ? entry?.source ?? "MCP server" : entry?.source}</p>
        </div>
        <Badge variant="secondary">{bindings.length ? "Attached" : "Available"}</Badge>
      </div>
      {bindings.some(({ requireApproval }) => requireApproval) && (
        <p className="flex items-center gap-2 px-4 pt-3 text-sm text-muted-foreground sm:px-5">
          <ShieldCheck className="size-4" /> Approval required
        </p>
      )}
      <div className="console-toolbar justify-between">
        <Input type="search" aria-label="Search tools" placeholder="Search tools…" value={filter}
          onChange={(event) => setFilter(event.currentTarget.value)} className="max-w-sm" />
        <span className="text-xs tabular-nums text-muted-foreground">{chosen.size} selected</span>
      </div>
      {editable && available.length > 0 && <div className="flex flex-wrap gap-1 px-3 py-1 sm:px-4">
        <Button size="sm" variant="ghost" disabled={saving || !tools.some(({ name }) => known.has(name) && !chosen.has(name))}
          onClick={() => {
            setSaved(false);
            setDraft(new Set([...chosen, ...tools.filter(({ name }) => known.has(name)).map(({ name }) => name)]));
          }}>{filter ? "Select matches" : "Select all"}</Button>
        <Button size="sm" variant="ghost" disabled={saving || !chosen.size} onClick={() => {
          setSaved(false);
          setDraft(new Set());
        }}>Clear selection</Button>
      </div>}
      {entry?.tools == null && <p className="px-4 py-3 text-sm text-muted-foreground sm:px-5">
        {discovering ? "Loading tools…" : "Discovery is unavailable. Existing tool bindings are shown below when their names are known."}
      </p>}
      {bindings.length > 1 && <p className="px-4 py-3 text-sm text-muted-foreground sm:px-5">This server has multiple bindings. Manage them in kagent.</p>}
      <ul className="max-h-[55vh] divide-y divide-border overflow-y-auto">
        {tools.map(({ name, description, requireApproval }) => (
          <li key={name}>
            <label className="flex min-w-0 items-start gap-3 px-4 py-3 hover:bg-muted/40 sm:px-5">
              <input type="checkbox" className="mt-1 size-4 shrink-0 accent-primary"
                checked={chosen.has(name)} disabled={!editable || saving || (!known.has(name) && !chosen.has(name))}
                onChange={(event) => {
                  const next = new Set(chosen);
                  if (event.currentTarget.checked) next.add(name); else next.delete(name);
                  setSaved(false);
                  setDraft(next);
                }} />
              <span className="min-w-0 flex-1 break-words">
                <span className="block text-sm font-medium">{name}</span>
                {description && <span className="mt-0.5 block whitespace-pre-line text-xs text-muted-foreground">{description}</span>}
              </span>
              {requireApproval && <Badge variant="secondary" className="shrink-0"><ShieldCheck className="mr-1 size-3" /> Approval required</Badge>}
            </label>
          </li>
        ))}
      </ul>
      {!tools.length && entry?.tools != null && <p className="px-4 py-6 text-sm text-muted-foreground sm:px-5">
        {filter ? "No matching tools." : "This server returned no tools."}
      </p>}
      {(editable || error) && <div className="console-panel-footer">
        {error && <p role="alert" className="mr-auto text-sm text-destructive">{error}</p>}
        {saved && <p role="status" className="mr-auto flex items-center gap-1.5 text-sm text-muted-foreground"><Check className="size-4" /> Saved</p>}
        {changed && <Button size="sm" variant="ghost" disabled={saving} onClick={() => { setDraft(undefined); setError(""); }}>Reset</Button>}
        <Button size="sm" disabled={!editable || !changed || saving || [...chosen].some((tool) => !known.has(tool))} onClick={() => {
          setSaving(true);
          setError("");
          setSaved(false);
          void setAssistantTools(agent.uid, name, [...chosen]).then((updated) => {
            onSaved(updated);
            setDraft(undefined);
            setSaved(true);
          }).catch((cause: unknown) => setError(String(cause))).finally(() => setSaving(false));
        }}>{saving ? "Saving…" : "Save tools"}</Button>
      </div>}
    </div>
  );
}
