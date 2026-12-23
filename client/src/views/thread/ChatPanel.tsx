// The chat column: the open thread, its composer, preview pane and overlays.
// This component owns the chat's own state (thread store, composer, draft,
// outgoing queue and socket reconciliation) so the sidebar is a sibling that
// never re-renders when the member types or a turn streams.
import { memo, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from "react";

import { readDraft, writeDraft } from "../../lib/drafts";
import { HAS_ENGINE, HAS_SHELL, apiUrl } from "../../lib/session";
import { runningWebBundle, useWorkspaceIdentity, webBundleOutdated } from "../../lib/workspace-store";
import { machineId } from "../../lib/machine-rpc";
import { chatProjectOf, type PickedProject } from "../projects/projects";
import { titleBarDrag } from "../../lib/titlebar";
import { ThreadOverlays } from "./ThreadOverlays";
import { agentDeleting, busyFrom, remoteMachine, pruneStopping, threadAccess, threadFacts } from "./status";
import { CHAT_ROOT, type ChatRoute } from "./route";
import type { PushRoute } from "./hooks/use-thread-route";
import { ThreadPane } from "./thread-pane";
import { GenuiHostContext, type GenuiHost } from "../genui/actions";
import { ThreadHeader } from "./thread-header";
import { ThreadComposer } from "./thread-composer";
import { SubagentsPanel } from "./components/SubagentsPanel";
import { NotificationsOffer } from "./notifications-offer";
import { useChatData } from "./hooks/use-chat-data";
import { useThreadStore } from "./hooks/use-thread-store";
import { useComposer } from "./hooks/use-composer";
import { useOutgoing } from "./hooks/use-outgoing";
import { useMemberSocket } from "./hooks/use-member-socket";
import { useApprovalMode } from "./hooks/use-approval-mode";
import { useAgentList } from "../agents/agents-store";
import { useChatActions } from "./hooks/use-chat-actions";
import { useScrollPin } from "./hooks/use-scroll-pin";
import { PreviewPane, type PreviewTab } from "./preview/PreviewPane";
import { PreviewProvider, type OpenPreview } from "./preview/PreviewContext";
import type { PreviewRef } from "./route";

/** The chat column's imperative handle for the outer shell: navigation and
 *  route pages call these without subscribing to chat state. */
export interface ChatBridge {
  focusComposer: () => void;
  /** Writes the creation prompt into the scratch draft and opens a new chat. */
  openCreationChat: (request: string) => void;
  /** Requests a fresh WebSocket sync (used by Org Activity conversation views). */
  resync: () => void;
}

export interface ChatPanelProps {
  email: string;
  role: string;
  onSignOut: () => void;
  route: ChatRoute;
  pushRoute: PushRoute;
  /** A non-chat route page in the main column, or null for the chat surface. */
  routePage: ReactNode | null;
  hasTopHeader?: boolean;
  sidebarCollapsed: boolean;
  isMobile: boolean;
  openDrawerFromContent?: () => void;
  onOpenSettingsSection: (section: string) => void;
  onOpenChat: (chatId: string) => void;
  onOpenSpaceDoc?: (spaceId: string, docId: string, chunk?: number | null, page?: number | null) => void;
  onNewChat: () => void;
  onExpandSidebar: () => void;
  onCloseCreateProject: (open: boolean) => void;
  createProjectOpen: boolean;
  onboarded: boolean;
  onOnboarded?: () => void;
  bridgeRef: { current: ChatBridge | null };
}

export const ChatPanel = memo(function ChatPanel({
  email,
  role,
  onSignOut,
  route,
  pushRoute,
  routePage,
  hasTopHeader = true,
  sidebarCollapsed,
  isMobile,
  openDrawerFromContent,
  onOpenSettingsSection,
  onOpenChat,
  onOpenSpaceDoc,
  onNewChat,
  onExpandSidebar,
  onCloseCreateProject,
  createProjectOpen,
  onboarded,
  onOnboarded,
  bridgeRef,
}: ChatPanelProps) {
  const { chats, chatStatus, subagentTrees, archivedChats, projects, machines } = useChatData();
  const { renameChat, archiveChat, unarchiveChat, deleteChat } = useChatActions();
  const [previewTabs, setPreviewTabs] = useState<PreviewTab[]>([]);
  const previewRef = route.preview ?? null;
  const openPreview = useCallback<OpenPreview>(
    (ref, meta) => {
      setPreviewTabs((tabs) => {
        const rest = tabs.filter((t) => !(t.ref.kind === ref.kind && t.ref.id === ref.id));
        return [...rest, meta === undefined ? { ref } : { ref, meta }];
      });
      pushRoute({ preview: ref, previewFull: false });
    },
    [pushRoute],
  );
  const selectPreview = useCallback((ref: PreviewRef) => pushRoute({ preview: ref }), [pushRoute]);
  const closePreviewTab = useCallback(
    (ref: PreviewRef) => {
      const rest = previewTabs.filter((t) => !(t.ref.kind === ref.kind && t.ref.id === ref.id));
      setPreviewTabs(rest);
      const wasActive = previewRef !== null && previewRef.kind === ref.kind && previewRef.id === ref.id;
      if (wasActive) pushRoute({ preview: rest.length === 0 ? null : rest[rest.length - 1]!.ref, previewFull: false });
    },
    [previewTabs, previewRef, pushRoute],
  );
  const closePreview = useCallback(() => {
    setPreviewTabs([]);
    pushRoute({ preview: null, previewFull: false });
  }, [pushRoute]);
  const togglePreviewFull = useCallback(
    () => pushRoute({ preview: previewRef, previewFull: !(route.previewFull === true) }),
    [pushRoute, previewRef, route.previewFull],
  );
  const chatId = route.chatId;
  const overlay = route.overlay;
  const routeChatIdRef = useRef(chatId);
  routeChatIdRef.current = chatId;
  const handleCancelPending = useCallback(
    (failedChatId: string, fallbackChatId: string | null) => {
      if (routeChatIdRef.current === failedChatId) {
        pushRoute({ chatId: fallbackChatId }, { replace: true });
      }
    },
    [pushRoute],
  );
  const thread = useThreadStore(chatId, handleCancelPending);
  const {
    view,
    loadingEarlier,
    prependVersion,
    earlierAnchor,
    childTree,
    stopping,
    setStopping,
    pendingSend,
    pane,
    stick,
    atBottom,
    setAtBottom,
    openChatIdRef,
    scrollRestoreRef,
    loadEarlier,
    openForChat,
  } = thread;
  const {
    blocks,
    loading: threadLoading,
    displayedChatId,
    navigating,
    compacting,
    compactionAvailable,
    hasMore,
    phase,
    phaseStartedAt,
  } = view;
  // What the screen shows: the old thread while a swap is pending, the cold
  // deep-link target while its skeleton is up, and the route chat otherwise.
  const viewChatId = displayedChatId ?? chatId;
  const workspace = useWorkspaceIdentity();

  const composer = useComposer({ email, chatId, compactionAvailable, onSignOut, openChatIdRef });
  const {
    signOut,
    outgoingRef,
    pendingDraftsRef,
    ta,
    setDragOver,
    dragOver,
    addFiles,
    restoreForChat,
    gcDraftKeys,
    draftStorage,
  } = composer;
  const allAgents = useAgentList();
  // The open chat's server-side turn flag, from its status entry — the same
  // truth the sidebar spinner shows.
  const openStatus = viewChatId ? chatStatus[viewChatId] : undefined;
  const openGenerating = !!openStatus?.generating;
  // The composer's live turn, derived and never stored: the server's flag for
  // the open chat, plus the one local fact — a send this client made whose
  // own frame has not arrived yet. A reconnect cannot leave it stuck: the
  // resync's frame retires the pending send and `generating` takes over.
  const busy = busyFrom(openGenerating, pendingSend, viewChatId);
  // The chat a pre-send pick belongs to: the first send creates the chat and
  // persists the picked mode; the load effect below skips that chat once so
  // the pick survives instead of being refetched back to "default".
  const justCreatedApprovalRef = useRef<string | null>(null);
  // The chat this client just created: it has no sidebar row yet, so it
  // reads as an unknown thread rather than a read-only one until the row
  // lands.
  const justCreatedChatRef = useRef<string | null>(null);
  const approval = useApprovalMode({ chatId: viewChatId, justCreatedApprovalRef });
  // The composer's project binding. The chip renders only when a project
  // is actually bound or pre-picked (project context) — a plain chat-mode
  // chat shows no project affordance at all. On a new (unsent) chat the
  // pick applies when the send creates the chat; an existing chat displays
  // its project read-only — the binding cannot change after it started.
  const [pickedProject, setPickedProject] = useState<PickedProject | null>(null);
  const pickedProjectRef = useRef<PickedProject | null>(pickedProject);
  pickedProjectRef.current = pickedProject;
  const openRow = viewChatId
    ? (chats?.find((c) => c.id === viewChatId) ?? archivedChats?.find((c) => c.id === viewChatId))
    : undefined;
  // The visible chat's subtree, from the per-chat map the socket fills. It
  // survives navigation, so returning to a chat renders its tree at once.
  const subagentNodes = viewChatId ? (subagentTrees[viewChatId] ?? []) : [];
  const currentProject = pickedProject ?? chatProjectOf(openRow);
  // This client's own engine: its machine runs its own tools, so it is never
  // a remote machine with presence to show.
  const localMachineId = HAS_ENGINE ? machineId() : undefined;
  const outgoing = useOutgoing({
    composer,
    thread,
    chatId,
    busy,
    outgoingScope: `${apiUrl("")}\n${email}`,
    target: {
      openRow,
      currentProject,
      pickedProjectRef,
      approvalMode: approval.approvalMode,
    },
    justCreatedApprovalRef,
    justCreatedChatRef,
    pushRoute,
  });
  // Generated UI buttons send through the same path as the composer. The
  // host stays one object for the view's life; it reaches the current
  // send through a ref.
  const sendRef = useRef(outgoing.send);
  sendRef.current = outgoing.send;
  const genuiHost = useMemo<GenuiHost>(() => ({ send: (text) => void sendRef.current("normal", text) }), []);
  const recoverMissingChatRef = useRef<() => void>(() => {});
  const { socketRef } = useMemberSocket({
    signOut,
    thread,
    outgoing: { outgoingRef, observedUserIdsRef: composer.observedUserIdsRef, settleOutgoing: outgoing.settleOutgoing },
    recoverMissingChatRef,
    notificationScope: `${apiUrl("")}\n${email}`,
    agentsRoute: route.agents,
    role,
  });
  // A thread open that outlives the first wait asks the socket for one more
  // sync (see use-thread-store's state wait).
  thread.resyncRef.current = () => socketRef.current?.resync();

  // A browser tab reloads into the bundle the server serves, once nothing
  // is in flight: the identity frame names the served bundle on connect and
  // after every deploy. The desktop shell runs its own local bundle.

  const servedBundle = workspace?.web_bundle;
  useEffect(() => {
    if (HAS_SHELL || !webBundleOutdated(servedBundle, runningWebBundle())) return;
    if (busy || threadLoading || outgoingRef.current.size > 0) return;
    if ([...pendingDraftsRef.current.values()].some((files) => files.length > 0)) return;
    window.location.reload();
  });

  // First-run onboarding auto-show: a user the server flags as not yet
  // onboarded is pushed to /onboard, so the wizard owns the URL like any
  // other surface (reload lands back in it). A push, not a rewrite —
  // finishing the wizard navigates forward, and back from /onboard returns
  // to the pre-login view.
  useEffect(() => {
    if (onboarded || route.overlay?.kind === "onboard") return;
    pushRoute({ ...CHAT_ROOT, overlay: { kind: "onboard" } });
  }, [onboarded, route.overlay, pushRoute]);

  // The scratch pick is route state: the addressed new-chat surface
  // (/project/<id>/new) pre-picks its project for the first send; every
  // other surface — a tab root, an open thread — starts unbound. The pick
  // never waits for the projects list (a send before it loads must still
  // bind): the name fills in when the list arrives.
  useEffect(() => {
    if (route.chatId !== null || !route.newChat || route.projectId === null) {
      setPickedProject(null);
      return;
    }
    const p = projects?.find((x) => x.id === route.projectId);
    setPickedProject(
      p
        ? { id: p.id, name: p.name, machine_label: p.machine_label }
        : { id: route.projectId, name: "", machine_label: undefined },
    );
  }, [route.chatId, route.newChat, route.projectId, projects]);

  // Draft GC: per-chat draft keys would otherwise accumulate forever and
  // outlive their chats. Drop the keys whose chat left the sidebar lists
  // (archived or deleted); the scratch draft ("new") and the open chat's
  // key always stay, and unloaded lists prune nothing. A live activity
  // stamp rebuilds the chat array without changing the id set, so the
  // expensive localStorage walk runs only when membership changes.
  const draftGcSignature = useRef<string | null>(null);
  const gcDraftKeysRef = useRef(gcDraftKeys);
  gcDraftKeysRef.current = gcDraftKeys;
  useEffect(() => {
    if (chats === null) return;
    const signature =
      chats
        .map((c) => c.id)
        .sort()
        .join(",") +
      "|" +
      (archivedChats ?? [])
        .map((c) => c.id)
        .sort()
        .join(",");
    if (draftGcSignature.current === signature) return;
    draftGcSignature.current = signature;
    gcDraftKeysRef.current(chats, archivedChats);
  }, [chats, archivedChats]);

  // Chat switches keep cached content visible until the socket's History
  // frame overwrites it, then request a fresh sync for the new chat. The
  // composer's project pick is not touched here — it is route state, owned
  // by the pick effect above (an open thread is never pre-picked).
  const openForChatRef = useRef(openForChat);
  openForChatRef.current = openForChat;
  useEffect(() => {
    openForChatRef.current(chatId);
  }, [chatId]);
  useEffect(() => {
    socketRef.current?.resync();
  }, [chatId, socketRef]);

  // The composer belongs to the displayed chat, not the route target: a
  // pending swap keeps the old transcript and its draft until the one
  // committed swap. On first mount a non-null route with no display yet is
  // still pending, so its draft waits for the swap.
  const restoredDraftChatRef = useRef<string | null | undefined>(undefined);
  useEffect(() => {
    if (restoredDraftChatRef.current === displayedChatId) return;
    if (restoredDraftChatRef.current === undefined && chatId !== null && displayedChatId === null) return;
    restoredDraftChatRef.current = displayedChatId;
    restoreForChat(displayedChatId);
  }, [displayedChatId, chatId]);

  // A just-created chat keeps its editable composer until its sidebar row
  // lands; the marker then clears so a later visit is not treated as new.
  useEffect(() => {
    const cid = justCreatedChatRef.current;
    if (cid !== null && chats?.some((c) => c.id === cid)) justCreatedChatRef.current = null;
  }, [chats]);

  const openChatRef = useRef(onOpenChat);
  openChatRef.current = onOpenChat;
  const openChildChat = useCallback((id: string) => openChatRef.current(id), []);

  /** The open chat is gone server-side (a sync hits "no such chat"): fall
   * back to a fresh chat silently, carrying the composer text over so a
   * resend just creates a new chat. Held in a ref because the socket effect
   * captures callbacks once and must not see a stale route. */
  recoverMissingChatRef.current = () => {
    const dead = openChatIdRef.current;
    if (dead) {
      const text = readDraft(draftStorage, dead);
      if (text) writeDraft(draftStorage, null, text);
      writeDraft(draftStorage, dead, "");
    }
    onNewChat();
  };

  // Cancellation flags resolve into server truth: every push that moves a
  // chat's generating state gets a chance to lift its stopping flag.
  useEffect(() => {
    setStopping((prev) => pruneStopping(prev, chatStatus) ?? prev);
  }, [chatStatus, setStopping]);

  const activeChat = chats?.find((c) => c.id === viewChatId);
  // An archived thread is in the archived list, not the active one; its row
  // still supplies the title.
  const listedChat = activeChat ?? archivedChats?.find((c) => c.id === viewChatId);
  const assistantInbox = listedChat?.shared_agent_inbox === true;
  // A child chat is an execution transcript, not a sidebar chat: the lists
  // omit it, so it reads as read-only and never falls back to "New chat".
  // The tree node is checked first because it survives a state sync: a
  // sync's begin/done bracket must never flash a composer into a child
  // thread. An unknown thread hides the composer instead of showing an
  // editable one that would flip a moment later.
  const justCreatedChat = viewChatId !== null && justCreatedChatRef.current === viewChatId;
  const facts = threadFacts({ chatId: viewChatId, chats, archivedChats, childTree });
  // The chat's agent as the pushed tree binds it and the pushed list
  // describes it: an agent being deleted leaves its threads read-only.
  const deletingAgent = agentDeleting(viewChatId !== null ? (childTree?.agent_id ?? null) : null, allAgents);
  const access = threadAccess({
    chatId: viewChatId,
    chats,
    facts,
    justCreated: justCreatedChat,
    agentDeleting: deletingAgent !== null,
  });
  // A non-user thread's own title comes from its tree node: its chat row is
  // never in the sidebar, so the list has no title to show.
  const activeTitle =
    facts.type === "user"
      ? (listedChat?.title ?? childTree?.title ?? (viewChatId === null ? "New chat" : ""))
      : (childTree?.title ?? (facts.type === "routine" ? "Scheduled task run" : "Subagent thread"));
  const chatArchived = facts.archived;
  // Another member's chat an admin reads: every write is the owner's.
  const foreignChat = facts.owned === false;
  const renameOpenChat = useCallback(
    async (title: string) => {
      if (!title || title === activeChat?.title || !viewChatId) return;
      await renameChat(viewChatId, title);
    },
    [viewChatId, activeChat, renameChat],
  );
  // The header menu's archive: the open chat navigates back to the chats
  // list after archiving (an archived thread is a dead end for sending).
  const headerArchive = useCallback(async () => {
    if (!viewChatId) return;
    if (chatArchived) {
      await unarchiveChat(viewChatId);
      return;
    }
    await archiveChat(viewChatId);
    pushRoute(CHAT_ROOT);
  }, [viewChatId, chatArchived, archiveChat, unarchiveChat, pushRoute]);
  // Deletion is not archiving: the thread leaves every list, so the view
  // navigates away.
  const headerDelete = useCallback(async () => {
    if (!viewChatId) return;
    await deleteChat(viewChatId);
    pushRoute(CHAT_ROOT);
  }, [viewChatId, deleteChat, pushRoute]);
  const boundProject = projects?.find((project) => project.id === currentProject?.id);
  const projectChat = currentProject && openRow?.project_id === currentProject.id ? openRow : undefined;
  const isCloudOnlyProject = boundProject !== undefined && !boundProject.machine_id;
  const projectMachineId = isCloudOnlyProject
    ? undefined
    : (projectChat?.machine_id ?? (boundProject?.machine_id || undefined));
  const machineLabel = isCloudOnlyProject ? null : (projectChat?.machine_label ?? currentProject?.machine_label);
  const machine = remoteMachine({ machineId: projectMachineId, rowLabel: machineLabel, machines, localMachineId });
  const projectMachineLabel = isCloudOnlyProject ? null : (machine?.label ?? machineLabel);

  const loadEarlierNearTop = useCallback(() => {
    void loadEarlier();
  }, [loadEarlier]);

  // Stable identity for the latest non-queued user turn: `eventId` is shared
  // between an optimistic send and its echoed durable row, so the staged turn
  // never loses its anchor when the server echoes the message.
  const lastUserTurnId = useMemo(() => {
    for (let i = blocks.length - 1; i >= 0; i -= 1) {
      const b = blocks[i]!;
      if (b.kind === "user" && !b.queued) return b.eventId ?? b.key;
    }
    return null;
  }, [blocks]);

  // Stage-anchor the latest turn synchronously on frame 0 when the user sends
  // a new message or while a turn is running, and keep it anchored once that
  // turn settles so the final answer phases in underneath without shifting.
  // Opening an already-settled historical chat leaves `stagedTurnKey` null.
  const [stagedTurn, setStagedTurn] = useState<{ chatId: string | null; turnId: string | null }>({
    chatId: viewChatId,
    turnId: busy ? lastUserTurnId : null,
  });
  useLayoutEffect(() => {
    if (busy && lastUserTurnId !== null) {
      setStagedTurn((prev) =>
        prev.chatId === viewChatId && prev.turnId === lastUserTurnId
          ? prev
          : { chatId: viewChatId, turnId: lastUserTurnId },
      );
      return;
    }
    if (stagedTurn.chatId !== viewChatId) {
      setStagedTurn({ chatId: viewChatId, turnId: null });
    }
  }, [viewChatId, lastUserTurnId, busy, stagedTurn.chatId]);

  const stagedTurnKey =
    busy && lastUserTurnId !== null
      ? lastUserTurnId
      : stagedTurn.chatId === viewChatId && stagedTurn.turnId !== null && stagedTurn.turnId === lastUserTurnId
        ? stagedTurn.turnId
        : null;

  const scroll = useScrollPin({
    pane,
    stick,
    setAtBottom,
    scrollRestoreRef,
    earlierAnchor,
    prependVersion,
    displayedChatId,
    blocks,
    repinKeys: [subagentNodes, compacting, busy, hasMore, phase],
    onNearTop: loadEarlierNearTop,
    stageAnchored: stagedTurnKey !== null,
  });

  // Smoothly glide the newly submitted user message to the top of the viewport
  // starting on frame 0 (before paint), and gently confirm alignment on settle
  // unless the reader scrolled far up into earlier conversation history.
  const anchoredTurnRef = useRef<string | null>(null);
  const prevStageBusyRef = useRef<boolean>(busy);
  useLayoutEffect(() => {
    const wasBusy = prevStageBusyRef.current;
    prevStageBusyRef.current = busy;
    if (stagedTurnKey === null) {
      anchoredTurnRef.current = null;
      return;
    }
    const isNewStage = anchoredTurnRef.current !== stagedTurnKey;
    const justSettled = wasBusy && !busy;
    if (!isNewStage && !justSettled) return;
    anchoredTurnRef.current = stagedTurnKey;
    const key = stagedTurnKey;
    if (justSettled) {
      const el = pane.current;
      if (el) {
        const escaped = typeof CSS !== "undefined" && typeof CSS.escape === "function" ? CSS.escape(key) : key;
        const node = el.querySelector<HTMLElement>(`[data-user-turn="${escaped}"]`);
        if (node) {
          const delta = node.getBoundingClientRect().top - el.getBoundingClientRect().top;
          if (delta > el.clientHeight * 0.85) return;
        }
      }
    }
    scroll.scrollToTurn(key, "smooth");
  }, [stagedTurnKey, busy, pane, scroll.scrollToTurn]);

  // Jump-to-message (`?seq=<n>`): load earlier pages if the matched message
  // predates the loaded window, scroll it to the center, and briefly highlight.
  const targetSeq = route.chatId !== null && route.messageSeq != null ? route.messageSeq : null;
  const [highlightedSeq, setHighlightedSeq] = useState<number | null>(null);
  const jumpedTargetRef = useRef<string | null>(null);
  const jumpLoadAttemptsRef = useRef(0);
  const highlightTimerRef = useRef<number | null>(null);
  useEffect(
    () => () => {
      if (highlightTimerRef.current !== null) window.clearTimeout(highlightTimerRef.current);
    },
    [],
  );
  useEffect(() => {
    jumpLoadAttemptsRef.current = 0;
    if (targetSeq === null) {
      jumpedTargetRef.current = null;
      setHighlightedSeq(null);
    }
  }, [route.chatId, targetSeq]);
  useEffect(() => {
    if (targetSeq === null || displayedChatId === null || displayedChatId !== route.chatId) return;
    const key = `${displayedChatId}:${targetSeq}`;
    if (jumpedTargetRef.current === key) return;
    const container = pane.current;
    if (!container) return;
    const targetEl = container.querySelector<HTMLElement>(`[data-message-seq="${targetSeq}"]`);
    if (targetEl) {
      jumpedTargetRef.current = key;
      scrollRestoreRef.current = null;
      stick.current = false;
      setAtBottom(false);
      const reduced = window.matchMedia?.("(prefers-reduced-motion: reduce)").matches ?? false;
      targetEl.scrollIntoView?.({ block: "center", behavior: reduced ? "instant" : "smooth" });
      setHighlightedSeq(targetSeq);
      if (highlightTimerRef.current !== null) window.clearTimeout(highlightTimerRef.current);
      highlightTimerRef.current = window.setTimeout(() => {
        highlightTimerRef.current = null;
        setHighlightedSeq((prev) => (prev === targetSeq ? null : prev));
      }, 2600);
      return;
    }
    if (view.oldestSeq > targetSeq && hasMore && !loadingEarlier && jumpLoadAttemptsRef.current < 20) {
      jumpLoadAttemptsRef.current += 1;
      void loadEarlier();
    }
  }, [
    targetSeq,
    displayedChatId,
    route.chatId,
    blocks,
    view.oldestSeq,
    hasMore,
    loadingEarlier,
    loadEarlier,
    pane,
    scrollRestoreRef,
    stick,
    setAtBottom,
  ]);
  // A first send on the scratch surface, from the click until the server
  // accepts it: the composer freezes with its text until the route moves to
  // the created thread.
  const holdingFirstSend = outgoing.pendingSubmitId !== null && chatId === null;

  // A project-bound chat owns the project route — its URL is
  // /project/<id>/thread/<cid>, so the project context survives reload and
  // back/forward. A bare /thread/<id> for a project chat is rewritten in
  // place (replace: the bare address is not a step back) once the chat list
  // identifies its project.
  const routeTabDecidedRef = useRef<string | null>(null);
  useEffect(() => {
    if (!route.chatId || route.projectId !== null) {
      routeTabDecidedRef.current = null;
      return;
    }
    if (routeTabDecidedRef.current === route.chatId) return;
    if (chats === null || archivedChats === null) return;
    const row = chats.find((c) => c.id === route.chatId) ?? archivedChats.find((c) => c.id === route.chatId);
    if (!row) return;
    routeTabDecidedRef.current = route.chatId;
    const projectId = row.project_id;
    if (projectId) pushRoute({ projectId }, { replace: true });
  }, [route.chatId, route.projectId, chats, archivedChats, pushRoute]);

  bridgeRef.current = {
    focusComposer: () => ta.current?.focus(),
    openCreationChat: (request: string) => {
      const draft = readDraft(draftStorage, null);
      const prompt =
        draft === request || draft?.startsWith(`${request}\n\n`) ? draft : draft ? `${request}\n\n${draft}` : request;
      writeDraft(draftStorage, null, prompt);
      composer.setPrompt(prompt);
      onNewChat();
    },
    resync: () => socketRef.current?.resync(),
  };

  const composerVisible = routePage === null && route.tab === "chats" && !route.previewFull;
  useEffect(() => {
    if (isMobile || !composerVisible || access === "readonly" || navigating || overlay || route.searchOpen) return;
    const frame = requestAnimationFrame(() => {
      const textarea = ta.current;
      if (!textarea) return;
      textarea.focus({ preventScroll: true });
      const end = textarea.value.length;
      textarea.setSelectionRange(end, end);
    });
    return () => cancelAnimationFrame(frame);
  }, [
    isMobile,
    composerVisible,
    chatId,
    route.projectId,
    route.newChat,
    access,
    navigating,
    overlay,
    route.searchOpen,
    ta,
  ]);

  return (
    <>
      <div
        {...titleBarDrag}
        className={`relative flex min-h-0 min-w-0 flex-1 flex-col ${hasTopHeader && !isMobile && !sidebarCollapsed ? "-mt-[44px]" : ""}`}
        onDragOver={(e) => {
          if (![...e.dataTransfer.types].includes("Files")) return;
          e.preventDefault();
          setDragOver(true);
        }}
        onDragLeave={(e) => {
          // only leaving the pane itself (not entering a child) clears the hint
          if (!e.currentTarget.contains(e.relatedTarget as Node)) setDragOver(false);
        }}
        onDrop={(e) => {
          const files = Array.from(e.dataTransfer.files ?? []);
          if (files.length === 0) return;
          e.preventDefault();
          setDragOver(false);
          addFiles(files);
        }}
      >
        {dragOver && (
          <div className="pointer-events-none absolute inset-0 z-20 flex items-center justify-center bg-background/70 backdrop-blur-[2px]">
            <div className="rounded-xl border-2 border-dashed border-border bg-card px-6 py-5 text-muted-foreground shadow-lg">
              Drop files to attach
            </div>
          </div>
        )}
        {routePage ?? (
          <div className="flex min-h-0 min-w-0 flex-1">
            {/* The chat column takes the rest of the row and sets no minimum
                  of its own; the preview pane carries the minimum width. It is
                  the positioning box for the composer, so the card stays under
                  the chat and not under the pane. */}
            <div className="guild-chat-surface relative flex min-h-0 min-w-0 flex-1 flex-col bg-background">
              <ThreadHeader
                onOpenDrawer={openDrawerFromContent}
                chatId={viewChatId}
                title={activeTitle}
                project={
                  viewChatId !== null
                    ? currentProject
                    : route.newChat && pickedProject?.name && pickedProject.id === route.projectId
                      ? pickedProject
                      : null
                }
                machineLabel={projectMachineLabel}
                machineOnline={machine?.online}
                onOpenDevices={() => onOpenSettingsSection("machine")}
                onOpenProject={(projectId) => {
                  pushRoute({ ...CHAT_ROOT, projectId });
                  if (!isMobile) onExpandSidebar();
                }}
                titleLoading={threadLoading && blocks.length === 0}
                childTree={childTree}
                isChildThread={facts.type === "subagent" || facts.type === "routine"}
                showMenu={
                  !!viewChatId &&
                  (listedChat !== undefined || foreignChat) &&
                  facts.type === "user" &&
                  !facts.deleted &&
                  !assistantInbox
                }
                foreign={foreignChat}
                archived={chatArchived}
                renameSeed={activeChat?.title ?? ""}
                onOpenChat={onOpenChat}
                onRename={renameOpenChat}
                onArchiveToggle={headerArchive}
                onMakeRecurring={
                  viewChatId !== null && access === "writable" && facts.type === "user" && !assistantInbox
                    ? () => {
                        const request =
                          "Help me turn the work in this conversation into a scheduled task. Ask me to confirm what it should do, when it should run, and the timezone before creating it.";
                        const draft = composer.promptRef.current;
                        const next =
                          draft === request || draft?.endsWith(`\n\n${request}`)
                            ? draft
                            : draft
                              ? `${draft}\n\n${request}`
                              : request;
                        composer.promptRef.current = next;
                        composer.setPrompt(next);
                        requestAnimationFrame(() => {
                          composer.autoGrow();
                          ta.current?.focus();
                        });
                        ta.current?.focus();
                      }
                    : undefined
                }
                onDelete={headerDelete}
              />

              <NotificationsOffer />

              <SubagentsPanel
                chatId={viewChatId}
                nodes={subagentNodes}
                readOnly={access === "readonly"}
                onOpenChat={openChildChat}
              />

              <PreviewProvider value={openPreview}>
                <GenuiHostContext.Provider value={genuiHost}>
                  <ThreadPane
                    blocks={blocks}
                    highlightedSeq={highlightedSeq}
                    expandSeq={targetSeq}
                    loading={threadLoading}
                    viewChatId={viewChatId}
                    navigating={navigating}
                    hasMore={hasMore}
                    loadingEarlier={loadingEarlier}
                    onLoadEarlier={loadEarlierNearTop}
                    compacting={compacting}
                    busy={busy}
                    phase={phase}
                    phaseStartedAt={phaseStartedAt}
                    blocked={!!listedChat?.blocked}
                    stopping={stopping}
                    subagentNodes={subagentNodes}
                    originLink={childTree?.origin ?? null}
                    originAsThreadLink={childTree?.type === "user"}
                    onOpenChat={onOpenChat}
                    onOpenChildChat={openChildChat}
                    stagedTurnKey={stagedTurnKey}
                    scroll={{
                      pane,
                      onScroll: scroll.onScroll,
                      setContentEl: scroll.setContentEl,
                      composerH: scroll.composerH,
                      paneH: scroll.paneH,
                      onFrameToggle: scroll.onFrameToggle,
                      atBottom,
                      scrollToBottom: scroll.scrollToBottom,
                      scrollToTurn: scroll.scrollToTurn,
                      scrubToTurn: scroll.scrubToTurn,
                    }}
                  />
                </GenuiHostContext.Provider>
              </PreviewProvider>

              <ThreadComposer
                assistantInbox={assistantInbox}
                composer={composer}
                sending={outgoing}
                approval={approval}
                viewChatId={viewChatId}
                blocks={blocks}
                busy={busy}
                navigating={navigating}
                holdingFirstSend={holdingFirstSend}
                openGenerating={openGenerating}
                stopping={stopping}
                access={{
                  readOnly: access === "readonly",
                  unknown: access === "unknown",
                  facts,
                  foreign: foreignChat,
                  deletingAgent,
                  onUnarchive: () => void headerArchive(),
                }}
                currentProject={currentProject}
                machineLabel={projectMachineLabel}
                machineOnline={machine?.online}
                setComposerEl={scroll.setComposerEl}
              />
            </div>
            {previewRef !== null && (
              <PreviewPane
                tabs={previewTabs}
                active={previewRef}
                full={route.previewFull === true}
                isMobile={isMobile}
                onSelect={selectPreview}
                onClose={closePreviewTab}
                onCloseAll={closePreview}
                onToggleFull={togglePreviewFull}
                onOpenSpaceDoc={onOpenSpaceDoc}
              />
            )}
          </div>
        )}
      </div>
      <ThreadOverlays
        deviceOpen={overlay?.kind === "device"}
        onboardOpen={route.overlay?.kind === "onboard"}
        installOpen={overlay?.kind === "install"}
        createProjectOpen={createProjectOpen}
        onCloseCreateProject={onCloseCreateProject}
        onboarded={onboarded}
        onOnboarded={onOnboarded}
        machines={machines}
        projects={projects}
        pushRoute={pushRoute}
      />
    </>
  );
});
