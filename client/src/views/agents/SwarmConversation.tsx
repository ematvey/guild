import { templateMembers } from "./active-swarms";
import { useEffect, useRef, useState } from "react";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { toast } from "sonner";
import { endSwarm, postToSwarm, type AgentSwarm, type SwarmInstance } from "../../lib/api/swarms";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import { MobileShellHeaderLeading } from "../thread/surfaces/mobile-shell-context";
import { useAllTasks } from "../channels/channel-tasks-store";
import { MessageMarkdown } from "../markdown";

import {
  getTaskSwarm,
  markTaskMentionRead,
  postTaskSwarmMessage,
  type ChannelTask,
  type TaskComment,
  type TaskSwarmState,
} from "../../lib/api/channel-tasks";
import { useSyncedTaskDetail, useTaskDetailReconnectEpoch } from "../../lib/workspace-sync-store";
import { TaskSwarmRoster } from "../channels/TaskSwarmPanel";
import { request } from "../../lib/api/request";

type Navigation = { onBack: () => void; onTask: (id: string) => void; onEdit?: () => void };
export function TaskConversation({
  task,
  template,
  onChat,
  ...nav
}: Navigation & { task: ChannelTask; template?: AgentSwarm; onChat: (id: string) => void }) {
  const snapshot = useSyncedTaskDetail(task.id);
  const epoch = useTaskDetailReconnectEpoch();
  const [seed, setSeed] = useState<TaskSwarmState | null>(null);
  const [error, setError] = useState(false);
  useEffect(() => {
    if (snapshot) return;
    let cancelled = false;
    setSeed(null);
    setError(false);
    getTaskSwarm(task.id)
      .then((swarm) => {
        if (!cancelled) setSeed(swarm);
      })
      .catch(() => {
        if (!cancelled) setError(true);
      });
    return () => {
      cancelled = true;
    };
  }, [task.id, epoch, snapshot]);
  const detail = snapshot?.swarm ?? seed;
  if (!detail)
    return (
      <div className="p-6 text-sm text-muted-foreground">
        <button onClick={nav.onBack}>Agents</button> · {error ? "Conversation unavailable" : "Loading conversation…"}
      </div>
    );
  return (
    <SwarmConversation
      {...nav}
      swarm={template}
      task={task}
      roster={detail}
      comments={detail.messages}
      onChat={onChat}
    />
  );
}

