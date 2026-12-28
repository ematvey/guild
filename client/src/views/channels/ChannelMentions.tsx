// Unified `@` mention autocomplete (Agents + People) and Markdown message body
// renderer with plain semantic-blue `@` mention highlighting for channels.

import {
  useCallback,
  useEffect,
  useMemo,
  useState,
  type KeyboardEvent,
  type RefObject,
} from "react";
import Markdown from "react-markdown";
import { Robot01Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Avatar } from "@guild/ui/components/avatar";
import { FadeText } from "@guild/ui/components/fade-text";
import { listChannelMembers, type ChannelMember } from "../../lib/api/channels";
import { listAccessPeople } from "../access/access-api";
import { CHAT_MD_PLUGINS, MD_CLASS, MD_TABLE_CLASS, chatUrlTransform, mdComponents } from "../markdown";
import { isImeEnter } from "../thread/route";
import { useWorkProfiles } from "../thread/work-profiles-store";

export interface ChannelMentionOption {
  id: string;
  kind: "agent" | "person";
  label: string;
  handle: string;
  secondary?: string;
  avatarUrl?: string | null;
}

export interface MentionTrigger {
  start: number;
  query: string;
}

/** Finds an active `@query` mention token ending at `cursor` in `text`. */
export function findMentionTrigger(text: string, cursor: number): MentionTrigger | null {
  const before = text.slice(0, cursor);
  const match = /(^|\s)@([^\s@]*)$/.exec(before);
  if (!match) return null;
  const atIndex = cursor - match[2]!.length - 1;
  return { start: atIndex, query: match[2]! };
}

/** Formats a channel member's insertable `@` handle. */
export function memberMentionHandle(member: Pick<ChannelMember, "id" | "label" | "email">): string {
  const label = member.label.trim();
  if (label) return label;
  const local = member.email.split("@")[0]?.trim();
  return local || member.id;
}

/** Loads channel members with fallback to org access people when needed. */
export function useChannelMentionPeople(channelId: string | null): ChannelMember[] {
  const [members, setMembers] = useState<ChannelMember[]>([]);

  useEffect(() => {
    if (!channelId) {
      setMembers([]);
      return;
    }
    let cancelled = false;
    void listChannelMembers(channelId)
      .then(async (list) => {
        if (cancelled) return;
        if (list.length > 0) {
          setMembers(list);
          return;
        }
        try {
          const fallback = await listAccessPeople();
          if (cancelled) return;
          setMembers(
            fallback.map((p) => ({
              id: p.id,
              label: p.label,
              email: p.email ?? "",
              avatar_url: p.avatar_url ?? null,
              access_level: "read" as const,
            })),
          );
        } catch {
          if (!cancelled) setMembers([]);
        }
      })
      .catch(async () => {
        if (cancelled) return;
        try {
          const fallback = await listAccessPeople();
          if (cancelled) return;
          setMembers(
            fallback.map((p) => ({
              id: p.id,
              label: p.label,
              email: p.email ?? "",
              avatar_url: p.avatar_url ?? null,
              access_level: "read" as const,
            })),
          );
        } catch {
          if (!cancelled) setMembers([]);
        }
      });
    return () => {
      cancelled = true;
    };
  }, [channelId]);

  return members;
}

export interface UseChannelMentionsArgs {
  channelId: string | null;
  draft: string;
  cursorPos: number;
  setDraft: (next: string) => void;
  setCursorPos: (next: number) => void;
  textareaRef: RefObject<HTMLTextAreaElement | null>;
  maxHeight?: number;
}

export interface UseChannelMentionsResult {
  isOpen: boolean;
  options: ChannelMentionOption[];
  activeIndex: number;
  setActiveIndex: (index: number) => void;
  selectOption: (option: ChannelMentionOption) => void;
  insertMentionHandle: (handle: string) => void;
  triggerMention: () => void;
  handleKeyDown: (event: KeyboardEvent<HTMLTextAreaElement>) => boolean;
  resetDismissed: () => void;
}

