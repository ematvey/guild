import { useScrollPin } from "../thread/hooks/use-scroll-pin";
import { ChatTranscript } from "../thread/ChatTranscript";
import { CHAT_COLUMN_CLASS } from "../thread/blocks";
import { Avatar } from "@guild/ui/components/avatar";
import { withAttachmentLinks } from "../channels/ChannelAttachments";
import { splitMiddleDrop, swarmDraftRecipients, templateMembers } from "./active-swarms";
import { useEffect, useId, useRef, useState, type CSSProperties } from "react";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { toast } from "sonner";
import {
  addSwarmPeer,
  endSwarm,
  getSwarmInstance,
  postToSwarm,
  retireSwarmPeer,
  saveSwarmInstanceAsTemplate,
  setSwarmInstancePaused,
  updateSwarmInstance,
  updateSwarmPeer,
  type AddSwarmPeerInput,
  type AgentSwarm,
  type SaveSwarmTemplateInput,
  type SwarmInstance,
  type SwarmPeer,
  type UpdateSwarmInstanceInput,
  type UpdateSwarmPeerInput,
} from "../../lib/api/swarms";
import type { TeamExecutor } from "../../lib/api/executors";
import type { ProfileRow } from "../org/runtime/runtime-api";
import type { Choice } from "./SwarmMemberEditor";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import { MobileShellHeaderLeading } from "../thread/surfaces/mobile-shell-context";
import { useAllTasks } from "../channels/channel-tasks-store";
import { ChannelMessageBody } from "../channels/ChannelMentions";
import { ChannelMessageHeader } from "../channels/ChannelMessageHeader";
import { EntityComposer, type EntityComposerHandle, type EntityComposerSendPayload } from "../channels/EntityComposer";
import type { ChannelMember } from "../../lib/api/channels";
import { Sheet, SheetContent, SheetTitle, SheetTrigger, SheetDescription } from "@guild/ui/components/sheet";
import {
  DropdownMenu,
  DropdownMenuTrigger,
  DropdownMenuContent,
  DropdownMenuItem,
} from "@guild/ui/components/dropdown-menu";
import { Icon } from "@guild/ui/components/icon";
import { MoreHorizontalIcon, UserGroupIcon, ArrowLeft01Icon } from "@hugeicons/core-free-icons";
import { useIsMobile } from "@guild/ui/hooks/use-mobile";

import {
  getTaskSwarm,
  listTaskComments,
  markTaskMentionRead,
  type ChannelTask,
  type TaskComment,
} from "../../lib/api/channel-tasks";
import { useSyncedTaskDetail, useTaskDetailReconnectEpoch } from "../../lib/workspace-sync-store";
import { TaskSwarmRoster } from "../channels/TaskSwarmPanel";

import { SwarmRunView, resolveView } from "./SwarmRunView";

type Navigation = {
  runView?: string;
  changeView?: (view: string) => void;
  onBack: () => void;
  onTask: (id: string) => void;
  onEdit?: () => void;
  isAdmin?: boolean;
  profiles?: Pick<ProfileRow, "id" | "slug" | "label" | "description">[];
  modelChoices?: Choice[];
  integrations?: Choice[];
  executors?: TeamExecutor[];
  onSavedTemplate?: (template: AgentSwarm) => void;
};

export function TaskConversation({
  task,
  template,
  onChat,
  ...nav
}: Navigation & { task: ChannelTask; template?: AgentSwarm; onChat: (id: string) => void }) {
  const snapshot = useSyncedTaskDetail(task.id);
  const epoch = useTaskDetailReconnectEpoch();
  const [seed, setSeed] = useState<{ swarm: SwarmInstance | null; comments: TaskComment[] } | null>(null);
  const [error, setError] = useState(false);

  useEffect(() => {
    if (snapshot) return;
    let cancelled = false;
    setSeed(null);
    setError(false);
    Promise.all([
      task.swarm_instance_id ? getSwarmInstance(task.swarm_instance_id) : getTaskSwarm(task.id),
      listTaskComments(task.id),
    ])
      .then(([swarm, comments]) => {
        if (!cancelled) setSeed({ swarm, comments });
      })
      .catch(() => {
        if (!cancelled) setError(true);
      });
    return () => {
      cancelled = true;
    };
  }, [task.id, task.swarm_instance_id, epoch, snapshot]);

  const detail = snapshot?.swarm ?? seed?.swarm;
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
      instance={detail}
      activity={snapshot?.comments ?? seed?.comments}
      onChat={onChat}
    />
  );
}