export function SwarmConversation({
  swarm,
  task,
  roster,
  comments,
  onChat,
  onEdit,
  instance,
  onBack,
  onStarted,
  onTask,
}: Navigation & {
  swarm?: AgentSwarm;
  task?: ChannelTask;
  roster?: TaskSwarmState | null;
  comments?: TaskComment[];
  onChat?: (id: string) => void;
  instance?: SwarmInstance;
  onStarted?: (id: string) => void;
}) {
  const [body, setBody] = useState("");
  const [taskId, setTaskId] = useState("");
  const [sending, setSending] = useState(false);
  const { tasks } = useAllTasks();
  const [adding, setAdding] = useState(false);
  const [profile, setProfile] = useState("");
  const input = useRef<HTMLTextAreaElement>(null);
  const choices = templateMembers(swarm);
  const posts = task
    ? (comments ?? []).map((c) => ({
        id: c.id,
        author: c.sender_handle ? "@" + c.sender_handle : c.author_label,
        body: c.body,
        created_at: c.created_at,
      }))
    : (instance?.posts ?? []);
  const end = useRef<HTMLDivElement>(null);
  const lastTarget = useRef("");
  useEffect(() => {
    const focus = () => {
      const id = window.location.hash.slice(1);
      const target = id.startsWith("comment-") ? document.getElementById(id) : null;
      if (target && task) {
        if (lastTarget.current !== id) {
          target.scrollIntoView({ block: "start" });
          lastTarget.current = id;
          const commentId = id.slice(8);
          if (task.unread_mentions?.some((m) => m.comment_id === commentId))
            void markTaskMentionRead(task.id, commentId).catch(() => {
              lastTarget.current = "";
            });
        }
      } else if (!lastTarget.current) end.current?.scrollIntoView({ block: "nearest" });
    };
    focus();
    window.addEventListener("hashchange", focus);
    return () => window.removeEventListener("hashchange", focus);
  }, [posts.length, task]);
  const busy = instance?.peers.some((p) => p.working);
  const linked = task ?? tasks.find((task) => task.id === instance?.task_id);
  async function send() {
    if (sending || !body.trim() || (adding && !profile)) return;
    setSending(true);
    try {
      if (task) await postTaskSwarmMessage(task.id, body.trim());
      else if (instance && adding) {
        await request("POST", "/api/v1/swarm-instances/" + instance.id + "/messages", {
          add_profile_id: profile,
          body: body.trim(),
        });
        setAdding(false);
        setProfile("");
      } else if (swarm) {
        const result = await postToSwarm(swarm.id, instance?.id, body.trim(), taskId || undefined);
        if (!instance) onStarted?.(result.id);
      }
      setBody("");
      setTaskId("");
    } catch (e) {
      toast.error(e instanceof Error ? e.message : "Could not send message.");
    } finally {
      setSending(false);
    }
  }
  return (
    <div className="flex min-h-0 min-w-0 flex-1 flex-col">
      <header
        {...titleBarDragDeep}
        className={`flex items-center gap-2 border-b border-border/50 px-4 text-sm ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
      >
        <MobileShellHeaderLeading />
        <button onClick={onBack} className="text-muted-foreground">
          Agents
        </button>
        <span className="text-muted-foreground">/</span>
        <FadeText className="min-w-0 flex-1">{task?.swarm_instance_slug ?? instance?.slug ?? swarm?.label}</FadeText>
        {onEdit && (
          <Button variant="ghost" size="sm" onClick={onEdit}>
            Edit template
          </Button>
        )}
        {instance && (
          <Button
            variant="ghost"
            size="sm"
            disabled={busy}
            onClick={async () => {
              try {
                await endSwarm(instance.id);
                onBack();
              } catch {
                toast.error("Could not end this swarm.");
              }
            }}
          >
            End swarm
          </Button>
        )}
      </header>
      <div data-scrollable className="max-h-[40%] shrink-0 overflow-y-auto border-b border-border/50">
        <div className="mx-auto max-w-3xl px-5 py-3">
          <h2 className="text-base font-semibold">{swarm?.label ?? task?.assignee_label}</h2>
          <p className="text-xs text-muted-foreground">
            {swarm?.team_name && swarm.team_name + " · "}Team conversation
          </p>
          {task && onChat ? (
            <TaskSwarmRoster
              taskId={task.id}
              swarm={roster ?? null}
              swarmInstanceSlug={task.swarm_instance_slug}
              profiles={choices}
              onReload={() => {}}
              onOpenChat={onChat}
              onSteerHandle={(handle) => {
                setBody((prev) => prev + "@" + handle + " ");
                input.current?.focus();
              }}
            />
          ) : (
            <div className="mt-2 flex flex-wrap gap-x-4 gap-y-1 text-xs">
              {instance
                ? instance.peers.map((p) => (
                    <span key={p.handle} className={p.working ? "text-blue-500" : "text-muted-foreground"}>
                      @{p.handle} · {p.working ? "working" : "idle"}
                    </span>
                  ))
                : swarm?.participants.map((p, i) => <span key={i}>{p.label}</span>)}
              {instance && choices.length > 0 && (
                <button
                  className="text-foreground"
                  onClick={() => {
                    setAdding(!adding);
                    setProfile("");
                    input.current?.focus();
                  }}
                >
                  {adding ? "Cancel addition" : "+ Add participant"}
                </button>
              )}
            </div>
          )}
          {linked && (
            <button className="mt-2 block w-full text-left text-sm text-blue-500" onClick={() => onTask(linked.id)}>
              <FadeText>
                {linked.task_key} {linked.title}
              </FadeText>
            </button>
          )}
        </div>
      </div>
      <div data-scrollable className="min-h-0 flex-1 overflow-y-auto">
        <div className="mx-auto max-w-3xl space-y-5 px-5 py-5">
          {posts.map((post, i) => (
            <article key={i} id={"id" in post ? "comment-" + post.id : undefined}>
              <div className="mb-1 flex flex-wrap items-baseline gap-x-2 text-sm font-medium">
                {post.author}
                <time className="text-xs font-normal text-muted-foreground">
                  {new Date(post.created_at).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" })}
                </time>
              </div>
              <MessageMarkdown>{post.body}</MessageMarkdown>
            </article>
          ))}
          <div ref={end} />
        </div>
      </div>
      <div className="mx-auto w-full max-w-3xl p-4">
        <div className="rounded-xl border border-border/60 bg-muted/30 p-3">
          {adding && (
            <select
              aria-label="Participant"
              className="mb-2 w-full bg-background text-sm"
              value={profile}
              onChange={(e) => setProfile(e.target.value)}
            >
              <option value="">Choose a template member</option>
              {choices.map((p) => (
                <option key={p.id} value={p.id}>
                  {p.label}
                </option>
              ))}
            </select>
          )}
          <textarea
            ref={input}
            aria-label="Message swarm"
            rows={3}
            className="w-full resize-none bg-transparent text-sm outline-none"
            value={body}
            disabled={sending}
            placeholder={
              adding
                ? "Give the new participant a brief…"
                : instance || task
                  ? "Message everyone or @mention a participant…"
                  : "What should the team work on?"
            }
            onChange={(e) => setBody(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter" && !e.shiftKey && !e.nativeEvent.isComposing) {
                e.preventDefault();
                void send();
              }
            }}
          />
          <div className="flex items-center justify-between gap-3">
            {!task && !adding ? (
              <select
                className="min-w-0 max-w-64 bg-background text-xs text-muted-foreground"
                aria-label="Link task"
                value={taskId}
                onChange={(e) => setTaskId(e.target.value)}
              >
                <option value="">{linked ? "Change linked task" : "Link task (optional)"}</option>
                {tasks.map((t) => (
                  <option key={t.id} value={t.id}>
                    {t.task_key} {t.title}
                  </option>
                ))}
              </select>
            ) : (
              <span />
            )}
            <Button size="sm" disabled={sending || !body.trim() || (adding && !profile)} onClick={send}>
              {adding ? "Add participant" : instance || task ? "Send" : "Start swarm"}
            </Button>
          </div>
        </div>
      </div>
    </div>
  );
}