export function useChannelMentions({
  channelId,
  draft,
  cursorPos,
  setDraft,
  setCursorPos,
  textareaRef,
  maxHeight = 180,
}: UseChannelMentionsArgs): UseChannelMentionsResult {
  const { profiles } = useWorkProfiles();
  const people = useChannelMentionPeople(channelId);
  const [activeIndex, setActiveIndex] = useState(0);
  const [dismissedAt, setDismissedAt] = useState<number | null>(null);

  useEffect(() => {
    setDismissedAt(null);
  }, [channelId]);

  const trigger = useMemo(() => {
    const found = findMentionTrigger(draft, cursorPos);
    if (!found) return null;
    if (dismissedAt !== null && dismissedAt === found.start) return null;
    return found;
  }, [draft, cursorPos, dismissedAt]);

  const options = useMemo<ChannelMentionOption[]>(() => {
    if (!trigger) return [];
    const q = trigger.query.toLowerCase();
    const agents: ChannelMentionOption[] = [];
    for (const p of profiles) {
      const handle = p.slug || p.label;
      if (
        q === "" ||
        p.label.toLowerCase().includes(q) ||
        handle.toLowerCase().includes(q) ||
        p.description.toLowerCase().includes(q)
      ) {
        agents.push({
          id: `agent:${p.id}`,
          kind: "agent",
          label: p.label,
          handle,
          secondary: p.description.trim() || `@${handle}`,
        });
      }
    }
    const members: ChannelMentionOption[] = [];
    for (const person of people) {
      const email = person.email ?? "";
      const display = person.label.trim() || email || person.id;
      const handle = memberMentionHandle(person);
      if (
        q === "" ||
        display.toLowerCase().includes(q) ||
        email.toLowerCase().includes(q) ||
        handle.toLowerCase().includes(q)
      ) {
        members.push({
          id: `person:${person.id}`,
          kind: "person",
          label: display,
          handle,
          secondary:
            person.access_level === "owner"
              ? "Owner"
              : email && email !== display
                ? email
                : undefined,
          avatarUrl: person.avatar_url ?? null,
        });
      }
    }
    if (q === "") {
      return [...agents.slice(0, 5), ...members.slice(0, 6)];
    }
    return [...agents, ...members].slice(0, 8);
  }, [trigger, profiles, people]);

  useEffect(() => {
    setActiveIndex(0);
  }, [trigger?.query, options.length]);

  const focusAndResize = useCallback(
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
    [textareaRef, maxHeight],
  );

  const selectOption = useCallback(
    (option: ChannelMentionOption) => {
      if (!trigger) return;
      const inserted = `@${option.handle} `;
      const nextDraft = draft.slice(0, trigger.start) + inserted + draft.slice(cursorPos);
      const nextCursor = trigger.start + inserted.length;
      setDraft(nextDraft);
      setCursorPos(nextCursor);
      setDismissedAt(null);
      focusAndResize(nextCursor);
    },
    [trigger, draft, cursorPos, setDraft, setCursorPos, focusAndResize],
  );

  const insertMentionHandle = useCallback(
    (handle: string) => {
      const clean = handle.trim();
      if (!clean) return;
      const el = textareaRef.current;
      const pos = el ? (el.selectionStart ?? draft.length) : draft.length;
      const before = draft.slice(0, pos);
      const after = draft.slice(pos);
      const needsSpaceBefore = before.length > 0 && !/\s$/.test(before);
      const inserted = `${needsSpaceBefore ? " " : ""}@${clean} `;
      const nextDraft = before + inserted + after;
      const nextCursor = before.length + inserted.length;
      setDraft(nextDraft);
      setCursorPos(nextCursor);
      setDismissedAt(null);
      focusAndResize(nextCursor);
    },
    [draft, setDraft, setCursorPos, textareaRef, focusAndResize],
  );

  const triggerMention = useCallback(() => {
    const el = textareaRef.current;
    const pos = el ? (el.selectionStart ?? draft.length) : draft.length;
    const before = draft.slice(0, pos);
    const after = draft.slice(pos);
    const needsSpaceBefore = before.length > 0 && !/\s$/.test(before);
    const inserted = `${needsSpaceBefore ? " " : ""}@`;
    const nextDraft = before + inserted + after;
    const nextCursor = before.length + inserted.length;
    setDraft(nextDraft);
    setCursorPos(nextCursor);
    setDismissedAt(null);
    focusAndResize(nextCursor);
  }, [draft, setDraft, setCursorPos, textareaRef, focusAndResize]);

  const handleKeyDown = useCallback(
    (event: KeyboardEvent<HTMLTextAreaElement>): boolean => {
      if (!trigger || options.length === 0) return false;
      if (event.key === "ArrowDown") {
        event.preventDefault();
        setActiveIndex((i) => (i + 1) % options.length);
        return true;
      }
      if (event.key === "ArrowUp") {
        event.preventDefault();
        setActiveIndex((i) => (i - 1 + options.length) % options.length);
        return true;
      }
      if ((event.key === "Enter" || event.key === "Tab") && !isImeEnter(event)) {
        event.preventDefault();
        const chosen = options[activeIndex] ?? options[0];
        if (chosen) selectOption(chosen);
        return true;
      }
      if (event.key === "Escape") {
        event.preventDefault();
        setDismissedAt(trigger.start);
        return true;
      }
      return false;
    },
    [trigger, options, activeIndex, selectOption],
  );

  const resetDismissed = useCallback(() => {
    setDismissedAt(null);
  }, []);

  return {
    isOpen: trigger !== null && options.length > 0,
    options,
    activeIndex,
    setActiveIndex,
    selectOption,
    insertMentionHandle,
    triggerMention,
    handleKeyDown,
    resetDismissed,
  };
}

