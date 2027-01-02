// Shared auto-growing entity composer for ChannelView, ChannelThreadDrawer, and
// ChannelTaskDrawer. Handles `@` mentions (plus extra Swarm Roster candidates),
// `#` channel refs, optional file attachments, scope-guarded failed-send
// recovery (restoring rawBody and revoking stale attachment object URLs),
// coarse-pointer touch targets, and mobile bottom safe-area inset.

import {
  useCallback,
  useEffect,
  useImperativeHandle,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent,
  type ReactNode,
  type RefObject,
} from "react";
import { ArrowUp02Icon, AtIcon, Attachment01Icon, HashtagIcon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import type { ChannelAttachment, ChannelMember } from "../../lib/api/channels";
import { ComposerAddTrigger, AttachFilesItem } from "../thread/ComposerAddTrigger";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem } from "@guild/ui/components/dropdown-menu";
import { isImeEnter } from "../thread/route";
import { ChannelComposerAttachments, useChannelComposerAttachments } from "./ChannelAttachments";
import {
  ChannelComposerBackdrop,
  ChannelMentionPopover,
  findMentionTrigger,
  useChannelMentions,
  type ChannelMentionOption,
} from "./ChannelMentions";

export interface ExtraMentionCandidate {
  id: string;
  handle: string;
  label?: string;
  secondary?: string;
}

export interface EntityComposerSendPayload {
  rawBody: string;
  body: string;
  attachments: ChannelAttachment[];
}

export interface EntityComposerHandle {
  insertMentionHandle: (handle: string) => void;
  prependToken: (token: string) => void;
  focus: () => void;
}

export interface EntityComposerProps {
  /** Scope identifier for the current target (`channelId`, `channelId:rootId`, `task:taskId`).
   *  Changing `scopeKey` resets draft, textarea height, and staged attachments, and
   *  guards async failure restoration against clobbering the newly selected target. */
  scopeKey: string;
  /** Channel ID used for `@mention` member lookup and optional attachment uploads. */
  channelId: string | null;
  /** Enable attachment file picker, paste, and drag-and-drop (requires non-null `channelId`). */
  enableAttachments?: boolean;
  /** Optional extra `@mention` candidates (e.g., Swarm Roster handles in `ChannelTaskDrawer`). */
  extraMentionCandidates?: readonly ExtraMentionCandidate[];
  /** Visual presentation:
   *  - `"floating"`: ChannelView bottom-floating composer
   *  - `"drawer"`: ChannelThreadDrawer hairline composer
   *  - `"inline"`: ChannelTaskDrawer bottom-docked comment composer */
  variant?: "floating" | "drawer" | "inline";
  placeholder: string;
  ariaLabel: string;
  sendAriaLabel: string;
  /** Max auto-grow height of the `<textarea>` in pixels. */
  maxHeight?: number;
  /** Optional header slot rendered directly above the composer box (e.g. reply banner). */
  headerSlot?: ReactNode | ((draft: string, replace: (next: string) => void) => ReactNode);
  /** Async send handler. Reject/throw on failure to restore `rawBody` & attachments on the same scope. */
  onSend: (payload: EntityComposerSendPayload) => Promise<void>;
  /** Invoked on send failure ONLY when the composer is still on the same `scopeKey`. */
  onSendError?: (error: unknown, scopeKey: string) => void;
  /** Receives loaded mention people so callers do not need a duplicate fetch. */
  onMembersChange?: (members: ChannelMember[]) => void;
  addMenuItems?: ReactNode;
  floatingColumnClassName?: string;
  floatingRef?: (node: HTMLDivElement | null) => void;
  composerRef?: RefObject<EntityComposerHandle | null>;
}

const SWARM_OPTION_PREFIX = "extra-mention:";

