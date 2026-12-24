// Unified Project surface for BOTH `/project/<id>` (Shared Project Home) and
// `/project/<id>/workspace[/folder/<fid>|/doc/<did>]` (Workspace Space tab).
// Matches the borderless liquid-glass top bar, centered auto-resizing composer,
// Project instructions, Workspace doc strip, Sharing AccessPanel, and private
// per-member chats list.
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  Archive,
  ArrowCounterClockwise,
  ArrowUp,
  CalendarDot,
  CaretLeft,
  CaretRight,
  Chat,
  Check,
  DotsThree,
  FileText,
  Folder,
  Link,
  MagnifyingGlass,
  Paperclip,
  PencilSimple,
  Plus,
  PushPin,
  Repeat,
  SlidersHorizontal,
  SpinnerGap,
  Stack,
  Trash,
  Users,
  X,
} from "@phosphor-icons/react";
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
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@guild/ui/components/dialog";
import {
  type ContextMenuPoint,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  PointerContextMenu,
} from "@guild/ui/components/dropdown-menu";
import { FadeText } from "@guild/ui/components/fade-text";
import { Input } from "@guild/ui/components/input";
import { Skeleton, SkeletonRows } from "@guild/ui/components/skeleton";
import { Textarea } from "@guild/ui/components/textarea";
import { stripMarkdown } from "@guild/ui/lib/strip-markdown";
import type { ChatApprovalMode } from "../../lib/api/approvals";
import {
  deleteProject,
  ensureProjectSpace,
  linkProjectSpace,
  listProjectSpaces,
  shareSpaceWithProject,
  unlinkProjectSpace,
  updateProject,
  type LinkedProjectSpace,
} from "../../lib/api/projects";
import {
  createSpace,
  getProjectSpace,
  listSpaces,
  type SpaceDocument,
  type SpaceSummary,
} from "../../lib/api/spaces";
import type { DraftAttachment } from "../../lib/outgoing-command";
import { relativeTime } from "../../lib/relative-time";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import { AccessPanel } from "../access/AccessPanel";
import { SpaceWorkspace, SpaceWorkspaceSkeleton, type SpaceWorkspaceNavigateTarget } from "../spaces/SpacesPage";
import type { SpacesRoute } from "../spaces/spaces-route";
import { APPROVAL_MODES } from "../thread/approval";
import { AttachmentFileChip, AttachmentImageThumb, modalityOf } from "../thread/attachments";
import type { StartProjectChatOptions } from "../thread/ChatPanel";
import {
  archivedProjectsStore,
  chatPaginationStore,
  loadMoreProjectChats,
  projectsStore,
  useSidebarRows,
} from "../thread/chat-stores";
import { useApprovalMode } from "../thread/hooks/use-approval-mode";
import { useChatActions } from "../thread/hooks/use-chat-actions";
import {
  detectSpaceMention,
  extractSpaceRefsFromPrompt,
  findInlineSpaceMentions,
  useMentionableSpaces,
  type MentionableSpace,
  type PickedSpaceMention,
} from "../thread/hooks/use-composer";
import { isImeEnter, type ProjectWorkspaceRoute } from "../thread/route";
import { byRecentActivity, type PickedProject } from "./projects";

/** Airy full-width thread row for Project Home (`Your chats`), using compact
 *  relative timestamps and hover-revealed actions instead of sidebar chrome. */
function ProjectChatRow({
  title,
  routine,
  scheduledTask,
  lastActivity,
  active,
  status,
  pinned,
  onClick,
  onPin,
  onRename,
  archiveLabel,
  onArchive,
  onDelete,
}: {
  title: string;
  routine?: string;
  scheduledTask?: boolean;
  lastActivity?: string;
  active: boolean;
  status: { generating: boolean; working?: boolean; unread: boolean; blocked?: boolean };
  pinned?: boolean;
  onClick: () => void;
  onPin?: () => void;
  onRename?: (title: string) => void;
  archiveLabel?: string;
  onArchive?: () => void;
  onDelete?: () => void;
}) {
  const [editing, setEditing] = useState(false);
  const [menuOpen, setMenuOpen] = useState(false);
  const inputRef = useRef<HTMLInputElement | null>(null);
  const settledRef = useRef(false);
  const displayTitle = stripMarkdown(title);
  const hasActions = Boolean(onPin || onRename || onArchive || onDelete);

  const commitRename = (save: boolean) => {
    if (settledRef.current) return;
    settledRef.current = true;
    const next = inputRef.current?.value.trim();
    setEditing(false);
    if (save && next && next !== title) onRename?.(next);
  };

  if (editing) {
    return (
      <div className="flex h-11 items-center gap-2 px-2">
        <input
          ref={inputRef}
          autoFocus
          defaultValue={title}
          onFocus={(e) => e.currentTarget.select()}
          onBlur={() => commitRename(true)}
          onKeyDown={(e) => {
            e.stopPropagation();
            if (e.key === "Enter") commitRename(true);
            else if (e.key === "Escape") {
              e.preventDefault();
              commitRename(false);
            }
          }}
          className="guild-plain-input min-w-0 flex-1 rounded-md border border-border bg-background px-2 py-1 text-sm text-foreground"
        />
      </div>
    );
  }

  return (
    <div
      onContextMenu={
        hasActions
          ? (e) => {
              e.preventDefault();
              setMenuOpen(true);
            }
          : undefined
      }
      className={`group/chat flex h-11 items-center gap-2 rounded-lg px-2 transition-colors ${
        active ? "bg-foreground/[0.06]" : "hover:bg-foreground/[0.04]"
      }`}
    >
      <button type="button" onClick={onClick} className="flex h-full min-w-0 flex-1 items-center gap-2.5 text-left">
        <FadeText
          className={`min-w-0 flex-1 text-sm ${displayTitle ? "text-foreground/95" : "text-muted-foreground"}`}
          fadeWidth={16}
        >
          {displayTitle || "New thread"}
        </FadeText>
        {status.blocked ? (
          <span
            role="img"
            aria-label="Blocked"
            title="Waiting for your input"
            className="size-2 shrink-0 rounded-full bg-red-500"
          />
        ) : status.generating || status.working ? (
          <SpinnerGap className="size-3.5 shrink-0 animate-spin text-muted-foreground" aria-label="Working" />
        ) : status.unread ? (
          <span
            role="img"
            aria-label="Unread"
            title="Unseen replies"
            className="size-2 shrink-0 rounded-full bg-amber-400"
          />
        ) : null}
        {routine !== undefined ? (
          <Repeat className="size-3.5 shrink-0 text-muted-foreground" aria-label={`Scheduled task: ${routine}`} />
        ) : scheduledTask ? (
          <CalendarDot className="size-3.5 shrink-0 text-muted-foreground" aria-label="Scheduled task run" />
        ) : null}
        {lastActivity && (
          <time
            dateTime={lastActivity}
            title={new Date(lastActivity).toLocaleString()}
            className="shrink-0 whitespace-nowrap text-sm text-muted-foreground/80"
          >
            {relativeTime(lastActivity)}
          </time>
        )}
      </button>
      {hasActions && (
        <DropdownMenu open={menuOpen} onOpenChange={setMenuOpen}>
          <DropdownMenuTrigger asChild>
            <button
              type="button"
              aria-label="Chat options"
              title="Chat options"
              className="inline-flex size-7 shrink-0 items-center justify-center rounded-md text-muted-foreground opacity-0 transition-opacity hover:bg-foreground/[0.06] hover:text-foreground group-hover/chat:opacity-100 group-focus-within/chat:opacity-100 data-[state=open]:opacity-100 pointer-coarse:opacity-100"
            >
              <DotsThree className="size-4" weight="bold" />
            </button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" className="min-w-36">
            {onPin && (
              <DropdownMenuItem onSelect={onPin}>
                <PushPin />
                {pinned ? "Unpin" : "Pin"}
              </DropdownMenuItem>
            )}
            {onRename && (
              <DropdownMenuItem
                onSelect={() => {
                  settledRef.current = false;
                  setEditing(true);
                }}
              >
                <PencilSimple />
                Rename
              </DropdownMenuItem>
            )}
            {onArchive && (
              <DropdownMenuItem onSelect={onArchive}>
                {archiveLabel === "Unarchive" ? <ArrowCounterClockwise /> : <Archive />}
                {archiveLabel ?? "Archive"}
              </DropdownMenuItem>
            )}
            {onDelete && (
              <>
                <DropdownMenuSeparator />
                <DropdownMenuItem className="text-destructive focus:text-destructive" onSelect={onDelete}>
                  <Trash />
                  Delete
                </DropdownMenuItem>
              </>
            )}
          </DropdownMenuContent>
        </DropdownMenu>
      )}
    </div>
  );
}

export interface ProjectWorkspaceViewProps {
  projectId: string;
  activeTab: "chats" | "workspace";
  workspace: ProjectWorkspaceRoute | null;
  chatId?: string | null;
  onNavigateWorkspace: (next: ProjectWorkspaceRoute, opts?: { replace?: boolean }) => void;
  onNavigateProjectWorkspace?: (
    targetProjectId: string,
    next: ProjectWorkspaceRoute,
    opts?: { replace?: boolean },
  ) => void;
  onNavigateSpace?: (next: SpacesRoute, opts?: { replace?: boolean }) => void;
  onOpenChats: (projectId: string) => void;
  onOpenWorkspace: (projectId: string) => void;
  onOpenChat: (chatId: string) => void;
  onNewChat: (project: PickedProject) => void;
  onStartProjectChat?: (project: PickedProject, opts: StartProjectChatOptions) => void;
  onBackToProjects?: () => void;
  onOpenChatDeleted?: () => void;
}