export function SwarmConversation({
  runView,
  changeView,
  swarm,
  task,
  activity,
  onChat,
  onEdit,
  instance,
  onBack,
  onStarted,
  onTask,
  isAdmin = false,
  profiles = [],
  modelChoices = [],
  integrations = [],
  executors = [],
  onSavedTemplate,
}: Navigation & {
  swarm?: AgentSwarm;
  task?: ChannelTask;
  activity?: TaskComment[];
  onChat?: (id: string) => void;
  instance?: SwarmInstance;
  onStarted?: (id: string) => void;
}) {
  const [linking, setLinking] = useState(false);
  const [taskId, setTaskId] = useState("");
  const [members, setMembers] = useState<ChannelMember[]>([]);
  const [open, setOpen] = useState(false);
  const [showAllDormant, setShowAllDormant] = useState(false);
  const [expandedPeers, setExpandedPeers] = useState<SwarmPeer[] | null>(null);
  const [loadingDormant, setLoadingDormant] = useState(false);
  const pendingMention = useRef<string | null>(null);
  const composer = useRef<EntityComposerHandle>(null);
  const mobile = useIsMobile();
  const { tasks } = useAllTasks();
  const choices = templateMembers(swarm);

  useEffect(() => {
    setShowAllDormant(false);
    setExpandedPeers(null);
  }, [instance?.id]);

  const basePeers = instance?.peers ?? [];
  const peers = showAllDormant && expandedPeers ? expandedPeers : basePeers;
  const totalPeers = instance?.total_peers ?? basePeers.length;
  const dormantCount = instance?.dormant_count ?? 0;
  const working = peers.filter((p) => p.working || p.status === "working").length;

  async function toggleShowDormant() {
    if (!instance?.id || loadingDormant) return;
    if (showAllDormant) {
      setShowAllDormant(false);
      return;
    }
    setLoadingDormant(true);
    try {
      const full = await getSwarmInstance(instance.id, { includeDormant: true });
      setExpandedPeers(full.peers);
      setShowAllDormant(true);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not load dormant participants");
    } finally {
      setLoadingDormant(false);
    }
  }

  async function togglePeerPause(peerId: string, nextPaused: boolean) {
    if (!instance?.id) return;
    try {
      await updateSwarmPeer(instance.id, peerId, nextPaused ? "paused" : "idle");
      toast.success(nextPaused ? "Participant paused" : "Participant resumed");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not update participant");
    }
  }

  async function toggleSwarmPause() {
    if (!instance?.id) return;
    try {
      await setSwarmInstancePaused(instance.id, !instance.paused);
      toast.success(instance.paused ? "Swarm resumed" : "Swarm paused");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not update swarm state");
    }
  }

  async function handleUpdatePeer(peerId: string, patch: UpdateSwarmPeerInput) {
    if (!instance?.id) return;
    try {
      const updated = await updateSwarmPeer(instance.id, peerId, patch);
      if (patch.handle && updated.handle && changeView) {
        changeView(`${view}:team:${encodeURIComponent(updated.handle)}`);
      }
      toast.success("Participant updated");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not update participant");
      throw err;
    }
  }

  async function handleRetirePeer(peerId: string) {
    if (!instance?.id) return;
    try {
      await retireSwarmPeer(instance.id, peerId);
      toast.success("Participant retired");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not retire participant");
      throw err;
    }
  }

  async function handleAddPeer(input: AddSwarmPeerInput) {
    if (!instance?.id) return;
    try {
      const added = await addSwarmPeer(instance.id, input);
      toast.success(`Added @${added.handle}`);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not add participant");
      throw err;
    }
  }

  async function handleUpdateInstance(patch: UpdateSwarmInstanceInput) {
    if (!instance?.id) return;
    try {
      await updateSwarmInstance(instance.id, patch);
      toast.success("Swarm settings saved");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not update swarm settings");
      throw err;
    }
  }

  async function handleSaveAsTemplate(input?: SaveSwarmTemplateInput) {
    if (!instance?.id) return;
    try {
      const saved = await saveSwarmInstanceAsTemplate(instance.id, input);
      toast.success(`Saved template "${saved.label}"`);
      onSavedTemplate?.(saved);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not save swarm as template");
      throw err;
    }
  }

  const posts = (instance?.posts ?? []).map((p, i) => {
    const senderHandle = p.sender_handle || peers.find((peer) => "@" + peer.handle === p.author)?.handle || undefined;
    return {
      id: String(p.id ?? i),
      author_label: p.author,
      addressed_handles: p.addressed_handles,
      human_reply: p.human_reply,
      author_user_id: p.author_user_id ?? null,
      author_avatar_url: null,
      sender_handle: senderHandle,
      body: p.body,
      created_at: p.created_at,
    };
  });

  const speakers = new Map<string, string>();
  for (const { sender_handle: handle } of posts) {
    if (handle && !speakers.has(handle)) speakers.set(handle, `var(--chart-${1 + (speakers.size % 6)})`);
  }
  // Display the canonical peer handle everywhere so sidebar, message headers,
  // composer recipient pills, and inserted @mentions never diverge.
  const displayHandle = (handle: string) => handle;
  const view = window.location.hash.startsWith("#comment-") ? "chat" : resolveView(runView);
  const follow = useRef(true);
  const mention = (handle: string) => composer.current?.insertMentionHandle(handle);
  const transcript = useRef<HTMLDivElement>(null);
  const [atBottom, setAtBottom] = useState(true);
  const conversationId = instance?.id ?? task?.id ?? swarm?.id ?? null;
  const scroll = useScrollPin({
    pane: transcript,
    stick: follow,
    setAtBottom,
    scrollRestoreRef: useRef(null),
    earlierAnchor: useRef(null),
    displayedChatId: conversationId + view,
    blocks: posts,
    repinKeys: [posts.length],
    onNearTop: () => {},
  });
  const turnItems = posts.map((post, i) => ({
    key: post.id,
    index: i + 1,
    working: false,
    ts: post.created_at,
    preview: `${post.sender_handle ?? post.author_label} · ${post.body.slice(0, 120).replace(/\s+/g, " ")}`,
  }));
  const lastTarget = useRef("");
  useEffect(() => {
    const focus = () => {
      const id = window.location.hash.slice(1);
      const target = id.startsWith("comment-") ? document.getElementById(id) : null;
      if (target && task) {
        if (lastTarget.current !== id) {
          follow.current = false;
          target.scrollIntoView({ block: "start" });
          lastTarget.current = id;
          const commentId = id.slice(8);
          if (task.unread_mentions?.some((m) => m.comment_id === commentId))
            void markTaskMentionRead(task.id, commentId).catch(() => {
              lastTarget.current = "";
            });
        }
      }
    };
    focus();
    window.addEventListener("hashchange", focus);
    return () => window.removeEventListener("hashchange", focus);
  }, [posts.length, task, view]);

  const busy = peers.some((p) => p.working || p.status === "working");
  const isDirectInstance = Boolean(instance && !instance.assigned && !task);
  const linked = task ?? tasks.find((t) => t.id === instance?.task_id);

  async function send({ body: text, attachments }: EntityComposerSendPayload) {
    const body = withAttachmentLinks(text, attachments);
    follow.current = true;
    const result = await postToSwarm(swarm?.id, instance?.id, body, taskId || undefined);
    setTaskId("");
    setLinking(false);
    if (!instance && result?.id) onStarted?.(result.id);
  }

  function failed(err: unknown) {
    toast.error(err instanceof Error ? err.message : "Could not send message.");
  }

  const title = instance?.label || instance?.slug || task?.swarm_instance_slug || swarm?.label;
  const isPersonal = Boolean(swarm?.personal || instance?.personal);
  const active = Boolean(instance);

  const chatPane = (
    <ChatTranscript
      viewChatId={conversationId}
      inlineHeader
      turnItems={turnItems}
      scroll={{ ...scroll, pane: transcript, atBottom }}
    >
      {!active && (
        <div className="space-y-2">
          <h2 className="text-base font-semibold">Start swarm</h2>
          <p className="text-sm text-muted-foreground">
            {isPersonal ? "Personal · " : ""}
            {swarm?.participants.map((p) => p.label).join(" · ")}
          </p>
        </div>
      )}
      {posts.map((p) => (
        <article
          key={p.id}
          data-user-turn={p.id}
          id={`comment-${p.id}`}
          className="min-w-0 border-l-[3px] border-transparent pl-2.5"
          style={
            p.sender_handle
              ? ({
                  "--speaker": speakers.get(p.sender_handle),
                  borderColor: "color-mix(in srgb, var(--speaker) 72%, transparent)",
                } as CSSProperties)
              : undefined
          }
        >
          <div className="flex items-start gap-2 pb-1">
            <Avatar
              name={p.sender_handle?.split("-").slice(-2).join(" ") ?? p.author_label}
              src={p.author_avatar_url}
              className={
                p.sender_handle
                  ? "size-8 rounded-lg border-transparent bg-[color-mix(in_srgb,var(--speaker)_14%,transparent)] text-xs !text-[color:var(--speaker)]"
                  : "size-8 rounded-lg text-xs"
              }
            />
            <div className="min-w-0">
              <ChannelMessageHeader
                message={p}
                participantHandle={p.sender_handle}
                participantLabel={p.sender_handle ? displayHandle(p.sender_handle) : undefined}
                plainAuthor={!p.sender_handle}
                members={members}
                onMention={mention}
              />
              <div className="text-xs leading-5">
                {p.human_reply ? (
                  <span className="text-muted-foreground">Reply to user</span>
                ) : p.addressed_handles?.length ? (
                  <span className="font-medium text-foreground [overflow-wrap:anywhere]">
                    To{" "}
                    {p.addressed_handles.map((handle, i) => (
                      <span key={handle}>
                        {i > 0 ? ", " : ""}
                        <button
                          type="button"
                          className="hover:underline"
                          title={`@${handle}`}
                          aria-label={`Mention @${handle}`}
                          onClick={() => mention(handle)}
                        >
                          @{displayHandle(handle)}
                        </button>
                      </span>
                    ))}
                  </span>
                ) : (
                  <span className="inline-flex items-center gap-1 text-muted-foreground">
                    <Icon icon={UserGroupIcon} className="size-3.5" aria-hidden="true" />
                    Everyone
                  </span>
                )}
              </div>
            </div>
          </div>
          <SwarmFoldedBody
            body={p.body}
            members={members}
            onMention={mention}
            onOpenTask={onTask}
            onToggle={scroll.onFrameToggle}
          />
        </article>
      ))}
    </ChatTranscript>
  );

  const composerPane = (
    <EntityComposer
      floatingColumnClassName={CHAT_COLUMN_CLASS}
      composerRef={composer}
      scopeKey={"swarm:" + (instance?.id ?? task?.id ?? swarm?.id)}
      channelId={linked?.channel_id ?? null}
      enableAttachments
      floatingRef={scroll.setComposerEl}
      addMenuItems={
        active ? (
          <DropdownMenuItem onSelect={() => setOpen(true)}>
            <Icon icon={UserGroupIcon} aria-hidden="true" />
            Participants
          </DropdownMenuItem>
        ) : undefined
      }
      variant="floating"
      placeholder={active ? "Message swarm…" : "What should the team work on?"}
      ariaLabel="Message swarm"
      sendAriaLabel={active ? "Send" : "Start swarm"}
      extraMentionCandidates={peers.map((p) => ({
        id: p.handle,
        handle: p.handle,
        secondary: p.working || p.status === "working" ? "Working" : p.status === "paused" ? "Paused" : "Idle",
      }))}
      onMembersChange={setMembers}
      onSend={send}
      onSendError={failed}
      headerSlot={
        !task && (!instance || linking) ? (
          <select
            aria-label="Link task"
            className="mb-1 max-w-full bg-background py-1 text-xs text-muted-foreground"
            value={taskId}
            onChange={(e) => setTaskId(e.target.value)}
          >
            <option value="">Link task (optional)</option>
            {tasks.map((t) => (
              <option key={t.id} value={t.id}>
                {t.task_key} {t.title}
              </option>
            ))}
          </select>
        ) : active ? (
          (draft, replace) => {
            const { handles } = swarmDraftRecipients(draft);
            const addressed = peers.filter((p) => handles.has(p.handle.toLowerCase()));
            const without = (remove: string[]) => swarmDraftRecipients(draft, remove).text;
            return (
              <div
                data-scrollable
                className="mb-1 flex items-center gap-3 overflow-x-auto whitespace-nowrap text-xs text-muted-foreground"
              >
                <button
                  type="button"
                  aria-pressed={!addressed.length}
                  className="py-1 aria-pressed:text-foreground aria-pressed:underline underline-offset-4"
                  onClick={() => replace(without(addressed.map((p) => p.handle.toLowerCase())))}
                >
                  Everyone
                </button>
                {peers.map((p) => (
                  <button
                    key={p.handle}
                    type="button"
                    aria-pressed={addressed.includes(p)}
                    className="py-1 aria-pressed:text-blue-500 aria-pressed:underline underline-offset-4"
                    onClick={() =>
                      replace(addressed.includes(p) ? without([p.handle.toLowerCase()]) : `@${p.handle} ${draft}`)
                    }
                  >
                    @{displayHandle(p.handle)}
                  </button>
                ))}
              </div>
            );
          }
        ) : undefined
      }
    />
  );

  return (
    <div className="relative flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
      <header
        {...titleBarDragDeep}
        className={`flex shrink-0 items-center gap-1 border-b border-border/50 px-2 sm:px-4 text-sm ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
      >
        <MobileShellHeaderLeading />
        <Button variant="ghost" size="sm" aria-label="Back to agents" className="hidden sm:flex" onClick={onBack}>
          <Icon icon={ArrowLeft01Icon} className="size-4" />
        </Button>
        <FadeText className="min-w-0 flex-1 font-medium" title={title}>
          {title}
        </FadeText>
        {isPersonal && <span className="shrink-0 px-1 text-xs text-muted-foreground">Personal</span>}
        {linked && (
          <Button
            variant="ghost"
            size="sm"
            title={linked.title}
            onClick={() => onTask(linked.id)}
            className="max-w-28 px-1.5 text-xs text-muted-foreground"
          >
            <FadeText>{linked.task_key || "Task"}</FadeText>
          </Button>
        )}
        {active && (
          <Sheet open={open} onOpenChange={setOpen}>
            <SheetTrigger asChild>
              <Button
                variant="ghost"
                size="sm"
                aria-label={`Participants, ${working} working of ${totalPeers}`}
                className="gap-1 px-2"
              >
                {working > 0 && <span className="size-1.5 rounded-full bg-blue-500" />}
                <Icon icon={UserGroupIcon} className="size-4" />
                {totalPeers}
              </Button>
            </SheetTrigger>
            <SheetContent
              onCloseAutoFocus={(event) => {
                if (!pendingMention.current) return;
                event.preventDefault();
                mention(pendingMention.current);
                pendingMention.current = null;
              }}
              side={mobile ? "bottom" : "right"}
              className={
                mobile
                  ? "max-h-[85dvh] rounded-t-2xl px-4 pt-4 pb-[max(1rem,env(safe-area-inset-bottom))]"
                  : "w-[28rem] max-w-full p-5"
              }
            >
              <div>
                <SheetTitle>Participants</SheetTitle>
                <SheetDescription>{title}</SheetDescription>
              </div>
              <div data-scrollable className="min-h-0 overflow-y-auto">
                <TaskSwarmRoster
                  instanceId={instance?.id}
                  swarm={instance ?? null}
                  profiles={choices}
                  onReload={() => {}}
                  onOpenChat={(chatId) => {
                    setOpen(false);
                    onChat?.(chatId);
                  }}
                  onSteerHandle={(handle) => {
                    pendingMention.current = handle;
                    setOpen(false);
                  }}
                />
              </div>
            </SheetContent>
          </Sheet>
        )}
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button variant="ghost" size="sm" className="px-2" aria-label="Swarm actions">
              <Icon icon={MoreHorizontalIcon} className="size-4" />
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end">
            {instance && (
              <DropdownMenuItem onSelect={() => void toggleSwarmPause()}>
                {instance.paused ? "Resume swarm" : "Pause swarm"}
              </DropdownMenuItem>
            )}
            {isDirectInstance && (
              <DropdownMenuItem
                onSelect={() => {
                  setLinking(!linking);
                  setTaskId("");
                }}
              >
                {linking ? "Cancel task link" : linked ? "Change linked task" : "Link task"}
              </DropdownMenuItem>
            )}
            {onEdit && <DropdownMenuItem onSelect={onEdit}>Edit template</DropdownMenuItem>}
            {isDirectInstance && instance && (
              <DropdownMenuItem
                disabled={busy}
                onSelect={async () => {
                  try {
                    await endSwarm(instance.id);
                    onBack();
                  } catch (e) {
                    failed(e);
                  }
                }}
              >
                End swarm
              </DropdownMenuItem>
            )}
            <DropdownMenuItem onSelect={onBack}>All agents</DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
      </header>
      {active && changeView ? (
        <SwarmRunView
          view={view}
          route={runView}
          change={changeView}
          peers={peers}
          totalPeers={totalPeers}
          dormantCount={dormantCount}
          showingAllDormant={showAllDormant}
          loadingDormant={loadingDormant}
          onToggleShowDormant={() => void toggleShowDormant()}
          posts={posts}
          display={displayHandle}
          task={linked}
          workspace={instance?.workspace}
          instance={instance}
          paused={instance?.paused}
          isAdmin={isAdmin}
          profiles={profiles}
          modelChoices={modelChoices}
          integrations={integrations}
          executors={executors}
          onToggleSwarmPause={() => void toggleSwarmPause()}
          onOpenParticipants={() => setOpen(true)}
          onChat={onChat}
          onTogglePeerPause={togglePeerPause}
          onUpdatePeer={handleUpdatePeer}
          onRetirePeer={handleRetirePeer}
          onAddPeer={handleAddPeer}
          onUpdateInstance={handleUpdateInstance}
          onSaveAsTemplate={handleSaveAsTemplate}
          composerHeight={scroll.composerH}
          members={members}
          mention={mention}
          onTask={onTask}
          activity={activity}
          cite={(text) => composer.current?.prependToken(text)}
          chat={chatPane}
          composer={composerPane}
        />
      ) : (
        <>
          {chatPane}
          {composerPane}
        </>
      )}
    </div>
  );
}

// Fold large swarm messages by dropping the middle so the opening context and
// closing verdict, commit reference, or question remain visible together.
export function SwarmFoldedBody({
  body,
  members,
  onMention,
  onOpenTask,
  onToggle,
  className = "text-base",
}: {
  body: string;
  members: ChannelMember[];
  onMention: (handle: string) => void;
  onOpenTask: (id: string) => void;
  onToggle?: () => void;
  className?: string;
}) {
  const id = useId();
  const root = useRef<HTMLDivElement>(null);
  const [expanded, setExpanded] = useState(false);
  const fold = splitMiddleDrop(body);

  function toggle() {
    onToggle?.();
    if (expanded && root.current && root.current.getBoundingClientRect().top < 0) {
      root.current.closest("article, section, details")?.scrollIntoView({ block: "start" });
    }
    setExpanded((prev) => !prev);
  }

  if (!fold) {
    return (
      <div className={className}>
        <ChannelMessageBody
          body={body}
          members={members}
          className="[&>:first-child]:mt-0 [&>:last-child]:mb-0"
          onMention={onMention}
          onOpenTask={onOpenTask}
        />
      </div>
    );
  }

  const omittedLabel =
    fold.omittedLines > 0
      ? `${fold.omittedLines} ${fold.omittedLines === 1 ? "line" : "lines"} omitted`
      : `${fold.omittedChars} chars omitted`;

  return (
    <div ref={root} id={id} className={className}>
      {expanded ? (
        <>
          <ChannelMessageBody
            body={body}
            members={members}
            className="[&>:first-child]:mt-0 [&>:last-child]:mb-0"
            onMention={onMention}
            onOpenTask={onOpenTask}
          />
          <button
            type="button"
            aria-expanded={true}
            aria-controls={id}
            onClick={toggle}
            className="mt-2 flex w-full items-center gap-2 text-left text-xs text-muted-foreground hover:text-foreground"
          >
            <span aria-hidden="true" className="h-px w-3 shrink-0 border-t border-dashed border-border" />
            <span className="shrink-0 tabular-nums">Hide middle</span>
            <span aria-hidden="true" className="h-px flex-1 border-t border-dashed border-border" />
          </button>
        </>
      ) : (
        <>
          {fold.head && (
            <ChannelMessageBody
              body={fold.head}
              members={members}
              className="[&>:first-child]:mt-0 [&>:last-child]:mb-0"
              onMention={onMention}
              onOpenTask={onOpenTask}
            />
          )}
          <button
            type="button"
            aria-expanded={false}
            aria-controls={id}
            onClick={toggle}
            className="my-2 flex w-full items-center gap-2 text-left text-xs text-muted-foreground hover:text-foreground"
          >
            <span aria-hidden="true" className="h-px w-3 shrink-0 border-t border-dashed border-border" />
            <span className="shrink-0 tabular-nums">⋯ {omittedLabel} · Show middle</span>
            <span aria-hidden="true" className="h-px flex-1 border-t border-dashed border-border" />
          </button>
          {fold.tail && (
            <ChannelMessageBody
              body={fold.tail}
              members={members}
              className="[&>:first-child]:mt-0 [&>:last-child]:mb-0"
              onMention={onMention}
              onOpenTask={onOpenTask}
            />
          )}
        </>
      )}
    </div>
  );
}