export function EntityComposer({
  scopeKey,
  channelId,
  enableAttachments = false,
  extraMentionCandidates,
  variant = "floating",
  placeholder,
  ariaLabel,
  sendAriaLabel,
  maxHeight = 180,
  headerSlot,
  onSend,
  onSendError,
  onMembersChange,
  composerRef,
  floatingColumnClassName,
  floatingRef,
  addMenuItems,
}: EntityComposerProps) {
  const [draft, setDraft] = useState("");
  const [cursorPos, setCursorPos] = useState(0);
  const [sendingScope, setSendingScope] = useState<string | null>(null);
  const [mergedActiveIndex, setMergedActiveIndex] = useState(0);
  const [dismissedExtraAt, setDismissedExtraAt] = useState<number | null>(null);

  const textareaRef = useRef<HTMLTextAreaElement>(null);
  const backdropRef = useRef<HTMLDivElement>(null);
  const activeScopeRef = useRef(scopeKey);
  activeScopeRef.current = scopeKey;

  const attachmentsEnabled = Boolean(enableAttachments && channelId);
  const attachments = useChannelComposerAttachments(attachmentsEnabled ? channelId : null, scopeKey);

  const mentions = useChannelMentions({
    channelId,
    draft,
    cursorPos,
    setDraft,
    setCursorPos,
    textareaRef,
    maxHeight,
  });

  useEffect(() => {
    onMembersChange?.(mentions.people);
  }, [mentions.people, onMembersChange]);

  // Reset draft, cursor, mention dismissal, and textarea height whenever scopeKey changes.
  useEffect(() => {
    setDraft("");
    setCursorPos(0);
    setDismissedExtraAt(null);
    mentions.resetDismissed();
    if (textareaRef.current) {
      textareaRef.current.style.height = "auto";
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps -- reset only on scopeKey change
  }, [scopeKey]);

  const syncHeight = useCallback(() => {
    const el = textareaRef.current;
    if (!el) return;
    el.style.height = "auto";
    if (el.value !== "") {
      el.style.height = `${Math.min(el.scrollHeight, maxHeight)}px`;
    }
  }, [maxHeight]);

  // Keep textarea height in sync after programmatic draft updates (mention pick,
  // failure restore, scope reset) as well as user typing.
  useLayoutEffect(() => {
    syncHeight();
  }, [draft, scopeKey, syncHeight]);

  // Merge optional extra `@mention` candidates (e.g. Swarm Roster handles) ahead of
  // standard channel/profile mentions when an `@` trigger is active.
  const trigger = useMemo(() => {
    const found = findMentionTrigger(draft, cursorPos);
    if (!found) return null;
    if (dismissedExtraAt !== null && dismissedExtraAt === found.start) return null;
    return found;
  }, [draft, cursorPos, dismissedExtraAt]);

  const extraOptions = useMemo<ChannelMentionOption[]>(() => {
    if (!trigger || trigger.kind !== "@" || !extraMentionCandidates?.length) return [];
    const q = trigger.query.toLowerCase();
    const out: ChannelMentionOption[] = [];
    const seen = new Set<string>();
    for (const candidate of extraMentionCandidates) {
      const handle = candidate.handle.trim().replace(/^@+/, "");
      if (!handle) continue;
      const lowerHandle = handle.toLowerCase();
      if (seen.has(lowerHandle)) continue;
      const label = candidate.label?.trim() || `@${handle}`;
      const secondary = candidate.secondary?.trim();
      if (
        q === "" ||
        lowerHandle.includes(q) ||
        label.toLowerCase().includes(q) ||
        (secondary && secondary.toLowerCase().includes(q))
      ) {
        seen.add(lowerHandle);
        out.push({
          id: `${SWARM_OPTION_PREFIX}${candidate.id}`,
          kind: "agent",
          label: label.startsWith("@") ? label : `@${handle}`,
          handle,
          insertText: `@${handle} `,
          secondary: secondary || (label !== `@${handle}` ? label : undefined),
        });
      }
    }
    return out;
  }, [trigger, extraMentionCandidates]);

  const mergedOptions = useMemo<ChannelMentionOption[]>(() => {
    if (extraOptions.length === 0) return mentions.options;
    const baseOptions = mentions.isOpen ? mentions.options : [];
    const extraHandles = new Set(extraOptions.map((o) => o.handle?.toLowerCase()).filter(Boolean));
    const dedupedBase = baseOptions.filter((o) => !o.handle || !extraHandles.has(o.handle.toLowerCase()));
    return [...extraOptions, ...dedupedBase].slice(0, 14);
  }, [extraOptions, mentions.isOpen, mentions.options]);

  const isMentionOpen = trigger !== null && (extraOptions.length > 0 || mentions.isOpen) && mergedOptions.length > 0;

  useEffect(() => {
    setMergedActiveIndex(0);
  }, [trigger?.kind, trigger?.query, mergedOptions.length]);

  const focusAndPlaceCursor = useCallback(
    (nextCursor: number) => {
      requestAnimationFrame(() => {
        const el = textareaRef.current;
        if (!el) return;
        el.focus();
        el.setSelectionRange(nextCursor, nextCursor);
        el.style.height = "auto";
        el.style.height = `${Math.min(el.scrollHeight, maxHeight)}px`;
      });
    },
    [maxHeight],
  );

  const selectMergedOption = useCallback(
    (option: ChannelMentionOption) => {
      if (option.id.startsWith(SWARM_OPTION_PREFIX) && trigger) {
        const inserted = option.insertText;
        const nextDraft = draft.slice(0, trigger.start) + inserted + draft.slice(cursorPos);
        const nextCursor = trigger.start + inserted.length;
        setDraft(nextDraft);
        setCursorPos(nextCursor);
        setDismissedExtraAt(null);
        mentions.resetDismissed();
        focusAndPlaceCursor(nextCursor);
        return;
      }
      setDismissedExtraAt(null);
      mentions.selectOption(option);
    },
    [trigger, draft, cursorPos, mentions, focusAndPlaceCursor],
  );

  useImperativeHandle(
    composerRef,
    () => ({
      insertMentionHandle: (handle: string) => {
        mentions.insertMentionHandle(handle);
      },
      prependToken: (token: string) => {
        setDraft((prev) => (prev.startsWith(token) ? prev : `${token}${prev}`));
        requestAnimationFrame(() => {
          const el = textareaRef.current;
          if (!el) return;
          el.focus();
          const pos = el.value.length;
          el.setSelectionRange(pos, pos);
          setCursorPos(pos);
          syncHeight();
        });
      },
      focus: () => {
        textareaRef.current?.focus();
      },
    }),
    [mentions, syncHeight],
  );

  const sending = sendingScope === scopeKey;
  const draftRef = useRef(draft);
  draftRef.current = draft;

  const handleSend = useCallback(async () => {
    if (sending || (attachmentsEnabled && attachments.hasUploading)) return;
    const targetScopeKey = activeScopeRef.current;
    const rawBody = draft.trim();
    const body = mentions.resolveOutgoingBody(rawBody);
    const uploaded = attachmentsEnabled ? attachments.uploadedAttachments : [];
    if (rawBody === "" && uploaded.length === 0) return;

    const taken = attachmentsEnabled ? attachments.takeForSend() : [];
    setDraft("");
    setCursorPos(0);
    setDismissedExtraAt(null);
    mentions.resetDismissed();
    if (textareaRef.current) {
      textareaRef.current.style.height = "auto";
    }
    setSendingScope(targetScopeKey);
    try {
      await onSend({ rawBody, body, attachments: uploaded });
      if (taken.length > 0) {
        attachments.releaseTaken(taken);
      }
    } catch (err) {
      if (activeScopeRef.current === targetScopeKey) {
        if (draftRef.current === "") {
          setDraft(rawBody);
          setCursorPos(rawBody.length);
        }
        if (taken.length > 0) {
          attachments.restoreFailedSend(taken);
        }
        onSendError?.(err, targetScopeKey);
      } else if (taken.length > 0) {
        // Switched away from target scope while request was in flight:
        // do not clobber the new scope and revoke stale attachment object URLs.
        attachments.releaseTaken(taken);
      }
    } finally {
      setSendingScope((cur) => (cur === targetScopeKey ? null : cur));
    }
  }, [sending, attachmentsEnabled, attachments, draft, mentions, onSend, onSendError]);

  const handleKeyDown = (event: KeyboardEvent<HTMLTextAreaElement>) => {
    if (isMentionOpen && trigger) {
      if (event.key === "ArrowDown") {
        event.preventDefault();
        setMergedActiveIndex((i) => (i + 1) % mergedOptions.length);
        return;
      }
      if (event.key === "ArrowUp") {
        event.preventDefault();
        setMergedActiveIndex((i) => (i - 1 + mergedOptions.length) % mergedOptions.length);
        return;
      }
      if ((event.key === "Enter" || event.key === "Tab") && !isImeEnter(event)) {
        event.preventDefault();
        const chosen = mergedOptions[mergedActiveIndex] ?? mergedOptions[0];
        if (chosen) selectMergedOption(chosen);
        return;
      }
      if (event.key === "Escape") {
        event.preventDefault();
        setDismissedExtraAt(trigger.start);
        mentions.handleKeyDown(event);
        return;
      }
    }

    if (mentions.handleKeyDown(event)) return;
    if (event.key === "Enter" && !event.shiftKey && !isImeEnter(event)) {
      event.preventDefault();
      void handleSend();
    }
  };

  const canSend =
    (draft.trim() !== "" || (attachmentsEnabled && attachments.uploadedAttachments.length > 0)) &&
    !(attachmentsEnabled && attachments.hasUploading) &&
    !sending;

  const isFloating = variant === "floating";
  const isDrawer = variant === "drawer";

  const iconBtnSize = isFloating
    ? "size-8 shrink-0 rounded-full text-muted-foreground hover:bg-foreground/10 hover:text-foreground pointer-coarse:size-10"
    : isDrawer
      ? "size-7 shrink-0 rounded-md text-muted-foreground hover:bg-foreground/10 hover:text-foreground pointer-coarse:size-9"
      : "size-7 shrink-0 rounded-full text-muted-foreground hover:bg-foreground/10 hover:text-foreground pointer-coarse:size-9";

  const sendBtnSize = isFloating
    ? "size-8 shrink-0 rounded-full bg-foreground text-background hover:bg-foreground/90 disabled:opacity-35 pointer-coarse:size-10"
    : isDrawer
      ? "size-7 shrink-0 rounded-lg bg-foreground text-background hover:bg-foreground/90 disabled:opacity-35 pointer-coarse:size-9"
      : "size-7 shrink-0 rounded-full bg-foreground text-background hover:bg-foreground/90 disabled:opacity-35 pointer-coarse:size-9";

  const iconSize = isFloating || isDrawer ? "size-4" : "size-3.5";

  const cardClass = isFloating
    ? `rounded-2xl border border-border/50 bg-[var(--chat-composer-background,var(--secondary))] p-1.5 shadow-sm transition-colors ${
        attachmentsEnabled && attachments.isDragging ? "border-dashed border-foreground/40 bg-accent/40" : ""
      }`
    : isDrawer
      ? `rounded-xl border border-border/70 bg-card/50 transition-colors ${
          attachmentsEnabled && attachments.isDragging ? "border-dashed border-foreground/40 bg-accent/40" : ""
        }`
      : `rounded-2xl bg-[var(--chat-composer-background,var(--secondary))] p-2 transition-colors ${
          attachmentsEnabled && attachments.isDragging ? "ring-1 ring-dashed ring-foreground/40 bg-accent/40" : ""
        }`;

  const textLayoutClass =
    isFloating || isDrawer
      ? "px-3 pb-1 pt-2 font-sans text-base leading-6"
      : "px-2 pb-1 pt-1 font-sans text-sm leading-5";

  const textareaSizeClass = isFloating ? "min-h-9 max-h-40" : isDrawer ? "min-h-9 max-h-36" : "min-h-7 max-h-36";

  const innerContent = (
    <div className="pointer-events-auto relative w-full">
      {typeof headerSlot === "function"
        ? headerSlot(draft, (next) => {
            setDraft(next);
            setCursorPos(next.length);
            requestAnimationFrame(() => {
              textareaRef.current?.focus();
              textareaRef.current?.setSelectionRange(next.length, next.length);
            });
          })
        : headerSlot}
      <ChannelMentionPopover
        open={isMentionOpen}
        options={mergedOptions}
        activeIndex={mergedActiveIndex}
        onHoverIndex={setMergedActiveIndex}
        onSelect={selectMergedOption}
      />
      <div {...(attachmentsEnabled ? attachments.dragHandlers : {})} className={cardClass}>
        {attachmentsEnabled && (
          <>
            <input
              ref={attachments.fileInputRef}
              type="file"
              multiple
              onChange={attachments.handleFileInputChange}
              className="hidden"
              aria-hidden="true"
              tabIndex={-1}
            />
            <ChannelComposerAttachments items={attachments.staged} onRemove={attachments.removeAttachment} />
          </>
        )}
        <div className="relative">
          <ChannelComposerBackdrop
            draft={draft}
            members={mentions.people}
            backdropRef={backdropRef}
            className={textLayoutClass}
          />
          <textarea
            ref={textareaRef}
            data-scrollable
            rows={1}
            value={draft}
            onChange={(e) => {
              setDraft(e.target.value);
              setCursorPos(e.target.selectionStart ?? e.target.value.length);
              setDismissedExtraAt(null);
              mentions.resetDismissed();
              syncHeight();
              if (backdropRef.current) {
                backdropRef.current.scrollTop = e.currentTarget.scrollTop;
              }
            }}
            onScroll={(e) => {
              if (backdropRef.current) {
                backdropRef.current.scrollTop = e.currentTarget.scrollTop;
              }
            }}
            onSelect={(e) => {
              setCursorPos(e.currentTarget.selectionStart ?? draft.length);
            }}
            onPaste={attachmentsEnabled ? attachments.handlePaste : undefined}
            onKeyDown={handleKeyDown}
            placeholder={placeholder}
            aria-label={ariaLabel}
            className={`relative z-10 w-full resize-none border-0 bg-transparent text-foreground placeholder:text-muted-foreground shadow-none outline-none ${textareaSizeClass} ${textLayoutClass}`}
          />
        </div>
        <div
          className={
            isFloating
              ? "flex flex-nowrap items-center justify-between gap-x-2 px-1 pb-0.5 pt-1"
              : isDrawer
                ? "flex items-center justify-between px-1.5 pb-1.5 pt-1"
                : "flex items-center justify-between px-1 pt-1"
          }
        >
          <div className="flex items-center gap-0.5">
            {isFloating ? (
              <DropdownMenu>
                <ComposerAddTrigger
                  label={attachmentsEnabled ? "Add files, mentions or references" : "Add mentions or references"}
                />
                <DropdownMenuContent align="start" side="top" onCloseAutoFocus={(event) => event.preventDefault()}>
                  {addMenuItems}
                  {attachmentsEnabled && <AttachFilesItem onSelect={() => attachments.openFilePicker()} />}
                  <DropdownMenuItem onSelect={() => mentions.triggerMention()}>
                    <Icon icon={AtIcon} aria-hidden="true" />
                    Mention
                  </DropdownMenuItem>
                  <DropdownMenuItem onSelect={() => mentions.triggerChannelReference()}>
                    <Icon icon={HashtagIcon} aria-hidden="true" />
                    Reference channel
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
            ) : attachmentsEnabled ? (
              <Button
                type="button"
                size="icon"
                variant="ghost"
                aria-label="Attach files"
                title="Attach files"
                onClick={() => attachments.openFilePicker()}
                className={iconBtnSize}
              >
                <Icon icon={Attachment01Icon} className={iconSize} aria-hidden="true" />
              </Button>
            ) : null}
            <Button
              type="button"
              size="icon"
              variant="ghost"
              aria-label="Mention person, agent, project, or space"
              title="Mention (@)"
              onClick={() => mentions.triggerMention()}
              className={iconBtnSize}
            >
              <Icon icon={AtIcon} className={iconSize} aria-hidden="true" />
            </Button>
            <Button
              type="button"
              size="icon"
              variant="ghost"
              aria-label="Reference channel"
              title="Reference channel (#)"
              onClick={() => mentions.triggerChannelReference()}
              className={iconBtnSize}
            >
              <Icon icon={HashtagIcon} className={iconSize} aria-hidden="true" />
            </Button>
          </div>
          <Button
            type="button"
            size="icon"
            disabled={!canSend}
            aria-label={sendAriaLabel}
            title={sendAriaLabel}
            onClick={() => void handleSend()}
            className={sendBtnSize}
          >
            <Icon icon={ArrowUp02Icon} className={iconSize} aria-hidden="true" />
          </Button>
        </div>
      </div>
    </div>
  );

  if (isFloating) {
    return (
      <div
        ref={floatingRef}
        className={`pointer-events-none absolute inset-x-0 bottom-0 z-30 pt-6 pb-[max(0.75rem,env(safe-area-inset-bottom))] ${headerSlot ? "bg-[linear-gradient(to_bottom,transparent,var(--background)_1.5rem)]" : "bg-gradient-to-t from-background via-background/95 to-transparent"}`}
      >
        <div className={`px-4 sm:px-6 ${floatingColumnClassName ?? ""}`}>{innerContent}</div>
      </div>
    );
  }

  if (isDrawer) {
    return <div className="shrink-0 px-3 pt-1 pb-[max(0.75rem,env(safe-area-inset-bottom))]">{innerContent}</div>;
  }

  return (
    <div className="shrink-0 border-t border-border/50 px-4 pt-3 pb-[max(0.75rem,env(safe-area-inset-bottom))] sm:px-6">
      <div className="mx-auto w-full max-w-3xl">{innerContent}</div>
    </div>
  );
}