// Module-level stale-while-revalidate caches keyed by projectId so switching
// between projects renders immediately without skeleton flashes or stale data.
const linkedSpacesCache = new Map<string, LinkedProjectSpace[]>();
const recentDocsCache = new Map<string, { docs: SpaceDocument[]; total: number }>();

export function ProjectWorkspaceView({
  projectId,
  activeTab,
  workspace,
  chatId = null,
  onNavigateWorkspace,
  onNavigateProjectWorkspace,
  onNavigateSpace,
  onOpenChats,
  onOpenWorkspace,
  onOpenChat,
  onNewChat,
  onStartProjectChat,
  onBackToProjects,
  onOpenChatDeleted,
}: ProjectWorkspaceViewProps) {
  const projects = projectsStore.use();
  const archivedProjects = archivedProjectsStore.use();
  const { chats, grouping, archivedRows } = useSidebarRows();
  const pagination = chatPaginationStore.use();
  const projectPagination = pagination.projects[projectId];
  const { pinChat, renameChat, archiveChat, unarchiveChat, deleteChat } = useChatActions();

  const activeProject = projects?.find((p) => p.id === projectId);
  const archivedProject = archivedProjects?.find((p) => p.id === projectId);
  const project = activeProject ?? archivedProject ?? null;
  const isArchived = Boolean(archivedProject && !activeProject);

  const [chatQuery, setChatQuery] = useState("");
  const [filterOpen, setFilterOpen] = useState(false);
  const [deleteTarget, setDeleteTarget] = useState<{ id: string; title: string } | null>(null);
  const [deleteProjectOpen, setDeleteProjectOpen] = useState(false);
  const [shareOpen, setShareOpen] = useState(false);
  const [instructionsOpen, setInstructionsOpen] = useState(false);
  const [instructionsDraft, setInstructionsDraft] = useState("");
  const [detailsOpen, setDetailsOpen] = useState(false);
  const [nameDraft, setNameDraft] = useState("");
  const [descDraft, setDescDraft] = useState("");
  const [savingMeta, setSavingMeta] = useState(false);
  const [headerContextPoint, setHeaderContextPoint] = useState<ContextMenuPoint | null>(null);

  const [homePrompt, setHomePrompt] = useState("");
  const [homeCaret, setHomeCaret] = useState(0);
  const [pendingFiles, setPendingFiles] = useState<DraftAttachment[]>([]);
  const [pickedMentions, setPickedMentions] = useState<PickedSpaceMention[]>([]);
  const [mentionDismissed, setMentionDismissed] = useState(false);
  const [mentionIndex, setMentionIndex] = useState(0);
  const [plusMenuOpen, setPlusMenuOpen] = useState(false);
  const [plusSubmenu, setPlusSubmenu] = useState<"root" | "spaces">("root");
  const [spacePickerQuery, setSpacePickerQuery] = useState("");
  const [composerDragOver, setComposerDragOver] = useState(false);
  const scrollRef = useRef<HTMLDivElement | null>(null);
  const composerRef = useRef<HTMLTextAreaElement | null>(null);
  const backdropRef = useRef<HTMLDivElement | null>(null);
  const fileInputRef = useRef<HTMLInputElement | null>(null);
  const approvalNullRef = useRef<string | null>(null);
  const approval = useApprovalMode({ chatId: null, justCreatedApprovalRef: approvalNullRef });
  const mentionableSpaces = useMentionableSpaces();

  const [recentDocsState, setRecentDocsState] = useState<{
    projectId: string;
    docs: SpaceDocument[];
    total: number;
  } | null>(null);
  const [linkedSpacesState, setLinkedSpacesState] = useState<{
    projectId: string;
    items: LinkedProjectSpace[];
  } | null>(null);
  const [linkMenuOpen, setLinkMenuOpen] = useState(false);
  const [linkMenuQuery, setLinkMenuQuery] = useState("");
  const [allSpaces, setAllSpaces] = useState<SpaceSummary[] | null>(null);
  const [sharingSpaceId, setSharingSpaceId] = useState<string | null>(null);
  const [createSpaceOpen, setCreateSpaceOpen] = useState(false);
  const [newSpaceName, setNewSpaceName] = useState("");
  const [newSpaceDesc, setNewSpaceDesc] = useState("");
  const [creatingSpace, setCreatingSpace] = useState(false);
  const [provisionedSpaceId, setProvisionedSpaceId] = useState<string | null>(null);
  const [provisionError, setProvisionError] = useState<string | null>(null);
  const [retryToken, setRetryToken] = useState(0);

  const cachedLinkedSpaces = linkedSpacesCache.get(projectId);
  const linkedSpaces: LinkedProjectSpace[] | null =
    linkedSpacesState?.projectId === projectId
      ? linkedSpacesState.items
      : cachedLinkedSpaces !== undefined
        ? cachedLinkedSpaces
        : project && (project.linked_space_count ?? 0) === 0
          ? []
          : null;

  const cachedRecentDocs = recentDocsCache.get(projectId);
  const recentDocs: SpaceDocument[] | null =
    recentDocsState?.projectId === projectId
      ? recentDocsState.docs
      : cachedRecentDocs !== undefined
        ? cachedRecentDocs.docs
        : project && (project.doc_count ?? 0) === 0
          ? []
          : null;
  const totalDocs: number | null =
    recentDocsState?.projectId === projectId
      ? recentDocsState.total
      : cachedRecentDocs !== undefined
        ? cachedRecentDocs.total
        : null;

  const updateLinkedSpaces = useCallback(
    (targetProjectId: string, updater: (prev: LinkedProjectSpace[]) => LinkedProjectSpace[]) => {
      const base =
        linkedSpacesState?.projectId === targetProjectId
          ? linkedSpacesState.items
          : (linkedSpacesCache.get(targetProjectId) ?? []);
      const next = updater(base);
      linkedSpacesCache.set(targetProjectId, next);
      setLinkedSpacesState({ projectId: targetProjectId, items: next });
    },
    [linkedSpacesState],
  );

  const autoGrowHomeComposer = useCallback(() => {
    const el = composerRef.current;
    if (!el) return;
    el.style.height = "auto";
    el.style.height = `${Math.min(el.scrollHeight, 160)}px`;
  }, []);

  const addHomeFiles = useCallback((files: File[]) => {
    if (files.length === 0) return;
    const next: DraftAttachment[] = files.map((file) => ({
      id: `local-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`,
      filename: file.name,
      content_type: file.type || "application/octet-stream",
      size_bytes: file.size,
      modality: modalityOf(file.type),
      file,
      previewUrl: file.type.startsWith("image/") ? URL.createObjectURL(file) : undefined,
    }));
    setPendingFiles((prev) => [...prev, ...next]);
  }, []);

  const removeHomeFile = useCallback((id: string) => {
    setPendingFiles((prev) => {
      const target = prev.find((f) => f.id === id);
      if (target?.previewUrl) URL.revokeObjectURL(target.previewUrl);
      return prev.filter((f) => f.id !== id);
    });
  }, []);

  // Reset local state when switching projects.
  useEffect(() => {
    setChatQuery("");
    setFilterOpen(false);
    setDeleteTarget(null);
    setDeleteProjectOpen(false);
    setShareOpen(false);
    setInstructionsOpen(false);
    setDetailsOpen(false);
    setHomePrompt("");
    setHomeCaret(0);
    setPendingFiles((prev) => {
      for (const f of prev) {
        if (f.previewUrl) URL.revokeObjectURL(f.previewUrl);
      }
      return [];
    });
    setPickedMentions([]);
    setPlusMenuOpen(false);
    setPlusSubmenu("root");
    setSpacePickerQuery("");
    setLinkMenuOpen(false);
    setLinkMenuQuery("");
    setCreateSpaceOpen(false);
    setNewSpaceName("");
    setNewSpaceDesc("");
    setProvisionedSpaceId(null);
    setProvisionError(null);
    if (scrollRef.current) scrollRef.current.scrollTop = 0;
  }, [projectId]);

  const inlineSpaceMatches = useMemo(
    () => findInlineSpaceMentions(homePrompt, mentionableSpaces, pickedMentions),
    [homePrompt, mentionableSpaces, pickedMentions],
  );
  const selectedSpaceIds = useMemo(() => new Set(inlineSpaceMatches.map((m) => m.item.id)), [inlineSpaceMatches]);
  const spaceMention = useMemo(
    () => (!mentionDismissed && mentionableSpaces.length > 0 ? detectSpaceMention(homePrompt, homeCaret) : null),
    [homePrompt, homeCaret, mentionDismissed, mentionableSpaces.length],
  );
  const spaceMentionMatches = useMemo<MentionableSpace[]>(() => {
    if (!spaceMention) return [];
    const q = spaceMention.query.trim().toLowerCase();
    const filtered = q
      ? mentionableSpaces.filter(
          (item) => item.name.toLowerCase().includes(q) || item.description?.toLowerCase().includes(q),
        )
      : mentionableSpaces;
    return filtered.slice(0, 8);
  }, [spaceMention, mentionableSpaces]);
  useEffect(() => {
    setMentionDismissed(false);
    setMentionIndex(0);
  }, [spaceMention?.start]);

  const filteredPlusSpaces = useMemo(() => {
    const q = spacePickerQuery.trim().toLowerCase();
    if (!q) return mentionableSpaces;
    return mentionableSpaces.filter(
      (item) => item.name.toLowerCase().includes(q) || item.description?.toLowerCase().includes(q),
    );
  }, [mentionableSpaces, spacePickerQuery]);

  const highlightedSegments = useMemo(() => {
    if (!homePrompt || inlineSpaceMatches.length === 0) return null;
    const segments: { key: string; text: string; highlighted: boolean }[] = [];
    let cursor = 0;
    for (const m of inlineSpaceMatches) {
      if (m.start > cursor) {
        segments.push({ key: `t-${cursor}`, text: homePrompt.slice(cursor, m.start), highlighted: false });
      }
      segments.push({ key: `m-${m.start}`, text: homePrompt.slice(m.start, m.end), highlighted: true });
      cursor = m.end;
    }
    if (cursor < homePrompt.length) {
      segments.push({ key: `t-${cursor}`, text: homePrompt.slice(cursor), highlighted: false });
    }
    return segments;
  }, [homePrompt, inlineSpaceMatches]);

  const acceptHomeSpaceMention = useCallback(
    (item: MentionableSpace) => {
      const span = detectSpaceMention(homePrompt, homeCaret);
      const token = `@${item.name} `;
      let nextText: string;
      let nextCaret: number;
      if (span) {
        nextText = homePrompt.slice(0, span.start) + token + homePrompt.slice(span.end);
        nextCaret = span.start + token.length;
      } else {
        const prefix = homePrompt && !/\s$/.test(homePrompt) ? `${homePrompt} ` : homePrompt;
        nextText = `${prefix}${token}`;
        nextCaret = nextText.length;
      }
      setPickedMentions((prev) => [
        ...prev,
        {
          spaceId: item.id,
          name: item.name,
          kind: item.kind,
          ...(item.projectId ? { projectId: item.projectId } : {}),
        },
      ]);
      setHomePrompt(nextText);
      setHomeCaret(nextCaret);
      setMentionIndex(0);
      requestAnimationFrame(() => {
        composerRef.current?.focus();
        composerRef.current?.setSelectionRange(nextCaret, nextCaret);
        autoGrowHomeComposer();
      });
    },
    [homePrompt, homeCaret, autoGrowHomeComposer],
  );

  const toggleHomeSpaceRef = useCallback(
    (item: MentionableSpace) => {
      if (selectedSpaceIds.has(item.id)) {
        const matches = findInlineSpaceMentions(homePrompt, mentionableSpaces, pickedMentions).filter(
          (m) => m.item.id === item.id,
        );
        if (matches.length > 0) {
          let next = homePrompt;
          for (let i = matches.length - 1; i >= 0; i -= 1) {
            const m = matches[i]!;
            const trimEnd = next[m.end] === " " ? m.end + 1 : m.end;
            next = next.slice(0, m.start) + next.slice(trimEnd);
          }
          setHomePrompt(next);
          setPickedMentions((prev) => prev.filter((p) => p.spaceId !== item.id));
          requestAnimationFrame(autoGrowHomeComposer);
        }
        return;
      }
      acceptHomeSpaceMention(item);
    },
    [selectedSpaceIds, homePrompt, mentionableSpaces, pickedMentions, autoGrowHomeComposer, acceptHomeSpaceMention],
  );

  const effectiveSpaceId = project?.space_id || provisionedSpaceId;

  // Load recent Space documents for the Project Home Workspace strip only when the project has files.
  useEffect(() => {
    if (activeTab !== "chats" || !project) return;
    if ((project.doc_count ?? 0) === 0) {
      recentDocsCache.set(project.id, { docs: [], total: 0 });
      return;
    }
    const targetId = project.id;
    let cancelled = false;
    void getProjectSpace(targetId)
      .then((detail) => {
        if (cancelled) return;
        const activeDocs = (detail.documents ?? [])
          .filter((d) => !d.deleted_at)
          .sort((a, b) => Date.parse(b.updated_at) - Date.parse(a.updated_at));
        const entry = { docs: activeDocs.slice(0, 3), total: activeDocs.length };
        recentDocsCache.set(targetId, entry);
        setRecentDocsState({ projectId: targetId, ...entry });
      })
      .catch(() => {
        if (cancelled) return;
        if (!recentDocsCache.has(targetId)) {
          setRecentDocsState({ projectId: targetId, docs: [], total: 0 });
        }
      });
    return () => {
      cancelled = true;
    };
  }, [activeTab, project?.id, project?.doc_count]);

  // Older paired-machine projects created before project workspaces may not yet
  // have a linked Space; provision it automatically when the Workspace tab opens.
  useEffect(() => {
    if (activeTab !== "workspace" || !project || effectiveSpaceId) return;
    let cancelled = false;
    setProvisionError(null);
    void ensureProjectSpace(project.id)
      .then((res) => {
        if (cancelled) return;
        setProvisionedSpaceId(res.space_id);
      })
      .catch((err) => {
        if (cancelled) return;
        setProvisionError(err instanceof Error ? err.message : "Could not initialize project workspace");
      });
    return () => {
      cancelled = true;
    };
  }, [activeTab, project?.id, effectiveSpaceId, retryToken]);

  // Load linked standalone Spaces whenever Project Home is active or sharing changes.
  const refreshLinkedSpaces = useCallback(async () => {
    if (!project) return;
    const targetId = project.id;
    try {
      const items = await listProjectSpaces(targetId);
      linkedSpacesCache.set(targetId, items);
      setLinkedSpacesState({ projectId: targetId, items });
    } catch {
      if (!linkedSpacesCache.has(targetId)) {
        setLinkedSpacesState({ projectId: targetId, items: [] });
      }
    }
  }, [project?.id]);

  useEffect(() => {
    if (activeTab !== "chats" || !project) return;
    const targetId = project.id;
    let cancelled = false;
    void listProjectSpaces(targetId)
      .then((items) => {
        if (cancelled) return;
        linkedSpacesCache.set(targetId, items);
        setLinkedSpacesState({ projectId: targetId, items });
      })
      .catch(() => {
        if (cancelled) return;
        if (!linkedSpacesCache.has(targetId)) {
          setLinkedSpacesState({ projectId: targetId, items: [] });
        }
      });
    return () => {
      cancelled = true;
    };
  }, [
    activeTab,
    project?.id,
    project?.linked_space_count,
    project?.shared,
    project?.member_count,
    project?.visibility,
    shareOpen,
  ]);

  useEffect(() => {
    if (!linkMenuOpen) return;
    let cancelled = false;
    void listSpaces()
      .then((items) => {
        if (!cancelled) setAllSpaces(items);
      })
      .catch(() => {
        if (!cancelled) setAllSpaces([]);
      });
    return () => {
      cancelled = true;
    };
  }, [linkMenuOpen]);

  const linkableSpaces = useMemo(() => {
    const linkedSet = new Set((linkedSpaces ?? []).map((s) => s.space_id));
    const q = linkMenuQuery.trim().toLowerCase();
    return (allSpaces ?? []).filter((s) => {
      if (s.kind !== "standalone") return false;
      if (linkedSet.has(s.id)) return false;
      if (!q) return true;
      return s.name.toLowerCase().includes(q) || (s.description ?? "").toLowerCase().includes(q);
    });
  }, [allSpaces, linkedSpaces, linkMenuQuery]);

  const handleLinkSpace = async (space: SpaceSummary) => {
    if (!project) return;
    setLinkMenuOpen(false);
    setLinkMenuQuery("");
    try {
      const linked = await linkProjectSpace(project.id, space.id);
      updateLinkedSpaces(project.id, (prev) => [...prev.filter((s) => s.space_id !== linked.space_id), linked]);
      toast.success(`Linked "${space.name}"`);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not link space");
    }
  };

  const handleUnlinkSpace = async (space: LinkedProjectSpace) => {
    if (!project) return;
    try {
      await unlinkProjectSpace(project.id, space.space_id);
      updateLinkedSpaces(project.id, (prev) => prev.filter((s) => s.space_id !== space.space_id));
      toast.success(`Unlinked "${space.name}"`);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not unlink space");
    }
  };

  const handleShareSpaceWithProject = async (space: LinkedProjectSpace) => {
    if (!project || sharingSpaceId) return;
    setSharingSpaceId(space.space_id);
    try {
      const updated = await shareSpaceWithProject(project.id, space.space_id);
      updateLinkedSpaces(project.id, (prev) => prev.map((s) => (s.space_id === updated.space_id ? updated : s)));
      toast.success(`Shared "${space.name}" with project members`);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not share space");
    } finally {
      setSharingSpaceId(null);
    }
  };

  const handleCreateAndLinkSpace = async () => {
    const trimmed = newSpaceName.trim();
    if (!project || !trimmed || creatingSpace) return;
    setCreatingSpace(true);
    try {
      const created = await createSpace({
        name: trimmed,
        description: newSpaceDesc.trim() || undefined,
        visibility: "private",
        agent_writable: true,
      });
      const linked = await linkProjectSpace(project.id, created.id);
      updateLinkedSpaces(project.id, (prev) => [...prev.filter((s) => s.space_id !== linked.space_id), linked]);
      setCreateSpaceOpen(false);
      setNewSpaceName("");
      setNewSpaceDesc("");
      toast.success(`Created and linked "${created.name}"`);
      void refreshLinkedSpaces();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not create space");
    } finally {
      setCreatingSpace(false);
    }
  };

  const openLinkedSpace = (spaceId: string) => {
    if (onNavigateSpace) {
      onNavigateSpace({ spaceId });
      return;
    }
    const href = `/spaces/${encodeURIComponent(spaceId)}`;
    window.history.pushState(null, "", href);
    window.dispatchEvent(new PopStateEvent("popstate"));
  };

  const projectChats = useMemo(() => {
    if (!project) return [];
    return [
      ...(grouping.chatsByProject[project.id] ?? []),
      ...(archivedRows ?? []).filter((chat) => chat.project_id === project.id),
    ].sort(byRecentActivity);
  }, [project, grouping.chatsByProject, archivedRows]);

  const filteredChats = useMemo(() => {
    const q = chatQuery.trim().toLowerCase();
    if (!q) return projectChats;
    return projectChats.filter((chat) => (chat.title ?? "New chat").toLowerCase().includes(q));
  }, [projectChats, chatQuery]);

  const handleWorkspaceNavigate = useCallback(
    (next: SpaceWorkspaceNavigateTarget, opts?: { replace?: boolean }) => {
      const nextShowDeleted = next.showDeleted !== undefined ? next.showDeleted : Boolean(workspace?.showDeleted);
      const patch: ProjectWorkspaceRoute = {};
      if (next.docId) {
        patch.docId = next.docId;
        if (next.versionId) patch.versionId = next.versionId;
        if (next.mode === "edit") patch.mode = "edit";
        if (typeof next.chunk === "number") patch.chunk = next.chunk;
        if (typeof next.page === "number") patch.page = next.page;
        if (next.panel) patch.panel = next.panel;
      } else if (next.folderId) {
        patch.folderId = next.folderId;
      }
      if (nextShowDeleted) {
        patch.showDeleted = true;
      }

      if (next.spaceId && effectiveSpaceId && next.spaceId !== effectiveSpaceId) {
        const otherProject =
          projects?.find((p) => p.space_id === next.spaceId) ??
          archivedProjects?.find((p) => p.space_id === next.spaceId) ??
          null;
        if (otherProject && onNavigateProjectWorkspace) {
          onNavigateProjectWorkspace(otherProject.id, patch, opts);
          return;
        }
        if (onNavigateSpace) {
          onNavigateSpace({ spaceId: next.spaceId, ...patch }, opts);
          return;
        }
      }

      onNavigateWorkspace(patch, opts);
    },
    [
      archivedProjects,
      effectiveSpaceId,
      onNavigateProjectWorkspace,
      onNavigateSpace,
      onNavigateWorkspace,
      projects,
      workspace?.showDeleted,
    ],
  );

  if (projects === null) {
    if (activeTab === "workspace") {
      return (
        <div className="flex min-h-0 min-w-0 flex-1 flex-col bg-background">
          <SpaceWorkspaceSkeleton surface="project" hasOpenDoc={Boolean(workspace?.docId)} />
        </div>
      );
    }
    return (
      <div className="flex min-h-0 min-w-0 flex-1 flex-col bg-background">
        <div
          {...titleBarDragDeep}
          className={`flex ${TOP_ROW} shrink-0 items-center justify-between gap-3 px-3 sm:px-4 ${CAPTION_BUTTONS_INSET}`}
        >
          <Skeleton className="h-4 w-36" />
        </div>
        <div className="work-page-content py-12">
          <Skeleton className="h-7 w-48" />
          <Skeleton className="mt-3 h-4 w-80" />
          <Skeleton className="mt-6 h-20 w-full rounded-3xl" />
          <div className="mt-8">
            <SkeletonRows rows={4} className="[&>div]:h-10 [&>div]:px-2" />
          </div>
        </div>
      </div>
    );
  }

  if (!project) {
    return (
      <div className="flex min-h-0 flex-1 flex-col items-center justify-center gap-3 p-6 text-center">
        <p className="text-sm text-muted-foreground">This project is unavailable.</p>
        {onBackToProjects && (
          <Button variant="outline" size="sm" onClick={onBackToProjects}>
            Back to Projects
          </Button>
        )}
      </div>
    );
  }

  const isOwner = project.access_level === undefined || project.access_level === "owner";
  const canEdit = isOwner || project.access_level === "edit";
  const canManage = project.can_manage ?? isOwner;
  const docCount = totalDocs ?? project.doc_count ?? 0;

  const pickedProject: PickedProject = {
    id: project.id,
    name: project.name,
  };

  const openInstructionsModal = () => {
    setInstructionsDraft(project.instructions ?? "");
    setInstructionsOpen(true);
  };

  const openDetailsModal = () => {
    setNameDraft(project.name);
    setDescDraft(project.description ?? "");
    setDetailsOpen(true);
  };

  const saveInstructions = async () => {
    if (!canEdit || savingMeta) return;
    setSavingMeta(true);
    try {
      await updateProject(project.id, { instructions: instructionsDraft });
      setInstructionsOpen(false);
      toast.success("Project instructions saved");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not save instructions");
    } finally {
      setSavingMeta(false);
    }
  };

  const saveDetails = async () => {
    const trimmedName = nameDraft.trim();
    if (!canEdit || !trimmedName || savingMeta) return;
    setSavingMeta(true);
    try {
      await updateProject(project.id, { name: trimmedName, description: descDraft.trim() });
      setDetailsOpen(false);
      toast.success("Project updated");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not update project");
    } finally {
      setSavingMeta(false);
    }
  };

  const handleArchiveToggle = async () => {
    if (!isOwner) return;
    try {
      await updateProject(project.id, { archived: !isArchived });
      toast.success(isArchived ? "Project unarchived" : "Project archived");
      if (!isArchived) onBackToProjects?.();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not update project");
    }
  };

  const handleDeleteProject = async () => {
    if (!isOwner) return;
    try {
      await deleteProject(project.id);
      setDeleteProjectOpen(false);
      toast.success("Project deleted");
      onBackToProjects?.();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not delete project");
    }
  };

  const submitHomePrompt = () => {
    const text = homePrompt.trim();
    if ((!text && pendingFiles.length === 0) || isArchived) return;
    const filesToSend = pendingFiles;
    const refsToSend = extractSpaceRefsFromPrompt(text, mentionableSpaces, pickedMentions);
    const approvalToSend = approval.approvalMode;
    setHomePrompt("");
    setHomeCaret(0);
    setPendingFiles([]);
    setPickedMentions([]);
    if (composerRef.current) composerRef.current.style.height = "auto";
    if (onStartProjectChat) {
      onStartProjectChat(pickedProject, {
        prompt: text,
        attachments: filesToSend,
        spaceRefs: refsToSend,
        approvalMode: approvalToSend,
      });
    } else {
      onNewChat(pickedProject);
    }
  };

  const sharingButtonLabel = project.shared
    ? project.visibility === "org"
      ? "Everyone in org"
      : `${project.member_count ?? 2} members`
    : "Share";

  const projectMenuItems = (
    <>
      {canEdit && !isArchived && (
        <DropdownMenuItem onSelect={openDetailsModal}>
          <PencilSimple />
          Edit details
        </DropdownMenuItem>
      )}
      <DropdownMenuItem onSelect={openInstructionsModal}>
        <SlidersHorizontal />
        {canEdit ? "Instructions" : "View instructions"}
      </DropdownMenuItem>
      {!isArchived && (
        <DropdownMenuItem onSelect={() => setShareOpen(true)}>
          <Users />
          Sharing
        </DropdownMenuItem>
      )}
      <DropdownMenuSeparator />
      <DropdownMenuItem
        onSelect={() => {
          const url = `${window.location.origin}/project/${encodeURIComponent(project.id)}`;
          void navigator.clipboard?.writeText(url).then(() => toast("Project URL copied"));
        }}
      >
        <Link />
        Copy project URL
      </DropdownMenuItem>
      {isOwner && (
        <>
          <DropdownMenuSeparator />
          <DropdownMenuItem onSelect={() => void handleArchiveToggle()}>
            {isArchived ? <ArrowCounterClockwise /> : <Archive />}
            {isArchived ? "Unarchive" : "Archive"}
          </DropdownMenuItem>
          <DropdownMenuItem
            className="text-destructive focus:text-destructive"
            onSelect={() => setDeleteProjectOpen(true)}
          >
            <Trash />
            Delete project
          </DropdownMenuItem>
        </>
      )}
    </>
  );

  const projectOptionsMenu = (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button
          type="button"
          variant="ghost"
          size="icon"
          className="size-7 rounded-lg text-muted-foreground hover:bg-foreground/[0.06] hover:text-foreground"
          aria-label="Project options"
          title="Project options"
        >
          <DotsThree className="size-4" weight="bold" />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="min-w-44">
        {projectMenuItems}
      </DropdownMenuContent>
    </DropdownMenu>
  );

  const workspaceHeaderActions = (
    <div className="flex shrink-0 items-center gap-1.5">
      {!isArchived && (
        <button
          type="button"
          onClick={() => setShareOpen(true)}
          className="inline-flex h-7 items-center gap-1.5 rounded-lg px-2 text-sm text-muted-foreground transition-colors hover:bg-foreground/[0.06] hover:text-foreground"
          title="Project sharing"
        >
          <Users className="size-4 shrink-0" aria-hidden="true" />
          <span className="hidden lg:inline">{sharingButtonLabel}</span>
        </button>
      )}
      <button
        type="button"
        onClick={() => onOpenChats(project.id)}
        className="inline-flex h-7 items-center gap-1.5 rounded-lg px-2 text-sm text-muted-foreground transition-colors hover:bg-foreground/[0.06] hover:text-foreground"
        title="Back to project overview"
      >
        <Chat className="size-4 shrink-0" aria-hidden="true" />
        <span className="hidden sm:inline">Overview</span>
      </button>
      {projectOptionsMenu}
    </div>
  );

  const approvalFullLabel =
    approval.approvalMode === "default" ? approval.accountDefault : APPROVAL_MODES[approval.approvalMode].label;

  return (
    <div className="relative flex min-h-0 min-w-0 flex-1 flex-col bg-background">
      {/* Unified borderless liquid-glass top bar on Project Home; Workspace owns its own single top bar */}
      {activeTab === "chats" && (
        <div
          {...titleBarDragDeep}
          onContextMenu={(event) => {
            event.preventDefault();
            setHeaderContextPoint({ x: event.clientX, y: event.clientY });
          }}
          className={`guild-liquid-glass-header flex ${TOP_ROW} shrink-0 items-center justify-between gap-2 px-3 sm:gap-3 sm:px-4 ${CAPTION_BUTTONS_INSET}`}
        >
          <nav aria-label="Breadcrumb" className="flex min-w-0 flex-1 items-center gap-1.5 text-sm">
            {onBackToProjects && (
              <>
                <button
                  type="button"
                  onClick={onBackToProjects}
                  className="shrink-0 text-muted-foreground transition-colors hover:text-foreground"
                >
                  Projects
                </button>
                <span aria-hidden="true" className="shrink-0 text-muted-foreground/50">
                  /
                </span>
              </>
            )}
            <FadeText as="span" className="min-w-0 max-w-64 flex-1 font-semibold text-foreground" fadeWidth={16}>
              {project.name}
            </FadeText>
          </nav>

          <div className="flex shrink-0 items-center gap-1.5 sm:gap-3">
            {!isArchived && (
              <button
                type="button"
                onClick={() => setShareOpen(true)}
                className="inline-flex h-8 items-center gap-1.5 rounded-lg px-2 text-sm text-muted-foreground transition-colors hover:bg-foreground/[0.06] hover:text-foreground sm:h-7"
                title="Project sharing"
              >
                <Users className="size-4 shrink-0" aria-hidden="true" />
                <span className="hidden sm:inline">{sharingButtonLabel}</span>
              </button>
            )}

            {docCount > 0 && (
              <button
                type="button"
                onClick={() => onOpenWorkspace(project.id)}
                className="inline-flex h-8 items-center gap-1.5 rounded-lg px-2 text-sm text-muted-foreground transition-colors hover:bg-foreground/[0.06] hover:text-foreground sm:h-7"
                title="Open project files"
              >
                <Stack className="size-4 shrink-0" aria-hidden="true" />
                <span>{`${docCount} ${docCount === 1 ? "doc" : "docs"}`}</span>
              </button>
            )}

            {projectOptionsMenu}
          </div>
          <PointerContextMenu
            point={headerContextPoint}
            onClose={() => setHeaderContextPoint(null)}
            className="min-w-44"
          >
            {projectMenuItems}
          </PointerContextMenu>
        </div>
      )}

      {/* Main full-width content surface */}
      {activeTab === "chats" ? (
        <div ref={scrollRef} data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none">
          <div className="work-page-content pb-12 pt-8 sm:pb-16 sm:pt-16">
            {/* Project title, description & quiet metadata */}
            <div>
              <h1 className="text-lg font-bold tracking-tight text-foreground">{project.name}</h1>
              {project.description ? (
                <p className="mt-1.5 text-sm leading-relaxed text-muted-foreground">{project.description}</p>
              ) : canEdit && !isArchived ? (
                <button
                  type="button"
                  onClick={openDetailsModal}
                  className="mt-1.5 text-sm text-muted-foreground/60 transition-colors hover:text-muted-foreground"
                >
                  Add a short description…
                </button>
              ) : null}

              <div className="mt-2.5 flex flex-wrap items-center justify-between gap-x-4 gap-y-1 text-sm text-muted-foreground">
                <button
                  type="button"
                  onClick={() => setShareOpen(true)}
                  className="transition-colors hover:text-foreground"
                >
                  {project.shared ? `Shared with ${project.share_summary}` : "Private project"}
                </button>
                <button
                  type="button"
                  onClick={openInstructionsModal}
                  className="text-muted-foreground transition-colors hover:text-foreground"
                >
                  {project.instructions
                    ? canEdit
                      ? "Edit instructions"
                      : "View instructions"
                    : canEdit
                      ? "Add instructions"
                      : "No instructions"}
                </button>
              </div>
            </div>

            {/* Embedded compact auto-resizing composer (full in-place attachments, @ mentions, approval mode) */}
            {!isArchived && (
              <div className="mt-5">
                <input
                  ref={fileInputRef}
                  type="file"
                  multiple
                  className="hidden"
                  onChange={(e) => {
                    const files = Array.from(e.target.files ?? []);
                    if (files.length > 0) addHomeFiles(files);
                    e.target.value = "";
                  }}
                />
                <div
                  onDragOver={(e) => {
                    if (![...e.dataTransfer.types].includes("Files")) return;
                    e.preventDefault();
                    setComposerDragOver(true);
                  }}
                  onDragLeave={(e) => {
                    if (!e.currentTarget.contains(e.relatedTarget as Node)) setComposerDragOver(false);
                  }}
                  onDrop={(e) => {
                    const files = Array.from(e.dataTransfer.files ?? []);
                    setComposerDragOver(false);
                    if (files.length === 0) return;
                    e.preventDefault();
                    addHomeFiles(files);
                  }}
                  className={`rounded-3xl bg-[var(--chat-composer-background,var(--secondary))] p-2 text-sm transition-shadow ${
                    composerDragOver ? "ring-1 ring-primary/40" : ""
                  }`}
                >
                  {pendingFiles.length > 0 && (
                    <div className="flex flex-wrap items-center gap-2 px-1 pb-2">
                      {pendingFiles
                        .filter((a) => a.modality === "image")
                        .map((a) => (
                          <AttachmentImageThumb key={a.id} att={a} onRemove={() => removeHomeFile(a.id)} />
                        ))}
                      {pendingFiles
                        .filter((a) => a.modality !== "image")
                        .map((a) => (
                          <AttachmentFileChip key={a.id} att={a} onRemove={() => removeHomeFile(a.id)} />
                        ))}
                    </div>
                  )}

                  {spaceMentionMatches.length > 0 && (
                    <div data-scrollable className="mb-1 max-h-52 overflow-y-auto rounded-xl bg-card p-1 shadow-md">
                      {spaceMentionMatches.map((item, i) => {
                        const picked = selectedSpaceIds.has(item.id);
                        const subtitle =
                          item.kind === "project"
                            ? item.description && item.description !== "Project workspace"
                              ? item.description
                              : undefined
                            : item.description ||
                              (typeof item.documentCount === "number"
                                ? `${item.documentCount} ${item.documentCount === 1 ? "doc" : "docs"}`
                                : undefined);
                        return (
                          <button
                            key={item.id}
                            type="button"
                            onMouseDown={(e) => {
                              e.preventDefault();
                              acceptHomeSpaceMention(item);
                            }}
                            onMouseEnter={() => setMentionIndex(i)}
                            className={`flex w-full items-center gap-2 rounded-lg px-2.5 py-1.5 text-left ${
                              i === Math.min(mentionIndex, spaceMentionMatches.length - 1) ? "bg-accent" : ""
                            }`}
                          >
                            {item.kind === "project" ? (
                              <Folder className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                            ) : (
                              <Stack className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                            )}
                            <FadeText
                              className="max-w-[55%] shrink-0 text-sm font-medium text-foreground"
                              fadeWidth={14}
                            >
                              {item.name}
                            </FadeText>
                            {item.kind === "project" && (
                              <span className="shrink-0 text-sm text-muted-foreground/80">Project</span>
                            )}
                            {subtitle && (
                              <FadeText className="flex-1 text-sm text-muted-foreground" fadeWidth={16}>
                                {subtitle}
                              </FadeText>
                            )}
                            {picked && (
                              <Check className="ml-auto size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                            )}
                          </button>
                        );
                      })}
                    </div>
                  )}

                  <div className="relative">
                    {highlightedSegments && (
                      <div
                        ref={backdropRef}
                        aria-hidden="true"
                        className="pointer-events-none absolute inset-0 overflow-hidden whitespace-pre-wrap [overflow-wrap:break-word] px-3 pb-1 pt-2 font-sans text-base leading-6 text-transparent"
                      >
                        {highlightedSegments.map((seg) =>
                          seg.highlighted ? (
                            <mark
                              key={seg.key}
                              className="rounded bg-primary/15 text-transparent ring-1 ring-inset ring-primary/25"
                            >
                              {seg.text}
                            </mark>
                          ) : (
                            <span key={seg.key}>{seg.text}</span>
                          ),
                        )}
                        {homePrompt.endsWith("\n") ? "\u200b" : null}
                      </div>
                    )}
                    <Textarea
                      ref={composerRef}
                      rows={1}
                      value={homePrompt}
                      onChange={(e) => {
                        setHomePrompt(e.target.value);
                        setHomeCaret(e.target.selectionStart ?? e.target.value.length);
                        autoGrowHomeComposer();
                        if (backdropRef.current) backdropRef.current.scrollTop = e.currentTarget.scrollTop;
                      }}
                      onScroll={(e) => {
                        if (backdropRef.current) backdropRef.current.scrollTop = e.currentTarget.scrollTop;
                      }}
                      onSelect={(e) => setHomeCaret(e.currentTarget.selectionStart ?? 0)}
                      onPaste={(e) => {
                        const files = Array.from(e.clipboardData?.files ?? []);
                        if (files.length > 0) {
                          e.preventDefault();
                          addHomeFiles(files);
                        }
                      }}
                      onKeyDown={(e) => {
                        if (spaceMentionMatches.length > 0) {
                          if (e.key === "ArrowDown") {
                            e.preventDefault();
                            setMentionIndex((i) => (i + 1) % spaceMentionMatches.length);
                            return;
                          }
                          if (e.key === "ArrowUp") {
                            e.preventDefault();
                            setMentionIndex((i) => (i - 1 + spaceMentionMatches.length) % spaceMentionMatches.length);
                            return;
                          }
                          if (e.key === "Enter" || e.key === "Tab") {
                            e.preventDefault();
                            acceptHomeSpaceMention(
                              spaceMentionMatches[Math.min(mentionIndex, spaceMentionMatches.length - 1)]!,
                            );
                            return;
                          }
                          if (e.key === "Escape") {
                            e.preventDefault();
                            setMentionDismissed(true);
                            return;
                          }
                        }
                        if (e.key === "Enter" && !e.shiftKey && !isImeEnter(e)) {
                          e.preventDefault();
                          submitHomePrompt();
                        }
                      }}
                      placeholder={`Start a chat in ${project.name}…`}
                      aria-label={`Start a chat in ${project.name}`}
                      className="relative z-10 min-h-9 max-h-40 resize-none border-0 bg-transparent px-3 pb-1 pt-2 font-sans text-base leading-6 text-foreground shadow-none"
                    />
                  </div>

                  <div className="flex items-center justify-between gap-2 px-1 pb-0.5 pt-2">
                    <div className="flex items-center gap-1">
                      <DropdownMenu
                        open={plusMenuOpen}
                        onOpenChange={(open) => {
                          setPlusMenuOpen(open);
                          if (!open) {
                            setPlusSubmenu("root");
                            setSpacePickerQuery("");
                          }
                        }}
                      >
                        <DropdownMenuTrigger asChild>
                          <Button
                            type="button"
                            size="icon"
                            variant="ghost"
                            className="size-8 rounded-full text-foreground/85 hover:bg-foreground/10 hover:text-foreground"
                            title="Add files or reference spaces"
                            aria-label="Add files or reference spaces"
                          >
                            <Plus className="size-4" />
                          </Button>
                        </DropdownMenuTrigger>
                        <DropdownMenuContent
                          align="start"
                          className={plusSubmenu === "spaces" ? "w-72" : "w-60"}
                          onCloseAutoFocus={(e) => {
                            e.preventDefault();
                            composerRef.current?.focus();
                          }}
                        >
                          {plusSubmenu === "root" ? (
                            <>
                              <DropdownMenuItem
                                onSelect={() => {
                                  setPlusMenuOpen(false);
                                  fileInputRef.current?.click();
                                }}
                              >
                                <Paperclip className="size-4" />
                                Attach files
                              </DropdownMenuItem>
                              {mentionableSpaces.length > 0 && (
                                <DropdownMenuItem
                                  onSelect={(e) => {
                                    e.preventDefault();
                                    setPlusSubmenu("spaces");
                                  }}
                                >
                                  <Stack className="size-4" />
                                  <span className="flex-1">Reference space or project</span>
                                  {selectedSpaceIds.size > 0 && (
                                    <span className="text-sm text-muted-foreground">{selectedSpaceIds.size}</span>
                                  )}
                                  <CaretRight className="size-3.5 text-muted-foreground" />
                                </DropdownMenuItem>
                              )}
                            </>
                          ) : (
                            <div className="p-1">
                              <div className="mb-1 flex items-center gap-1 px-1">
                                <button
                                  type="button"
                                  onClick={() => {
                                    setPlusSubmenu("root");
                                    setSpacePickerQuery("");
                                  }}
                                  className="inline-flex size-6 items-center justify-center rounded-md text-muted-foreground hover:bg-accent hover:text-foreground"
                                  aria-label="Back"
                                >
                                  <CaretLeft className="size-3.5" />
                                </button>
                                <span className="text-sm font-medium text-muted-foreground">Spaces &amp; Projects</span>
                              </div>
                              <div className="relative mb-1.5 px-1">
                                <MagnifyingGlass
                                  className="pointer-events-none absolute left-3 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground"
                                  aria-hidden="true"
                                />
                                <Input
                                  autoFocus
                                  value={spacePickerQuery}
                                  onChange={(e) => setSpacePickerQuery(e.target.value)}
                                  onKeyDown={(e) => e.stopPropagation()}
                                  placeholder="Filter spaces & projects…"
                                  className="h-8 border-border/60 bg-background/60 pl-8 text-sm"
                                />
                              </div>
                              <div data-scrollable className="max-h-56 overflow-y-auto">
                                {filteredPlusSpaces.length === 0 ? (
                                  <div className="px-2 py-3 text-center text-sm text-muted-foreground">No matches</div>
                                ) : (
                                  filteredPlusSpaces.map((item) => {
                                    const checked = selectedSpaceIds.has(item.id);
                                    return (
                                      <button
                                        key={item.id}
                                        type="button"
                                        onClick={() => toggleHomeSpaceRef(item)}
                                        className="flex w-full items-center gap-2 rounded-lg px-2 py-1.5 text-left text-sm hover:bg-accent"
                                      >
                                        {item.kind === "project" ? (
                                          <Folder
                                            className="size-3.5 shrink-0 text-muted-foreground"
                                            aria-hidden="true"
                                          />
                                        ) : (
                                          <Stack
                                            className="size-3.5 shrink-0 text-muted-foreground"
                                            aria-hidden="true"
                                          />
                                        )}
                                        <FadeText className="min-w-0 flex-1 text-foreground" fadeWidth={12}>
                                          {item.name}
                                        </FadeText>
                                        {checked && (
                                          <Check
                                            className="size-3.5 shrink-0 text-muted-foreground"
                                            aria-hidden="true"
                                          />
                                        )}
                                      </button>
                                    );
                                  })
                                )}
                              </div>
                            </div>
                          )}
                        </DropdownMenuContent>
                      </DropdownMenu>

                      <DropdownMenu>
                        <DropdownMenuTrigger asChild>
                          <Button
                            type="button"
                            size="sm"
                            variant="ghost"
                            className={`h-8 shrink-0 rounded-full px-2.5 text-sm font-normal hover:bg-foreground/10 ${
                              approval.approvalMode === "full_access"
                                ? "text-amber-500 hover:text-amber-400"
                                : "text-muted-foreground hover:text-foreground"
                            }`}
                            title="How tool actions are approved in this chat"
                          >
                            <span>{approvalFullLabel}</span>
                          </Button>
                        </DropdownMenuTrigger>
                        <DropdownMenuContent align="start" className="w-72">
                          <DropdownMenuLabel>Approval mode</DropdownMenuLabel>
                          {(Object.keys(APPROVAL_MODES) as (keyof typeof APPROVAL_MODES)[]).map((k) => {
                            const m = APPROVAL_MODES[k];
                            const selected = approval.approvalMode === k;
                            return (
                              <DropdownMenuItem
                                key={k}
                                onSelect={() => approval.pickApprovalMode(k as ChatApprovalMode)}
                                className={`flex flex-col items-start gap-0.5 py-2 ${selected ? "bg-foreground/[0.06]" : ""}`}
                              >
                                <div className="flex w-full items-center justify-between gap-2">
                                  <span
                                    className={`text-sm font-medium ${k === "full_access" ? "text-amber-500" : "text-foreground"}`}
                                  >
                                    {m.label}
                                  </span>
                                  {selected && <Check className="size-3.5 shrink-0 text-foreground" />}
                                </div>
                                <span className="text-sm leading-snug text-muted-foreground">{m.hint}</span>
                              </DropdownMenuItem>
                            );
                          })}
                        </DropdownMenuContent>
                      </DropdownMenu>
                    </div>
                    <Button
                      type="button"
                      size="icon"
                      className="size-8 shrink-0 rounded-full"
                      disabled={!homePrompt.trim() && pendingFiles.length === 0}
                      title="Send"
                      aria-label="Send"
                      onClick={submitHomePrompt}
                    >
                      <ArrowUp />
                    </Button>
                  </div>
                </div>
                {project.shared && (
                  <div className="mt-2.5 flex items-center justify-end px-2 text-sm text-muted-foreground/75">
                    <span>Your chats here are private</span>
                  </div>
                )}
              </div>
            )}

            {/* Linked spaces section (Option A: Projects link to 0..N standalone Spaces with strict ACL) */}
            <section className="mt-9" aria-label="Linked spaces">
              <div className="mb-3 flex items-center justify-between gap-2">
                <h2 className="text-sm font-medium text-muted-foreground">Linked spaces</h2>
                {canEdit && !isArchived && (
                  <div className="flex items-center gap-3">
                    <DropdownMenu
                      open={linkMenuOpen}
                      onOpenChange={(open) => {
                        setLinkMenuOpen(open);
                        if (!open) setLinkMenuQuery("");
                      }}
                    >
                      <DropdownMenuTrigger asChild>
                        <button
                          type="button"
                          className="inline-flex items-center gap-1 text-sm text-muted-foreground transition-colors hover:text-foreground"
                        >
                          <Plus className="size-3" aria-hidden="true" />
                          <span>Link space</span>
                        </button>
                      </DropdownMenuTrigger>
                      <DropdownMenuContent align="end" className="w-72 p-1.5">
                        <div className="mb-1.5 flex items-center gap-1.5 rounded-md bg-foreground/[0.04] px-2 py-1">
                          <MagnifyingGlass className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                          <input
                            autoFocus
                            type="text"
                            value={linkMenuQuery}
                            onChange={(e) => setLinkMenuQuery(e.target.value)}
                            onKeyDown={(e) => e.stopPropagation()}
                            placeholder="Filter spaces…"
                            aria-label="Filter spaces to link"
                            className="guild-plain-input min-w-0 flex-1 bg-transparent text-sm text-foreground placeholder:text-muted-foreground/60"
                          />
                        </div>
                        <div data-scrollable className="max-h-56 overflow-y-auto">
                          {allSpaces === null ? (
                            <div className="px-2 py-3 text-center text-sm text-muted-foreground">Loading…</div>
                          ) : linkableSpaces.length === 0 ? (
                            <div className="px-2 py-3 text-center text-sm text-muted-foreground">
                              {linkMenuQuery.trim() ? "No matching spaces." : "All your spaces are already linked."}
                            </div>
                          ) : (
                            linkableSpaces.map((sp) => (
                              <DropdownMenuItem
                                key={sp.id}
                                onSelect={() => void handleLinkSpace(sp)}
                                className="flex items-center gap-2"
                              >
                                <Stack className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                                <FadeText className="min-w-0 flex-1 text-sm text-foreground" fadeWidth={12}>
                                  {sp.name}
                                </FadeText>
                                <span className="shrink-0 text-sm text-muted-foreground">
                                  {sp.document_count} {sp.document_count === 1 ? "doc" : "docs"}
                                </span>
                              </DropdownMenuItem>
                            ))
                          )}
                        </div>
                      </DropdownMenuContent>
                    </DropdownMenu>

                    <button
                      type="button"
                      onClick={() => setCreateSpaceOpen(true)}
                      className="inline-flex items-center gap-1 text-sm text-muted-foreground transition-colors hover:text-foreground"
                    >
                      <Plus className="size-3" aria-hidden="true" />
                      <span>New space</span>
                    </button>
                  </div>
                )}
              </div>

              {linkedSpaces === null ? (
                <div className="divide-y divide-foreground/[0.06] rounded-xl border border-foreground/[0.08] bg-card/35">
                  {Array.from({ length: Math.min(Math.max(project.linked_space_count ?? 1, 1), 4) }, (_, idx) => (
                    <div key={idx} className="flex items-center justify-between gap-3 px-3.5 py-2.5">
                      <Skeleton className="h-5 w-44 rounded" />
                      <Skeleton className="h-4 w-12 rounded" />
                    </div>
                  ))}
                </div>
              ) : linkedSpaces.length > 0 ? (
                <div className="divide-y divide-foreground/[0.06] rounded-xl border border-foreground/[0.08] bg-card/35">
                  {linkedSpaces.map((sp) => {
                    const hasAccessGap = Boolean(sp.missing_org_wide || (sp.missing_members_count ?? 0) > 0);
                    const gapLabel = sp.missing_org_wide
                      ? "Not shared with everyone in org"
                      : `${sp.missing_members_count} project ${sp.missing_members_count === 1 ? "member" : "members"} can't access`;
                    return (
                      <div key={sp.space_id} className="group flex flex-col gap-1.5 px-3.5 py-2.5">
                        <div className="flex min-w-0 items-center gap-2.5">
                          <button
                            type="button"
                            onClick={() => openLinkedSpace(sp.space_id)}
                            className="flex min-w-0 flex-1 items-center gap-2 text-left"
                          >
                            <Stack
                              className="size-4 shrink-0 text-muted-foreground transition-colors group-hover:text-foreground"
                              aria-hidden="true"
                            />
                            <FadeText
                              className="min-w-0 flex-1 text-sm font-medium text-foreground group-hover:underline"
                              fadeWidth={14}
                            >
                              {sp.name}
                            </FadeText>
                            <span className="shrink-0 text-sm text-muted-foreground">
                              {sp.document_count === 0
                                ? "Empty"
                                : `${sp.document_count} ${sp.document_count === 1 ? "doc" : "docs"}`}
                            </span>
                          </button>
                          {canEdit && !isArchived && (
                            <button
                              type="button"
                              onClick={() => void handleUnlinkSpace(sp)}
                              title={`Unlink ${sp.name}`}
                              aria-label={`Unlink ${sp.name}`}
                              className="inline-flex size-6 shrink-0 items-center justify-center rounded-md text-muted-foreground/70 opacity-100 transition-opacity hover:bg-foreground/[0.06] hover:text-foreground sm:opacity-0 sm:group-hover:opacity-100 focus:opacity-100 pointer-coarse:size-8 pointer-coarse:opacity-100"
                            >
                              <X className="size-3.5" aria-hidden="true" />
                            </button>
                          )}
                        </div>
                        {hasAccessGap && (
                          <div className="flex flex-wrap items-center justify-between gap-2 pl-6 text-sm">
                            <span className="text-amber-600/90 dark:text-amber-400/90">{gapLabel}</span>
                            {sp.can_share_space && (
                              <button
                                type="button"
                                disabled={sharingSpaceId === sp.space_id}
                                onClick={() => void handleShareSpaceWithProject(sp)}
                                className="font-medium text-foreground/85 underline decoration-foreground/30 underline-offset-2 transition-colors hover:text-foreground hover:decoration-foreground disabled:opacity-50"
                              >
                                {sharingSpaceId === sp.space_id ? "Sharing…" : "Share with project"}
                              </button>
                            )}
                          </div>
                        )}
                      </div>
                    );
                  })}
                </div>
              ) : (
                <div className="flex flex-col items-start justify-between gap-2 rounded-xl border border-foreground/[0.07] bg-card/25 px-4 py-3 text-sm text-muted-foreground sm:flex-row sm:items-center sm:gap-3">
                  <span>No spaces linked yet. Agents can still read any space you have access to.</span>
                  {canEdit && !isArchived && (
                    <button
                      type="button"
                      onClick={() => setLinkMenuOpen(true)}
                      className="shrink-0 text-sm font-medium text-foreground/85 transition-colors hover:text-foreground"
                    >
                      Link space
                    </button>
                  )}
                </div>
              )}
            </section>

            {/* Legacy Project Workspace documents (shown only when documents exist) */}
            {docCount > 0 && (
              <section className="mt-9" aria-label="Workspace documents">
                <div className="mb-3 flex items-center justify-between gap-2">
                  <h2 className="text-sm font-medium text-muted-foreground">Project files</h2>
                  <button
                    type="button"
                    onClick={() => onOpenWorkspace(project.id)}
                    className="inline-flex items-center gap-0.5 text-sm text-muted-foreground transition-colors hover:text-foreground"
                  >
                    <span>{`Open all ${docCount}`}</span>
                    <CaretRight className="size-3" aria-hidden="true" />
                  </button>
                </div>
                {recentDocs === null ? (
                  <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-3">
                    <Skeleton className="h-16 rounded-xl" />
                    <Skeleton className="h-16 rounded-xl" />
                    <Skeleton className="h-16 rounded-xl" />
                  </div>
                ) : (
                  <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-3">
                    {recentDocs.map((doc) => {
                      const author = doc.updated_by_name || doc.created_by_name || "";
                      const updatedLabel = relativeTime(doc.updated_at);
                      return (
                        <button
                          key={doc.id}
                          type="button"
                          onClick={() => onNavigateWorkspace({ docId: doc.id })}
                          className="group flex flex-col rounded-xl border border-foreground/[0.08] bg-card/55 px-3.5 py-3 text-left transition-colors hover:border-foreground/[0.15] hover:bg-card/85"
                        >
                          <div className="flex min-w-0 items-center gap-1.5">
                            <FileText
                              className="size-3.5 shrink-0 text-muted-foreground transition-colors group-hover:text-foreground"
                              aria-hidden="true"
                            />
                            <FadeText className="min-w-0 flex-1 text-sm font-medium text-foreground" fadeWidth={12}>
                              {doc.title || doc.filename}
                            </FadeText>
                          </div>
                          <FadeText className="mt-1 text-sm text-muted-foreground" fadeWidth={12}>
                            {`Updated ${updatedLabel}${author ? ` by ${author}` : ""}`}
                          </FadeText>
                        </button>
                      );
                    })}
                  </div>
                )}
              </section>
            )}

            {/* Your chats section */}
            <section className="mt-9" aria-label="Your chats">
              <div className="mb-2 flex items-center justify-between gap-2">
                <h2 className="text-sm font-medium text-muted-foreground">Your chats</h2>
                {projectChats.length > 0 && (
                  <button
                    type="button"
                    onClick={() => {
                      setFilterOpen((v) => !v);
                      if (filterOpen) setChatQuery("");
                    }}
                    aria-label="Filter chats"
                    title="Filter chats"
                    className="inline-flex size-6 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-foreground/[0.06] hover:text-foreground"
                  >
                    <MagnifyingGlass className="size-3.5" aria-hidden="true" />
                  </button>
                )}
              </div>

              {filterOpen && projectChats.length > 0 && (
                <div className="mb-3 flex items-center gap-2 border-b border-foreground/[0.08] pb-1.5">
                  <MagnifyingGlass className="size-3.5 shrink-0 text-muted-foreground/70" aria-hidden="true" />
                  <input
                    autoFocus
                    type="text"
                    value={chatQuery}
                    onChange={(e) => setChatQuery(e.target.value)}
                    placeholder="Filter chats…"
                    aria-label="Filter project chats"
                    className="guild-plain-input min-w-0 flex-1 bg-transparent text-sm text-foreground placeholder:text-muted-foreground/60"
                  />
                  {chatQuery && (
                    <button
                      type="button"
                      onClick={() => setChatQuery("")}
                      aria-label="Clear filter"
                      className="inline-flex size-6 items-center justify-center rounded text-muted-foreground hover:bg-accent hover:text-foreground"
                    >
                      <X className="size-3.5" />
                    </button>
                  )}
                </div>
              )}

              {chats === null ? (
                <SkeletonRows rows={4} className="[&>div]:h-10 [&>div]:px-2" />
              ) : filteredChats.length > 0 ? (
                <div className="divide-y divide-foreground/[0.06]">
                  {filteredChats.map((chat) => {
                    const sharedInbox = chat.shared_agent_inbox === true;
                    return (
                      <div key={chat.id} className="py-0.5">
                        <ProjectChatRow
                          title={chat.title ?? ""}
                          routine={chat.routine?.name}
                          scheduledTask={chat.type === "routine"}
                          lastActivity={chat.last_activity_at ?? chat.created_at}
                          active={chat.id === chatId}
                          status={{
                            generating: !!chat.generating,
                            working: !!chat.working,
                            unread: !!chat.unread && !chat.archived,
                            blocked: !!chat.blocked,
                          }}
                          pinned={!!chat.pinned_at}
                          onPin={
                            !isArchived && !chat.archived && !sharedInbox
                              ? () => pinChat(chat.id, !chat.pinned_at)
                              : undefined
                          }
                          onClick={() => onOpenChat(chat.id)}
                          onRename={
                            !chat.archived && !sharedInbox ? (title) => void renameChat(chat.id, title) : undefined
                          }
                          archiveLabel={chat.archived ? "Unarchive" : undefined}
                          onArchive={
                            sharedInbox
                              ? undefined
                              : chat.archived
                                ? () => void unarchiveChat(chat.id)
                                : () => void archiveChat(chat.id)
                          }
                          onDelete={
                            !sharedInbox ? () => setDeleteTarget({ id: chat.id, title: chat.title ?? "" }) : undefined
                          }
                        />
                      </div>
                    );
                  })}
                  {!isArchived && projectPagination?.hasMore && (
                    <div className="pt-2">
                      <button
                        type="button"
                        disabled={projectPagination.loading}
                        onClick={() => void loadMoreProjectChats(projectId)}
                        className="rounded-md px-2 py-1.5 text-sm text-muted-foreground transition-colors hover:bg-accent hover:text-foreground disabled:opacity-50"
                      >
                        {projectPagination.loading ? "Loading…" : "Show more"}
                      </button>
                    </div>
                  )}
                </div>
              ) : projectChats.length > 0 ? (
                <p className="py-10 text-center text-sm text-muted-foreground">No chats matching “{chatQuery}”.</p>
              ) : (
                <p className="py-6 text-sm text-muted-foreground">
                  {isArchived
                    ? "No chats in this archived project."
                    : "No chats in this project yet — start one above."}
                </p>
              )}
            </section>
          </div>
        </div>
      ) : provisionError ? (
        <div className="flex min-h-0 flex-1 flex-col items-center justify-center gap-3 p-6 text-center">
          <p className="text-sm text-destructive">{provisionError}</p>
          <Button variant="outline" size="sm" onClick={() => setRetryToken((t) => t + 1)}>
            Retry
          </Button>
        </div>
      ) : !effectiveSpaceId ? (
        <SpaceWorkspaceSkeleton surface="project" hasOpenDoc={Boolean(workspace?.docId)} />
      ) : (
        <SpaceWorkspace
          spaceId={effectiveSpaceId}
          surface="project"
          projectTitle={project.name}
          headerActions={workspaceHeaderActions}
          onBack={() => onOpenChats(project.id)}
          folderId={workspace?.folderId ?? null}
          docId={workspace?.docId ?? null}
          versionId={workspace?.versionId ?? null}
          mode={workspace?.mode ?? "view"}
          chunk={workspace?.chunk ?? null}
          page={workspace?.page ?? null}
          panel={workspace?.panel ?? null}
          showDeleted={Boolean(workspace?.showDeleted)}
          onNavigate={handleWorkspaceNavigate}
        />
      )}

      {/* Share project dialog */}
      <Dialog open={shareOpen} onOpenChange={setShareOpen}>
        <DialogContent className="max-w-md">
          <DialogHeader>
            <DialogTitle>Share {project.name}</DialogTitle>
            <DialogDescription>
              Collaborators share this project’s workspace documents and instructions. Each member’s chats stay private.
            </DialogDescription>
          </DialogHeader>
          <AccessPanel kind="project" id={project.id} disabled={!canManage} />
        </DialogContent>
      </Dialog>

      {/* Instructions dialog */}
      <Dialog open={instructionsOpen} onOpenChange={setInstructionsOpen}>
        <DialogContent className="max-w-lg">
          <DialogHeader>
            <DialogTitle>Project instructions</DialogTitle>
            <DialogDescription>
              Automatically included in every conversation started in {project.name}.
            </DialogDescription>
          </DialogHeader>
          {canEdit && !isArchived ? (
            <>
              <Textarea
                autoFocus
                value={instructionsDraft}
                onChange={(e) => setInstructionsDraft(e.target.value)}
                placeholder="Describe goals, conventions, tone, or standing rules for agents working in this project…"
                className="min-h-52 resize-y text-sm leading-relaxed"
              />
              <div className="flex justify-end gap-2">
                <Button variant="ghost" size="sm" onClick={() => setInstructionsOpen(false)} disabled={savingMeta}>
                  Cancel
                </Button>
                <Button size="sm" onClick={() => void saveInstructions()} disabled={savingMeta}>
                  {savingMeta ? "Saving…" : "Save instructions"}
                </Button>
              </div>
            </>
          ) : (
            <div className="max-h-72 overflow-y-auto whitespace-pre-wrap rounded-lg border border-border/70 bg-muted/20 p-3 text-sm leading-relaxed text-foreground/90">
              {project.instructions || "No instructions have been added to this project yet."}
            </div>
          )}
        </DialogContent>
      </Dialog>

      {/* Edit project details dialog */}
      <Dialog open={detailsOpen} onOpenChange={setDetailsOpen}>
        <DialogContent className="max-w-[calc(100vw-2rem)] sm:max-w-md">
          <DialogHeader>
            <DialogTitle>Edit project details</DialogTitle>
          </DialogHeader>
          <div className="space-y-3">
            <div className="space-y-1.5">
              <label htmlFor="project-edit-name" className="text-sm font-medium text-muted-foreground">
                Name
              </label>
              <Input
                id="project-edit-name"
                autoFocus
                value={nameDraft}
                onChange={(e) => setNameDraft(e.target.value)}
                placeholder="Project name"
                className="h-9 text-sm"
              />
            </div>
            <div className="space-y-1.5">
              <label htmlFor="project-edit-desc" className="text-sm font-medium text-muted-foreground">
                Description
              </label>
              <Input
                id="project-edit-desc"
                value={descDraft}
                onChange={(e) => setDescDraft(e.target.value)}
                placeholder="Short summary of this project"
                className="h-9 text-sm"
              />
            </div>
          </div>
          <div className="flex justify-end gap-2">
            <Button variant="ghost" size="sm" onClick={() => setDetailsOpen(false)} disabled={savingMeta}>
              Cancel
            </Button>
            <Button size="sm" onClick={() => void saveDetails()} disabled={!nameDraft.trim() || savingMeta}>
              {savingMeta ? "Saving…" : "Save"}
            </Button>
          </div>
        </DialogContent>
      </Dialog>

      {/* Create & link standalone Space dialog */}
      <Dialog open={createSpaceOpen} onOpenChange={setCreateSpaceOpen}>
        <DialogContent className="max-w-[calc(100vw-2rem)] sm:max-w-md">
          <DialogHeader>
            <DialogTitle>New space</DialogTitle>
            <DialogDescription>
              Create a standalone Space and link it to “{project.name}”. It starts private to you until you share it.
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-3">
            <div className="space-y-1.5">
              <label htmlFor="project-new-space-name" className="text-sm font-medium text-muted-foreground">
                Name
              </label>
              <Input
                id="project-new-space-name"
                autoFocus
                value={newSpaceName}
                onChange={(e) => setNewSpaceName(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter" && newSpaceName.trim()) {
                    e.preventDefault();
                    void handleCreateAndLinkSpace();
                  }
                }}
                placeholder="e.g. Patent filings"
                className="h-9 text-sm"
              />
            </div>
            <div className="space-y-1.5">
              <label htmlFor="project-new-space-desc" className="text-sm font-medium text-muted-foreground">
                Description
              </label>
              <Input
                id="project-new-space-desc"
                value={newSpaceDesc}
                onChange={(e) => setNewSpaceDesc(e.target.value)}
                placeholder="Optional short description"
                className="h-9 text-sm"
              />
            </div>
          </div>
          <div className="flex justify-end gap-2">
            <Button
              variant="ghost"
              size="sm"
              onClick={() => setCreateSpaceOpen(false)}
              disabled={creatingSpace}
            >
              Cancel
            </Button>
            <Button
              size="sm"
              onClick={() => void handleCreateAndLinkSpace()}
              disabled={!newSpaceName.trim() || creatingSpace}
            >
              {creatingSpace ? "Creating…" : "Create & link"}
            </Button>
          </div>
        </DialogContent>
      </Dialog>

      {/* Delete thread confirmation */}
      <AlertDialog open={deleteTarget !== null} onOpenChange={(open) => !open && setDeleteTarget(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete “{deleteTarget?.title || "New thread"}”?</AlertDialogTitle>
            <AlertDialogDescription>
              This removes the thread from your lists and stops any active run. This cannot be undone.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction
              className="bg-destructive text-white hover:bg-destructive/90"
              onClick={() => {
                if (!deleteTarget) return;
                const id = deleteTarget.id;
                setDeleteTarget(null);
                void deleteChat(id).then(() => {
                  if (id === chatId) onOpenChatDeleted?.();
                });
              }}
            >
              Delete
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      {/* Delete project confirmation */}
      <AlertDialog open={deleteProjectOpen} onOpenChange={setDeleteProjectOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete “{project.name}”?</AlertDialogTitle>
            <AlertDialogDescription>
              This permanently deletes the project and its workspace documents. Existing chats remain in your history.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction
              className="bg-destructive text-white hover:bg-destructive/90"
              onClick={() => void handleDeleteProject()}
            >
              Delete project
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
