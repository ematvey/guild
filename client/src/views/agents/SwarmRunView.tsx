import { ResizeHandle, useResizableWidth } from "../../components/ResizeHandle";
import { useLayoutEffect, useId, useEffect, useRef, useState, type ReactNode, type CSSProperties } from "react";
import { FadeText } from "@guild/ui/components/fade-text";
import type { ChannelTask, TaskComment, TaskSwarmState } from "../../lib/api/channel-tasks";
import type { SwarmWorkspace } from "../../lib/api/swarms";
import type { ChannelMember } from "../../lib/api/channels";
import { request } from "../../lib/api/request";
import { TaskSharedWork } from "../channels/TaskSharedWork";
import { ChannelMessageBody } from "../channels/ChannelMentions";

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
type Post = Pick<TaskComment, "id" | "author_label" | "created_at" | "sender_handle" | "addressed_handles" | "body">;
type Peer = { handle: string; working: boolean };
type Props = {
  view: View;
  route?: string;
  activity?: TaskComment[];
  cite?: (s: string) => void;
  chat?: ReactNode;
  composer?: ReactNode;
  peers: Peer[];
  posts: Post[];
  display: (handle: string) => string;
  task?: ChannelTask | null;
  workspace?: SwarmWorkspace;
  roster?: TaskSwarmState | null;
  onChat?: (id: string) => void;
  composerHeight: number;
  members: ChannelMember[];
  mention: (handle: string) => void;
  onTask: (id: string) => void;
  change: (v: string) => void;
};
const clock = (stamp: string) => new Date(stamp).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
const label = "text-xs font-medium text-muted-foreground";
export const clippedMessageFade = "linear-gradient(to bottom, black calc(100% - 1.65em), transparent)";

