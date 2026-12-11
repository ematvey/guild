// The thread view: transcript, composer and sidebar for one chat. State
// lives in the hooks under thread/hooks/ and the chat stores, pure
// derivations in the sibling modules, the parts in their own components, and
// this file assembles the component tree.
import { Component, useCallback, useEffect, useMemo, useRef, useState, type ErrorInfo, type ReactNode } from "react";

import { ArrowUp } from "lucide-react";
import { Dialog, DialogContent, DialogTitle } from "@guild/ui/components/dialog";
import { SettingsPanel } from "../sidebar/settings-panel";
import { Button } from "@guild/ui/components/button";
import { useIsMobile } from "@guild/ui/hooks/use-mobile";
import { Sheet, SheetContent, SheetTitle } from "@guild/ui/components/sheet";

import { readDraft, writeDraft } from "../../lib/drafts";
import { setPendingThreadProfileId } from "../../lib/api/chats";
import { listWorkProfiles, type WorkProfileRow } from "../../lib/api/runtime";
import { HAS_ENGINE, HAS_SHELL } from "../../lib/session";
import { openExternal } from "../../lib/open-external";
import { apiUrl, serverUrl } from "../../lib/session";
import { runningWebBundle, useWorkspaceIdentity, webBundleOutdated } from "../../lib/workspace-store";
import { machineId } from "../../lib/machine-rpc";
import { chatProjectOf, type PickedProject } from "../projects/projects";
import { SKILLS_CATALOG } from "../skills/skills-route";
import { SidebarMenu, WorkNavigation, WorkSidebarHeader, type RailTab } from "../sidebar-rail";
import { OVERLAY_TITLE_BAR, titleBarDrag, titleBarDragDeep } from "../../lib/titlebar";
import { ThreadOverlays } from "./ThreadOverlays";
import {
  agentDeleting,
  busyFrom,
  remoteMachine,
  pruneStopping,
  tabPaneLayout,
  threadAccess,
  threadFacts,
} from "./status";
import { CHAT_ROOT, SURFACE_BASE, isControlRoute } from "./route";
import { archivedChatsStore, chatsStore, resetChatStores } from "./chat-stores";
import { ThreadPane } from "./thread-pane";
import { GenuiHostContext, type GenuiHost } from "../genui/actions";
import { ThreadHeader } from "./thread-header";
import { ThreadComposer } from "./thread-composer";
import { SubagentsPanel } from "./components/SubagentsPanel";
import { NotificationsOffer } from "./notifications-offer";
import { SidebarSurface } from "./surfaces/sidebar-surface";
import { RoutePage } from "./surfaces/route-page";
import { SettingsPage } from "./surfaces/settings-page";
import { SkillsPage } from "./surfaces/skills-page";
import { AgentRoutinesPage } from "../agents/AgentRoutines";
import { AppsSurface } from "./surfaces/apps-page";
import { APPS_HOME } from "../apps/apps-route";
import { ConnectionsPage } from "../connections/ConnectionsPage";
import { OnboardingConnectionsDialog } from "../connections/OnboardingConnectionsDialog";
import { useMemberConnections } from "../connections/connections-store";
import { routePath, useThreadRoute } from "./hooks/use-thread-route";
import { useChatData } from "./hooks/use-chat-data";
import { useThreadStore } from "./hooks/use-thread-store";
import { useComposer } from "./hooks/use-composer";
import { useOutgoing } from "./hooks/use-outgoing";
import { useMemberSocket } from "./hooks/use-member-socket";
import { useApprovalMode } from "./hooks/use-approval-mode";
import { useAgentList } from "../agents/agents-store";
import { useChatActions } from "./hooks/use-chat-actions";
import { Sidebar, useSidebar } from "../sidebar/sidebar";
import { useMobileGestures } from "./hooks/use-mobile-gestures";
import { useScrollPin } from "./hooks/use-scroll-pin";
import { useMemberProfile } from "../../lib/profile-store";
import { PreviewPane, type PreviewTab } from "./preview/PreviewPane";
import { PreviewProvider, type OpenPreview } from "./preview/PreviewContext";
import type { PreviewRef } from "./route";

