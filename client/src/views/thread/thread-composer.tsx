// The composer that floats over the transcript: a read-only notice, a
// loading placeholder, or the editable card — queued chips, retryable sends,
// attachments, the mention picker, the prompt, and the action row (attach,
// project chip, approval mode, context ring, send / stop).
import { useState } from "react";
import {
  ArrowUp,
  Check,
  CornerDownRight,
  Cpu,
  Loader2,
  Navigation,
  Plus,
  ShieldCheck,
  Square,
  Trash2,
} from "lucide-react";
import { toast } from "sonner";
import { Button } from "@guild/ui/components/button";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { stripMarkdown } from "@guild/ui/lib/strip-markdown";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import { Textarea } from "@guild/ui/components/textarea";
import { Skeleton } from "@guild/ui/components/skeleton";
import { ContextRing } from "../../components/context-ring";
import { FadeTitle } from "../sidebar/chrome";
import { projectChipLabel, type PickedProject } from "../projects/projects";
import type { ChatApprovalMode } from "../../lib/api/approvals";
import { steerThread, type WorkProfileRow } from "../../lib/api/runtime";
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

/** One read-only chip for project + machine. The composer never binds
 *  projects: a chat is projectless unless it was started from a project
 *  (the sidebar project row's "+", which pre-picks the binding). The
 *  executing machine is project-derived: an existing chat inherits its bound
 *  project's machine, a new chat the picked project's. The dot renders only
 *  for a remote machine (on desktop the local machine executes its own
 *  tools) whose live socket state is known in the machines store. */