export function ChannelMentionPopover({
  open,
  options,
  activeIndex,
  onHoverIndex,
  onSelect,
}: {
  open: boolean;
  options: ChannelMentionOption[];
  activeIndex: number;
  onHoverIndex: (index: number) => void;
  onSelect: (option: ChannelMentionOption) => void;
}) {
  if (!open || options.length === 0) return null;

  const firstAgentIdx = options.findIndex((o) => o.kind === "agent");
  const firstPersonIdx = options.findIndex((o) => o.kind === "person");

  return (
    <div
      role="listbox"
      aria-label="Mention an agent or person"
      className="absolute bottom-full left-0 z-20 mb-2 max-h-72 w-72 overflow-y-auto rounded-xl border border-border bg-popover py-1 text-popover-foreground shadow-md"
    >
      {options.map((option, idx) => (
        <div key={option.id}>
          {idx === firstAgentIdx && (
            <div className="px-2.5 pb-0.5 pt-1 text-2xs font-medium text-muted-foreground">
              Agents
            </div>
          )}
          {idx === firstPersonIdx && (
            <div
              className={`px-2.5 pb-0.5 text-2xs font-medium text-muted-foreground ${
                firstAgentIdx !== -1 ? "mt-1 border-t border-border/60 pt-1.5" : "pt-1"
              }`}
            >
              People
            </div>
          )}
          <button
            type="button"
            role="option"
            aria-selected={idx === activeIndex}
            onMouseDown={(e) => {
              e.preventDefault();
              onSelect(option);
            }}
            onMouseEnter={() => onHoverIndex(idx)}
            className={`flex w-full items-center gap-2.5 px-2.5 py-1.5 text-left text-sm transition-colors ${
              idx === activeIndex ? "bg-accent text-accent-foreground" : "hover:bg-accent/60"
            }`}
          >
            {option.kind === "agent" ? (
              <span className="flex size-6 shrink-0 items-center justify-center rounded-md bg-muted text-muted-foreground">
                <Icon icon={Robot01Icon} className="size-3.5" aria-hidden="true" />
              </span>
            ) : (
              <Avatar
                src={option.avatarUrl}
                name={option.label}
                className="size-6 shrink-0 text-2xs"
              />
            )}
            <div className="min-w-0 flex-1">
              <FadeText as="div" className="font-medium text-foreground">
                {option.label}
              </FadeText>
              {option.secondary && (
                <FadeText as="div" className="text-xs text-muted-foreground">
                  {option.secondary}
                </FadeText>
              )}
            </div>
          </button>
        </div>
      ))}
    </div>
  );
}

