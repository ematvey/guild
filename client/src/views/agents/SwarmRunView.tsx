import { ResizeHandle, useResizableWidth } from "../../components/ResizeHandle";
import { useEffect, useRef, useState, type ReactNode, type CSSProperties } from "react";
import { FadeText } from "@guild/ui/components/fade-text";
import type { ChannelTask, TaskComment } from "../../lib/api/channel-tasks";
import type { SwarmInstance, SwarmPeer, SwarmStatus, SwarmWorkspace } from "../../lib/api/swarms";
import type { ChannelMember } from "../../lib/api/channels";
import { request } from "../../lib/api/request";
import { formatTurnElapsed } from "./active-swarms";
import { SwarmFoldedBody } from "./SwarmConversation";

const panels = ["files", "team", "topics", "task", "closed"] as const;
type View = "activity" | "chat";
export function resolveView(value?: string): View {
  return value?.split(":")[0] === "chat" ? "chat" : "activity";
}
const encode = (s: string) => encodeURIComponent(s).replaceAll("~", "%7E");
function decode(value: string) {
  try {
    return decodeURIComponent(value);
  } catch {
    return "";
  }
}
export function panelRoute(route = "") {
  const [base, tab = "", key = "", rev = "", size = ""] = route.split(":");
  const panel = panels.find((x) => x === tab) ?? (base === "team" ? "team" : undefined);
  return { panel, key: decode(key), rev, expanded: size === "wide" };
}
type Post = {
  id: string;
  author_label: string;
  created_at: string;
  sender_handle?: string;
  addressed_handles?: string[];
  body: string;
  human_reply?: boolean;
};
type Peer = Pick<
  SwarmPeer,
  | "handle"
  | "working"
  | "profile_label"
  | "chat_id"
  | "turn_count"
  | "turn_started_at"
  | "last_activity_at"
  | "status_reason"
  | "current_focus"
  | "brief"
  | "dormant"