type ThreadProps = {
  email: string;
  role?: string;
  displayName?: string | null;
  avatarUrl?: string | null;
  onSignOut: () => void;
  /** Web only: false = the user has not completed the first-run onboarding
   *  wizard yet (server-side onboarded flag). Desktop skips it. */
  onboarded?: boolean;
  /** Flips App-level state once onboarding completes, so the wizard
   *  unmounts without waiting for the next apiMe. */
  onOnboarded?: () => void;
  /** Desktop multi-workspace: shows the pair/sign-in card over the running
   *  app; the login activates the new workspace. The base_url argument is
   *  set when a dead-token row asks to sign in again. Absent on the web. */
  onAddWorkspace?: (baseUrl?: string) => void;
};

/** A render exception anywhere in the chat view must never unmount the app:
 * without this boundary the user is left on a bare background (there is no
 * other boundary above this subtree). */
class ChatErrorBoundary extends Component<{ children: ReactNode }, { error: Error | null }> {
  state = { error: null as Error | null };
  static getDerivedStateFromError(error: Error) {
    return { error };
  }
  componentDidCatch(error: Error, info: ErrorInfo) {
    console.error("Chat view crashed:", error, info.componentStack);
  }
  render() {
    if (!this.state.error) return this.props.children;
    return (
      <div className="fixed inset-0 flex flex-col items-center justify-center gap-3 bg-background px-6 text-center text-foreground">
        <p className="font-medium">The chat view crashed.</p>
        <p className="max-w-md text-sm text-muted-foreground">{String(this.state.error.message || this.state.error)}</p>
        <Button variant="outline" size="sm" onClick={() => window.location.reload()}>
          Reload
        </Button>
      </div>
    );
  }
}

export default function Thread(props: ThreadProps) {
  const scope = `${apiUrl("")}\n${props.email}`;
  return (
    <ChatErrorBoundary key={scope}>
      <ThreadView key={scope} {...props} />
    </ChatErrorBoundary>
  );
}