function ProjectChip({
  project,
  machineLabel,
  machineOnline,
}: {
  project: PickedProject | null;
  machineLabel?: string | null;
  machineOnline?: boolean;
}) {
  if (!project) return null;
  const label = projectChipLabel({ ...project, machine_label: machineLabel });
  return (
    <span
      className="flex h-8 min-w-0 max-w-44 items-center gap-1.5 rounded-full px-2 text-muted-foreground pointer-coarse:h-10"
      title={machineOnline === undefined ? label : `${label} (${machineOnline ? "online" : "offline"})`}
    >
      {machineOnline !== undefined && (
        <span
          role="img"
          aria-label={machineOnline ? "Online" : "Offline"}
          className={`size-2 shrink-0 rounded-full ${machineOnline ? "bg-emerald-500" : "bg-muted-foreground/60"}`}
        />
      )}
      <FadeTitle text={label} />
    </span>
  );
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
  // Icon-only on narrow screens: the icon must say which mode is active,
  // not always the shield.
  const ActiveIcon = approvalMode === "default" ? ShieldCheck : APPROVAL_MODES[approvalMode].icon;
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button
          size="sm"
          variant="ghost"
          className={`h-8 shrink-0 gap-1 rounded-full px-2 hover:bg-foreground/10 pointer-coarse:h-10 ${
            approvalMode === "full_access"
              ? "text-orange-500 hover:text-orange-400"
              : "text-muted-foreground hover:text-foreground"
          }`}
          title="How tool actions are approved in this chat"
        >
          <ActiveIcon className="size-4 shrink-0" />
          <span className="hidden sm:inline">
            {approvalMode === "default" ? accountDefault : APPROVAL_MODES[approvalMode].label}
          </span>
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="start" className="w-72">
        <DropdownMenuLabel className="text-xs text-muted-foreground">
          How should tool actions be approved?
        </DropdownMenuLabel>
        {(Object.keys(APPROVAL_MODES) as (keyof typeof APPROVAL_MODES)[]).map((m) => {
          const entry = APPROVAL_MODES[m];
          const Icon = entry.icon;
          return (
            <DropdownMenuItem key={m} onClick={() => pickApprovalMode(m)}>
              <div className="flex w-full items-start gap-2.5">
                <Icon className={`mt-0.5 size-4 shrink-0 ${entry.iconCls ?? "text-muted-foreground"}`} />
                <div className="min-w-0 flex-1">
                  <div className="text-sm font-medium">{entry.label}</div>
                  <div className="text-xs text-muted-foreground">{entry.hint}</div>
                </div>
                {approvalMode === m && <Check className="mt-1 size-3.5 shrink-0" />}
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
  currentProject,
  machineLabel,
  machineOnline,
  profilePicker,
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
  machineLabel?: string | null;
  machineOnline?: boolean;
  profilePicker?: {
    profiles: WorkProfileRow[];
    value: string;
    onChange: (profileId: string) => void;
  };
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
    ta,
    autoGrow,
    pending,
    setPending,
    fileInput,
    addFiles,
  } = composer;
  const { stoppingAndSendingMessage, stopAndSendChip, withdrawChip, deliverOutgoing, send, requestStop } = sending;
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
  const hasContent = !!prompt.trim() || pending.length > 0;
  const mode = sendButtonState({
    hasContent,
    generating,
    stopping: !!viewChatId && !!stopping[viewChatId],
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

  return (
    // The composer floats over the chat content; the scroll pane runs
    // full-height behind it and offsets it by its measured height. The
    // home-indicator inset is padding under the card, not a gap: most of
    // the inset becomes the strip the indicator sits in, so the card keeps
    // a short step above the edge instead of a dead band.
    <div
      ref={setComposerEl}
      data-composer
      className="pointer-events-none absolute inset-x-0 bottom-0 z-10 bg-gradient-to-t from-background via-background/85 to-transparent px-3 pb-[max(1rem,calc(env(safe-area-inset-bottom)-0.25rem))] pt-6 sm:px-4"
    >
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
          <div className="min-h-14 px-3 pt-3">
            <Skeleton className="h-5 w-2/5" />
          </div>
          <div className="flex items-center justify-between px-1 pt-1">
            <Skeleton className="h-7 w-24 rounded-full" />
            <Skeleton className="size-7 rounded-full" />
          </div>
        </div>
      ) : (
        <div className={`${COMPOSER_SURFACE} p-2 text-base`}>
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
                    <CornerDownRight className="size-3.5 shrink-0 text-muted-foreground" />
                    <span className="min-w-0 flex-1 truncate" title={chipPreview}>
                      {chipPreview}
                    </span>
                    {b.attachments && b.attachments.length > 0 && (
                      <span className="shrink-0 text-xs text-muted-foreground">+{b.attachments.length}</span>
                    )}
                    <span className="shrink-0 text-xs text-muted-foreground">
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
                        className="shrink-0 rounded px-2 py-1 text-xs text-muted-foreground hover:bg-muted hover:text-foreground disabled:opacity-50"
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
                        <Trash2 className="size-3.5" />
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
                    <span className="min-w-0 flex-1 truncate" title={commandPreview}>
                      Send needs retry: {commandPreview || "attachments"}
                    </span>
                    <Button
                      variant="outline"
                      size="sm"
                      disabled={command.running}
                      onClick={() => void deliverOutgoing(command)}
                    >
                      Retry send
                    </Button>
                  </div>
                  {command.error && (
                    <div className="truncate text-xs text-muted-foreground/80" title={command.error}>
                      {command.error}
                    </div>
                  )}
                </div>
              );
            })}
          {pending.length > 0 && (
            <div className="flex flex-wrap items-start gap-2 px-1 pb-2">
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
            <div data-scrollable className="mb-1 max-h-52 overflow-y-auto rounded-xl bg-card shadow-md">
              {mentionMatches.map((sk, i) => (
                <button
                  key={sk.name}
                  type="button"
                  onMouseDown={(e) => {
                    // preventDefault keeps focus (and the caret) in the textarea
                    e.preventDefault();
                    acceptMention(sk.name);
                  }}
                  onMouseEnter={() => setMentionIndex(i)}
                  className={`flex w-full flex-col gap-0.5 px-3 py-1.5 text-left ${
                    i === Math.min(mentionIndex, mentionMatches.length - 1) ? "bg-accent" : ""
                  }`}
                >
                  <span className="text-sm font-medium">/{sk.name}</span>
                  <span className="line-clamp-1 text-xs text-muted-foreground">
                    {sk.builtin
                      ? stripMarkdown(sk.description)
                      : `${stripMarkdown(sk.description) || "Installed org skill"} — the skill's instructions are attached when you send`}
                  </span>
                </button>
              ))}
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
            placeholder="Type / for skills and commands"
            data-scrollable
            // Not disabled while streaming: a disabled focused element blurs
            // to body, and the composer must keep focus/caret during
            // generation (send is guarded by `busy` anyway). readOnly (not
            // disabled) for the held first send too — the screen stays
            // frozen with the sent text until navigation.
            readOnly={holdingFirstSend || navigating}
            aria-label="Message"
            className="min-h-14 max-h-40 resize-none border-0 bg-transparent px-3 pb-2 pt-3 text-foreground shadow-none"
          />
          {/* One line, never wrapping: on narrow screens the labeled badges
              collapse to their icons (text stays in the title tooltip). */}
          <div className="flex flex-nowrap items-center justify-between gap-x-2 px-1 pb-0.5 pt-1">
            <div className="flex min-w-0 flex-1 flex-nowrap items-center gap-0.5">
              <Button
                size="icon"
                variant="ghost"
                className="size-8 shrink-0 rounded-full text-foreground/85 hover:bg-foreground/10 hover:text-foreground pointer-coarse:size-10"
                onClick={() => fileInput.current?.click()}
                disabled={busy || navigating}
                title="Attach images, audio, or files"
                aria-label="Attach files"
              >
                <Plus className="size-4" />
              </Button>
              <ProjectChip project={currentProject} machineLabel={machineLabel} machineOnline={machineOnline} />
              {!assistantInbox && <ApprovalModeMenu {...approval} />}
              {profilePicker && profilePicker.profiles.length > 1 && viewChatId === null && !assistantInbox && (
                <Select
                  value={profilePicker.value}
                  onValueChange={profilePicker.onChange}
                  disabled={busy || navigating || holdingFirstSend}
                >
                  <SelectTrigger
                    aria-label="Execution profile"
                    title="Choose execution profile for this thread"
                    className="h-8 w-fit max-w-44 shrink-0 gap-1 rounded-full border-0 bg-transparent px-2 text-xs font-medium text-muted-foreground shadow-none hover:bg-foreground/10 hover:text-foreground pointer-coarse:h-10"
                  >
                    <Cpu className="size-3.5 shrink-0" aria-hidden="true" />
                    <SelectValue placeholder="Profile" />
                  </SelectTrigger>
                  <SelectContent>
                    {profilePicker.profiles.map((p) => (
                      <SelectItem
                        key={p.id}
                        value={p.id}
                        title={[p.description, p.model_route].filter(Boolean).join(" · ") || undefined}
                      >
                        {p.label || p.slug}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              )}
            </div>
            <div className="flex min-w-0 max-w-[55%] items-center gap-1">
              {!assistantInbox && <ContextRing chatId={viewChatId} />}
              {canSteer && (
                <Button
                  type="button"
                  size="sm"
                  variant="secondary"
                  disabled={steering}
                  className="h-8 shrink-0 gap-1 rounded-full px-2.5 text-xs pointer-coarse:h-10"
                  title="Inject guidance into the active turn without stopping it"
                  onClick={() => void handleSteer()}
                >
                  {steering ? (
                    <Loader2 className="size-3.5 animate-spin" />
                  ) : (
                    <Navigation className="size-3.5" aria-hidden="true" />
                  )}
                  <span>Steer</span>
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
                  <Square className={`size-3.5 fill-current ${mode === "stopping" ? "animate-pulse" : ""}`} />
                ) : mode === "pending" ? (
                  <Loader2 className="size-3.5 animate-spin" />
                ) : (
                  <ArrowUp />
                )}
              </Button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