// --- Markdown body with plain semantic-blue `@` mention highlighting ---

interface MdastNode {
  type: string;
  value?: string;
  children?: MdastNode[];
  data?: {
    hName?: string;
    hProperties?: Record<string, unknown>;
  };
}

const SKIP_MENTION_PARENTS = new Set(["code", "inlineCode", "link", "linkReference", "html"]);
// Matches `@mention` only at start of string or after whitespace, never inside
// email addresses (`user@example.com`) and without swallowing trailing punctuation.
const MENTION_TOKEN_RE = /(^|\s)(@[\p{L}\p{N}](?:[\p{L}\p{N}_-]*|\.(?=[\p{L}\p{N}_-]))*)/gu;

function splitTextMentions(value: string): MdastNode[] | null {
  MENTION_TOKEN_RE.lastIndex = 0;
  let match: RegExpExecArray | null;
  let lastIndex = 0;
  let nodes: MdastNode[] | null = null;

  while ((match = MENTION_TOKEN_RE.exec(value)) !== null) {
    const leading = match[1] ?? "";
    const mention = match[2] ?? "";
    const mentionStart = match.index + leading.length;
    if (!nodes) nodes = [];
    if (mentionStart > lastIndex) {
      nodes.push({ type: "text", value: value.slice(lastIndex, mentionStart) });
    }
    nodes.push({
      type: "channelMention",
      data: {
        hName: "span",
        hProperties: {
          className: ["font-medium", "text-blue-600", "dark:text-blue-400"],
        },
      },
      children: [{ type: "text", value: mention }],
    });
    lastIndex = mentionStart + mention.length;
  }

  if (!nodes) return null;
  if (lastIndex < value.length) {
    nodes.push({ type: "text", value: value.slice(lastIndex) });
  }
  return nodes;
}

function walkMentions(node: MdastNode): void {
  if (!node.children || SKIP_MENTION_PARENTS.has(node.type)) return;
  const nextChildren: MdastNode[] = [];
  let changed = false;
  for (const child of node.children) {
    if (child.type === "text" && typeof child.value === "string" && child.value.includes("@")) {
      const split = splitTextMentions(child.value);
      if (split) {
        nextChildren.push(...split);
        changed = true;
        continue;
      }
    }
    walkMentions(child);
    nextChildren.push(child);
  }
  if (changed) {
    node.children = nextChildren;
  }
}

function remarkChannelMentions() {
  return (tree: MdastNode) => {
    walkMentions(tree);
  };
}

const CHANNEL_MD_PLUGINS = [...CHAT_MD_PLUGINS, remarkChannelMentions];

/** Renders channel message Markdown with plain semantic-blue `@` mention highlights. */
export function ChannelMessageBody({
  body,
  className = "",
}: {
  body: string;
  className?: string;
}) {
  if (body.trim() === "") return null;
  return (
    <div className={`${MD_CLASS} ${MD_TABLE_CLASS} leading-[1.7] text-foreground ${className}`}>
      <Markdown
        remarkPlugins={CHANNEL_MD_PLUGINS}
        components={mdComponents}
        urlTransform={chatUrlTransform}
      >
        {body}
      </Markdown>
    </div>
  );
}