function ThreadView(props: ThreadProps) {
  const { email, onSignOut, onAddWorkspace, onOnboarded } = props;
  // The pushed profile is the live source; the props seed it from the login
  // or me response until the first push lands. Onboarding only moves to
  // done, so either source saying done is done.
  const pushed = useMemberProfile();
  const role = pushed?.role ?? props.role ?? "member";
  const displayName = pushed !== null ? pushed.display_name : props.displayName;
  const avatarUrl = pushed !== null ? pushed.avatar_url : props.avatarUrl;
  const onboarded = (props.onboarded ?? true) || pushed?.onboarded === true;
  // The chat stores outlive a view; a new workspace scope (a remount) starts
  // from an empty sidebar.
  useEffect(() => resetChatStores, []);
  const { chats, chatStatus, subagentTrees, archivedChats, projects, machines } = useChatData();
  const { route, pushRoute } = useThreadRoute({ role });
  // The preview pane: the open files (per session), the one the address
  // names, and whether it fills the window. The address is the source of
  // truth for what is on screen; the tab list is the reader's session.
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
  const thread = useThreadStore(chatId);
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
  const personalAgent = pushed
    ? allAgents?.find((item) => item.is_personal && item.owner_user_id === pushed.id && item.status === "active")
    : undefined;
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
  const [workProfiles, setWorkProfiles] = useState<WorkProfileRow[]>([]);
  const [pickedProfileId, setPickedProfileId] = useState<string>("");
  const defaultThreadProfileId = useMemo(() => {
    const def = workProfiles.find((p) => p.is_default_thread) ?? workProfiles[0];
    return def?.id ?? "";
  }, [workProfiles]);
  useEffect(() => {
    let active = true;
    void listWorkProfiles()
      .then((res) => {
        if (!active) return;
        const list = Array.isArray(res?.profiles) ? res.profiles : [];
        setWorkProfiles(list);
        const def = list.find((p) => p.is_default_thread) ?? list[0];
        setPickedProfileId((cur) => (cur && list.some((p) => p.id === cur) ? cur : (def?.id ?? "")));
      })
      .catch(() => {
        if (active) setWorkProfiles([]);
      });
    return () => {
      active = false;
    };
  }, []);
  const prevViewChatIdRef = useRef<string | null>(viewChatId);
  useEffect(() => {
    if (prevViewChatIdRef.current !== null && viewChatId === null) {
      setPickedProfileId(defaultThreadProfileId);
    }
    prevViewChatIdRef.current = viewChatId;
  }, [viewChatId, defaultThreadProfileId]);
  const [createProjectOpen, setCreateProjectOpen] = useState(false);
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
  });
  // A thread open that outlives the first wait asks the socket for one more
  // sync (see use-thread-store's state wait).
  thread.resyncRef.current = () => socketRef.current?.resync();
  const isMobile = useIsMobile();
  const [open, setOpen] = useState(false); // mobile drawer
  const [sidebarScrolled, setSidebarScrolled] = useState(false);
  const sidebarScroller = useRef<HTMLDivElement | null>(null);
  const syncSidebarScroll = useCallback((element: HTMLDivElement | null) => {
    sidebarScroller.current = element;
    if (element) setSidebarScrolled(element.scrollTop > 0);
  }, []);
  // Desktop sidebar: one shared width and collapse flag, persisted, so the
  // chat, project, settings, apps and integrations lists behave alike.
  const sidebarState = useSidebar();
  const shell = useRef<HTMLDivElement>(null);
  const openDrawer = useCallback(() => setOpen(true), []);
  const openDrawerFromContent = isMobile && !OVERLAY_TITLE_BAR ? openDrawer : undefined;
  useMobileGestures({ isMobile, shell, onEdgeSwipe: openDrawer });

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

  const { renameChat, archiveChat, unarchiveChat, deleteChat } = useChatActions();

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

  const openChat = useCallback(
    (id: string) => {
      // Navigation only: the chatId effect performs the actual load, so back/
      // forward, deep links and sidebar picks all share one code path. The
      // chat's project rides along so the sidebar's project filter stays in
      // step with the URL.
      const row = chatsStore.get()?.find((c) => c.id === id) ?? archivedChatsStore.get()?.find((c) => c.id === id);
      setOpen(false);
      pushRoute({ chatId: id, projectId: row?.project_id ?? null, overlay: null, tab: "chats" });
    },
    [pushRoute],
  );

  // A stable opener for the pinned child list: the chevron must not rebuild
  // the rows on every composer key.
  const openChatRef = useRef(openChat);
  openChatRef.current = openChat;
  const openChildChat = useCallback((id: string) => openChatRef.current(id), []);

  const newChat = useCallback(() => {
    // Navigation only: the route moves to the addressed scratch composer
    // (/chats/new); the
    // chatId effect clears the thread and the pick effect drops any pick.
    setPickedProfileId(defaultThreadProfileId);
    pushRoute({
      chatId: null,
      projectId: null,
      overlay: null,
      skills: null,
      newChat: true,
      tab: "chats",
    });
    setOpen(false);
    ta.current?.focus();
  }, [pushRoute, ta, defaultThreadProfileId]);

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
    newChat();
  };
  const newChatRef = useRef(newChat);
  newChatRef.current = newChat;
  // Global hotkeys (desktop client + browser): Cmd/Ctrl+B toggles the
  // sidebar; Cmd/Ctrl+N opens a new thread on the desktop client, while
  // browsers hear only Ctrl+Alt+N — Chrome and friends reserve plain
  // Ctrl+N at the browser level and never deliver it to the page.
  useEffect(() => {
    if (isMobile && !OVERLAY_TITLE_BAR) return;
    const onKey = (e: KeyboardEvent) => {
      if (!(e.ctrlKey || e.metaKey) || e.shiftKey) return;
      if (e.code === "KeyB" && !e.altKey) {
        e.preventDefault();
        if (isMobile) setOpen((value) => !value);
        else sidebarState.toggleCollapsed();
      } else if (e.code === "KeyN" && (HAS_SHELL ? true : e.altKey)) {
        e.preventDefault();
        newChatRef.current();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [isMobile, sidebarState.toggleCollapsed]);

  /** Sidebar: new chat inside a project (the project row's hover "+").
   * Navigates to the project's addressed scratch view — the pick effect
   * derives the composer's binding from the route. */
  const newChatInProject = useCallback(
    (project: PickedProject) => {
      setPickedProfileId(defaultThreadProfileId);
      pushRoute({ chatId: null, projectId: project.id, overlay: null, skills: null, newChat: true });
      setOpen(false);
      ta.current?.focus();
    },
    [pushRoute, ta, defaultThreadProfileId],
  );
  const openCreateProject = useCallback(() => setCreateProjectOpen(true), []);
  const leaveDeletedChat = useCallback(() => pushRoute(CHAT_ROOT), [pushRoute]);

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
  const projectMachineId = projectChat?.machine_id ?? boundProject?.machine_id;
  const machineLabel = projectChat?.machine_label ?? currentProject?.machine_label;
  const machine = remoteMachine({ machineId: projectMachineId, rowLabel: machineLabel, machines, localMachineId });
  const projectMachineLabel = machine?.label ?? machineLabel;

  const loadEarlierNearTop = useCallback(() => {
    void loadEarlier();
  }, [loadEarlier]);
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
  });
  // A first send on the scratch surface, from the click until the server
  // accepts it: the composer freezes with its text until the route moves to
  // the created thread.
  const holdingFirstSend = outgoing.pendingSubmitId !== null && chatId === null;

  const railTab: RailTab = route.skills ? "skills" : route.apps ? "apps" : route.tab;
  const controlRoute = isControlRoute(route);
  const paneLayout = tabPaneLayout(route, isMobile);
  const settingsSection = route.settingsSection;
  const projectsDestination =
    route.projectsPage ||
    (route.projectId !== null && route.chatId === null && !route.newChat && paneLayout.mainPane === "chat");
  const lastChat = useRef<{ chatId: string | null; projectId: string | null }>({ chatId: null, projectId: null });
  useEffect(() => {
    if (paneLayout.mainPane === "chat" && !projectsDestination && route.overlay === null) {
      lastChat.current = { chatId: route.chatId, projectId: route.projectId };
    }
  }, [paneLayout.mainPane, projectsDestination, route.chatId, route.projectId, route.overlay]);
  const switchTab = (tab: RailTab) => {
    if (tab === "chats") {
      if (paneLayout.mainPane !== "chat" || projectsDestination) {
        pushRoute({
          ...CHAT_ROOT,
          ...lastChat.current,
          tab: "chats",
          agents: null,
          settingsSection: null,
          settingsDetail: null,
        });
        sidebarState.setCollapsed(false);
      }
      return;
    }
    const target = tabPaneLayout(
      {
        ...route,
        tab: tab === "settings" ? tab : "chats",
        skills: tab === "skills" ? SKILLS_CATALOG : null,
        agents: null,
        apps: tab === "apps" ? APPS_HOME : null,
      },
      isMobile,
    );
    // A collapsed sidebar hides the target's list — a tab pick is an intent
    // to see it, so the pick re-expands the sidebar.
    if (target.expandsPanel) sidebarState.setCollapsed(false);
    if (tab === "apps") {
      pushRoute({ ...SURFACE_BASE, skills: null, agents: null, apps: APPS_HOME });
      return;
    }
    if (tab === "skills") {
      pushRoute({ ...SURFACE_BASE, skills: SKILLS_CATALOG, agents: null });
      return;
    }
    pushRoute({ ...CHAT_ROOT, tab: "settings", settingsSection: route.settingsSection ?? "account" });
  };
  // Mobile drawer picks: a panel tab keeps the sheet open on its panel; the
  // route tabs (agents / activity) render in the main column, so the
  // sheet gets out of the way. Picking the already-active panel tab does
  // nothing — it must not clear the open chat.
  const mobileSwitchTab = (tab: RailTab) => {
    if (tab === "skills" || tab === "apps") {
      switchTab(tab);
      setOpen(false);
      return;
    }
    if (tab === railTab && route.agents === null) {
      setOpen(false);
      return;
    }
    switchTab(tab);
    setOpen(false);
  };
  const openSettingsSection = useCallback(
    (id: string) => {
      // Navigation: the section pick owns its /settings/<section> address, so
      // back/forward walks the sections and a reload restores the pick.
      pushRoute({ ...CHAT_ROOT, tab: "settings", settingsSection: id, settingsDetail: null });
      // Close the mobile drawer before showing the Settings dialog.
      if (isMobile) setOpen(false);
    },
    [pushRoute, isMobile],
  );

  const sidebarClose = useCallback(() => setOpen(false), []);
  // The mobile drawer carries the rail too, so every panel tab renders there;
  // its header X closes the sheet (the built-in corner close is suppressed:
  // it would sit on top of the header's new-thread plus).
  const renderSidebar = (mode: "history" | "projects" | "search") => (
    <SidebarSurface
      mode={mode}
      historyFilter={route.historyFilter}
      onHistoryFilter={(historyFilter) => pushRoute({ historyFilter })}
      chatId={chatId}
      projectId={route.projectId}
      onOpenChat={openChat}
      onNewChatInProject={newChatInProject}
      onNewProject={openCreateProject}
      onOpenProject={(projectId) => pushRoute({ ...CHAT_ROOT, tab: "chats", projectId })}
      onBackToProjects={() => pushRoute({ ...CHAT_ROOT, tab: "chats", projectsPage: true })}
      onOpenChatDeleted={leaveDeletedChat}
    />
  );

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

  const openCreationChat = (request: string) => {
    const draft = readDraft(draftStorage, null);
    const prompt =
      draft === request || draft?.startsWith(`${request}\n\n`) ? draft : draft ? `${request}\n\n${draft}` : request;
    writeDraft(draftStorage, null, prompt);
    composer.setPrompt(prompt);
    newChat();
  };
  // A route page takes the column right of the rail until the member returns to chat.
  const routePage = controlRoute ? (
    <RoutePage onOpenDrawer={openDrawerFromContent}>
      <div className="m-auto flex flex-col items-center gap-4 p-4 text-center">
        {role === "admin" ? (
          <Button onClick={() => openExternal(serverUrl() + routePath(route), { link: true })}>
            Open Guild Control Center
          </Button>
        ) : (
          <p className="max-w-sm text-sm text-muted-foreground">
            Guild Control Center is restricted to Guild administrators.
          </p>
        )}
        <Button variant="ghost" onClick={() => switchTab("chats")}>
          Back to chats
        </Button>
      </div>
    </RoutePage>
  ) : route.connectionsPage ? (
    <RoutePage title="Connections" onOpenDrawer={openDrawerFromContent}>
      <ConnectionsPage />
    </RoutePage>
  ) : projectsDestination ? (
    <RoutePage title="Projects" onOpenDrawer={openDrawerFromContent}>
      {renderSidebar("projects")}
    </RoutePage>
  ) : route.agents?.view === "agent" && route.agents.personalRoutines ? (
    <RoutePage title="Scheduled tasks" onOpenDrawer={openDrawerFromContent}>
      <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-contain">
        <div>
          <AgentRoutinesPage
            agentId={route.agents.agentId}
            routineId={route.agents.routineId}
            routineRunId={route.agents.routineRunId}
            memberOwned
            canManage
            onOpenChat={openChat}
            onNavigate={(next) => {
              if (next.view === "agent" && next.tab === "routines") {
                pushRoute({ ...CHAT_ROOT, agents: { ...next, personalRoutines: true } });
              }
            }}
          />
        </div>
      </div>
    </RoutePage>
  ) : paneLayout.mainPane === "appsPage" && route.apps !== undefined && route.apps !== null ? (
    <RoutePage title="Apps" onOpenDrawer={openDrawerFromContent}>
      <AppsSurface
        route={route.apps}
        pushRoute={pushRoute}
        onOpenChat={openChat}
        onCreateApp={() =>
          openCreationChat("Help me build an app. Ask what it should do, who will use it, and what data it needs.")
        }
      />
    </RoutePage>
  ) : paneLayout.mainPane === "skillsPage" && route.skills !== null ? (
    <RoutePage title="Customize" onOpenDrawer={openDrawerFromContent}>
      <SkillsPage
        route={route.skills}
        me={{ email, displayName: displayName ?? undefined, role }}
        onCreateSkill={() =>
          openCreationChat(
            "Help me create a reusable skill. Ask what it should do, when to use it, and what examples or files it needs.",
          )
        }
        pushRoute={pushRoute}
      />
    </RoutePage>
  ) : null;

  const composerVisible = routePage === null && route.tab === "chats" && !route.previewFull;
  useEffect(() => {
    if (composerVisible && viewChatId === null && workProfiles.length > 1 && pickedProfileId) {
      setPendingThreadProfileId(pickedProfileId);
    } else {
      setPendingThreadProfileId(null);
    }
    return () => setPendingThreadProfileId(null);
  }, [composerVisible, viewChatId, workProfiles.length, pickedProfileId]);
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

  const openRoutines = () => {
    if (isMobile) setOpen(false);
    pushRoute({
      ...CHAT_ROOT,
      agents: {
        view: "agent",
        agentId: personalAgent?.id ?? "me",
        tab: "routines",
        personalRoutines: true,
      },
    });
  };
  const openSearch = () => {
    if (isMobile) setOpen(false);
    pushRoute({ searchOpen: true });
  };
  const openProjects = () => {
    if (isMobile) setOpen(false);
    pushRoute({ ...CHAT_ROOT, tab: "chats", agents: null, projectsPage: true });
  };
  const openConnections = () => {
    if (isMobile) setOpen(false);
    pushRoute({ ...CHAT_ROOT, tab: "chats", agents: null, connectionsPage: true });
  };
  const { requiredMissingCount } = useMemberConnections();
  const workNavigation = (
    <WorkNavigation
      active={
        route.connectionsPage
          ? "connections"
          : projectsDestination
            ? "projects"
            : route.agents?.view === "agent" && route.agents.personalRoutines
              ? "routines"
              : railTab
      }
      onNewChat={newChat}
      showNewChatShortcut={!isMobile}
      onSearch={openSearch}
      onProjects={openProjects}
      onConnections={openConnections}
      requiredConnectionsCount={requiredMissingCount}
      onTabChange={isMobile ? mobileSwitchTab : switchTab}
      onOpenRoutines={openRoutines}
    />
  );
  const sidebarBody = (
    <div className="relative flex min-h-0 flex-1 flex-col">
      <div
        ref={syncSidebarScroll}
        onScroll={(event) => setSidebarScrolled(event.currentTarget.scrollTop > 0)}
        className="work-sidebar-scroll min-h-0 flex-1 overflow-x-hidden overflow-y-auto overscroll-contain"
      >
        {workNavigation}
        {renderSidebar("history")}
      </div>
      {sidebarScrolled && (
        <Button
          variant="ghost"
          size="icon"
          aria-label="Scroll sidebar to top"
          title="Scroll sidebar to top"
          className="absolute right-2 top-2 z-20 size-8 rounded-full border border-border bg-sidebar text-muted-foreground shadow-sm hover:bg-sidebar-accent hover:text-sidebar-foreground focus-visible:bg-sidebar-accent focus-visible:text-sidebar-foreground"
          onClick={(event) => {
            const scroller = sidebarScroller.current;
            if (event.detail === 0)
              scroller?.querySelector<HTMLButtonElement>("nav button")?.focus({ preventScroll: true });
            scroller?.scrollTo({
              top: 0,
              behavior: window.matchMedia("(prefers-reduced-motion: reduce)").matches ? "instant" : "smooth",
            });
          }}
        >
          <ArrowUp aria-hidden="true" />
        </Button>
      )}
    </div>
  );
  const menu = (
    <SidebarMenu
      onOpenSettings={openSettingsSection}
      onSetupDevice={() => {
        if (isMobile) setOpen(false);
        pushRoute({ overlay: { kind: "device" } });
      }}
      onOpenControl={
        role === "admin"
          ? () => {
              if (isMobile) setOpen(false);
              pushRoute({ ...CHAT_ROOT, tab: "settings", settingsSection: "users" });
            }
          : undefined
      }
      onOpenHelp={() => {
        if (isMobile) setOpen(false);
        pushRoute({ ...CHAT_ROOT, overlay: { kind: "onboard" } });
      }}
      email={email}
      displayName={displayName}
      avatarUrl={avatarUrl}
      onSignOut={signOut}
      onAddWorkspace={onAddWorkspace}
      workspaceName={workspace?.name}
    />
  );

  return (
    <div
      ref={shell}
      data-shell
      className="guild-sidebar-theme fixed inset-0 flex flex-col bg-background text-foreground"
    >
      {(!isMobile || OVERLAY_TITLE_BAR) && (
        <header {...titleBarDragDeep} className="relative shrink-0">
          {!isMobile && (
            <div
              aria-hidden="true"
              className={`pointer-events-none absolute inset-y-0 left-0 bg-sidebar shadow-[inset_-1px_0_var(--border)] ${sidebarScrolled && !sidebarState.collapsed ? "border-b border-border/60" : ""} ${sidebarState.resizing ? "" : "transition-[width] duration-150 motion-reduce:transition-none"}`}
              style={{ width: sidebarState.collapsed ? 0 : sidebarState.width }}
            />
          )}
          <div className="relative">
            <WorkSidebarHeader
              onToggle={isMobile ? openDrawer : sidebarState.toggleCollapsed}
              expanded={isMobile ? open : !sidebarState.collapsed}
            />
          </div>
        </header>
      )}
      <div className="flex min-h-0 flex-1">
        {isMobile ? (
          <Sheet open={open} onOpenChange={setOpen}>
            <SheetContent
              id="work-sidebar"
              side="left"
              className="guild-sidebar-theme w-72 gap-0 bg-sidebar p-0 pt-[env(safe-area-inset-top)] pb-[env(safe-area-inset-bottom)]"
              hideClose
            >
              <SheetTitle className="sr-only">Guild sidebar</SheetTitle>
              <WorkSidebarHeader onClose={sidebarClose} showDivider={sidebarScrolled} />
              {sidebarBody}
              {menu}
            </SheetContent>
          </Sheet>
        ) : (
          <Sidebar {...sidebarState}>
            {sidebarBody}
            {menu}
          </Sidebar>
        )}

        {/* main column */}
        <div
          {...titleBarDrag}
          className={`relative flex min-h-0 min-w-0 flex-1 flex-col ${!isMobile && !sidebarState.collapsed ? "-mt-11" : ""}`}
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
                  onOpenDevices={() => openSettingsSection("machine")}
                  onOpenProject={(projectId) => {
                    pushRoute({ ...CHAT_ROOT, projectId });
                    if (!isMobile) sidebarState.setCollapsed(false);
                  }}
                  titleLoading={threadLoading && blocks.length === 0}
                  childTree={childTree}
                  isSubagent={facts.type === "subagent"}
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
                  onOpenChat={openChat}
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
                      onOpenChat={openChat}
                      onOpenChildChat={openChildChat}
                      scroll={{
                        pane,
                        onScroll: scroll.onScroll,
                        setContentEl: scroll.setContentEl,
                        composerH: scroll.composerH,
                        onFrameToggle: scroll.onFrameToggle,
                        atBottom,
                        scrollToBottom: scroll.scrollToBottom,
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
                  profilePicker={{
                    profiles: workProfiles,
                    value: pickedProfileId || defaultThreadProfileId,
                    onChange: setPickedProfileId,
                  }}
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
                />
              )}
            </div>
          )}
        </div>
      </div>

      <Dialog
        open={route.searchOpen === true}
        onOpenChange={(open) => {
          if (!open) pushRoute({ searchOpen: false });
        }}
      >
        <DialogContent className="max-w-xl" aria-describedby={undefined}>
          <DialogTitle className="text-base">Search</DialogTitle>
          {renderSidebar("search")}
        </DialogContent>
      </Dialog>
      <Dialog
        open={route.tab === "settings" && !controlRoute && settingsSection !== null}
        onOpenChange={(open) => {
          if (!open && route.overlay === null) switchTab("chats");
        }}
      >
        <DialogContent
          className="guild-sidebar-theme flex h-[calc(100dvh_-_clamp(2rem,min(14dvh,8vw),16rem))] w-[calc(100%_-_clamp(2rem,calc(18vw_-_2.5rem),28rem))] max-w-none flex-col gap-0 overflow-hidden p-0"
          aria-describedby={undefined}
        >
          <DialogTitle className="border-b border-border px-5 py-3 text-base">
            {settingsSection === "machine" ? "Devices" : "Settings"}
          </DialogTitle>
          <div className="flex min-h-0 flex-1 flex-col sm:flex-row">
            <div className="max-h-[30dvh] shrink-0 overflow-y-auto border-b border-border sm:max-h-none sm:w-44 sm:border-b-0 sm:border-r">
              <SettingsPanel activeSection={settingsSection} onSelectSection={openSettingsSection} />
            </div>
            {settingsSection !== null && (
              <SettingsPage
                section={settingsSection}
                email={email}
                displayName={displayName}
                avatarUrl={avatarUrl}
                role={role}
                detail={route.settingsDetail}
                onDetailChange={(settingsDetail) => pushRoute({ settingsDetail })}
                onSetupDevice={() => pushRoute({ overlay: { kind: "device" } })}
              />
            )}
          </div>
        </DialogContent>
      </Dialog>
      <ThreadOverlays
        deviceOpen={overlay?.kind === "device"}
        onboardOpen={route.overlay?.kind === "onboard"}
        installOpen={overlay?.kind === "install"}
        createProjectOpen={createProjectOpen}
        onCloseCreateProject={setCreateProjectOpen}
        onboarded={onboarded}
        onOnboarded={onOnboarded}
        machines={machines}
        projects={projects}
        pushRoute={pushRoute}
      />
      <OnboardingConnectionsDialog
        accountKey={email}
        onOpenConnections={openConnections}
        suppress={
          route.connectionsPage === true ||
          route.overlay !== null ||
          !onboarded ||
          createProjectOpen ||
          route.searchOpen === true ||
          route.settingsSection !== null
        }
      />
    </div>
  );
}