function FoldedMessage({
  children,
  body,
  members,
  mention,
  onTask,
}: Pick<Props, "members" | "mention" | "onTask"> & { children: ReactNode; body: string }) {
  const [open, setOpen] = useState(false);
  const id = useId();
  const content = useRef<HTMLDivElement>(null);
  const [long, setLong] = useState(false);
  useLayoutEffect(() => {
    const message = content.current?.firstElementChild;
    if (!message) return;
    const measure = () => setLong(message.scrollHeight > parseFloat(getComputedStyle(message).lineHeight) * 2 + 1);
    measure();
    const observer = new ResizeObserver(measure);
    observer.observe(message);
    return () => observer.disconnect();
  }, [body]);
  const clipped = long && !open;
  return (
    <div className="relative min-w-0 border-b border-border/50 py-3">
      <button
        type="button"
        className="flex w-full items-baseline gap-2 text-left text-xs disabled:cursor-default aria-[expanded=false]:after:absolute aria-[expanded=false]:after:inset-0 aria-[expanded=false]:after:z-10"
        disabled={!long}
        aria-expanded={long ? open : undefined}
        aria-controls={id}
        aria-description={clipped ? excerpt(body) : undefined}
        onClick={() => setOpen(!open)}
      >
        {children}
      </button>
      <div
        ref={content}
        id={id}
        inert={clipped}
        className="mt-1"
        style={clipped ? { maskImage: clippedMessageFade, WebkitMaskImage: clippedMessageFade } : undefined}
      >
        <ChannelMessageBody
          body={body}
          members={members}
          onMention={mention}
          onOpenTask={onTask}
          className={`[&>:first-child]:mt-0 [&>:last-child]:mb-0 ${clipped ? "max-h-[2lh] overflow-clip" : ""}`}
        />
      </div>
    </div>
  );
}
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
    posts,
    display,
    task,
    roster,
    onChat,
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
  const tab = panel ?? "files";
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
  const files = w?.files ?? [];
  const file = files.find((f) => f.path === key);
  const topics = groupBy(w?.topics ?? [], (p) => p.topic);
  const byAuthor = groupBy(
    posts.filter((p) => !task?.unread_mentions?.some((m) => m.comment_id === p.id)),
    (p) => p.sender_handle,
  );
  const handles = Array.from(
    new Set([...posts.flatMap((p) => (p.sender_handle ? [p.sender_handle] : [])), ...peers.map((p) => p.handle)]),
  );
  const color = (h: string) => `var(--chart-${1 + (Math.max(0, handles.indexOf(h)) % 6)})`;
  const pending = new Set(task?.unread_mentions?.map((m) => m.comment_id));
  const alerts = posts.filter((p) => pending.has(p.id));
  const postIds = new Set(posts.map((p) => p.id));
  const work = activity.filter((p) => !p.swarm_message && !postIds.has(p.id));
  const entries = [
    ...exchanges(posts.filter((p) => !pending.has(p.id))).map((group) => ({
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
      <FoldedMessage key={p.id} body={p.body} members={members} mention={mention} onTask={onTask}>
        <span className="font-semibold" style={{ color: h ? color(h) : undefined }}>
          {h ? display(h) : p.author_label}
        </span>
        <FadeText className="min-w-0 flex-1 text-muted-foreground">
          {p.addressed_handles?.length ? `→ ${p.addressed_handles.map(display).join(", ")}` : "Everyone"}
        </FadeText>
        <time className="shrink-0 tabular-nums text-muted-foreground">{clock(p.created_at)}</time>
      </FoldedMessage>
    );
  }
  function lane({ handle: h, working }: Peer, compact = false, stacked = false) {
    const m = roster?.members.find((m) => m.handle === h);
    const latest = byAuthor.get(h)?.at(-1);
    const published = files.find((f) => f.author.replace(/^@/, "") === h);
    const status = roster?.paused ? "paused" : (m?.status ?? (working ? "working" : "idle"));
    const name = (
      <button
        className="flex min-w-0 items-center gap-1.5 py-1 font-semibold"
        style={{ color: color(h) }}
        onClick={() => go("team", h)}
      >
        <span
          className={`size-1.5 shrink-0 rounded-full ${status === "working" ? "bg-current" : "border border-current"}`}
        />
        <FadeText>@{display(h)}</FadeText>
      </button>
    );
    if (compact)
      return (
        <div key={h} className="shrink-0">
          {name}
        </div>
      );
    return (
      <section
        key={h}
        className={
          stacked
            ? "min-w-0 border-b border-border/60 py-3 first:pt-0 last:border-0"
            : "min-w-0 flex-[1_0_12rem] border-t-2 py-1"
        }
        style={stacked ? undefined : { borderColor: color(h) }}
      >
        <div className="flex items-center justify-between gap-2">
          {name}
          <button
            className="px-2 text-muted-foreground hover:text-foreground"
            aria-label={`Address ${display(h)}`}
            onClick={() => {
              if (narrow()) change(view);
              mention(h);
            }}
          >
            @
          </button>
        </div>
        <div className={label}>
          {status}
          {m && ` · ${countLabel(m.turn_count, "turn")}`}
          {latest && ` · ${clock(latest.created_at)}`}
        </div>
        <div className="my-1 max-h-[3em] overflow-hidden text-xs leading-normal [overflow-wrap:anywhere]">
          {latest ? excerpt(latest.body) : published ? "Shared a file" : "No shared messages"}
        </div>
        {published && (
          <button
            className="block w-full text-left font-mono text-xs"
            style={{ color: color(h) }}
            onClick={() => go("files", published.path)}
          >
            <FadeText>↳ {published.path}</FadeText>
          </button>
        )}
      </section>
    );
  }
  const selected = roster?.members.find((m) => m.handle === key);
  const working = peers.filter((p) => p.working).length;
  const inspectorOpen = !!panel && panel !== "closed";
  const tabs = ["files", "team", "topics", ...(task ? ["task"] : [])];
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
        {roster?.paused ? "Paused" : working ? `${working} of ${peers.length} working` : "Idle"} ·{" "}
        {countLabel(posts.length, "message")}
      </div>
      {alerts.map((p) => (
        <section key={p.id} className="mb-3 border-l-2 border-amber-500 pl-3">
          <div className={label}>Mentioned you · {clock(p.created_at)}</div>
          {update(p)}
          <button
            className="py-1 text-xs text-blue-500"
            onClick={() => {
              if (p.sender_handle) mention(p.sender_handle);
            }}
          >
            {p.sender_handle ? `Reply to @${display(p.sender_handle)}` : ""}
          </button>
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
            {roster && <TaskSharedWork swarm={roster} />}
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
              {selected?.chat_id && onChat && <button onClick={() => onChat(selected.chat_id!)}>Open thread →</button>}
            </div>
            {(byAuthor.get(key) ?? []).slice().reverse().map(update)}
          </>
        ) : (
          peers.map((p) => lane(p, false, true))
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
                  <FoldedMessage key={p.time + i} body={p.body} members={members} mention={mention} onTask={onTask}>
                    <FadeText className="min-w-0 flex-1">{p.author}</FadeText>
                    <time className="shrink-0 tabular-nums text-muted-foreground">{clock(p.time)}</time>
                  </FoldedMessage>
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
          className="hidden shrink-0 gap-4 overflow-x-auto border-b border-border/60 px-5 py-3 @3xl:flex"
        >
          {peers.map((p) => lane(p))}
        </div>
        <div data-scrollable className="flex shrink-0 gap-4 overflow-x-auto px-4 pt-1 text-xs @3xl:hidden">
          {peers.map((p) => lane(p, true))}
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
              <button
                className="ml-auto text-muted-foreground"
                onClick={() => go(tab === "closed" ? "files" : "closed")}
              >
                {tab === "closed" ? "Show inspector" : "Hide inspector"}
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
