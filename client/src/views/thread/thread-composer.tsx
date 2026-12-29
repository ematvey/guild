// The composer that floats over the transcript: a read-only notice, a
// loading placeholder, or the editable card — queued chips, retryable sends,
// attachments, the mention picker, the prompt, and the action row (attach,
// project chip, approval mode, context ring, send / stop).
import { useMemo, useRef, useState } from "react";
import {
  Add01Icon,
  ArrowDown01Icon,
  ArrowLeft01Icon,
  ArrowRight01Icon,
  ArrowUp02Icon,
  Attachment01Icon,
  CornerDownRightIcon,
  Delete02Icon,
  Folder01Icon,
  Layers01Icon,
  Navigation03Icon,
  Search01Icon,
  SquareIcon,
  Tick02Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { toast } from "sonner";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { Input } from "@guild/ui/components/input";
import { stripMarkdown } from "@guild/ui/lib/strip-markdown";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import { Textarea } from "@guild/ui/components/textarea";
import { Skeleton } from "@guild/ui/components/skeleton";
import { Spinner } from "@guild/ui/components/spinner";
import { ContextRing } from "../../components/context-ring";
import { addMachineRoot } from "../../lib/api/machines";
import { useMachines } from "../../lib/machines-store";
import {
  recordWorkingFolderUse,
  setActiveWorkingFolder,
  shortFolderName,
  useWorkingFolders,
} from "../../lib/working-folders";
import type { PickedProject } from "../projects/projects";
import type { ChatApprovalMode } from "../../lib/api/approvals";
import { steerThread } from "../../lib/api/runtime";
import type { OutgoingCommand } from "../../lib/outgoing-command";
import type { RenderBlock } from "../../lib/thread-reducer";
import type { Agent } from "../agents/agents-api";
import { AttachmentImageThumb, AttachmentFileChip } from "./attachments";
import { APPROVAL_MODES } from "./approval";
import { sendButtonState, type ThreadFacts } from "./status";
import { CHAT_COLUMN_CLASS } from "./blocks";
import { QuestionCard } from "./question-card";
import { isImeEnter } from "./route";
import type { ComposerHandle } from "./hooks/use-composer";

const COMPOSER_SURFACE = `${CHAT_COLUMN_CLASS} pointer-events-auto rounded-3xl bg-[var(--chat-composer-background,var(--secondary))]`;

/** Why the composer is read-only for this thread. */
function readOnlyNotice(facts: ThreadFacts, foreign: boolean, deletingAgent: Agent | null): string {
  if (facts.type === "user" && foreign) {
    return "Read-only. This thread belongs to another member; only its owner can send messages or change it.";
  }
  if (facts.deleted) return "Deleted. This thread is out of your lists and its runs have stopped.";
  if (facts.type === "user" && deletingAgent !== null) {
    return `Read-only. ${deletingAgent.name} is being deleted; restoring the agent makes this thread writable again.`;
  }
  if (facts.type === "routine") return "Scheduled task run. Read-only — the agent wrote this transcript on a schedule.";
  if (facts.type === "subagent") return "Subagent thread. Read-only — the parent agent drives this conversation.";
  return "Archived. Unarchive this thread to send a message.";
}

/** Lightweight non-binding Working Folder picker: lets the user grant agent
 *  access to a folder on any connected machine (recently used folders, approved
 *  roots, or pick/allow a new folder path). Defaults to the local desktop
 *  machine when running in the desktop shell. */
function WorkingFolderPicker({ disabled }: { disabled?: boolean }) {
  const machines = useMachines() ?? [];
  const { recents, active } = useWorkingFolders();
  const [open, setOpen] = useState(false);
  const [adding, setAdding] = useState(false);
  const [targetMachineId, setTargetMachineId] = useState("");
  const [folderInput, setFolderInput] = useState("");
  const [savingRoot, setSavingRoot] = useState(false);

  const onlineMachines = useMemo(() => machines.filter((m) => m.connected), [machines]);
  const defaultMachine = onlineMachines[0] ?? machines[0] ?? null;

  const pickFolder = (machineId: string, machineName: string, folder: string) => {
    recordWorkingFolderUse({ machineId, machineName, folder });
    setOpen(false);
    setAdding(false);
  };

  const handleAllowFolder = async (e: React.FormEvent) => {
    e.preventDefault();
    const mid = targetMachineId || defaultMachine?.machine_id || "";
    const machine = machines.find((m) => m.machine_id === mid) ?? defaultMachine;
    const folder = folderInput.trim();
    if (!machine || !folder || savingRoot) return;
    setSavingRoot(true);
    try {
      const alreadyApproved = (machine.roots ?? []).some((r) => r.folder === folder);
      if (!alreadyApproved) {
        await addMachineRoot(machine.machine_id, folder);
      }
      pickFolder(machine.machine_id, machine.name, folder);
      setFolderInput("");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not allow folder.");
    } finally {
      setSavingRoot(false);
    }
  };

  const buttonLabel = active
    ? `${active.machineName} · ${shortFolderName(active.folder)}`
    : "Folder";

  return (
    <DropdownMenu
      open={open}
      onOpenChange={(next) => {
        setOpen(next);
        if (!next) setAdding(false);
        else if (!targetMachineId && defaultMachine) setTargetMachineId(defaultMachine.machine_id);
      }}
    >
      <DropdownMenuTrigger asChild>
        <Button
          type="button"
          size="sm"
          variant="ghost"
          disabled={disabled}
          className={`h-8 min-w-0 max-w-52 shrink-0 gap-1.5 rounded-full px-2.5 text-sm font-normal hover:bg-foreground/10 pointer-coarse:h-10 ${
            active ? "text-foreground/90 hover:text-foreground" : "text-muted-foreground hover:text-foreground"
          }`}
          title={active ? `Working folder: ${active.folder} on ${active.machineName}` : "Allow working folder"}
        >
          <Icon icon={Folder01Icon} className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
          <FadeText className="min-w-0 max-w-36" fadeWidth={12}>
            {buttonLabel}
          </FadeText>
          <Icon icon={ArrowDown01Icon} className="size-3 shrink-0 text-muted-foreground/80" aria-hidden="true" />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="start" className="w-72">
        <DropdownMenuLabel className="text-2xs font-medium text-muted-foreground">
          Working folder (non-binding)
        </DropdownMenuLabel>
        {active && (
          <DropdownMenuItem
            onSelect={() => {
              setActiveWorkingFolder(null);
              setOpen(false);
            }}
          >
            <span className="flex-1 text-xs text-muted-foreground">No folder access</span>
          </DropdownMenuItem>
        )}

        {recents.length > 0 && (
          <>
            <DropdownMenuSeparator />
            <DropdownMenuLabel className="text-2xs font-normal text-muted-foreground">Recently used</DropdownMenuLabel>
            {recents.slice(0, 5).map((r) => {
              const selected = active?.machineId === r.machineId && active?.folder === r.folder;
              return (
                <DropdownMenuItem
                  key={`${r.machineId}:${r.folder}`}
                  onSelect={() => pickFolder(r.machineId, r.machineName, r.folder)}
                >
                  <Icon icon={Folder01Icon} className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                  <div className="min-w-0 flex-1">
                    <FadeText className="text-xs font-medium text-foreground">{shortFolderName(r.folder)}</FadeText>
                    <FadeText className="font-mono text-2xs text-muted-foreground">
                      {r.machineName} · {r.folder}
                    </FadeText>
                  </div>
                  {selected && <Icon icon={Tick02Icon} className="size-3.5 shrink-0" aria-hidden="true" />}
                </DropdownMenuItem>
              );
            })}
          </>
        )}

        {machines.some((m) => (m.roots?.length ?? 0) > 0) && (
          <>
            <DropdownMenuSeparator />
            <DropdownMenuLabel className="text-2xs font-normal text-muted-foreground">Machine folders</DropdownMenuLabel>
            <div data-scrollable className="max-h-44 overflow-y-auto">
              {machines.flatMap((m) =>
                (m.roots ?? []).map((root) => {
                  const selected = active?.machineId === m.machine_id && active?.folder === root.folder;
                  return (
                    <DropdownMenuItem
                      key={`${m.machine_id}:${root.id}`}
                      onSelect={() => pickFolder(m.machine_id, m.name, root.folder)}
                    >
                      <span
                        className={`size-1.5 shrink-0 rounded-full ${
                          m.connected ? "bg-emerald-500" : "bg-muted-foreground/40"
                        }`}
                      />
                      <div className="min-w-0 flex-1">
                        <FadeText className="text-xs text-foreground">{shortFolderName(root.folder)}</FadeText>
                        <FadeText className="font-mono text-2xs text-muted-foreground">
                          {m.name} · {root.folder}
                        </FadeText>
                      </div>
                      {selected && <Icon icon={Tick02Icon} className="size-3.5 shrink-0" aria-hidden="true" />}
                    </DropdownMenuItem>
                  );
                }),
              )}
            </div>
          </>
        )}

        {machines.length > 0 && (
          <>
            <DropdownMenuSeparator />
            {adding ? (
              <form onSubmit={(e) => void handleAllowFolder(e)} className="space-y-2 p-2">
                {machines.length > 1 && (
                  <select
                    value={targetMachineId || defaultMachine?.machine_id || ""}
                    onChange={(e) => setTargetMachineId(e.target.value)}
                    onKeyDown={(e) => e.stopPropagation()}
                    className="w-full rounded-md border border-border/60 bg-background px-2 py-1 text-xs text-foreground outline-none"
                  >
                    {machines.map((m) => (
                      <option key={m.machine_id} value={m.machine_id}>
                        {m.name} {m.connected ? "(online)" : "(offline)"}
                      </option>
                    ))}
                  </select>
                )}
                <div className="flex items-center gap-1.5">
                  <input
                    type="text"
                    autoFocus
                    value={folderInput}
                    onChange={(e) => setFolderInput(e.target.value)}
                    onKeyDown={(e) => e.stopPropagation()}
                    placeholder="/path/to/folder"
                    className="min-w-0 flex-1 rounded-md border border-border/60 bg-background px-2 py-1 font-mono text-xs text-foreground placeholder:text-muted-foreground/60 outline-none"
                  />
                  <Button
                    type="submit"
                    size="sm"
                    disabled={!folderInput.trim() || savingRoot}
                    className="h-7 px-2 text-xs"
                  >
                    {savingRoot ? "…" : "Use"}
                  </Button>
                </div>
              </form>
            ) : (
              <DropdownMenuItem
                onSelect={(e) => {
                  e.preventDefault();
                  setAdding(true);
                }}
              >
                <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                <span className="text-xs">Allow another folder…</span>
              </DropdownMenuItem>
            )}
          </>
        )}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

function approvalShortLabel(mode: ChatApprovalMode | "default", accountDefault: string): string {
  if (mode === "ask") return "Ask";
  if (mode === "approve_for_me") return "Auto";
  if (mode === "full_access") return "Full";
  if (accountDefault === "Ask for approval") return "Ask";
  if (accountDefault === "Full access") return "Full";
  if (accountDefault === "Deny all") return "Deny";
  return "Auto";
}

function ApprovalModeMenu({
  approvalMode,
  accountDefault,
  pickApprovalMode,
}: {
  approvalMode: ChatApprovalMode | "default";
  accountDefault: string;
  pickApprovalMode: (mode: keyof typeof APPROVAL_MODES) => void;
}) {
  const fullLabel = approvalMode === "default" ? accountDefault : APPROVAL_MODES[approvalMode].label;
  const compactLabel = approvalShortLabel(approvalMode, accountDefault);
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button
          size="sm"
          variant="ghost"
          className={`h-8 shrink-0 rounded-full px-2.5 text-sm font-normal hover:bg-foreground/10 pointer-coarse:h-10 ${
            approvalMode === "full_access"
              ? "text-amber-500 hover:text-amber-400"
              : "text-muted-foreground hover:text-foreground"
          }`}
          title="How tool actions are approved in this chat"
        >
          <span className="sm:hidden">{compactLabel}</span>
          <span className="hidden sm:inline">{fullLabel}</span>
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="start" className="w-72">
        <DropdownMenuLabel>Tool approvals</DropdownMenuLabel>
        {(Object.keys(APPROVAL_MODES) as (keyof typeof APPROVAL_MODES)[]).map((m) => {
          const entry = APPROVAL_MODES[m];
          const selected = approvalMode === m;
          return (
            <DropdownMenuItem
              key={m}
              onClick={() => pickApprovalMode(m)}
              className={selected ? "bg-foreground/[0.06]" : undefined}
            >
              <div className="flex w-full items-start gap-2.5">
                <div className="min-w-0 flex-1">
                  <div className={`text-sm font-medium ${m === "full_access" ? "text-amber-500" : "text-foreground"}`}>
                    {entry.label}
                  </div>
                  <div className="mt-0.5 text-sm text-muted-foreground">{entry.hint}</div>
                </div>
                {selected && <Icon icon={Tick02Icon} className="mt-0.5 size-3.5 shrink-0 text-foreground" />}
              </div>
            </DropdownMenuItem>
          );
        })}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

export interface ComposerSend {
  stoppingAndSendingMessage: string | null;
  stopAndSendChip: (block: RenderBlock) => Promise<void>;
  withdrawChip: (block: RenderBlock) => Promise<void>;
  deliverOutgoing: (command: OutgoingCommand) => Promise<unknown>;
  dismissOutgoing: (command: OutgoingCommand) => void;
  send: (mode: "normal" | "queue" | "stop_and_send") => Promise<unknown>;
  requestStop: () => Promise<string | undefined>;
}

export function ThreadComposer({
  assistantInbox,
  composer,
  sending,
  approval,
  viewChatId,
  blocks,
  busy,
  navigating,
  holdingFirstSend,
  openGenerating,
  stopping,
  access,
  currentProject: _currentProject,
  availableProjects: _availableProjects,
  onPickProject: _onPickProject,
  centered = false,
  centeredHeading = "What should we work on?",
  setComposerEl,
}: {
  assistantInbox: boolean;
  composer: ComposerHandle;
  sending: ComposerSend;
  approval: {
    approvalMode: ChatApprovalMode | "default";
    accountDefault: string;
    pickApprovalMode: (mode: keyof typeof APPROVAL_MODES) => void;
  };
  viewChatId: string | null;
  blocks: RenderBlock[];
  busy: boolean;
  navigating: boolean;
  /** A first send is in flight from the scratch surface: the composer
   *  stays frozen with its text until the route moves. */
  holdingFirstSend: boolean;
  openGenerating: boolean;
  stopping: Record<string, true>;
  access: {
    readOnly: boolean;
    unknown: boolean;
    facts: ThreadFacts;
    foreign: boolean;
    deletingAgent: Agent | null;
    onUnarchive: () => void;
  };
  currentProject: PickedProject | null;
  /** Active projects selectable on a new unsent thread. */
  availableProjects?: PickedProject[];
  onPickProject?: (project: PickedProject | null) => void;
  machineLabel?: string | null;
  machineOnline?: boolean;
  /** Vertically center the compact composer on an empty new thread. */
  centered?: boolean;
  centeredHeading?: string;
  onlineMachines?: { name: string }[];
  setComposerEl: (el: HTMLDivElement | null) => void;
}) {
  const {
    fileStore,
    prompt,
    setPrompt,
    promptRef,
    outgoingRef,
    setCaret,
    setMentionDismissed,
    mentionIndex,
    setMentionIndex,
    mentionMatches,
    acceptMention,
    mentionableSpaces,
    inlineSpaceMatches,
    spaceRefs,
    toggleSpaceMentionInline,
    spaceMentionMatches,
    spaceMentionIndex,
    setSpaceMentionIndex,
    setSpaceMentionDismissed,
    acceptSpaceMention,
    ta,
    autoGrow,
    pending,
    setPending,
    fileInput,
    addFiles,
  } = composer;
  const backdropRef = useRef<HTMLDivElement>(null);
  const [addMenuOpen, setAddMenuOpen] = useState(false);
  const [addMenuView, setAddMenuView] = useState<"root" | "spaces">("root");
  const [spacePickerQuery, setSpacePickerQuery] = useState("");
  const filteredPickerSpaces = useMemo(() => {
    const q = spacePickerQuery.trim().toLowerCase();
    if (!q) return mentionableSpaces;
    return mentionableSpaces.filter(
      (item) => item.name.toLowerCase().includes(q) || item.description?.toLowerCase().includes(q),
    );
  }, [mentionableSpaces, spacePickerQuery]);
  const selectedSpaceIds = useMemo(() => new Set(spaceRefs.map((r) => r.id)), [spaceRefs]);
  const highlightedSegments = useMemo(() => {
    if (inlineSpaceMatches.length === 0) return null;
    const parts: Array<{ key: string; text: string; highlighted: boolean }> = [];
    let cursor = 0;
    for (const m of inlineSpaceMatches) {
      if (m.start > cursor) {
        parts.push({ key: `t:${cursor}`, text: prompt.slice(cursor, m.start), highlighted: false });
      }
      parts.push({ key: `m:${m.start}`, text: prompt.slice(m.start, m.end), highlighted: true });
      cursor = m.end;
    }
    if (cursor < prompt.length) {
      parts.push({ key: `t:${cursor}`, text: prompt.slice(cursor), highlighted: false });
    }
    return parts;
  }, [prompt, inlineSpaceMatches]);
  const {
    stoppingAndSendingMessage,
    stopAndSendChip,
    withdrawChip,
    deliverOutgoing,
    dismissOutgoing,
    send,
    requestStop,
  } = sending;
  const { facts, foreign } = access;
  const [steering, setSteering] = useState(false);
  const removePending = (id: string) =>
    setPending((p) =>
      p.filter((x) => {
        if (x.id !== id) return true;
        if (x.previewUrl) URL.revokeObjectURL(x.previewUrl);
        return false;
      }),
    );
  const queuedChips = blocks.filter((b) => b.kind === "user" && b.queued && !b.pending);

  // While a turn generates the composer stays usable: with content the send
  // queues (Ctrl/Cmd+Enter stops the active turn and sends); empty, the button turns into Stop. A
  // clicked stop shows its own state (pulsing square, "Stopping…") until
  // the server's generating=false lands — the stop is cooperative
  // server-side, so this is the only immediate feedback the click can
  // honestly get. A first-send submit in flight (create/prepare/send round
  // trip, the chat not on the server yet) shows the pending spinner
  // instead: there is no turn to stop and nothing to send again.
  let pendingQuestion: RenderBlock["question"];
  if (busy && !navigating) {
    for (let index = blocks.length - 1; index >= 0; index--) {
      const block = blocks[index]!;
      if (block.kind === "user" && !block.queued) break;
      if (block.question && !block.question.answers) {
        pendingQuestion = block.question;
        break;
      }
    }
  }
  const submitting = holdingFirstSend;
  const generating = openGenerating || (busy && !submitting);
  const isStopping = !!viewChatId && !!stopping[viewChatId];
  const hasContent = !!prompt.trim() || pending.length > 0;
  const mode = sendButtonState({
    hasContent,
    generating,
    stopping: isStopping,
    submitting,
  });

  const canSteer =
    generating &&
    !navigating &&
    !assistantInbox &&
    !access.readOnly &&
    Boolean(viewChatId) &&
    prompt.trim().length > 0 &&
    pending.length === 0;
  const handleSteer = async () => {
    const text = prompt.trim();
    if (!viewChatId || !text || steering) return;
    setSteering(true);
    try {
      await steerThread(viewChatId, text);
      promptRef.current = "";
      setPrompt("");
      fileStore.touchDraft(viewChatId);
      autoGrow();
      toast.success("Steer sent to active turn");
    } catch (cause) {
      toast.error("Could not steer active turn", {
        description: cause instanceof Error ? cause.message : String(cause),
      });
    } finally {
      setSteering(false);
    }
  };

  const showCentered = centered && !access.readOnly && !access.unknown && !pendingQuestion;

  return (
    // The composer floats over the chat content; the scroll pane runs
    // full-height behind it and offsets it by its measured height. On a fresh
    // empty thread, the same mounted composer sits vertically centered and
    // moves smoothly to the bottom on first send without unmounting the input.
    <div
      ref={showCentered ? undefined : setComposerEl}
      data-composer
      data-composer-centered={showCentered ? "true" : undefined}
      className={
        showCentered
          ? "pointer-events-none absolute inset-0 z-10 flex flex-col justify-center px-3 pb-[12vh] sm:px-4 md:pl-10 md:pr-4 lg:px-10"
          : "pointer-events-none absolute inset-x-0 bottom-0 z-10 bg-gradient-to-t from-background via-background/70 to-transparent px-3 pb-[max(1rem,calc(env(safe-area-inset-bottom)-0.25rem))] pt-3 sm:px-4 md:pl-10 md:pr-4 lg:px-10"
      }
    >
      {showCentered && (
        <h1 className="mb-5 text-center text-2xl font-medium tracking-tight text-foreground/95">{centeredHeading}</h1>
      )}
      {access.readOnly ? (
        <div className={`${COMPOSER_SURFACE} flex items-center gap-3 px-5 py-4 text-sm text-muted-foreground`}>
          <span className="min-w-0 flex-1">{readOnlyNotice(facts, foreign, access.deletingAgent)}</span>
          {facts.type === "user" && facts.archived && !facts.deleted && !foreign && (
            <Button variant="secondary" size="sm" onClick={access.onUnarchive}>
              Unarchive
            </Button>
          )}
        </div>
      ) : !access.unknown && pendingQuestion && viewChatId ? (
        <div className={`${COMPOSER_SURFACE} shadow-lg shadow-black/10 ring-1 ring-primary/20`}>
          <QuestionCard
            key={pendingQuestion.request_id}
            question={pendingQuestion}
            chatId={viewChatId}
            stopping={!!stopping[viewChatId]}
            onDismiss={requestStop}
          />
        </div>
      ) : access.unknown ? (
        <div aria-label="Loading thread composer" className={`${COMPOSER_SURFACE} p-2`}>
          <div className="min-h-9 px-3 pb-1 pt-2">
            <Skeleton className="h-5 w-2/5" />
          </div>
          <div className="flex items-center justify-between px-1 pb-0.5 pt-0.5">
            <Skeleton className="h-8 w-24 rounded-full" />
            <Skeleton className="size-8 rounded-full" />
          </div>
        </div>
      ) : (
        <div className={`${COMPOSER_SURFACE} p-2 text-sm`}>
          <input
            ref={fileInput}
            type="file"
            multiple
            className="hidden"
            onChange={(e) => {
              addFiles(Array.from(e.target.files ?? []));
              e.target.value = "";
            }}
          />
          {queuedChips.length > 0 && (
            <div className="space-y-1.5 px-1 pb-2">
              {queuedChips.map((b) => {
                const chipPreview = stripMarkdown(b.text);
                return (
                  <div key={b.key} className="flex items-center gap-2 rounded-xl bg-background/40 px-3 py-2 text-sm">
                    <Icon icon={CornerDownRightIcon} className="size-3.5 shrink-0 text-muted-foreground" />
                    <FadeText className="min-w-0 flex-1 " title={chipPreview}>
                      {chipPreview}
                    </FadeText>
                    {b.attachments && b.attachments.length > 0 && (
                      <span className="shrink-0 text-sm text-muted-foreground">+{b.attachments.length}</span>
                    )}
                    <span className="shrink-0 text-sm text-muted-foreground">
                      {b.queuedKind === "child_result"
                        ? "Subagent result"
                        : b.queuedKind === "turn"
                          ? "Queued turn"
                          : b.queuedMode === "stop_and_send"
                            ? "Stop and send"
                            : "Queued"}
                    </span>
                    {b.queuedMode !== "stop_and_send" && b.eventId && (
                      <button
                        type="button"
                        disabled={stoppingAndSendingMessage === b.eventId}
                        className="shrink-0 rounded px-2 py-1 text-sm text-muted-foreground hover:bg-muted hover:text-foreground disabled:opacity-50"
                        onClick={() => void stopAndSendChip(b)}
                        title="Stop the active turn and send this message next"
                      >
                        {stoppingAndSendingMessage === b.eventId ? "Stopping…" : "Stop and send"}
                      </button>
                    )}
                    {b.eventId && (
                      <button
                        type="button"
                        aria-label="Remove queued message"
                        className="shrink-0 rounded p-1 text-muted-foreground hover:bg-muted hover:text-foreground"
                        onClick={() => void withdrawChip(b)}
                      >
                        <Icon icon={Delete02Icon} className="size-3.5" />
                      </button>
                    )}
                  </div>
                );
              })}
            </div>
          )}
          {[...outgoingRef.current.values()]
            .filter((c) => c.error && (c.chatId ?? c.originChatId) === viewChatId)
            .map((command) => {
              const commandPreview = stripMarkdown(command.text);
              return (
                <div key={command.id} className="px-2 pb-2 text-sm text-muted-foreground">
                  <div className="flex items-center gap-2">
                    <FadeText className="min-w-0 flex-1 " title={commandPreview}>
                      Send needs retry: {commandPreview || "attachments"}
                    </FadeText>
                    <Button
                      variant="outline"
                      size="sm"
                      disabled={command.running}
                      onClick={() => void deliverOutgoing(command)}
                    >
                      Retry send
                    </Button>
                    <button
                      type="button"
                      aria-label="Delete failed send"
                      title="Delete failed send"
                      disabled={command.running}
                      className="shrink-0 rounded p-1 text-muted-foreground hover:bg-muted hover:text-foreground disabled:opacity-50"
                      onClick={() => dismissOutgoing(command)}
                    >
                      <Icon icon={Delete02Icon} className="size-3.5" />
                    </button>
                  </div>
                  {command.error && (
                    <FadeText as="div" className="text-sm text-muted-foreground/80" title={command.error}>
                      {command.error}
                    </FadeText>
                  )}
                </div>
              );
            })}
          {pending.length > 0 && (
            <div className="flex flex-wrap items-center gap-2 px-1 pb-2">
              {pending
                .filter((a) => a.modality === "image")
                .map((a) => (
                  <AttachmentImageThumb key={a.id} att={a} onRemove={() => removePending(a.id)} />
                ))}
              {pending
                .filter((a) => a.modality !== "image")
                .map((a) => (
                  <AttachmentFileChip key={a.id} att={a} onRemove={() => removePending(a.id)} />
                ))}
            </div>
          )}
          {mentionMatches.length > 0 && (
            <div data-scrollable className="mb-1 max-h-52 overflow-y-auto rounded-xl bg-card p-1 shadow-md">
              {mentionMatches.map((sk, i) => {
                const subtitle = sk.builtin
                  ? stripMarkdown(sk.description)
                  : stripMarkdown(sk.description) || "Installed org skill";
                return (
                  <button
                    key={sk.name}
                    type="button"
                    onMouseDown={(e) => {
                      // preventDefault keeps focus (and the caret) in the textarea
                      e.preventDefault();
                      acceptMention(sk.name);
                    }}
                    onMouseEnter={() => setMentionIndex(i)}
                    className={`flex w-full items-center gap-2 rounded-lg px-2.5 py-1.5 text-left ${
                      i === Math.min(mentionIndex, mentionMatches.length - 1) ? "bg-accent" : ""
                    }`}
                  >
                    <span className="shrink-0 text-sm font-medium text-foreground">/{sk.name}</span>
                    {subtitle && (
                      <FadeText className="flex-1 text-sm text-muted-foreground" fadeWidth={16}>
                        {subtitle}
                      </FadeText>
                    )}
                  </button>
                );
              })}
            </div>
          )}
          {mentionMatches.length === 0 && spaceMentionMatches.length > 0 && (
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
                      acceptSpaceMention(item);
                    }}
                    onMouseEnter={() => setSpaceMentionIndex(i)}
                    className={`flex w-full items-center gap-2 rounded-lg px-2.5 py-1.5 text-left ${
                      i === Math.min(spaceMentionIndex, spaceMentionMatches.length - 1) ? "bg-accent" : ""
                    }`}
                  >
                    {item.kind === "project" ? (
                      <Icon
                        icon={Folder01Icon}
                        className="size-3.5 shrink-0 text-muted-foreground"
                        aria-hidden="true"
                      />
                    ) : (
                      <Icon
                        icon={Layers01Icon}
                        className="size-3.5 shrink-0 text-muted-foreground"
                        aria-hidden="true"
                      />
                    )}
                    <FadeText className="max-w-[55%] shrink-0 text-sm font-medium text-foreground" fadeWidth={14}>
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
                      <Icon
                        icon={Tick02Icon}
                        className="ml-auto size-3.5 shrink-0 text-muted-foreground"
                        aria-hidden="true"
                      />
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
                {prompt.endsWith("\n") ? "\u200b" : null}
              </div>
            )}
            <Textarea
              ref={ta}
              value={prompt}
              onChange={(e) => {
                fileStore.touchDraft(viewChatId);
                promptRef.current = e.target.value;
                setPrompt(e.target.value);
                setCaret(e.target.selectionStart ?? e.target.value.length);
                autoGrow();
                if (backdropRef.current) backdropRef.current.scrollTop = e.currentTarget.scrollTop;
              }}
              onScroll={(e) => {
                if (backdropRef.current) backdropRef.current.scrollTop = e.currentTarget.scrollTop;
              }}
              onSelect={(e) => setCaret(e.currentTarget.selectionStart ?? 0)}
              onPaste={(e) => {
                // Clipboard files (screenshot copies, image copies) attach
                // like drag-and-drop instead of doing nothing.
                const files = Array.from(e.clipboardData?.files ?? []);
                if (files.length > 0) {
                  e.preventDefault();
                  addFiles(files);
                }
              }}
              onKeyDown={(e) => {
                if (navigating) return;
                if (mentionMatches.length > 0) {
                  if (e.key === "ArrowDown") {
                    e.preventDefault();
                    setMentionIndex((i) => (i + 1) % mentionMatches.length);
                    return;
                  }
                  if (e.key === "ArrowUp") {
                    e.preventDefault();
                    setMentionIndex((i) => (i - 1 + mentionMatches.length) % mentionMatches.length);
                    return;
                  }
                  if (e.key === "Enter" || e.key === "Tab") {
                    e.preventDefault();
                    acceptMention(mentionMatches[Math.min(mentionIndex, mentionMatches.length - 1)].name);
                    return;
                  }
                  if (e.key === "Escape") {
                    e.preventDefault();
                    setMentionDismissed(true);
                    return;
                  }
                }
                if (mentionMatches.length === 0 && spaceMentionMatches.length > 0) {
                  if (e.key === "ArrowDown") {
                    e.preventDefault();
                    setSpaceMentionIndex((i) => (i + 1) % spaceMentionMatches.length);
                    return;
                  }
                  if (e.key === "ArrowUp") {
                    e.preventDefault();
                    setSpaceMentionIndex((i) => (i - 1 + spaceMentionMatches.length) % spaceMentionMatches.length);
                    return;
                  }
                  if (e.key === "Enter" || e.key === "Tab") {
                    e.preventDefault();
                    acceptSpaceMention(
                      spaceMentionMatches[Math.min(spaceMentionIndex, spaceMentionMatches.length - 1)]!,
                    );
                    return;
                  }
                  if (e.key === "Escape") {
                    e.preventDefault();
                    setSpaceMentionDismissed(true);
                    return;
                  }
                }
                if (e.key === "Enter" && !e.shiftKey) {
                  // An IME commits a candidate with Enter; that keystroke is
                  // the commit, not a submit.
                  if (isImeEnter(e)) return;
                  e.preventDefault();
                  // While a turn runs: Enter queues for the next turn;
                  // Ctrl/Cmd+Enter cancels the active turn and dispatches this
                  // message once the active turn settles.
                  void send(busy ? (e.ctrlKey || e.metaKey ? "stop_and_send" : "queue") : "normal");
                }
              }}
              rows={1}
              placeholder={
                mentionableSpaces.length > 0
                  ? "Type / for skills, @ for spaces & projects"
                  : "Type / for skills and commands"
              }
              data-scrollable
              // Not disabled while streaming: a disabled focused element blurs
              // to body, and the composer must keep focus/caret during
              // generation (send is guarded by `busy` anyway). readOnly (not
              // disabled) for the held first send too — the screen stays
              // frozen with the sent text until navigation.
              readOnly={holdingFirstSend || navigating}
              aria-label="Message"
              className="relative z-[1] min-h-9 max-h-40 resize-none border-0 bg-transparent px-3 pb-1 pt-2 font-sans text-base leading-6 text-foreground shadow-none"
            />
          </div>
          {/* One line, never wrapping: on narrow screens the labeled badges
              collapse to their icons (text stays in the title tooltip). */}
          <div className="flex flex-nowrap items-center justify-between gap-x-2 px-1 pb-0.5 pt-2">
            <div className="flex min-w-0 flex-1 flex-nowrap items-center gap-0.5">
              <DropdownMenu
                open={addMenuOpen}
                onOpenChange={(open) => {
                  setAddMenuOpen(open);
                  if (!open) {
                    setAddMenuView("root");
                    setSpacePickerQuery("");
                  }
                }}
              >
                <DropdownMenuTrigger asChild>
                  <Button
                    type="button"
                    size="icon"
                    variant="ghost"
                    className="size-8 shrink-0 rounded-full text-foreground/85 hover:bg-foreground/10 hover:text-foreground pointer-coarse:size-10"
                    disabled={busy || navigating}
                    title="Add files or reference a space or project"
                    aria-label="Add files or reference a space or project"
                  >
                    <Icon icon={Add01Icon} className="size-4" />
                  </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="start" className="min-w-56 w-max max-w-[calc(100vw-2rem)]">
                  {addMenuView === "root" ? (
                    <>
                      <DropdownMenuItem
                        onSelect={() => {
                          setAddMenuOpen(false);
                          fileInput.current?.click();
                        }}
                      >
                        <Icon icon={Attachment01Icon} aria-hidden="true" />
                        <span className="text-sm text-foreground">Attach files</span>
                      </DropdownMenuItem>
                      {mentionableSpaces.length > 0 && (
                        <DropdownMenuItem
                          onSelect={(e) => {
                            e.preventDefault();
                            setAddMenuView("spaces");
                          }}
                        >
                          <Icon icon={Layers01Icon} aria-hidden="true" />
                          <span className="flex-1 text-sm text-foreground">Reference space or project</span>
                          <Icon icon={ArrowRight01Icon} className="ml-2 size-3.5 shrink-0" aria-hidden="true" />
                        </DropdownMenuItem>
                      )}
                    </>
                  ) : (
                    <>
                      <div className="flex items-center gap-1 px-1 pb-1">
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          className="h-7 gap-1 px-1.5 text-sm text-muted-foreground hover:text-foreground"
                          onClick={() => {
                            setAddMenuView("root");
                            setSpacePickerQuery("");
                          }}
                        >
                          <Icon icon={ArrowLeft01Icon} className="size-3.5" aria-hidden="true" />
                          <span>Spaces & Projects</span>
                        </Button>
                      </div>
                      {mentionableSpaces.length > 1 && (
                        <div className="px-1 pb-1.5">
                          <div className="relative">
                            <Icon
                              icon={Search01Icon}
                              className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground"
                              aria-hidden="true"
                            />
                            <Input
                              autoFocus
                              value={spacePickerQuery}
                              onChange={(e) => setSpacePickerQuery(e.target.value)}
                              onKeyDown={(e) => e.stopPropagation()}
                              placeholder="Filter spaces & projects…"
                              aria-label="Filter spaces and projects"
                              className="h-8 pl-8 text-sm"
                            />
                          </div>
                        </div>
                      )}
                      <div data-scrollable className="max-h-56 overflow-y-auto">
                        {filteredPickerSpaces.length === 0 ? (
                          <div className="px-2 py-3 text-center text-sm text-muted-foreground">
                            No matching spaces or projects
                          </div>
                        ) : (
                          filteredPickerSpaces.map((item) => {
                            const selected = selectedSpaceIds.has(item.id);
                            const subtitle =
                              item.kind === "project"
                                ? "Project"
                                : item.description ||
                                  (typeof item.documentCount === "number"
                                    ? `${item.documentCount} ${item.documentCount === 1 ? "doc" : "docs"}`
                                    : undefined);
                            return (
                              <DropdownMenuItem
                                key={item.id}
                                onSelect={(e) => {
                                  e.preventDefault();
                                  toggleSpaceMentionInline(item);
                                  setAddMenuOpen(false);
                                }}
                                className="flex items-center gap-2 px-2 py-1.5"
                              >
                                {item.kind === "project" ? (
                                  <Icon
                                    icon={Folder01Icon}
                                    className="size-3.5 shrink-0 text-muted-foreground"
                                    aria-hidden="true"
                                  />
                                ) : (
                                  <Icon
                                    icon={Layers01Icon}
                                    className="size-3.5 shrink-0 text-muted-foreground"
                                    aria-hidden="true"
                                  />
                                )}
                                <FadeText
                                  className="max-w-[60%] shrink-0 text-sm font-medium text-foreground"
                                  fadeWidth={14}
                                >
                                  {item.name}
                                </FadeText>
                                {subtitle && (
                                  <FadeText className="flex-1 text-sm text-muted-foreground" fadeWidth={14}>
                                    {subtitle}
                                  </FadeText>
                                )}
                                {selected && (
                                  <Icon icon={Tick02Icon} className="ml-auto size-3.5 shrink-0" aria-hidden="true" />
                                )}
                              </DropdownMenuItem>
                            );
                          })
                        )}
                      </div>
                    </>
                  )}
                </DropdownMenuContent>
              </DropdownMenu>
              {!assistantInbox && <ApprovalModeMenu {...approval} />}
              {!assistantInbox && <WorkingFolderPicker disabled={busy || navigating || holdingFirstSend} />}
            </div>
            <div className="flex min-w-0 max-w-[55%] items-center gap-1">
              {!assistantInbox && <ContextRing chatId={viewChatId} />}
              {canSteer && (
                <Button
                  type="button"
                  size="sm"
                  variant="secondary"
                  disabled={steering}
                  className="h-8 shrink-0 gap-1 rounded-full px-2.5 text-sm pointer-coarse:h-10"
                  title="Inject guidance into the active turn without stopping it"
                  onClick={() => void handleSteer()}
                >
                  {steering ? (
                    <Spinner className="size-3.5" />
                  ) : (
                    <Icon icon={Navigation03Icon} className="size-3.5" aria-hidden="true" />
                  )}
                  <span>Steer</span>
                </Button>
              )}
              {generating && hasContent && (
                <Button
                  type="button"
                  size="icon"
                  variant="secondary"
                  className="size-8 shrink-0 rounded-full pointer-coarse:size-10"
                  onClick={() => void requestStop()}
                  disabled={navigating || isStopping}
                  title={isStopping ? "Stopping…" : "Stop"}
                  aria-label={isStopping ? "Stopping" : "Stop"}
                >
                  <Icon icon={SquareIcon} className={`size-3.5 fill-current ${isStopping ? "animate-pulse" : ""}`} />
                </Button>
              )}
              <Button
                size="icon"
                className="size-8 shrink-0 rounded-full pointer-coarse:size-10"
                onClick={() =>
                  mode === "stop" || mode === "stopping"
                    ? void requestStop()
                    : void send(generating ? "queue" : "normal")
                }
                disabled={navigating || mode === "pending" || mode === "stopping" || (mode === "send" && !hasContent)}
                title={
                  mode === "stopping"
                    ? "Stopping…"
                    : mode === "stop"
                      ? "Stop"
                      : mode === "pending"
                        ? "Sending…"
                        : generating
                          ? "Queue (Ctrl+Enter stops current turn and sends)"
                          : "Send"
                }
              >
                {mode === "stop" || mode === "stopping" ? (
                  <Icon
                    icon={SquareIcon}
                    className={`size-3.5 fill-current ${mode === "stopping" ? "animate-pulse" : ""}`}
                  />
                ) : mode === "pending" ? (
                  <Spinner className="size-3.5" />
                ) : (
                  <Icon icon={ArrowUp02Icon} />
                )}
              </Button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
