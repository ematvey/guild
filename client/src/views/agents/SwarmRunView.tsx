import { useEffect, useState } from "react";
import { FadeText } from "@guild/ui/components/fade-text";
import type { ChannelTask, TaskComment, TaskSwarmState } from "../../lib/api/channel-tasks";
import type { SwarmWorkspace } from "../../lib/api/swarms";
import type { ChannelMember } from "../../lib/api/channels";
import { request } from "../../lib/api/request";
import { TaskSharedWork } from "../channels/TaskSharedWork";
import { ChannelMessageBody } from "../channels/ChannelMentions";

const views = ["brief", "team", "timeline", "chat"] as const;
type View = (typeof views)[number];
export function resolveView(value?: string): View {
  return views.find((v) => v === value) ?? "brief";
}
export function RunSwitcher({ view, change }: { view: View; change: (v: string) => void }) {
  return (
    <nav aria-label="Run view" className="flex shrink-0 justify-center gap-5 border-b border-border/60 px-2 text-sm">
      {views.map((v) => (
        <button
          type="button"
          key={v}
          aria-current={view === v ? "page" : undefined}
          onClick={() => change(v)}
          className={
            "border-b-2 py-2.5 capitalize hover:text-foreground " +
            (v === view ? "border-foreground font-medium" : "border-transparent text-muted-foreground")
          }
        >
          {v}
        </button>
      ))}
    </nav>
  );
}
type Post = Pick<TaskComment, "id" | "author_label" | "created_at" | "sender_handle" | "addressed_handles" | "body">;
type Peer = { handle: string; working: boolean };
type Props = {
  view: View;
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
function FileBody({ id, file }: { id: string; file: SwarmWorkspace["files"][number] }) {
  const [text, setText] = useState("Opening file…");
  useEffect(() => {
    let live = true;
    const query = new URLSearchParams({ path: file.path, revision: file.revision });
    void request<{ content: string }>("GET", `/api/v1/swarm-instances/${id}/file?${query}`)
      .then((r) => {
        if (live) setText(r.content);
      })
      .catch(() => {
        if (live) setText("File unavailable");
      });
    return () => {
      live = false;
    };
  }, [id, file.path, file.revision]);
  return (
    <pre data-scrollable className="max-h-80 overflow-auto whitespace-pre-wrap py-3 text-xs">
      {text}
    </pre>
  );
}
function FileRow({ id, file }: { id: string; file: SwarmWorkspace["files"][number] }) {
  const [open, setOpen] = useState(false);
  return (
    <details onToggle={(e) => setOpen(e.currentTarget.open)} className="border-t border-border/50 py-2">
      <summary className="cursor-pointer">
        <span className="font-mono text-xs">{file.path}</span>
        <div className="pl-4 text-xs text-muted-foreground">
          {file.author} · {clock(file.time)} · {file.revision.slice(0, 7)}
        </div>
      </summary>
      {open && <FileBody id={id} file={file} />}
    </details>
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
function Workspace({ workspace: w, roster }: Props) {
  const topics = groupBy(w?.topics ?? [], (p) => p.topic);
  return (
    <section className="min-w-0 space-y-3">
      <h2 className="font-medium">Workspace</h2>
      {roster && <TaskSharedWork swarm={roster} />}
      {w?.files.map((f) => (
        <FileRow key={f.path + f.revision} id={w.id} file={f} />
      ))}
      {Array.from(topics, ([name, entries]) => (
        <details key={name} className="border-t border-border/50 py-2">
          <summary className="cursor-pointer">
            #{name} <span className={label}> · {entries.length}</span>
          </summary>
          {entries.map((p) => (
            <details key={p.time + p.author} className="mt-2 pl-3">
              <summary className="cursor-pointer text-xs">
                {p.author} · {clock(p.time)}
                <FadeText>{excerpt(p.body)}</FadeText>
              </summary>
              <p className="whitespace-pre-wrap py-2">{p.body}</p>
            </details>
          ))}
        </details>
      ))}
      {!w?.files.length && !topics.size && !roster?.work_items?.length && !roster?.artifacts?.length && (
        <p className="text-xs leading-relaxed text-muted-foreground">No shared files, work items or topics yet.</p>
      )}
    </section>
  );
}
export function SwarmRunView(props: Props) {
  const { view, peers, posts, display, task, roster, onChat, composerHeight, members, mention, onTask, change } = props;
  const handles = Array.from(
    new Set([...posts.flatMap((p) => (p.sender_handle ? [p.sender_handle] : [])), ...peers.map((p) => p.handle)]),
  );
  const color = (h: string) => `var(--chart-${1 + (handles.indexOf(h) % 6)})`;
  const working = peers.filter((p) => p.working).length;
  const first = posts[0],
    last = posts.at(-1);
  const byAuthor = groupBy(posts, (p) => p.sender_handle ?? `@${p.author_label}`);
  const start = first ? Date.parse(first.created_at) : 0;
  const span = last ? Math.max(1, Date.parse(last.created_at) - start) : 1;
  function strip(h: string) {
    const bins = Array<number>(56).fill(0);
    for (const p of byAuthor.get(h) ?? []) {
      const i = Math.max(0, Math.min(55, Math.floor(((Date.parse(p.created_at) - start) / span) * 56)));
      bins[i] = (bins[i] ?? 0) + 1;
    }
    return (
      <svg
        viewBox="0 0 280 28"
        role="img"
        aria-label={`${display(h)} messages over time`}
        preserveAspectRatio="none"
        className="h-7 w-full"
        style={{ color: color(h) }}
      >
        {bins.map((n, i) => {
          const size = n ? Math.min(28, 7 + Math.log2(n) * 6) : 2;
          return (
            <rect
              key={i}
              x={i * 5}
              y={(28 - size) / 2}
              width="3"
              height={size}
              rx="1"
              fill="currentColor"
              opacity={n ? 1 : 0.22}
            >
              <title>{countLabel(n, "message")}</title>
            </rect>
          );
        })}
      </svg>
    );
  }
  function update(p: Post) {
    const h = p.sender_handle;
    return (
      <details key={p.id} className="group min-w-0 border-b border-border/50 py-3">
        <summary className="cursor-pointer list-none [&::-webkit-details-marker]:hidden">
          <div className="flex items-baseline gap-2 text-xs">
            <span className="font-semibold" style={{ color: h ? color(h) : undefined }}>
              {h ? display(h) : p.author_label}
            </span>
            <FadeText className="min-w-0 flex-1 text-muted-foreground">
              {p.addressed_handles?.length ? `→ ${p.addressed_handles.map(display).join(", ")}` : "Everyone"}
            </FadeText>
            <time className="shrink-0 tabular-nums text-muted-foreground">{clock(p.created_at)}</time>
            <span aria-hidden className="text-muted-foreground group-open:rotate-90">
              ›
            </span>
          </div>
          <p className="mt-1 max-h-[3em] overflow-hidden leading-normal group-open:hidden [mask-image:linear-gradient(black_72%,transparent_110%)]">
            {excerpt(p.body)}
          </p>
        </summary>
        <ChannelMessageBody body={p.body} members={members} onMention={mention} onOpenTask={onTask} />
      </details>
    );
  }
  const team = view === "team";
  return (
    <div
      data-scrollable
      className="@container min-h-0 flex-1 overflow-y-auto overscroll-contain"
      style={{ paddingBottom: composerHeight + 20 }}
    >
      <div className="mx-auto max-w-5xl space-y-6 px-4 pt-5 text-sm [overflow-wrap:anywhere] @xl:px-8 @xl:pt-8">
        <section>
          <div className="flex items-center gap-2 text-xs text-muted-foreground">
            <span className={`size-2 rounded-full ${working ? "bg-emerald-500" : "bg-muted-foreground"}`} />
            {roster?.paused ? "Paused" : working ? `${working} of ${peers.length} working` : "Idle"} ·{" "}
            {countLabel(posts.length, "message")} {last && ` · Last at ${clock(last.created_at)}`}
          </div>
          {task && (
            <button
              type="button"
              className="mt-2 block w-full text-left text-lg font-semibold tracking-tight hover:underline"
              title={task.title}
              onClick={() => onTask(task.id)}
            >
              <FadeText>{task.title}</FadeText>
            </button>
          )}
        </section>
        {view === "brief" && peers.length > 0 && (
          <section className="space-y-1 border-y border-border/60 bg-gradient-to-r from-transparent via-muted/30 to-transparent py-4">
            <div className="mb-3 flex items-center justify-between">
              <h2 className="font-medium">Message activity</h2>
              <button className={`${label} hover:text-foreground`} onClick={() => change("team")}>
                Team →
              </button>
            </div>
            {peers.map(({ handle: h, working }) => (
              <button
                key={h}
                onClick={() => mention(h)}
                className="grid w-full grid-cols-[32%_1fr_2rem] items-center gap-2 text-left text-xs @xl:grid-cols-[10rem_1fr_3rem] hover:bg-muted/40"
              >
                <span className="flex min-w-0 items-center gap-2" style={{ color: color(h) }}>
                  <span
                    className={`size-1.5 shrink-0 rounded-full ${working ? "bg-current" : "border border-current"}`}
                  />
                  <FadeText>{display(h)}</FadeText>
                </span>
                {strip(h)}
                <span className="text-right tabular-nums text-muted-foreground">{byAuthor.get(h)?.length ?? 0}</span>
              </button>
            ))}
            {first && last && (
              <div className="grid grid-cols-[32%_1fr_2rem] gap-2 text-3xs tabular-nums text-muted-foreground @xl:grid-cols-[10rem_1fr_3rem]">
                <div className="col-start-2 flex justify-between">
                  <span>{clock(first.created_at)}</span>
                  <span>{clock(last.created_at)}</span>
                </div>
              </div>
            )}
          </section>
        )}
        {team ? (
          <div className="grid gap-x-6 gap-y-5 @2xl:grid-cols-2 @4xl:grid-cols-3">
            {peers.map(({ handle: h, working }) => {
              const m = roster?.members.find((m) => m.handle === h);
              const entries = byAuthor.get(h) ?? [];
              const latest = entries.at(-1);
              return (
                <section key={h} className="min-w-0 border-t-2 pt-3" style={{ borderColor: color(h) }}>
                  <div className="flex items-center justify-between gap-2">
                    <button className="min-w-0 font-semibold" style={{ color: color(h) }} onClick={() => mention(h)}>
                      <FadeText>@{display(h)}</FadeText>
                    </button>
                    <span className={label}>{m?.status ?? (working ? "working" : "idle")}</span>
                  </div>
                  {strip(h)}
                  <p className={label}>
                    {countLabel(entries.length, "message")} {m && ` · ${countLabel(m.turn_count, "turn")}`}
                    {m?.chat_id && onChat && (
                      <button className="float-right text-foreground" onClick={() => onChat(m.chat_id!)}>
                        Thread →
                      </button>
                    )}
                  </p>
                  {latest ? update(latest) : <p className="mt-3 text-muted-foreground">No messages yet</p>}
                  {entries.length > 1 && (
                    <details>
                      <summary className="cursor-pointer py-2 text-xs text-muted-foreground">
                        Earlier messages · {entries.length - 1}
                      </summary>
                      {entries.slice(0, -1).reverse().map(update)}
                    </details>
                  )}
                </section>
              );
            })}
          </div>
        ) : (
          <div className="grid gap-6 @3xl:grid-cols-[minmax(0,2fr)_minmax(0,1fr)]">
            <section className="min-w-0">
              <div className="flex justify-between">
                <h2 className="font-medium">{view === "brief" ? "Latest from each participant" : "Timeline"}</h2>
                <button className={label} onClick={() => change(view === "brief" ? "timeline" : "chat")}>
                  {view === "brief" ? "Timeline" : "Chat"} →
                </button>
              </div>
              {!posts.length && <p className="py-4 text-muted-foreground">Waiting for the first message</p>}
              {view === "brief"
                ? Array.from(byAuthor.values(), (a) => a[a.length - 1]!)
                    .sort((a, b) => Date.parse(b.created_at) - Date.parse(a.created_at))
                    .map(update)
                : exchanges(posts)
                    .reverse()
                    .map((group) =>
                      group.length === 1 ? (
                        update(group[0]!)
                      ) : (
                        <details className="border-b border-border/50 py-4" key={group[0]!.id}>
                          <summary className="cursor-pointer text-xs text-muted-foreground">
                            {group.length} directed messages · {clock(group[0]!.created_at)} –{" "}
                            {clock(group.at(-1)!.created_at)}
                            <FadeText className="mt-1 text-sm text-foreground">
                              {Array.from(new Set(group.flatMap((p) => [p.sender_handle!, ...p.addressed_handles!])))
                                .map(display)
                                .join(" · ")}
                            </FadeText>
                          </summary>
                          <div className="mt-2 border-l border-border pl-3">{group.slice().reverse().map(update)}</div>
                        </details>
                      ),
                    )}
            </section>
            <Workspace {...props} />
          </div>
        )}
        {team && <Workspace {...props} />}
      </div>
    </div>
  );
}
