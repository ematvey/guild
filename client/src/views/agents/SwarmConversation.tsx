import { useEffect, useRef, useState } from "react";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { toast } from "sonner";
import { endSwarm, postToSwarm, type AgentSwarm, type SwarmInstance } from "../../lib/api/swarms";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import { MobileShellHeaderLeading } from "../thread/surfaces/mobile-shell-context";
import { useAllTasks } from "../channels/channel-tasks-store";
import { MessageMarkdown } from "../markdown";

export function SwarmConversation({
  swarm,
  instance,
  onBack,
  onStarted,
  onTask,
}: {
  swarm: AgentSwarm;
  instance?: SwarmInstance;
  onBack: () => void;
  onStarted: (id: string) => void;
  onTask: (id: string) => void;
}) {
  const [body, setBody] = useState("");
  const [taskId, setTaskId] = useState("");
  const [sending, setSending] = useState(false);
  const { tasks } = useAllTasks();
  const end = useRef<HTMLDivElement>(null);
  useEffect(() => end.current?.scrollIntoView({ block: "nearest" }), [instance?.posts.length]);
  const busy = instance?.peers.some((p) => p.working);
  const linked = tasks.find((task) => task.id === instance?.task_id);
  async function send() {
    if (sending || !body.trim()) return;
    setSending(true);
    try {
      const result = await postToSwarm(swarm.id, instance?.id, body.trim(), taskId || undefined);
      setBody("");
      setTaskId("");
      if (!instance) onStarted(result.id);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : "Could not send message.");
    } finally {
      setSending(false);
    }
  }
  return (
    <div className="flex min-w-0 flex-1 flex-col">
      <header
        {...titleBarDragDeep}
        className={`flex items-center gap-2 border-b border-border/50 px-4 text-sm ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
      >
        <MobileShellHeaderLeading />
        <button onClick={onBack} className="text-muted-foreground">
          Agents
        </button>
        <span className="text-muted-foreground">/</span>
        <FadeText className="min-w-0 flex-1">{instance?.slug ?? swarm.label}</FadeText>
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
      <div data-scrollable className="min-h-0 flex-1 overflow-y-auto">
        <div className="mx-auto max-w-3xl space-y-5 px-5 py-6">
          <div>
            <h2 className="text-base font-semibold">{swarm.label}</h2>
            <p className="text-xs text-muted-foreground">{swarm.team_name} · Team conversation</p>
            <div className="mt-2 flex flex-wrap gap-x-4 gap-y-1 text-xs">
              {instance
                ? instance.peers.map((p) => (
                    <span key={p.handle} className={p.working ? "text-blue-500" : "text-muted-foreground"}>
                      @{p.handle} · {p.working ? "working" : "idle"}
                    </span>
                  ))
                : swarm.participants.map((p, i) => <span key={i}>{p.label}</span>)}
            </div>
            {linked && (
              <button className="mt-2 text-sm text-blue-500" onClick={() => onTask(linked.id)}>
                {linked.task_key} {linked.title}
              </button>
            )}
          </div>
          {instance?.posts.map((post, i) => (
            <article key={i}>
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
          <textarea
            aria-label="Message swarm"
            rows={3}
            className="w-full resize-none bg-transparent text-sm outline-none"
            value={body}
            disabled={sending}
            placeholder={instance ? "Message everyone or @mention a participant…" : "What should the team work on?"}
            onChange={(e) => setBody(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter" && !e.shiftKey && !e.nativeEvent.isComposing) {
                e.preventDefault();
                void send();
              }
            }}
          />
          <div className="flex items-center justify-between gap-3">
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
            <Button size="sm" disabled={sending || !body.trim()} onClick={send}>
              {instance ? "Send" : "Start swarm"}
            </Button>
          </div>
        </div>
      </div>
    </div>
  );
}