> & {
  id?: string;
  status?: SwarmStatus;
};
type Props = {
  view: View;
  route?: string;
  activity?: TaskComment[];
  cite?: (s: string) => void;
  chat?: ReactNode;
  composer?: ReactNode;
  peers: Peer[];
  totalPeers?: number;
  dormantCount?: number;
  showingAllDormant?: boolean;
  loadingDormant?: boolean;
  onToggleShowDormant?: () => void;
  posts: Post[];
  display: (handle: string) => string;
  task?: ChannelTask | null;
  workspace?: SwarmWorkspace;
  instance?: SwarmInstance | null;
  paused?: boolean;
  onToggleSwarmPause?: () => void;
  onOpenParticipants?: () => void;
  onChat?: (id: string) => void;
  onTogglePeerPause?: (peerId: string, nextPaused: boolean) => void;
  composerHeight: number;
  members: ChannelMember[];
  mention: (handle: string) => void;
  onTask: (id: string) => void;
  change: (v: string) => void;
};
const STATUS_RANK: Record<SwarmStatus, number> = {
  working: 0,
  failed: 1,
  paused: 2,
  idle: 3,
  done: 4,
};
function peerStatusLabel(status: SwarmStatus) {
  switch (status) {
    case "working":
      return "Working";
    case "paused":
      return "Paused";
    case "done":
      return "Stopped";
    case "failed":
      return "Failed";
    default:
      return "Idle";
  }
}
function peerDotClass(status: SwarmStatus) {
  switch (status) {
    case "working":
      return "bg-blue-500";
    case "paused":
      return "bg-amber-500";
    case "done":
      return "bg-emerald-500";
    case "failed":
      return "bg-destructive";
    default:
      return "bg-muted-foreground/50";
  }
}
function peerStatusTextClass(status: SwarmStatus) {
  switch (status) {
    case "working":
      return "working-shimmer font-medium";
    case "paused":
      return "text-amber-600 dark:text-amber-400 font-medium";
    case "done":
      return "text-emerald-600 dark:text-emerald-400";
    case "failed":
      return "text-destructive font-medium";
    default:
      return "text-muted-foreground";
  }
}
const clock = (stamp: string) => new Date(stamp).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
const label = "text-xs font-medium text-muted-foreground";
export function exchanges(posts: Post[]) {
  const groups: Post[][] = [];
  for (const p of posts) {
    const tail = groups.at(-1);
    if (p.sender_handle && p.addressed_handles?.length && tail?.[0]?.sender_handle && tail[0].addressed_handles?.length)
      tail.push(p);
    else groups.push([p]);
  }
  return groups;
}
export function excerpt(body: string) {
  return body
    .replace(/```[\s\S]*?```/g, " [code] ")
    .replace(/[*`]+|^#+\s+/gm, "")
    .replace(/\s+/g, " ")
    .trim()
    .slice(0, 240);
}
function countLabel(n: number, noun: string) {
  return `${n} ${noun}${n === 1 ? "" : "s"}`;
}
type FileInfo = SwarmWorkspace["files"][number];
type ReadResult = { content: string; history?: { revision: string; author: string; time: string }[] };
function FileBody({
  id,
  file,
  rev,
  select,
  cite,
  back,
}: {
  id: string;
  file: FileInfo;
  rev: string;
  select: (rev: string) => void;
  cite?: (s: string) => void;
  back: () => void;
}) {
  const [result, setResult] = useState<ReadResult | null>();
  const revision = rev || file.revision;
  useEffect(() => {
    let live = true;
    const query = new URLSearchParams({ path: file.path, revision });
    void request<ReadResult>("GET", `/api/v1/swarm-instances/${id}/file?${query}`)
      .then((r) => {
        if (live) setResult(r);
      })
      .catch(() => {
        if (live) setResult(null);
      });
    return () => {
      live = false;
    };
  }, [id, file.path, revision]);
  return (
    <div className="space-y-3">
      <div className="flex justify-between text-xs">
        <button onClick={back}>← All files</button>
        <button className="text-blue-500" onClick={() => cite?.(`\`${file.path}\` (${revision.slice(0, 7)}) `)}>
          Cite in chat
        </button>
      </div>
      <h3 className="font-mono text-sm font-medium">{file.path}</h3>
      {result?.history?.length ? (
        <select
          aria-label="File revision"
          className="w-full bg-transparent text-xs text-muted-foreground"
          value={revision}
          onChange={(e) => select(e.target.value)}
        >
          {result.history.map((r) => (
            <option key={r.revision} value={r.revision}>
              {r.revision.slice(0, 7)} · {r.author} · {new Date(r.time).toLocaleString()}
            </option>
          ))}
        </select>
      ) : null}
      <pre
        data-scrollable
        className="overflow-auto whitespace-pre-wrap [overflow-wrap:anywhere] border-t border-border/60 pt-3 text-xs leading-relaxed"
      >
        {result === null ? "File unavailable" : (result?.content ?? "Opening file…")}
      </pre>
    </div>
  );
}
function groupBy<T, K>(rows: T[], key: (row: T) => K) {
  const groups = new Map<K, T[]>();
  for (const row of rows) {
    const k = key(row);
    const group = groups.get(k);
    if (group) group.push(row);
    else groups.set(k, [row]);
  }
  return groups;
}
export function SwarmRunView(props: Props) {
  const {
    view,
    route,
    peers,
    totalPeers,
    dormantCount = 0,
    showingAllDormant = false,
    loadingDormant = false,
    onToggleShowDormant,
    posts,
    display,
    task,
    instance,
    paused: pausedProp,
    onToggleSwarmPause,
    onOpenParticipants,
    onChat,
    onTogglePeerPause,
    composerHeight,
    members,
    mention,
    onTask,
    change,
    workspace: w,
    activity = [],
    chat,
    composer,
    cite,
  } = props;
  const { panel, key, rev, expanded } = panelRoute(route);
  const tab = panel ?? "team";
  const isPaused = Boolean(pausedProp ?? instance?.paused);
  const resize = useResizableWidth({
    storageKey: "guild.swarm.inspector",
    defaultWidth: 340,
    min: 260,
    max: 700,
    edge: "left",
  });
  function go(next: string, item = "", revision = "", wide = false, main = view) {
    change([main, next, encode(item), revision, wide ? "wide" : ""].join(":").replace(/:+$/, ""));
  }
  const [nowTick, setNowTick] = useState(() => Date.now());
  const effectiveStatus = (p: Peer): SwarmStatus => {
    const base = p.status ?? (p.working ? "working" : "idle");
    if (isPaused && base === "working") return "paused";
    return base;
  };
  const orderedPeers = peers.slice().sort((a, b) => STATUS_RANK[effectiveStatus(a)] - STATUS_RANK[effectiveStatus(b)]);
  const hasWorkingTimer = orderedPeers.some((p) => effectiveStatus(p) === "working" && Boolean(p.turn_started_at));
  useEffect(() => {
    if (!hasWorkingTimer) return;
    setNowTick(Date.now());
    const id = window.setInterval(() => setNowTick(Date.now()), 30_000);
    return () => window.clearInterval(id);
  }, [hasWorkingTimer]);

  const files = w?.files ?? [];
  const file = files.find((f) => f.path === key);
  const topics = groupBy(w?.topics ?? [], (p) => p.topic);
  const lastHumanAt = posts.reduce(
    (max, p) => (!p.sender_handle ? Math.max(max, Date.parse(p.created_at) || 0) : max),
    0,
  );
  const pending = new Set(task?.unread_mentions?.map((m) => m.comment_id));
  const alerts = posts.filter(
    (p) => pending.has(p.id) || (Boolean(p.human_reply) && (Date.parse(p.created_at) || 0) > lastHumanAt),
  );
  const alertIds = new Set(alerts.map((p) => p.id));
  const byAuthor = groupBy(
    posts.filter((p) => !alertIds.has(p.id)),
    (p) => p.sender_handle,
  );
  const handles = Array.from(
    new Set([...posts.flatMap((p) => (p.sender_handle ? [p.sender_handle] : [])), ...peers.map((p) => p.handle)]),
  );
  const color = (h: string) => `var(--chart-${1 + (Math.max(0, handles.indexOf(h)) % 6)})`;
  const postIds = new Set(posts.map((p) => p.id));
  const work = activity.filter((p) => !postIds.has(p.id));
  const entries = [
    ...exchanges(posts.filter((p) => !alertIds.has(p.id))).map((group) => ({
      kind: "post" as const,
      time: group.at(-1)!.created_at,
      group,
    })),
    ...files.map((f) => ({ kind: "file" as const, time: f.time, f })),
    ...Array.from(topics, ([name, items]) => ({ kind: "topic" as const, time: items[0]!.time, name, items })),
    ...work.map((p) => ({ kind: "task" as const, time: p.created_at, p })),
  ].sort((a, b) => Date.parse(b.time) - Date.parse(a.time));

  function update(p: Post) {
    const h = p.sender_handle;
    return (
      <article key={p.id} className="min-w-0 border-b border-border/50 py-3">
        <div className="mb-1 flex items-baseline gap-2 text-xs">
          <span className="font-semibold" style={{ color: h ? color(h) : undefined }}>
            {h ? display(h) : p.author_label}
          </span>
          <FadeText className="min-w-0 flex-1 text-muted-foreground">
            {p.human_reply
              ? "→ You"
              : p.addressed_handles?.length
                ? `→ ${p.addressed_handles.map(display).join(", ")}`
                : "Everyone"}
          </FadeText>
          <time className="shrink-0 tabular-nums text-muted-foreground">{clock(p.created_at)}</time>
        </div>
        <SwarmFoldedBody
          body={p.body}
          members={members}
          onMention={mention}
          onOpenTask={onTask}
          className="text-base"
        />
      </article>
    );
  }

  function peerFocusLine(p: Peer, status: SwarmStatus, latest?: Post, published?: FileInfo) {
    if ((status === "paused" || status === "failed" || status === "done") && p.status_reason) {
      return p.status_reason;
    }
    if (p.current_focus) return p.current_focus;
    if (latest) return excerpt(latest.body);
    if (p.brief) return excerpt(p.brief);
    if (published) return `Published ${published.path}`;
    return status === "working" ? "Running active turn" : "Waiting for next message";
  }

  function stateCountsSummary() {
    const counts: Record<SwarmStatus, number> = { working: 0, failed: 0, paused: 0, idle: 0, done: 0 };
    for (const p of orderedPeers) counts[effectiveStatus(p)]++;
    const items: { key: string; dot: string; text: string; cls: string }[] = [];
    if (isPaused)
      items.push({
        key: "swarm-paused",
        dot: "bg-amber-500",
        text: "Swarm paused",
        cls: "text-amber-600 dark:text-amber-400 font-medium",
      });
    if (counts.working)
      items.push({
        key: "working",
        dot: "bg-blue-500",
        text: `${counts.working} working`,
        cls: "text-foreground font-medium",
      });
    if (counts.failed)
      items.push({
        key: "failed",
        dot: "bg-destructive",
        text: `${counts.failed} failed`,
        cls: "text-destructive font-medium",
      });
    if (counts.paused && !isPaused)
      items.push({
        key: "paused",
        dot: "bg-amber-500",
        text: `${counts.paused} paused`,
        cls: "text-amber-600 dark:text-amber-400",
      });
    if (counts.idle)
      items.push({
        key: "idle",
        dot: "bg-muted-foreground/50",
        text: `${counts.idle} idle`,
        cls: "text-muted-foreground",
      });
    if (counts.done)
      items.push({
        key: "done",
        dot: "bg-emerald-500",
        text: `${counts.done} stopped`,
        cls: "text-emerald-600 dark:text-emerald-400",
      });
    return items;
  }

  function lane(p: Peer, compact = false, stacked = false) {
    const h = p.handle;
    const latest = byAuthor.get(h)?.at(-1) ?? posts.filter((x) => x.sender_handle === h).at(-1);
    const published = files.find((f) => f.author.replace(/^@/, "") === h);
    const status = effectiveStatus(p);
    const elapsed = status === "working" ? formatTurnElapsed(p.turn_started_at, nowTick) : "";
    const turns = p.turn_count;
    const lastTime = p.last_activity_at ?? latest?.created_at;
    const chatId = p.chat_id;
    const peerKey = p.id || h;
    const focus = peerFocusLine(p, status, latest, published);
    const canPauseToggle = Boolean(onTogglePeerPause && !isPaused && (status === "working" || status === "paused"));

    if (compact) {
      return (
        <button
          key={h}
          type="button"
          className="flex shrink-0 items-center gap-1.5 py-1 text-xs"
          onClick={() => go("team", h)}
        >
          <span className={`size-1.5 shrink-0 rounded-full ${peerDotClass(status)}`} />
          <span className="font-semibold" style={{ color: color(h) }}>
            @{display(h)}
          </span>
          <span className={peerStatusTextClass(status)}>
            {elapsed ? `${peerStatusLabel(status)} ${elapsed}` : peerStatusLabel(status).toLowerCase()}
          </span>
        </button>
      );
    }

    const dimmed = status === "idle" || status === "done" || Boolean(p.dormant);
    return (
      <section
        key={h}
        className={
          stacked
            ? `min-w-0 border-b border-border/60 py-2.5 first:pt-0 last:border-0 ${dimmed ? "opacity-80" : ""}`
            : `min-w-0 border-b border-border/45 px-5 py-2 last:border-0 ${dimmed ? "opacity-80" : ""}`
        }
      >
        <div className="flex items-center gap-2 text-xs">
          <span className={`size-1.5 shrink-0 rounded-full ${peerDotClass(status)}`} />
          <button
            type="button"
            className="shrink-0 font-semibold hover:underline"
            style={{ color: color(h) }}
            onClick={() => go("team", h)}
          >
            @{display(h)}
          </button>
          <span className={`shrink-0 ${peerStatusTextClass(status)}`}>
            {peerStatusLabel(status)}
            {elapsed ? ` ${elapsed}` : ""}
          </span>
          <FadeText className="min-w-0 flex-1 text-muted-foreground">
            {[p.profile_label, turns ? `${turns}t` : "", lastTime ? clock(lastTime) : ""].filter(Boolean).join(" · ")}
          </FadeText>
          <div className="flex shrink-0 items-center gap-2 text-muted-foreground">
            <button
              type="button"
              className="hover:text-foreground"
              aria-label={`Address ${display(h)}`}
              onClick={() => {
                if (narrow()) change(view);
                mention(h);
              }}
            >
              @
            </button>
            {canPauseToggle && (
              <button
                type="button"
                className="hover:text-foreground"
                onClick={() => onTogglePeerPause?.(peerKey, status === "working")}
              >
                {status === "paused" ? "Resume" : "Pause"}
              </button>
            )}
            {chatId && onChat && (
              <button type="button" className="hover:text-foreground" onClick={() => onChat(chatId)}>
                Thread ↗
              </button>
            )}
          </div>
        </div>
        <div className="mt-0.5 flex items-baseline gap-2 pl-3.5 text-xs">
          <FadeText className="min-w-0 flex-1 text-foreground/90" title={focus}>
            {focus}
          </FadeText>
          {published && (
            <button
              type="button"
              className="shrink-0 font-mono text-xs text-muted-foreground underline decoration-foreground/25 underline-offset-2 hover:text-foreground"
              onClick={() => go("files", published.path)}
            >
              {published.path}
            </button>
          )}
        </div>
      </section>
    );
  }

  const dormantControl =
    dormantCount > 0 && onToggleShowDormant ? (
      <button
        type="button"
        disabled={loadingDormant}
        onClick={onToggleShowDormant}
        className="text-xs text-muted-foreground hover:text-foreground"
      >
        {loadingDormant
          ? "Loading dormant…"
          : showingAllDormant
            ? "Hide dormant"
            : `+ ${dormantCount} dormant · Show all`}
      </button>
    ) : null;

  const selectedPeer = orderedPeers.find((p) => p.handle === key);
  const summaryItems = stateCountsSummary();
  const working = peers.filter((p) => p.working || p.status === "working").length;
  const effectiveTotal = totalPeers ?? peers.length;
  const inspectorOpen = !!panel && panel !== "closed";
  const tabs = ["team", "files", "topics", ...(task ? ["task"] : [])];
  const button = (v: string, active: boolean, click: () => void) => (
    <button
      key={v}
      type="button"
      onClick={click}
      aria-current={active ? "page" : undefined}
      className={`shrink-0 border-b-2 py-2.5 capitalize ${active ? "border-current font-medium" : "border-transparent text-muted-foreground hover:text-foreground"}`}
    >
      {v}
    </button>
  );
  const inspectorTabs = tabs.map((t) => button(t, t === tab, () => go(t)));
  const stream = (
    <div
      key="stream"
      data-scrollable
      className="min-h-0 flex-1 overflow-y-auto overscroll-contain px-4 pt-3 text-sm [overflow-wrap:anywhere] @3xl:px-6"
      style={{ paddingBottom: composerHeight + 16 }}
    >
      {task && (
        <button className="block w-full text-left text-base font-semibold" onClick={() => onTask(task.id)}>
          <FadeText>{task.title}</FadeText>
        </button>
      )}
      <div className="mb-3 text-xs text-muted-foreground">
        {isPaused ? "Paused" : working ? `${working} of ${effectiveTotal} working` : "Idle"} ·{" "}
        {countLabel(posts.length, "message")}
      </div>
      {alerts.map((p) => (
        <section key={p.id} className="mb-3 border-l-2 border-amber-500 pl-3">
          <div className={label}>
            {pending.has(p.id) ? "Mentioned you" : "Needs human reply"} · {clock(p.created_at)}
          </div>
          {update(p)}
          {p.sender_handle && (
            <button
              type="button"
              className="py-1 text-xs font-medium text-foreground underline decoration-foreground/30 underline-offset-2 hover:decoration-foreground"
              onClick={() => mention(p.sender_handle!)}
            >
              Reply to @{display(p.sender_handle)}
            </button>
          )}
        </section>
      ))}
      {!entries.length && !alerts.length && <p className={label}>Waiting for the first update</p>}
      {entries.map((e) => {
        if (e.kind === "post") {
          const g = e.group;
          if (g.length === 1) return update(g[0]!);
          return (
            <details key={g[0]!.id} className="border-b border-border/50 py-3">
              <summary className="flex cursor-pointer list-none items-baseline gap-2 text-xs text-muted-foreground hover:text-foreground [&::-webkit-details-marker]:hidden">
                <time className="shrink-0 tabular-nums">{clock(e.time)}</time>
                <span className="shrink-0 font-medium text-foreground">{g.length} directed messages</span>
                <FadeText className="min-w-0 flex-1">
                  {Array.from(new Set(g.flatMap((p) => [p.sender_handle!, ...p.addressed_handles!])))
                    .map(display)
                    .join(" · ")}
                </FadeText>
              </summary>
              <div className="border-l border-border pl-3">{g.slice().reverse().map(update)}</div>
            </details>
          );
        }
        if (e.kind === "task")
          return (
            <button
              key={e.p.id}
              onClick={() => go("task")}
              className="block w-full border-b border-border/50 py-2 text-left text-xs text-muted-foreground"
            >
              <FadeText>
                {clock(e.time)} · {task?.task_key} · {e.p.author_label} · {excerpt(e.p.body)}
              </FadeText>
            </button>
          );
        return (
          <button
            key={e.kind + (e.kind === "file" ? e.f.path : e.name)}
            className="block w-full border-b border-border/50 py-3 text-left text-xs text-muted-foreground"
            onClick={() => (e.kind === "file" ? go("files", e.f.path) : go("topics", e.name))}
          >
            {clock(e.time)} ·{" "}
            {e.kind === "file" ? (
              <>
                <span style={{ color: color(e.f.author) }}>{display(e.f.author)}</span> published{" "}
                <span className="font-mono text-foreground underline">{e.f.path}</span> · {e.f.revision.slice(0, 7)}
              </>
            ) : (
              <>
                #{e.name} · {excerpt(e.items[0]!.body)}
              </>
            )}
          </button>
        );
      })}
    </div>
  );
  const content = (
    <div
      key={tab + key + rev}
      data-scrollable
      className="min-h-0 flex-1 overflow-y-auto overscroll-contain p-4 text-sm [overflow-wrap:anywhere]"
    >
      {tab === "files" &&
        (file && w ? (
          <FileBody
            id={w.id}
            file={file}
            rev={rev}
            select={(r) => go("files", file.path, r, expanded)}
            back={() => go("files", "", "", expanded)}
            cite={(text) => {
              cite?.(text);
              if (narrow()) change(view);
            }}
          />
        ) : (
          <>
            {files.map((f) => (
              <button
                className="block w-full border-b border-border/50 py-2 text-left"
                key={f.path}
                onClick={() => go("files", f.path, "", expanded)}
              >
                <span className="font-mono text-xs">{f.path}</span>
                <div className={label}>
                  {display(f.author)} · {clock(f.time)} · {f.revision.slice(0, 7)}
                </div>
              </button>
            ))}
            {!files.length && <p className={label}>No shared files yet</p>}
          </>
        ))}
      {tab === "team" &&
        (key ? (
          <>
            <button className={label} onClick={() => go("team")}>
              ← Team
            </button>
            <h3 className="my-3 font-semibold" style={{ color: color(key) }}>
              @{display(key)}
            </h3>
            <div className="flex justify-between text-xs text-blue-500">
              <button
                onClick={() => {
                  if (narrow()) change(view);
                  mention(key);
                }}
              >
                Address @{display(key)}
              </button>
              {selectedPeer?.chat_id && onChat && (
                <button onClick={() => onChat(selectedPeer.chat_id!)}>Open thread →</button>
              )}
            </div>
            {(byAuthor.get(key) ?? []).slice().reverse().map(update)}
          </>
        ) : (
          <div className="space-y-1">
            {orderedPeers.length > 0 && (
              <div className="mb-2 flex flex-wrap items-center justify-between gap-2 border-b border-border/50 pb-2.5 text-xs">
                <div className="flex flex-wrap items-center gap-2.5">
                  {summaryItems.map((item) => (
                    <span key={item.key} className={`inline-flex items-center gap-1.5 tabular-nums ${item.cls}`}>
                      <span className={`size-1.5 shrink-0 rounded-full ${item.dot}`} />
                      {item.text}
                    </span>
                  ))}
                </div>
                <div className="flex items-center gap-2.5">
                  {onToggleSwarmPause && (
                    <button
                      type="button"
                      className="text-muted-foreground hover:text-foreground"
                      onClick={onToggleSwarmPause}
                    >
                      {isPaused ? "Resume" : "Pause"}
                    </button>
                  )}
                  {onOpenParticipants && (
                    <button
                      type="button"
                      className="text-muted-foreground hover:text-foreground"
                      onClick={onOpenParticipants}
                    >
                      + Add
                    </button>
                  )}
                </div>
              </div>
            )}
            {orderedPeers.map((p) => lane(p, false, true))}
            {dormantControl && <div className="pt-2">{dormantControl}</div>}
          </div>
        ))}
      {tab === "topics" &&
        (!topics.size ? (
          <p className={label}>No topics yet</p>
        ) : (
          Array.from(topics, ([name, items]) => (
            <section key={name} className="border-b border-border py-2">
              <button className="text-sm font-medium" onClick={() => go("topics", key === name ? "" : name)}>
                #{name} · {items.length}
              </button>
              {key === name &&
                items.map((p, i) => (
                  <article className="border-t border-border/45 py-2.5" key={p.time + i}>
                    <div className="mb-1 flex items-baseline gap-2 text-xs">
                      <FadeText className="min-w-0 flex-1 font-medium">{p.author}</FadeText>
                      <time className="shrink-0 tabular-nums text-muted-foreground">{clock(p.time)}</time>
                    </div>
                    <SwarmFoldedBody
                      body={p.body}
                      members={members}
                      onMention={mention}
                      onOpenTask={onTask}
                      className="text-base"
                    />
                  </article>
                ))}
            </section>
          ))
        ))}
      {tab === "task" && task && (
        <>
          <button className="text-left font-medium" onClick={() => onTask(task.id)}>
            {task.task_key} · {task.title} →
          </button>
          <p className={label}>{task.status.replaceAll("_", " ")}</p>
          {work.slice().reverse().map(update)}
        </>
      )}
    </div>
  );
  function narrow() {
    return root.current && getComputedStyle(root.current).getPropertyValue("--single").trim() === "1";
  }
  const root = useRef<HTMLDivElement>(null);
  return (
    <div className="@container flex min-h-0 min-w-0 flex-1 flex-col text-sm">
      <div ref={root} className="flex min-h-0 flex-1 flex-col [--single:1] @3xl:[--single:0]">
        <div
          data-scrollable
          className="flex shrink-0 items-center gap-3 overflow-x-auto px-4 pt-1.5 text-xs @3xl:hidden"
        >
          {orderedPeers.map((p) => lane(p, true))}
        </div>
        <nav
          data-scrollable
          aria-label="Run view"
          className="flex shrink-0 gap-4 overflow-x-auto border-b border-border/60 px-4 text-xs @3xl:hidden"
        >
          {button("activity", !inspectorOpen && view === "activity", () => change("activity"))}
          {tabs.map((t) => button(t, t === panel, () => go(t)))}
          {button("chat", !inspectorOpen && view === "chat", () => change("chat"))}
        </nav>
        <div className="flex min-h-0 flex-1">
          <main className={`relative min-h-0 min-w-0 flex-1 flex-col ${inspectorOpen ? "hidden @3xl:flex" : "flex"}`}>
            <nav className="hidden shrink-0 items-center gap-5 border-b border-border/50 px-5 text-xs @3xl:flex">
              {(["activity", "chat"] as const).map((v) =>
                button(v, v === view, () => go(panel ?? "", key, rev, expanded, v)),
              )}
              {summaryItems.length > 0 && (
                <button
                  type="button"
                  onClick={() => go("team")}
                  className="ml-auto flex items-center gap-2.5 text-muted-foreground transition-colors hover:text-foreground"
                >
                  {summaryItems.map((item) => (
                    <span key={item.key} className={`inline-flex items-center gap-1.5 tabular-nums ${item.cls}`}>
                      <span className={`size-1.5 shrink-0 rounded-full ${item.dot}`} />
                      {item.text}
                    </span>
                  ))}
                </button>
              )}
              <button
                className={`${summaryItems.length > 0 ? "" : "ml-auto "}text-muted-foreground hover:text-foreground`}
                onClick={() => go(tab === "closed" ? "team" : "closed")}
              >
                {tab === "closed" ? "Show panel" : "Hide panel"}
              </button>
            </nav>
            {view === "chat" ? chat : stream}
            {composer}
          </main>
          {tab !== "closed" && (
            <aside
              aria-label="Swarm inspector"
              className={`relative min-h-0 w-full shrink-0 flex-col border-border bg-background @3xl:flex @3xl:max-w-[60%] @3xl:border-l @3xl:w-[var(--inspector)] ${inspectorOpen ? "flex" : "hidden"}`}
              style={{ "--inspector": expanded ? "58%" : `${resize.width}px` } as CSSProperties}
            >
              {!expanded && (
                <ResizeHandle
                  onMouseDown={resize.startResize}
                  onDoubleClick={resize.resetWidth}
                  isResizing={resize.isResizing}
                  ariaLabel="Resize inspector"
                />
              )}
              <nav
                data-scrollable
                className="hidden shrink-0 items-center gap-3 overflow-x-auto border-b border-border/50 px-3 text-xs @3xl:flex"
              >
                {inspectorTabs}
                <button className="ml-auto text-blue-500" onClick={() => go(tab, key, rev, !expanded)}>
                  {expanded ? "Restore" : "Expand"}
                </button>
              </nav>
              {content}
            </aside>
          )}
        </div>
      </div>
    </div>
  );
}
