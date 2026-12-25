import { useEffect, useMemo, useState } from "react";
import {
  AlertCircleIcon,
  ArrowDown01Icon,
  InformationCircleIcon,
  Plug01Icon,
  RefreshIcon,
  Search01Icon,
  ServerStack01Icon,
  Share08Icon,
  ShieldCheckIcon,
  SquareLock02Icon,
  Tick02Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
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
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import { EmptyState } from "@guild/ui/components/empty-state";
import { Input } from "@guild/ui/components/input";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import { stripMarkdown } from "@guild/ui/lib/strip-markdown";
import { getAssistantToolCatalog, setAssistantTools, type inspectAssistant } from "../../lib/api/settings";
import { FadeText } from "@guild/ui/components/fade-text";

type Agent = Awaited<ReturnType<typeof inspectAssistant>>;
const GUILD_TOOLS = "guild:tools";

type CatalogEntry = Awaited<ReturnType<typeof getAssistantToolCatalog>>["servers"][number];

function serverTitle(name: string, source?: string) {
  if (name === GUILD_TOOLS) return "Guild tools";
  if (source === "Agent Gateway") return "Organization tools";
  return name;
}

function serverSubtitle(name: string, title: string, source?: string) {
  if (name === GUILD_TOOLS) return "Project access on a paired machine";
  if (title === name) return source ?? "MCP server";
  return source ? `${source} · ${name}` : name;
}

export type AgentSection = "overview" | "tools" | "hooks";

export function countAttachedTools(agent: Agent): { sources: number; tools: number; hasWildcard: boolean } {
  const mcpBindings = agent.tools.flatMap(({ mcp }) =>
    mcp?.server?.name && !agent.guildToolServers.includes(mcp.server.name) ? [mcp] : [],
  );
  const sourceNames = new Set(mcpBindings.map((item) => item.server!.name!));
  if (agent.guildTools.length && agent.guildProvisioned) sourceNames.add(GUILD_TOOLS);
  let tools = agent.guildProvisioned ? agent.guildTools.length : 0;
  let hasWildcard = false;
  for (const binding of mcpBindings) {
    if (!binding.tools?.length) hasWildcard = true;
    else tools += binding.tools.length;
  }
  return { sources: sourceNames.size, tools, hasWildcard };
}

export function AssistantTabs({
  view,
  onChange,
  toolSummary,
  hooksCount,
}: {
  view: AgentSection;
  onChange: (view: AgentSection) => void;
  toolSummary?: { sources: number; tools: number; hasWildcard: boolean };
  hooksCount?: { enabled: number; total: number } | null;
}) {
  const tabs: { id: AgentSection; label: string; count?: string }[] = [
    { id: "overview", label: "Overview" },
    {
      id: "tools",
      label: "Tools",
      count: toolSummary
        ? toolSummary.hasWildcard
          ? `${toolSummary.sources} sources`
          : String(toolSummary.tools)
        : undefined,
    },
    {
      id: "hooks",
      label: "Hooks",
      count: hooksCount ? `${hooksCount.enabled}/${hooksCount.total}` : undefined,
    },
  ];
  return (
    <nav aria-label="Agent sections" className="mt-3 -mb-1.5 flex gap-5">
      {tabs.map(({ id, label, count }) => {
        const active = id === view;
        return (
          <button
            key={id}
            type="button"
            aria-current={active ? "page" : undefined}
            onClick={active ? undefined : () => onChange(id)}
            className="inline-flex items-center gap-2 border-b-2 border-transparent px-0.5 pb-2.5 pt-1 text-sm text-muted-foreground outline-none transition-colors hover:text-foreground focus-visible:text-foreground aria-[current=page]:border-primary aria-[current=page]:font-semibold aria-[current=page]:text-foreground"
          >
            <span>{label}</span>
            {count !== undefined && (
              <span
                className={`rounded-full px-1.5 py-0.5 text-sm tabular-nums ${
                  active ? "bg-primary/10 text-primary" : "bg-muted text-muted-foreground"
                }`}
              >
                {count}
              </span>
            )}
          </button>
        );
      })}
    </nav>
  );
}

type SourceGroup = "Attached" | "Available" | "Unavailable";

interface SourceItem {
  name: string;
  title: string;
  entry?: CatalogEntry;
  attached: NonNullable<Agent["tools"][number]["mcp"]>[];
  group: SourceGroup;
}

export function AssistantTools({
  agent,
  server,
  onOpenServer,
  onSaved,
}: {
  agent: Agent;
  server: string | null;
  onOpenServer: (server?: string) => void;
  onSaved: (agent: Agent) => void;
}) {
  const [catalog, setCatalog] = useState<CatalogEntry[]>([]);
  const [version, setVersion] = useState(0);
  const [discovering, setDiscovering] = useState(true);
  const [discoveryError, setDiscoveryError] = useState("");
  const [sourceSearch, setSourceSearch] = useState("");
  const [hasUnsaved, setHasUnsaved] = useState(false);
  const [pendingSwitch, setPendingSwitch] = useState<string | null>(null);

  useEffect(() => {
    let active = true;
    void getAssistantToolCatalog()
      .then(
        ({ servers }) => {
          if (active) setCatalog(servers);
        },
        (cause: unknown) => {
          if (active) setDiscoveryError(cause instanceof Error ? cause.message : String(cause));
        },
      )
      .finally(() => {
        if (active) setDiscovering(false);
      });
    return () => {
      active = false;
    };
  }, [version]);

  const entries = useMemo<SourceItem[]>(() => {
    const bindings = agent.tools.flatMap(({ mcp }) =>
      mcp?.server?.name && !agent.guildToolServers.includes(mcp.server.name) ? [{ ...mcp, name: mcp.server.name }] : [],
    );
    if (agent.guildTools.length && agent.guildProvisioned) {
      bindings.push({
        name: GUILD_TOOLS,
        server: { name: GUILD_TOOLS },
        tools: agent.guildTools,
      });
    }
    const names = [...new Set([...bindings.map(({ name }) => name), ...catalog.map(({ name }) => name)])].filter(
      (name) => agent.guildProvisioned || name !== GUILD_TOOLS,
    );
    return names
      .map((name) => {
        const entry = catalog.find((item) => item.name === name);
        const attached = bindings.filter((binding) => binding.name === name);
        const group: SourceGroup = attached.length ? "Attached" : entry?.tools != null ? "Available" : "Unavailable";
        return {
          name,
          entry,
          attached,
          group,
          title: entry?.tools || attached.length ? serverTitle(name, entry?.source) : name,
        };
      })
      .sort((a, b) => {
        if (a.name === GUILD_TOOLS && b.name !== GUILD_TOOLS) return -1;
        if (b.name === GUILD_TOOLS && a.name !== GUILD_TOOLS) return 1;
        return a.title.localeCompare(b.title);
      });
  }, [agent, catalog]);

  const defaultEntry =
    entries.find((item) => item.name === GUILD_TOOLS) ??
    entries.find((item) => item.group === "Attached") ??
    entries.find((item) => item.group === "Available") ??
    entries[0];

  const selected = server ? entries.find((item) => item.name === server) : defaultEntry;

  const filteredSources = useMemo(() => {
    const needle = sourceSearch.trim().toLowerCase();
    if (!needle) return entries;
    return entries.filter(({ name, title, entry }) =>
      `${name} ${title} ${entry?.source ?? ""}`.toLowerCase().includes(needle),
    );
  }, [entries, sourceSearch]);

  const attachedCount = entries.filter((item) => item.group === "Attached").length;

  const requestSwitch = (nextName: string) => {
    if (selected?.name === nextName) return;
    if (hasUnsaved) {
      setPendingSwitch(nextName);
      return;
    }
    onOpenServer(nextName);
  };

  const refreshCatalog = () => {
    setDiscoveryError("");
    setDiscovering(true);
    setVersion((value) => value + 1);
  };

  const sourceBadgeText = (item: SourceItem) => {
    if (item.attached.length) {
      if (item.attached.some(({ tools }) => !tools?.length)) return "All";
      return String(item.attached.reduce((total, binding) => total + (binding.tools?.length ?? 0), 0));
    }
    if (item.entry?.tools) return String(item.entry.tools.length);
    return "—";
  };

  const renderSourceIcon = (item: SourceItem, className = "size-4 shrink-0") => {
    if (item.name === GUILD_TOOLS) return <Icon icon={Plug01Icon} className={className} />;
    if (item.entry?.source === "Agent Gateway") return <Icon icon={Share08Icon} className={className} />;
    return <Icon icon={ServerStack01Icon} className={className} />;
  };

  const groups: SourceGroup[] = ["Attached", "Available", "Unavailable"];

  return (
    <div className="space-y-4">
      {discoveryError && (
        <div
          role="alert"
          className="flex items-start gap-2.5 rounded-lg border border-destructive/30 bg-destructive/5 px-4 py-3 text-sm text-destructive"
        >
          <Icon icon={AlertCircleIcon} className="mt-0.5 size-4 shrink-0" />
          <span className="min-w-0 flex-1">{discoveryError}</span>
          <Button size="sm" variant="ghost" className="h-7 px-2 text-sm" onClick={refreshCatalog}>
            Retry
          </Button>
        </div>
      )}

      {!agent.guildProvisioned && (
        <div className="flex items-center gap-2.5 rounded-lg border border-border bg-muted/40 px-4 py-2.5 text-sm text-muted-foreground">
          <Icon icon={SquareLock02Icon} className="size-4 shrink-0" />
          <span>External agent: tool bindings are read-only here and managed in kagent.</span>
        </div>
      )}

      <div className="min-w-0 overflow-hidden rounded-xl border border-border bg-card">
        {/* Compact mobile/tablet source switcher (< lg) */}
        <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border bg-muted/20 px-4 py-3 lg:hidden">
          <div className="flex min-w-0 flex-1 items-center gap-2">
            <span className="shrink-0 text-sm font-medium text-muted-foreground">Source</span>
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button
                  size="sm"
                  variant="outline"
                  aria-label="Tool source"
                  disabled={!entries.length}
                  className="min-w-0 max-w-full justify-between"
                >
                  <span className="flex min-w-0 items-center gap-2">
                    {selected && renderSourceIcon(selected, "size-3.5 shrink-0 text-muted-foreground")}
                    <FadeText>{selected?.title ?? (discovering ? "Loading sources…" : "Select a source")}</FadeText>
                  </span>
                  <Icon icon={ArrowDown01Icon} className="size-3.5 shrink-0 opacity-60" />
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="start" className="max-h-[60vh] w-72 overflow-y-auto">
                {groups.map((group) => {
                  const rows = entries.filter((item) => item.group === group);
                  if (!rows.length) return null;
                  return (
                    <div key={group}>
                      {group !== "Attached" && <DropdownMenuSeparator />}
                      <DropdownMenuLabel className="text-sm text-muted-foreground">{group}</DropdownMenuLabel>
                      {rows.map((item) => (
                        <DropdownMenuItem
                          key={item.name}
                          role="menuitemradio"
                          aria-checked={selected?.name === item.name}
                          onSelect={() => requestSwitch(item.name)}
                        >
                          {renderSourceIcon(item, "size-4 shrink-0 text-muted-foreground")}
                          <span className="min-w-0 flex-1">
                            <FadeText className="block font-medium">{item.title}</FadeText>
                            <span className="block text-sm text-muted-foreground">
                              {item.attached.length
                                ? item.attached.some(({ tools }) => !tools?.length)
                                  ? "All tools attached"
                                  : `${sourceBadgeText(item)} attached`
                                : item.entry?.tools
                                  ? `${item.entry.tools.length} available`
                                  : "Catalog unavailable"}
                            </span>
                          </span>
                          {selected?.name === item.name && <Icon icon={Tick02Icon} className="size-4 shrink-0" />}
                        </DropdownMenuItem>
                      ))}
                    </div>
                  );
                })}
              </DropdownMenuContent>
            </DropdownMenu>
          </div>
          <Button size="sm" variant="outline" disabled={discovering} onClick={refreshCatalog}>
            <Icon icon={RefreshIcon} className={`size-3.5 ${discovering ? "animate-spin" : ""}`} />
            {discovering ? "Refreshing…" : "Refresh"}
          </Button>
        </div>

        {/* Unified split workbench */}
        <div className="grid min-h-[28rem] lg:grid-cols-[17.5rem_minmax(0,1fr)]">
          {/* Desktop source rail */}
          <aside aria-label="Tool sources" className="hidden flex-col border-r border-border bg-muted/15 lg:flex">
            <div className="flex min-h-[4.5rem] items-center justify-between gap-2 border-b border-border px-4 py-3">
              <div className="min-w-0">
                <div className="flex items-center gap-2">
                  <h2 className="text-sm font-semibold">Tool sources</h2>
                  {attachedCount > 0 && (
                    <span className="rounded-full bg-primary/10 px-1.5 py-0.5 text-sm font-medium tabular-nums text-primary">
                      {attachedCount} active
                    </span>
                  )}
                </div>
                <p className="mt-0.5 text-sm text-muted-foreground tabular-nums">
                  {entries.length} {entries.length === 1 ? "source" : "sources"} discovered
                </p>
              </div>
              <Button
                type="button"
                variant="ghost"
                size="icon"
                className="size-7 shrink-0 text-muted-foreground hover:text-foreground"
                aria-label="Refresh tool catalog"
                title="Refresh tool catalog"
                disabled={discovering}
                onClick={refreshCatalog}
              >
                <Icon icon={RefreshIcon} className={`size-3.5 ${discovering ? "animate-spin" : ""}`} />
              </Button>
            </div>

            {entries.length > 4 && (
              <div className="flex min-h-[3.25rem] items-center border-b border-border bg-muted/20 px-3 py-2">
                <div className="relative w-full">
                  <Icon
                    icon={Search01Icon}
                    className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground"
                  />
                  <Input
                    type="search"
                    aria-label="Filter tool sources"
                    placeholder="Filter sources…"
                    value={sourceSearch}
                    onChange={(event) => setSourceSearch(event.currentTarget.value)}
                    className="h-8 bg-background pl-8 text-sm"
                  />
                </div>
              </div>
            )}

            <div className="flex-1 overflow-y-auto p-2">
              {discovering && !entries.length ? (
                <SkeletonRows rows={4} />
              ) : !entries.length ? (
                <p className="px-3 py-6 text-center text-sm text-muted-foreground">No tool sources discovered.</p>
              ) : !filteredSources.length ? (
                <p className="px-3 py-6 text-center text-sm text-muted-foreground">No matching sources.</p>
              ) : (
                <div className="space-y-4">
                  {groups.map((group) => {
                    const rows = filteredSources.filter((item) => item.group === group);
                    if (!rows.length) return null;
                    return (
                      <div key={group}>
                        <p className="px-2 pb-1 text-sm font-semibold uppercase tracking-wider text-muted-foreground">
                          {group}
                        </p>
                        <ul className="space-y-0.5">
                          {rows.map((item) => {
                            const active = selected?.name === item.name;
                            return (
                              <li key={item.name}>
                                <button
                                  type="button"
                                  aria-current={active ? "page" : undefined}
                                  onClick={() => requestSwitch(item.name)}
                                  className={`flex w-full items-center gap-2.5 rounded-md px-2.5 py-2 text-left outline-none transition-colors focus-visible:ring-1 focus-visible:ring-ring ${
                                    active ? "bg-accent text-accent-foreground" : "text-foreground hover:bg-muted/60"
                                  } ${item.group === "Unavailable" && !active ? "opacity-70" : ""}`}
                                >
                                  <span
                                    className={`flex size-7 shrink-0 items-center justify-center rounded-md ${
                                      active ? "bg-background/80 text-primary" : "bg-muted text-muted-foreground"
                                    }`}
                                  >
                                    {renderSourceIcon(item, "size-3.5")}
                                  </span>
                                  <span className="min-w-0 flex-1">
                                    <span className="flex items-center gap-1.5">
                                      <FadeText className="text-sm font-medium">{item.title}</FadeText>
                                      {active && hasUnsaved && (
                                        <span
                                          className="size-1.5 shrink-0 rounded-full bg-amber-500"
                                          title="Unsaved changes"
                                        />
                                      )}
                                    </span>
                                    <FadeText className="block text-sm text-muted-foreground">
                                      {item.name === GUILD_TOOLS
                                        ? "Paired machine"
                                        : (item.entry?.source ?? "MCP server")}
                                    </FadeText>
                                  </span>
                                  <span
                                    className={`shrink-0 rounded-full px-1.5 py-0.5 text-sm font-medium tabular-nums ${
                                      item.attached.length
                                        ? "bg-emerald-500/15 text-emerald-700 dark:text-emerald-400"
                                        : "bg-muted text-muted-foreground"
                                    }`}
                                  >
                                    {sourceBadgeText(item)}
                                  </span>
                                </button>
                              </li>
                            );
                          })}
                        </ul>
                      </div>
                    );
                  })}
                </div>
              )}
            </div>
          </aside>

          {/* Right detail pane */}
          <div className="flex min-w-0 flex-col">
            {selected ? (
              <ServerTools
                key={selected.name}
                agent={agent}
                name={selected.name}
                title={selected.title}
                entry={selected.entry}
                bindings={selected.attached}
                onSaved={onSaved}
                discovering={discovering}
                onDirtyChange={setHasUnsaved}
              />
            ) : (
              <div className="flex flex-1 items-center justify-center p-6">
                <EmptyState
                  icon={Plug01Icon}
                  title={
                    discovering
                      ? "Discovering tool sources…"
                      : server
                        ? "Tool source not found"
                        : "No tool sources available"
                  }
                  hint={
                    discovering
                      ? "Querying kagent discovery and the configured Agent Gateway."
                      : server
                        ? `The tool source "${server}" is not attached to this agent or present in the current catalog.`
                        : "Configure MCP servers in kagent or the Agent Gateway to attach tools."
                  }
                  action={
                    !discovering && server && defaultEntry ? (
                      <Button size="sm" variant="outline" onClick={() => onOpenServer(defaultEntry.name)}>
                        Open {defaultEntry.title}
                      </Button>
                    ) : undefined
                  }
                  className="w-full max-w-md border-0 bg-transparent"
                />
              </div>
            )}
          </div>
        </div>
      </div>

      <p className="text-sm text-muted-foreground">
        Attached tools are persisted on the kagent AgentTemplate. Available catalogs are discovered from kagent and the
        configured Agent Gateway endpoint.
      </p>

      <AlertDialog open={pendingSwitch !== null} onOpenChange={(open) => !open && setPendingSwitch(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Discard unsaved tool changes?</AlertDialogTitle>
            <AlertDialogDescription>
              You have unsaved tool changes for {selected?.title}. Switching sources will discard those edits.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Keep editing</AlertDialogCancel>
            <AlertDialogAction
              onClick={() => {
                const target = pendingSwitch;
                setPendingSwitch(null);
                setHasUnsaved(false);
                if (target) onOpenServer(target);
              }}
            >
              Discard and switch
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}

function ToolCheckbox({
  checked,
  disabled,
  onChange,
}: {
  checked: boolean;
  disabled: boolean;
  onChange: (checked: boolean) => void;
}) {
  return (
    <span className="relative mt-0.5 inline-flex shrink-0 items-center justify-center">
      <input
        type="checkbox"
        className="peer sr-only"
        checked={checked}
        disabled={disabled}
        onChange={(event) => onChange(event.currentTarget.checked)}
      />
      <span
        aria-hidden="true"
        className={`flex size-4 items-center justify-center rounded-[4px] border transition-colors peer-focus-visible:ring-2 peer-focus-visible:ring-ring/60 peer-focus-visible:ring-offset-1 peer-focus-visible:ring-offset-background ${
          checked ? "border-primary bg-primary text-primary-foreground" : "border-input bg-background text-transparent"
        } ${disabled ? "opacity-50" : ""}`}
      >
        <Icon icon={Tick02Icon} className="size-3 stroke-[2.5]" />
      </span>
    </span>
  );
}

function ServerTools({
  agent,
  name,
  title,
  entry,
  bindings,
  onSaved,
  discovering,
  onDirtyChange,
}: {
  agent: Agent;
  name: string;
  title: string;
  entry?: CatalogEntry;
  bindings: NonNullable<Agent["tools"][number]["mcp"]>[];
  onSaved: (agent: Agent) => void;
  discovering: boolean;
  onDirtyChange: (dirty: boolean) => void;
}) {
  const [draft, setDraft] = useState<Set<string>>();
  const [filter, setFilter] = useState("");
  const [scope, setScope] = useState<"all" | "selected">("all");
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");

  const available = entry?.tools ?? [];
  const attached = useMemo(
    () =>
      bindings.some(({ tools }) => !tools?.length)
        ? available.map((tool) => tool.name)
        : [...new Set(bindings.flatMap(({ tools }) => tools ?? []))],
    [bindings, available],
  );
  const attachedSet = useMemo(() => new Set(attached), [attached]);
  const chosen = draft ?? attachedSet;
  const editable = agent.guildProvisioned && bindings.length <= 1 && entry?.tools != null;

  const addedCount = useMemo(() => [...chosen].filter((tool) => !attachedSet.has(tool)).length, [chosen, attachedSet]);
  const removedCount = useMemo(() => attached.filter((tool) => !chosen.has(tool)).length, [attached, chosen]);
  const changed = addedCount > 0 || removedCount > 0;

  useEffect(() => {
    onDirtyChange(changed);
    return () => onDirtyChange(false);
  }, [changed, onDirtyChange]);

  const known = useMemo(() => new Set(available.map(({ name: toolName }) => toolName)), [available]);

  const allTools = useMemo(
    () => [
      ...available,
      ...attached
        .filter((toolName) => !known.has(toolName))
        .map((toolName) => ({
          name: toolName,
          description: "Missing from the current catalog",
          requireApproval: false,
        })),
    ],
    [available, attached, known],
  );

  const visibleTools = useMemo(() => {
    const needle = filter.trim().toLowerCase();
    return allTools.filter(({ name: toolName, description }) => {
      if (scope === "selected" && !chosen.has(toolName)) return false;
      if (!needle) return true;
      return `${toolName} ${description ?? ""}`.toLowerCase().includes(needle);
    });
  }, [allTools, scope, chosen, filter]);

  const hasApprovalRequired = bindings.some(({ requireApproval }) => requireApproval);
  const hasUnknownSelection = [...chosen].some((tool) => !known.has(tool));
  const subtitle = serverSubtitle(name, title, entry?.source);

  const save = () => {
    setSaving(true);
    setError("");
    void setAssistantTools(agent.uid, name, [...chosen])
      .then((updated) => {
        onSaved(updated);
        setDraft(undefined);
        toast.success("Tools updated", {
          description: `${title}: ${chosen.size} ${chosen.size === 1 ? "tool" : "tools"} attached`,
        });
      })
      .catch((cause: unknown) => {
        const message = cause instanceof Error ? cause.message : String(cause);
        setError(message);
        toast.error("Could not update tools", { description: message });
      })
      .finally(() => setSaving(false));
  };

  return (
    <div className="flex min-h-full flex-col">
      {/* Source header */}
      <div className="flex min-h-[4.5rem] flex-wrap items-center justify-between gap-3 border-b border-border px-4 py-3 sm:px-5">
        <div className="flex min-w-0 items-start gap-3">
          <span className="flex size-9 shrink-0 items-center justify-center rounded-lg border border-border bg-muted/60 text-foreground">
            {name === GUILD_TOOLS ? (
              <Icon icon={Plug01Icon} className="size-4" />
            ) : entry?.source === "Agent Gateway" ? (
              <Icon icon={Share08Icon} className="size-4" />
            ) : (
              <Icon icon={ServerStack01Icon} className="size-4" />
            )}
          </span>
          <div className="min-w-0">
            <FadeText as="h3" className="text-sm font-semibold">
              {title}
            </FadeText>
            <FadeText as="p" className="mt-0.5 text-sm text-muted-foreground">
              {subtitle}
            </FadeText>
          </div>
        </div>
        <div className="flex flex-wrap items-center gap-2 text-sm">
          {hasApprovalRequired && (
            <span className="inline-flex items-center gap-1 font-medium text-amber-700 dark:text-amber-400">
              <Icon icon={ShieldCheckIcon} className="size-3.5" />
              Approval required
            </span>
          )}
          <span
            className={bindings.length ? "font-medium text-emerald-700 dark:text-emerald-400" : "text-muted-foreground"}
          >
            {bindings.length
              ? available.length
                ? `${attached.length} of ${available.length} attached`
                : "Attached"
              : "Not attached"}
          </span>
        </div>
      </div>

      {/* Unified filter + bulk toolbar */}
      <div className="flex min-h-[3.25rem] flex-wrap items-center gap-2 border-b border-border bg-muted/20 px-4 py-2 sm:px-5">
        <div className="relative min-w-44 flex-1 sm:max-w-xs">
          <Icon
            icon={Search01Icon}
            className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground"
          />
          <Input
            type="search"
            aria-label="Search tools"
            placeholder="Search tools…"
            value={filter}
            onChange={(event) => setFilter(event.currentTarget.value)}
            className="h-8 bg-background pl-8 text-sm"
          />
        </div>

        <div
          role="group"
          aria-label="Filter tools by selection"
          className="inline-flex items-center rounded-md border border-border bg-background p-0.5"
        >
          {(
            [
              ["all", `All (${allTools.length})`],
              ["selected", `Selected (${chosen.size})`],
            ] as const
          ).map(([value, label]) => (
            <button
              key={value}
              type="button"
              aria-pressed={scope === value}
              onClick={() => setScope(value)}
              className={`rounded-sm px-2.5 py-1 text-sm font-medium tabular-nums transition-colors ${
                scope === value ? "bg-primary text-primary-foreground" : "text-muted-foreground hover:text-foreground"
              }`}
            >
              {label}
            </button>
          ))}
        </div>

        {editable && available.length > 0 && (
          <div className="ml-auto flex items-center gap-1">
            <Button
              type="button"
              size="sm"
              variant="ghost"
              className="h-8 px-2.5 text-sm"
              disabled={
                saving || !visibleTools.some(({ name: toolName }) => known.has(toolName) && !chosen.has(toolName))
              }
              onClick={() => {
                setDraft(
                  new Set([
                    ...chosen,
                    ...visibleTools
                      .filter(({ name: toolName }) => known.has(toolName))
                      .map(({ name: toolName }) => toolName),
                  ]),
                );
              }}
            >
              {filter ? "Select matches" : "Select all"}
            </Button>
            <Button
              type="button"
              size="sm"
              variant="ghost"
              className="h-8 px-2.5 text-sm text-muted-foreground hover:text-foreground"
              disabled={saving || !chosen.size}
              onClick={() => setDraft(new Set())}
            >
              Clear
            </Button>
          </div>
        )}
      </div>

      {/* Contextual banners */}
      {entry?.tools == null && (
        <div className="flex items-center gap-2 border-b border-border bg-muted/30 px-4 py-2.5 text-sm text-muted-foreground sm:px-5">
          <Icon icon={InformationCircleIcon} className="size-3.5 shrink-0" />
          <span>
            {discovering
              ? "Loading tool catalog…"
              : "Catalog discovery is currently unavailable. Existing tool bindings are shown below when their names are known."}
          </span>
        </div>
      )}
      {bindings.length > 1 && (
        <div className="flex items-center gap-2 border-b border-border bg-muted/30 px-4 py-2.5 text-sm text-muted-foreground sm:px-5">
          <Icon icon={SquareLock02Icon} className="size-3.5 shrink-0" />
          <span>This server has multiple bindings on the AgentTemplate. Manage them in kagent.</span>
        </div>
      )}

      {/* Tool list */}
      <div className="flex-1 overflow-y-auto lg:max-h-[34rem]">
        {visibleTools.length > 0 ? (
          <ul className="divide-y divide-border/60">
            {visibleTools.map(({ name: toolName, description, requireApproval }) => {
              const isSelected = chosen.has(toolName);
              const isKnown = known.has(toolName);
              const disabled = !editable || saving || (!isKnown && !isSelected);
              return (
                <li key={toolName}>
                  <label
                    className={`flex min-w-0 items-start gap-3 px-4 py-3 transition-colors sm:px-5 ${
                      disabled ? "cursor-default" : "cursor-pointer hover:bg-muted/35"
                    } ${isSelected ? "bg-primary/[0.03]" : ""}`}
                  >
                    <ToolCheckbox
                      checked={isSelected}
                      disabled={disabled}
                      onChange={(nextChecked) => {
                        const next = new Set(chosen);
                        if (nextChecked) next.add(toolName);
                        else next.delete(toolName);
                        setDraft(next);
                      }}
                    />
                    <span className="min-w-0 flex-1">
                      <span className="flex flex-wrap items-center gap-2">
                        <span className="break-all font-mono text-sm font-medium text-foreground">{toolName}</span>
                        {!isKnown && (
                          <span className="text-sm font-medium text-amber-700 dark:text-amber-400">
                            · Unavailable in catalog
                          </span>
                        )}
                      </span>
                      {description && (
                        <span className="mt-1 block max-w-2xl text-sm leading-relaxed text-muted-foreground">
                          {stripMarkdown(description)}
                        </span>
                      )}
                    </span>
                    {requireApproval && (
                      <span className="inline-flex shrink-0 items-center gap-1 text-sm font-medium text-amber-700 dark:text-amber-400">
                        <Icon icon={ShieldCheckIcon} className="size-3.5" />
                        Approval
                      </span>
                    )}
                  </label>
                </li>
              );
            })}
          </ul>
        ) : entry?.tools != null ? (
          <div className="flex flex-col items-center justify-center px-6 py-12 text-center">
            <p className="text-sm font-medium">
              {filter
                ? "No tools match your search"
                : scope === "selected"
                  ? "No tools selected for this source"
                  : "No tools reported by this server"}
            </p>
            <p className="mt-1 text-sm text-muted-foreground">
              {filter
                ? `Try a different query or clear "${filter}".`
                : scope === "selected"
                  ? "Switch to All to select tools from this catalog."
                  : "Refresh the catalog after updating the MCP server."}
            </p>
            {(filter || scope === "selected") && (
              <div className="mt-3 flex items-center gap-2">
                {filter && (
                  <Button type="button" size="sm" variant="outline" onClick={() => setFilter("")}>
                    Clear search
                  </Button>
                )}
                {scope === "selected" && (
                  <Button type="button" size="sm" variant="outline" onClick={() => setScope("all")}>
                    Show all tools
                  </Button>
                )}
              </div>
            )}
          </div>
        ) : null}
      </div>

      {/* Save footer */}
      {(editable || error) && (
        <div className="flex flex-wrap items-center justify-end gap-2 border-t border-border bg-card px-4 py-3 sm:px-5">
          {error ? (
            <p role="alert" className="mr-auto text-sm text-destructive">
              {error}
            </p>
          ) : changed ? (
            <p className="mr-auto flex items-center gap-2 text-sm text-muted-foreground tabular-nums">
              <span className="size-1.5 rounded-full bg-amber-500" aria-hidden="true" />
              <span>
                {[addedCount > 0 ? `+${addedCount} added` : null, removedCount > 0 ? `-${removedCount} removed` : null]
                  .filter(Boolean)
                  .join(" · ")}
              </span>
            </p>
          ) : (
            <p className="mr-auto text-sm text-muted-foreground tabular-nums">
              {chosen.size} {chosen.size === 1 ? "tool" : "tools"} attached
            </p>
          )}
          {changed && (
            <Button
              type="button"
              size="sm"
              variant="ghost"
              disabled={saving}
              onClick={() => {
                setDraft(undefined);
                setError("");
              }}
            >
              Discard
            </Button>
          )}
          <Button
            type="button"
            size="sm"
            disabled={!editable || !changed || saving || hasUnknownSelection}
            onClick={save}
          >
            {saving ? "Saving…" : "Save tools"}
          </Button>
        </div>
      )}
    </div>
  );
}
