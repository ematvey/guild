// Unified `@` and `#` entity autocomplete (Agents, People, Projects, Spaces,
// Channels) and Markdown message body renderer with interactive entity cards
// and in-app SPA links for channels.

import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type ComponentPropsWithoutRef,
  type KeyboardEvent,
  type ReactNode,
  type RefObject,
} from "react";
import type { Components } from "react-markdown";
import {
  Activity01Icon,
  BubbleChatIcon,
  Calendar03Icon,
  DashboardSquare01Icon,
  File01Icon,
  Folder01Icon,
  HashtagIcon,
  InboxIcon,
  KanbanIcon,
  Layers01Icon,
  LockIcon,
  PackageIcon,
  Plug01Icon,
  Robot01Icon,
  Settings01Icon,
  Task01Icon,
} from "@hugeicons/core-free-icons";
import { Icon, type IconData } from "@guild/ui/components/icon";
import { Avatar } from "@guild/ui/components/avatar";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import type { WorkProfile } from "@guild/wire/rest";
import { listChannelMembers, type ChannelMember, type ChannelSummary } from "../../lib/api/channels";
import { listAccessPeople } from "../access/access-api";
import {
  CHAT_MD_PLUGINS,
  INLINE_ENTITY_ICON_CLASS,
  INLINE_ENTITY_LINK_CLASS,
  MessageMarkdown,
  mdComponents,
  navigateInternalGuildPath,
  parseInternalGuildPath,
} from "../markdown";
import { useSpaces } from "../spaces/spaces-store";
import { projectsStore } from "../thread/chat-stores";
import { isImeEnter } from "../thread/route";
import { useWorkProfiles } from "../thread/work-profiles-store";
import { useChannelList } from "./channels-store";

export type ChannelMentionKind = "agent" | "person" | "broadcast" | "project" | "space" | "channel";

export interface ChannelMentionOption {
  id: string;
  kind: ChannelMentionKind;
  label: string;
  /** Exact text inserted when selected (including trailing space). */
  insertText: string;
  /** Canonical internal Guild path for project/space tags (resolved to a Markdown link on send). */
  entityPath?: string;
  handle?: string;
  secondary?: string;
  avatarUrl?: string | null;
  isPrivate?: boolean;
}

export interface EntityTagTarget {
  label: string;
  path: string;
  /** Optional alternate handles (e.g. agent slug) that also resolve to this mention object. */
  aliases?: string[];
}

/**
 * Replaces inline `@Agent`, `@Person`, `@Project`, and `@Space` tags in outgoing
 * composer text with canonical inline Markdown objects:
 * - Mentions (`/mention/...`): `[@Display Name](/mention/agent/<id>)`
 * - Entities (`/project/...`, `/spaces/...`): `[Label](/project/<id>)`
 * Leaves code blocks, inline code, and emails untouched.
 */
export function resolveComposerEntityTags(text: string, entities: EntityTagTarget[]): string {
  if (!text || entities.length === 0) return text;

  const lookup = new Map<string, EntityTagTarget>();
  for (const entity of entities) {
    const label = entity.label.trim();
    if (!label || !entity.path) continue;
    const entry: EntityTagTarget = { label, path: entity.path };
    const key = label.toLowerCase();
    if (!lookup.has(key)) lookup.set(key, entry);
    for (const alias of entity.aliases ?? []) {
      const clean = alias.trim();
      if (!clean) continue;
      const aKey = clean.toLowerCase();
      if (!lookup.has(aKey)) lookup.set(aKey, entry);
    }
  }
  const sortedKeys = Array.from(lookup.keys()).sort((a, b) => b.length - a.length);
  if (sortedKeys.length === 0) return text;

  const escapeRe = (s: string) => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  const namesPattern = sortedKeys.map(escapeRe).join("|");
  const tagRe = new RegExp(`(^|[\\s(])@(${namesPattern})(?=$|[\\s.,!?:;)\\]])`, "gi");

  const replacePlain = (segment: string) =>
    segment.replace(tagRe, (full, leading: string, matched: string) => {
      const target = lookup.get(matched.toLowerCase());
      if (!target) return full;
      const isMention = target.path.startsWith("/mention/");
      const prefix = isMention ? "@" : "";
      return `${leading}[${prefix}${escapeMarkdownLabel(target.label)}](${target.path})`;
    });

  // Skip fenced code blocks (```...```) and inline code (`...`).
  const codeRe = /```[\s\S]*?```|`[^`\n]+`/g;
  let out = "";
  let cursor = 0;
  let m: RegExpExecArray | null;
  while ((m = codeRe.exec(text)) !== null) {
    if (m.index > cursor) out += replacePlain(text.slice(cursor, m.index));
    out += m[0];
    cursor = m.index + m[0].length;
  }
  if (cursor < text.length) out += replacePlain(text.slice(cursor));
  return out;
}

export interface MentionTrigger {
  kind: "@" | "#";
  start: number;
  query: string;
}

/** Finds an active `@query` or `#query` trigger token ending at `cursor` in `text`. */
export function findMentionTrigger(text: string, cursor: number): MentionTrigger | null {
  const before = text.slice(0, cursor);
  const match = /(^|\s)([@#])([^\s@#]*)$/.exec(before);
  if (!match) return null;
  const kind = match[2] as "@" | "#";
  const query = match[3] ?? "";
  const start = cursor - query.length - 1;
  return { kind, start, query };
}

/** Formats a channel member's insertable `@` handle. */
export function memberMentionHandle(member: Pick<ChannelMember, "id" | "label" | "email">): string {
  const label = member.label.trim();
  if (label) return label;
  const local = member.email.split("@")[0]?.trim();
  return local || member.id;
}

/** Escapes brackets in a Markdown link label so `[label](url)` stays valid. */
function escapeMarkdownLabel(label: string): string {
  return label.replace(/[\[\]]/g, "\\$&");
}

/** Performs an in-app SPA navigation by updating history and notifying the route hook. */
export function navigateInternalPath(path: string): void {
  navigateInternalGuildPath(path);
}

/** Loads channel members with fallback to org access people when needed. */
export function useChannelMentionPeople(channelId: string | null): ChannelMember[] {
  const [members, setMembers] = useState<ChannelMember[]>([]);

  useEffect(() => {
    let cancelled = false;
    const loadFallback = async () => {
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
    };

    if (!channelId) {
      void loadFallback();
      return () => {
        cancelled = true;
      };
    }

    void listChannelMembers(channelId)
      .then(async (list) => {
        if (cancelled) return;
        if (list.length > 0) {
          setMembers(list);
          return;
        }
        await loadFallback();
      })
      .catch(async () => {
        if (cancelled) return;
        await loadFallback();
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
  people: ChannelMember[];
  activeIndex: number;
  setActiveIndex: (index: number) => void;
  selectOption: (option: ChannelMentionOption) => void;
  insertMentionHandle: (handle: string) => void;
  triggerMention: () => void;
  triggerChannelReference: () => void;
  handleKeyDown: (event: KeyboardEvent<HTMLTextAreaElement>) => boolean;
  resetDismissed: () => void;
  resolveOutgoingBody: (text: string) => string;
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
  const projects = projectsStore.use();
  const { spaces } = useSpaces();
  const channels = useChannelList();
  const [activeIndex, setActiveIndex] = useState(0);
  const [dismissedAt, setDismissedAt] = useState<number | null>(null);
  const pickedEntitiesRef = useRef<Map<string, EntityTagTarget>>(new Map());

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

    if (trigger.kind === "#") {
      const channelOpts: ChannelMentionOption[] = [];
      for (const ch of channels ?? []) {
        if (ch.archived) continue;
        if (
          q === "" ||
          ch.name.toLowerCase().includes(q) ||
          ch.topic.toLowerCase().includes(q)
        ) {
          const memberLabel = `${ch.member_count} ${ch.member_count === 1 ? "member" : "members"}`;
          channelOpts.push({
            id: `channel:${ch.id}`,
            kind: "channel",
            label: ch.name,
            insertText: `#${ch.name} `,
            secondary: ch.topic.trim() || memberLabel,
            isPrivate: ch.visibility === "private",
          });
        }
      }
      return channelOpts.slice(0, 10);
    }

    const agents: ChannelMentionOption[] = [];
    for (const p of profiles) {
      const handle = p.slug || p.label;
      const display = p.label.trim() || handle;
      if (
        q === "" ||
        display.toLowerCase().includes(q) ||
        handle.toLowerCase().includes(q) ||
        p.description.toLowerCase().includes(q)
      ) {
        agents.push({
          id: `agent:${p.id}`,
          kind: "agent",
          label: display,
          handle,
          insertText: `@${display} `,
          entityPath: `/mention/agent/${encodeURIComponent(p.id)}`,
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
          insertText: `@${handle} `,
          entityPath: `/mention/person/${encodeURIComponent(person.id)}`,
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

    const projectOpts: ChannelMentionOption[] = [];
    for (const proj of projects ?? []) {
      const desc = proj.description?.trim() ?? "";
      if (
        q === "" ||
        proj.name.toLowerCase().includes(q) ||
        desc.toLowerCase().includes(q)
      ) {
        projectOpts.push({
          id: `project:${proj.id}`,
          kind: "project",
          label: proj.name,
          insertText: `@${proj.name} `,
          entityPath: `/project/${encodeURIComponent(proj.id)}`,
          secondary: desc || undefined,
        });
      }
    }

    const spaceOpts: ChannelMentionOption[] = [];
    for (const space of spaces) {
      const desc = space.description?.trim() ?? "";
      if (
        q === "" ||
        space.name.toLowerCase().includes(q) ||
        desc.toLowerCase().includes(q)
      ) {
        spaceOpts.push({
          id: `space:${space.id}`,
          kind: "space",
          label: space.name,
          insertText: `@${space.name} `,
          entityPath: `/spaces/${encodeURIComponent(space.id)}`,
          secondary:
            desc ||
            `${space.document_count} ${space.document_count === 1 ? "document" : "documents"}`,
        });
      }
    }

    const broadcastOpts: ChannelMentionOption[] = [];
    if (channelId) {
      if (q === "" || "channel".includes(q) || "everyone".includes(q)) {
        broadcastOpts.push({
          id: "broadcast:channel",
          kind: "broadcast",
          label: "@channel",
          handle: "channel",
          insertText: "@channel ",
          secondary: "Notify everyone in this channel",
        });
      }
      if (q === "" || "here".includes(q) || "active".includes(q)) {
        broadcastOpts.push({
          id: "broadcast:here",
          kind: "broadcast",
          label: "@here",
          handle: "here",
          insertText: "@here ",
          secondary: "Notify active members in this channel",
        });
      }
    }

    if (q === "") {
      return [
        ...agents.slice(0, 4),
        ...members.slice(0, 4),
        ...broadcastOpts,
        ...projectOpts.slice(0, 3),
        ...spaceOpts.slice(0, 3),
      ];
    }
    return [
      ...agents.slice(0, 4),
      ...members.slice(0, 4),
      ...broadcastOpts,
      ...projectOpts.slice(0, 4),
      ...spaceOpts.slice(0, 4),
    ].slice(0, 12);
  }, [trigger, channelId, profiles, people, projects, spaces, channels]);

  useEffect(() => {
    setActiveIndex(0);
  }, [trigger?.kind, trigger?.query, options.length]);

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
      if (option.entityPath) {
        pickedEntitiesRef.current.set(option.label.toLowerCase(), {
          label: option.label,
          path: option.entityPath,
        });
      }
      const inserted = option.insertText;
      const nextDraft = draft.slice(0, trigger.start) + inserted + draft.slice(cursorPos);
      const nextCursor = trigger.start + inserted.length;
      setDraft(nextDraft);
      setCursorPos(nextCursor);
      setDismissedAt(null);
      focusAndResize(nextCursor);
    },
    [trigger, draft, cursorPos, setDraft, setCursorPos, focusAndResize],
  );

  const resolveOutgoingBody = useCallback(
    (text: string): string => {
      const targets: EntityTagTarget[] = [
        ...pickedEntitiesRef.current.values(),
        ...profiles.map((p) => ({
          label: p.label.trim() || p.slug,
          path: `/mention/agent/${encodeURIComponent(p.id)}`,
          aliases: p.slug ? [p.slug] : undefined,
        })),
        ...people.map((person) => ({
          label: memberMentionHandle(person),
          path: `/mention/person/${encodeURIComponent(person.id)}`,
        })),
        ...(projects ?? []).map((p) => ({
          label: p.name,
          path: `/project/${encodeURIComponent(p.id)}`,
        })),
        ...spaces.map((s) => ({
          label: s.name,
          path: `/spaces/${encodeURIComponent(s.id)}`,
        })),
      ];
      return resolveComposerEntityTags(text, targets);
    },
    [profiles, people, projects, spaces],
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

  const insertTriggerChar = useCallback(
    (char: "@" | "#") => {
      const el = textareaRef.current;
      const pos = el ? (el.selectionStart ?? draft.length) : draft.length;
      const before = draft.slice(0, pos);
      const after = draft.slice(pos);
      const needsSpaceBefore = before.length > 0 && !/\s$/.test(before);
      const inserted = `${needsSpaceBefore ? " " : ""}${char}`;
      const nextDraft = before + inserted + after;
      const nextCursor = before.length + inserted.length;
      setDraft(nextDraft);
      setCursorPos(nextCursor);
      setDismissedAt(null);
      focusAndResize(nextCursor);
    },
    [draft, setDraft, setCursorPos, textareaRef, focusAndResize],
  );

  const triggerMention = useCallback(() => insertTriggerChar("@"), [insertTriggerChar]);
  const triggerChannelReference = useCallback(() => insertTriggerChar("#"), [insertTriggerChar]);

  const allMentionEntityNames = useMemo(
    () => [
      ...Array.from(pickedEntitiesRef.current.values()).map((e) => e.label),
      ...profiles.map((p) => p.label),
      ...people.map((m) => memberMentionHandle(m)),
      ...(projects ?? []).map((p) => p.name),
      ...spaces.map((s) => s.name),
    ],
    [profiles, people, projects, spaces],
  );

  const handleKeyDown = useCallback(
    (event: KeyboardEvent<HTMLTextAreaElement>): boolean => {
      if (trigger && options.length > 0) {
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
      }

      // Slack-style atomic inline mention deletion: Backspace or Delete removes
      // the entire multi-word mention object in one keystroke.
      if ((event.key === "Backspace" || event.key === "Delete") && !event.metaKey && !event.ctrlKey && !event.altKey) {
        const el = event.currentTarget;
        const start = el.selectionStart ?? cursorPos;
        const end = el.selectionEnd ?? cursorPos;
        if (start === end) {
          const spans = findComposerHighlightSpans(draft, profiles, people, channels, allMentionEntityNames);
          const hit = spans.find((s) =>
            event.key === "Backspace"
              ? start > s.start && start <= s.end
              : start >= s.start && start < s.end,
          );
          if (hit) {
            event.preventDefault();
            // Also trim a single trailing space right after the mention if present.
            const delEnd = draft[hit.end] === " " ? hit.end + 1 : hit.end;
            const nextDraft = draft.slice(0, hit.start) + draft.slice(delEnd);
            setDraft(nextDraft);
            setCursorPos(hit.start);
            focusAndResize(hit.start);
            return true;
          }
        }
      }
      return false;
    },
    [trigger, options, activeIndex, selectOption, cursorPos, draft, profiles, people, channels, allMentionEntityNames, setDraft, setCursorPos, focusAndResize],
  );

  const resetDismissed = useCallback(() => {
    setDismissedAt(null);
  }, []);

  return {
    isOpen: trigger !== null && options.length > 0,
    options,
    people,
    activeIndex,
    setActiveIndex,
    selectOption,
    insertMentionHandle,
    triggerMention,
    triggerChannelReference,
    handleKeyDown,
    resetDismissed,
    resolveOutgoingBody,
  };
}

const SECTION_LABELS: Record<ChannelMentionKind, string> = {
  agent: "Agents",
  person: "People",
  broadcast: "Notify",
  project: "Projects",
  space: "Spaces",
  channel: "Channels",
};

function OptionLeadingIcon({ option }: { option: ChannelMentionOption }) {
  if (option.kind === "person") {
    return (
      <Avatar
        src={option.avatarUrl}
        name={option.label}
        className="size-5 shrink-0 text-3xs"
      />
    );
  }
  const icon =
    option.kind === "agent"
      ? Robot01Icon
      : option.kind === "broadcast"
        ? HashtagIcon
        : option.kind === "project"
          ? Folder01Icon
          : option.kind === "space"
            ? Layers01Icon
            : option.isPrivate
              ? LockIcon
              : HashtagIcon;
  return (
    <span className="flex size-5 shrink-0 items-center justify-center rounded bg-muted text-muted-foreground">
      <Icon icon={icon} className="size-3" aria-hidden="true" />
    </span>
  );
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
  const listRef = useRef<HTMLDivElement | null>(null);
  const [maxHeight, setMaxHeight] = useState<number>(220);

  useLayoutEffect(() => {
    if (!open) return;

    const updateMaxHeight = () => {
      const el = listRef.current;
      const anchor = el?.parentElement;
      if (!anchor) return;
      const anchorTop = anchor.getBoundingClientRect().top;
      const container = anchor.closest("section, aside, main");
      const header = container?.querySelector("header");
      const headerBottom = header ? header.getBoundingClientRect().bottom : 0;
      const viewportTop = (window.visualViewport?.offsetTop ?? 0) + 8;
      const ceiling = Math.max(headerBottom + 8, viewportTop);
      const available = Math.floor(anchorTop - ceiling - 8);
      setMaxHeight(Math.max(88, Math.min(220, available)));
    };

    updateMaxHeight();
    window.addEventListener("resize", updateMaxHeight);
    window.visualViewport?.addEventListener("resize", updateMaxHeight);
    window.visualViewport?.addEventListener("scroll", updateMaxHeight);
    return () => {
      window.removeEventListener("resize", updateMaxHeight);
      window.visualViewport?.removeEventListener("resize", updateMaxHeight);
      window.visualViewport?.removeEventListener("scroll", updateMaxHeight);
    };
  }, [open, options.length]);

  useEffect(() => {
    if (!open) return;
    const activeEl = listRef.current?.querySelector<HTMLElement>('[aria-selected="true"]');
    activeEl?.scrollIntoView({ block: "nearest" });
  }, [open, activeIndex]);

  if (!open || options.length === 0) return null;

  return (
    <div
      ref={listRef}
      data-scrollable
      role="listbox"
      aria-label="Mention an agent, person, project, space, or channel"
      style={{ maxHeight: `${maxHeight}px` }}
      className="absolute bottom-full left-0 z-50 mb-1.5 w-64 max-w-[calc(100vw-2.5rem)] touch-pan-y overflow-y-auto overscroll-contain rounded-lg border border-border bg-card py-1 text-card-foreground shadow-lg"
    >
      {options.map((option, idx) => {
        const showHeader = idx === 0 || options[idx - 1]?.kind !== option.kind;
        return (
          <div key={option.id}>
            {showHeader && (
              <div
                className={`px-2.5 pb-0.5 text-3xs font-medium text-muted-foreground ${
                  idx > 0 ? "pt-1.5" : "pt-0.5"
                }`}
              >
                {SECTION_LABELS[option.kind]}
              </div>
            )}
            <button
              type="button"
              role="option"
              aria-selected={idx === activeIndex}
              title={option.secondary ? `${option.label} — ${option.secondary}` : option.label}
              onMouseDown={(e) => {
                // Keep focus on the composer textarea so keyboard navigation and
                // selection work without dismissing the mobile keyboard.
                e.preventDefault();
              }}
              onClick={() => onSelect(option)}
              onMouseEnter={() => onHoverIndex(idx)}
              className={`flex w-full items-center gap-2 px-2.5 py-1 text-left text-xs transition-colors ${
                idx === activeIndex ? "bg-accent text-accent-foreground" : "hover:bg-accent/60"
              }`}
            >
              <OptionLeadingIcon option={option} />
              <FadeText as="span" className="min-w-0 flex-1 font-medium text-foreground">
                {option.label}
              </FadeText>
            </button>
          </div>
        );
      })}
    </div>
  );
}

// --- Markdown body with interactive `@` mentions, `#` channel refs, and internal links ---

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
// Matches `@mention` or `#channel` only at start of string or after whitespace,
// never inside email addresses (`user@example.com`) and without swallowing trailing punctuation.
const ENTITY_TOKEN_RE = /(^|\s)([@#][\p{L}\p{N}](?:[\p{L}\p{N}_-]*|\.(?=[\p{L}\p{N}_-]))*)/gu;

function splitTextEntities(value: string): MdastNode[] | null {
  ENTITY_TOKEN_RE.lastIndex = 0;
  let match: RegExpExecArray | null;
  let lastIndex = 0;
  let nodes: MdastNode[] | null = null;

  while ((match = ENTITY_TOKEN_RE.exec(value)) !== null) {
    const leading = match[1] ?? "";
    const token = match[2] ?? "";
    const tokenStart = match.index + leading.length;
    const isMention = token.startsWith("@");
    const identifier = token.slice(1);
    if (!nodes) nodes = [];
    if (tokenStart > lastIndex) {
      nodes.push({ type: "text", value: value.slice(lastIndex, tokenStart) });
    }
    nodes.push({
      type: isMention ? "channelMention" : "channelReference",
      data: {
        hName: "span",
        hProperties: isMention
          ? { "data-channel-mention": identifier }
          : { "data-channel-ref": identifier },
      },
      children: [{ type: "text", value: token }],
    });
    lastIndex = tokenStart + token.length;
  }

  if (!nodes) return null;
  if (lastIndex < value.length) {
    nodes.push({ type: "text", value: value.slice(lastIndex) });
  }
  return nodes;
}

function walkEntities(node: MdastNode): void {
  if (!node.children || SKIP_MENTION_PARENTS.has(node.type)) return;
  const nextChildren: MdastNode[] = [];
  let changed = false;
  for (const child of node.children) {
    if (
      child.type === "text" &&
      typeof child.value === "string" &&
      (child.value.includes("@") || child.value.includes("#"))
    ) {
      const split = splitTextEntities(child.value);
      if (split) {
        nextChildren.push(...split);
        changed = true;
        continue;
      }
    }
    walkEntities(child);
    nextChildren.push(child);
  }
  if (changed) {
    node.children = nextChildren;
  }
}

function remarkChannelEntities() {
  return (tree: MdastNode) => {
    walkEntities(tree);
  };
}

const CHANNEL_MD_PLUGINS = [...CHAT_MD_PLUGINS, remarkChannelEntities];

export type InternalGuildLinkKind =
  | "project"
  | "space"
  | "space_doc"
  | "channel"
  | "app"
  | "task"
  | "board"
  | "thread"
  | "agent"
  | "skill"
  | "routine"
  | "attention"
  | "connection"
  | "activity"
  | "settings";

export interface InternalGuildLink {
  path: string;
  kind: InternalGuildLinkKind;
}

const SPACE_DOC_RE = /^\/spaces\/[^/]+\/doc\/[^/]+\/?$/i;
const PROJECT_DOC_RE = /^\/project\/[^/]+\/workspace\/doc\/[^/]+\/?$/i;
const SPACE_RE = /^\/spaces(?:\/.*)?$/i;
const PROJECT_RE = /^\/project\/[^/]+(?:\/.*)?$/i;
const PROJECTS_RE = /^\/projects(?:\/.*)?$/i;
const CHANNEL_RE = /^\/channels(?:\/.*)?$/i;
const APP_RE = /^\/apps(?:\/.*)?$/i;
const BOARD_TASK_RE = /^\/boards\/[^/]+\/tasks\/[^/]+\/?$/i;
const BOARD_RE = /^\/boards(?:\/.*)?$/i;
const TASK_RE = /^\/(?:task\/[^/]+|tasks|work)(?:\/.*)?$/i;
const THREAD_RE = /^\/(?:thread\/[^/]+|chats)(?:\/.*)?$/i;
const AGENT_RE = /^\/agents(?:\/.*)?$/i;
const SKILL_RE = /^\/skills(?:\/.*)?$/i;
const ROUTINE_RE = /^\/routines(?:\/.*)?$/i;
const ATTENTION_RE = /^\/(?:attention|inbox)(?:\/.*)?$/i;
const CONNECTION_RE = /^\/connections(?:\/.*)?$/i;
const ACTIVITY_RE = /^\/(?:activity|runs|traces)(?:\/.*)?$/i;

/** Parses an internal Guild pathname or same-origin URL for SPA navigation. */
export function parseInternalGuildLink(href: string | undefined): InternalGuildLink | null {
  const path = parseInternalGuildPath(href);
  if (path === null) return null;
  let pathname: string;
  try {
    pathname = new URL(path, "https://guild.invalid").pathname;
  } catch {
    return null;
  }

  if (SPACE_DOC_RE.test(pathname) || PROJECT_DOC_RE.test(pathname)) {
    return { path, kind: "space_doc" };
  }
  if (SPACE_RE.test(pathname)) {
    return { path, kind: "space" };
  }
  if (PROJECT_RE.test(pathname) || PROJECTS_RE.test(pathname)) {
    return { path, kind: "project" };
  }
  if (CHANNEL_RE.test(pathname)) {
    return { path, kind: "channel" };
  }
  if (APP_RE.test(pathname)) {
    return { path, kind: "app" };
  }
  if (BOARD_TASK_RE.test(pathname) || TASK_RE.test(pathname)) {
    return { path, kind: "task" };
  }
  if (BOARD_RE.test(pathname)) {
    return { path, kind: "board" };
  }
  if (THREAD_RE.test(pathname)) {
    return { path, kind: "thread" };
  }
  if (AGENT_RE.test(pathname)) {
    return { path, kind: "agent" };
  }
  if (SKILL_RE.test(pathname)) {
    return { path, kind: "skill" };
  }
  if (ROUTINE_RE.test(pathname)) {
    return { path, kind: "routine" };
  }
  if (ATTENTION_RE.test(pathname)) {
    return { path, kind: "attention" };
  }
  if (CONNECTION_RE.test(pathname)) {
    return { path, kind: "connection" };
  }
  if (ACTIVITY_RE.test(pathname)) {
    return { path, kind: "activity" };
  }
  return { path, kind: "settings" };
}

const INTERNAL_LINK_ICONS: Record<InternalGuildLinkKind, IconData> = {
  project: Folder01Icon,
  space: Layers01Icon,
  space_doc: File01Icon,
  channel: HashtagIcon,
  app: DashboardSquare01Icon,
  task: Task01Icon,
  board: KanbanIcon,
  thread: BubbleChatIcon,
  agent: Robot01Icon,
  skill: PackageIcon,
  routine: Calendar03Icon,
  attention: InboxIcon,
  connection: Plug01Icon,
  activity: Activity01Icon,
  settings: Settings01Icon,
};

function AgentMentionCard({
  profile,
  rawText,
  onMention,
  triggerClassName,
}: {
  profile: Pick<WorkProfile, "id" | "slug" | "label" | "description">;
  rawText: string;
  onMention?: (handle: string) => void;
  triggerClassName?: string;
}) {
  const [open, setOpen] = useState(false);
  const slug = profile.slug || profile.label;
  const description = profile.description.trim();

  return (
    <DropdownMenu open={open} onOpenChange={setOpen}>
      <DropdownMenuTrigger asChild>
        <button
          type="button"
          data-entity-kind="agent"
          data-entity-slug={slug}
          className={triggerClassName ?? INLINE_ENTITY_LINK_CLASS}
        >
          {rawText}
        </button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="start" className="w-72 p-3">
        <div className="flex items-start gap-2.5">
          <span className="flex size-8 shrink-0 items-center justify-center rounded-md bg-blue-500/10 text-blue-600 dark:bg-blue-400/15 dark:text-blue-400">
            <Icon icon={Robot01Icon} className="size-4" aria-hidden="true" />
          </span>
          <div className="min-w-0 flex-1">
            <FadeText as="div" className="text-sm font-semibold text-foreground">
              {profile.label}
            </FadeText>
            <FadeText as="div" className="text-xs text-muted-foreground">
              @{slug}
            </FadeText>
          </div>
        </div>
        {description && (
          <p className="mt-2 text-xs leading-relaxed text-muted-foreground">{description}</p>
        )}
        {onMention && (
          <Button
            type="button"
            variant="secondary"
            size="sm"
            onClick={() => {
              onMention(slug);
              setOpen(false);
            }}
            className="mt-2.5 w-full"
          >
            Mention @{slug}
          </Button>
        )}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

function PersonMentionCard({
  member,
  rawText,
  onMention,
  triggerClassName,
}: {
  member: ChannelMember;
  rawText: string;
  onMention?: (handle: string) => void;
  triggerClassName?: string;
}) {
  const [open, setOpen] = useState(false);
  const display = member.label.trim() || member.email || member.id;
  const handle = memberMentionHandle(member);
  const roleLabel = member.access_level === "owner" ? "Owner" : "Member";

  return (
    <DropdownMenu open={open} onOpenChange={setOpen}>
      <DropdownMenuTrigger asChild>
        <button
          type="button"
          data-entity-kind="person"
          data-entity-id={member.id}
          className={triggerClassName ?? INLINE_ENTITY_LINK_CLASS}
        >
          {rawText}
        </button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="start" className="w-72 p-3">
        <div className="flex items-start gap-2.5">
          <Avatar
            src={member.avatar_url}
            name={display}
            email={member.email}
            className="size-9 shrink-0 text-xs"
          />
          <div className="min-w-0 flex-1">
            <FadeText as="div" className="text-sm font-semibold text-foreground">
              {display}
            </FadeText>
            {member.email && member.email !== display && (
              <FadeText as="div" className="text-xs text-muted-foreground">
                {member.email}
              </FadeText>
            )}
            <div className="mt-0.5 text-xs text-muted-foreground">{roleLabel}</div>
          </div>
        </div>
        {onMention && (
          <Button
            type="button"
            variant="secondary"
            size="sm"
            onClick={() => {
              onMention(handle);
              setOpen(false);
            }}
            className="mt-2.5 w-full"
          >
            Mention
          </Button>
        )}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

function findMatchingProfile(profiles: WorkProfile[], handle: string): WorkProfile | undefined {
  const lower = handle.toLowerCase();
  return profiles.find(
    (p) => p.slug.toLowerCase() === lower || p.label.toLowerCase() === lower,
  );
}

function findMatchingMember(members: ChannelMember[], handle: string): ChannelMember | undefined {
  const lower = handle.toLowerCase();
  return members.find((m) => {
    const email = m.email.trim().toLowerCase();
    const local = email.split("@")[0] ?? "";
    return (
      memberMentionHandle(m).toLowerCase() === lower ||
      m.label.trim().toLowerCase() === lower ||
      (email !== "" && email === lower) ||
      (local !== "" && local === lower)
    );
  });
}

function findMatchingChannel(channels: ChannelSummary[] | null, name: string): ChannelSummary | undefined {
  if (!channels) return undefined;
  const lower = name.toLowerCase();
  return channels.find((c) => !c.archived && c.name.toLowerCase() === lower);
}

/** Interactive author name on a channel message or reply — opens the Agent Card or Person Card on click. */
export function ChannelAuthorTrigger({
  authorLabel,
  authorUserId,
  authorProfileId,
  authorAvatarUrl,
  members = [],
  onMention,
  className = "text-sm font-semibold",
}: {
  authorLabel: string;
  authorUserId: string | null;
  authorProfileId?: string | null;
  authorAvatarUrl?: string | null;
  members?: ChannelMember[];
  onMention?: (handle: string) => void;
  className?: string;
}) {
  const { profiles } = useWorkProfiles();

  if (authorProfileId) {
    const profile =
      profiles.find((p) => p.id === authorProfileId) ??
      findMatchingProfile(profiles, authorLabel) ?? {
        id: authorProfileId,
        slug: authorLabel.toLowerCase().replace(/\s+/g, "-"),
        label: authorLabel,
        description: "",
        is_default: false,
      };
    return (
      <AgentMentionCard
        profile={profile}
        rawText={authorLabel}
        onMention={onMention}
        triggerClassName={`inline cursor-pointer ${className} text-foreground hover:underline focus:outline-none`}
      />
    );
  }

  const member =
    (authorUserId ? members.find((m) => m.id === authorUserId) : undefined) ??
    findMatchingMember(members, authorLabel) ?? {
      id: authorUserId ?? authorLabel,
      label: authorLabel,
      email: "",
      avatar_url: authorAvatarUrl ?? null,
      access_level: "read" as const,
    };

  return (
    <PersonMentionCard
      member={member}
      rawText={authorLabel}
      onMention={onMention}
      triggerClassName={`inline cursor-pointer ${className} text-foreground hover:underline focus:outline-none`}
    />
  );
}

export interface ChannelMessageBodyProps {
  body: string;
  className?: string;
  members?: ChannelMember[];
  onNavigatePath?: (path: string) => void;
  onMention?: (handle: string) => void;
  onOpenTask?: (taskId: string) => void;
}

const MENTION_OBJECT_RE = /^\/mention\/(agent|person)\/([^/?#]+)$/i;
const TASK_LINK_RE = /^\/task\/([^/?#]+)\/?$/i;
const TASK_REF_LABEL_RE = /^((?:[A-Z][A-Z0-9]*-\d+|#\d+))(?:\s+([\s\S]+))?$/;

function parseMentionObjectHref(href: string | undefined): { kind: "agent" | "person"; id: string } | null {
  if (!href) return null;
  const m = MENTION_OBJECT_RE.exec(href.trim());
  if (!m) return null;
  return {
    kind: m[1].toLowerCase() as "agent" | "person",
    id: decodeURIComponent(m[2]),
  };
}

interface ParsedTaskLink {
  taskId: string;
  hash: string;
}

function parseTaskLinkHref(href: string | undefined): ParsedTaskLink | null {
  if (!href) return null;
  const trimmed = href.trim();
  let url: URL;
  if (trimmed.startsWith("/") && !trimmed.startsWith("//")) {
    try {
      url = new URL(trimmed, "https://guild.invalid");
    } catch {
      return null;
    }
  } else if (/^https?:\/\//i.test(trimmed)) {
    try {
      url = new URL(trimmed);
    } catch {
      return null;
    }
    if (typeof window !== "undefined" && window.location?.origin && url.origin !== window.location.origin) {
      return null;
    }
  } else {
    return null;
  }
  const m = TASK_LINK_RE.exec(url.pathname);
  if (!m) return null;
  let taskId = m[1]!;
  try {
    taskId = decodeURIComponent(taskId);
  } catch {
    // Keep raw segment if escape is malformed.
  }
  return { taskId, hash: url.hash };
}

function extractLinkText(children: ReactNode): string {
  if (typeof children === "string" || typeof children === "number") {
    return String(children);
  }
  if (Array.isArray(children)) {
    return children.map(extractLinkText).join("");
  }
  return "";
}

const INLINE_MENTION_LINK_CLASS = INLINE_ENTITY_LINK_CLASS;

/** Renders channel message Markdown with interactive `@` mentions, `#` channel links, and SPA internal links. */
export function ChannelMessageBody({
  body,
  className = "",
  members = [],
  onNavigatePath,
  onMention,
  onOpenTask,
}: ChannelMessageBodyProps) {
  const { profiles } = useWorkProfiles();
  const channels = useChannelList();
  const navigate = onNavigatePath ?? navigateInternalPath;

  const components = useMemo<Components>(() => {
    const DefaultAnchor = mdComponents.a;
    return {
      ...mdComponents,
      a: ({ node, href, children, ...rest }: ComponentPropsWithoutRef<"a"> & { node?: unknown }) => {
        const taskRef = parseTaskLinkHref(href);
        if (taskRef !== null) {
          const { taskId: taskRefId, hash: taskHash } = taskRef;
          const rawLabel = extractLinkText(children).trim();
          const keyMatch = rawLabel ? TASK_REF_LABEL_RE.exec(rawLabel) : null;
          const taskKey = keyMatch ? keyMatch[1] : null;
          const taskTitle = keyMatch ? (keyMatch[2]?.trim() ?? "") : rawLabel;
          const fallbackPath = `/tasks/${encodeURIComponent(taskRefId)}${taskHash}`;
          return (
            <a
              {...rest}
              href={fallbackPath}
              data-task-ref={taskRefId}
              onClick={(e) => {
                if (!e.metaKey && !e.ctrlKey && !e.shiftKey && !e.altKey && e.button === 0) {
                  e.preventDefault();
                  if (onOpenTask && !taskHash) {
                    onOpenTask(taskRefId);
                  } else {
                    navigate(fallbackPath);
                  }
                }
              }}
              className={INLINE_ENTITY_LINK_CLASS}
            >
              <Icon
                icon={Task01Icon}
                className={INLINE_ENTITY_ICON_CLASS}
                aria-hidden="true"
              />
              {taskKey && (
                <span
                  className={`font-mono text-[0.9em] tabular-nums ${
                    taskTitle ? "mr-1 text-muted-foreground" : "text-foreground"
                  }`}
                >
                  {taskKey}
                </span>
              )}
              {taskTitle ? (
                <span>{taskTitle}</span>
              ) : !taskKey ? (
                <span>{children}</span>
              ) : null}
            </a>
          );
        }
        const mentionObj = parseMentionObjectHref(href);
        if (mentionObj !== null) {
          const rawLabel =
            typeof children === "string"
              ? children
              : Array.isArray(children)
                ? children.map((c) => (typeof c === "string" ? c : "")).join("")
                : "";
          const display = rawLabel.startsWith("@") ? rawLabel : `@${rawLabel}`;
          if (mentionObj.kind === "agent") {
            const profile =
              profiles.find((p) => p.id === mentionObj.id) ?? {
                id: mentionObj.id,
                slug: display.replace(/^@/, "").toLowerCase().replace(/\s+/g, "-"),
                label: display.replace(/^@/, ""),
                description: "",
              };
            return (
              <AgentMentionCard
                profile={profile}
                rawText={display}
                onMention={onMention}
                triggerClassName={INLINE_MENTION_LINK_CLASS}
              />
            );
          }
          const member =
            members.find((m) => m.id === mentionObj.id) ?? {
              id: mentionObj.id,
              label: display.replace(/^@/, ""),
              email: "",
              avatar_url: null,
              access_level: "read" as const,
            };
          return (
            <PersonMentionCard
              member={member}
              rawText={display}
              onMention={onMention}
              triggerClassName={INLINE_MENTION_LINK_CLASS}
            />
          );
        }
        const internal = parseInternalGuildLink(href);
        if (internal !== null) {
          const icon = INTERNAL_LINK_ICONS[internal.kind];
          return (
            <a
              {...rest}
              href={internal.path}
              data-channel-entity-link="true"
              data-internal-entity={internal.kind}
              onClick={(e) => {
                if (!e.metaKey && !e.ctrlKey && !e.shiftKey && !e.altKey && e.button === 0) {
                  e.preventDefault();
                  navigate(internal.path);
                }
              }}
              className={INLINE_ENTITY_LINK_CLASS}
            >
              <Icon icon={icon} className={INLINE_ENTITY_ICON_CLASS} aria-hidden="true" />
              {children}
            </a>
          );
        }
        if (DefaultAnchor && typeof DefaultAnchor !== "string") {
          const FallbackAnchor = DefaultAnchor;
          return (
            <FallbackAnchor node={node as never} href={href} {...rest}>
              {children}
            </FallbackAnchor>
          );
        }
        return (
          <a href={href} {...rest}>
            {children}
          </a>
        );
      },
      span: ({
        node: _node,
        children,
        ...rest
      }: ComponentPropsWithoutRef<"span"> & {
        node?: unknown;
        "data-channel-mention"?: string;
        "data-channel-ref"?: string;
      }) => {
        const mentionHandle = rest["data-channel-mention"];
        if (typeof mentionHandle === "string" && mentionHandle !== "") {
          const rawText = `@${mentionHandle}`;
          const profile = findMatchingProfile(profiles, mentionHandle);
          if (profile) {
            return (
              <AgentMentionCard
                profile={profile}
                rawText={rawText}
                onMention={onMention}
              />
            );
          }
          const member = findMatchingMember(members, mentionHandle);
          if (member) {
            return (
              <PersonMentionCard
                member={member}
                rawText={rawText}
                onMention={onMention}
              />
            );
          }
          const lower = mentionHandle.toLowerCase();
          if (lower === "channel" || lower === "here") {
            return (
              <span
                data-entity-kind="broadcast"
                title={lower === "channel" ? "Notifies everyone in this channel" : "Notifies active members in this channel"}
                className="font-medium text-foreground"
              >
                {rawText}
              </span>
            );
          }
          return (
            <span className="font-medium text-foreground">
              {rawText}
            </span>
          );
        }

        const channelRefName = rest["data-channel-ref"];
        if (typeof channelRefName === "string" && channelRefName !== "") {
          const rawText = `#${channelRefName}`;
          const channel = findMatchingChannel(channels, channelRefName);
          if (!channel) {
            return <>{rawText}</>;
          }
          const path = `/channels/${encodeURIComponent(channel.id)}`;
          const memberLabel = `${channel.member_count} ${channel.member_count === 1 ? "member" : "members"}`;
          const title = channel.topic.trim() ? `${channel.topic.trim()} · ${memberLabel}` : memberLabel;
          return (
            <a
              href={path}
              title={title}
              data-channel-entity-link="true"
              data-entity-kind="channel"
              data-channel-id={channel.id}
              onClick={(e) => {
                if (!e.metaKey && !e.ctrlKey && !e.shiftKey && !e.altKey && e.button === 0) {
                  e.preventDefault();
                  navigate(path);
                }
              }}
              className={INLINE_ENTITY_LINK_CLASS}
            >
              {rawText}
            </a>
          );
        }

        return <span {...rest}>{children}</span>;
      },
    };
  }, [profiles, members, channels, navigate, onMention, onOpenTask]);

  if (body.trim() === "") return null;
  return (
    <MessageMarkdown
      remarkPlugins={CHANNEL_MD_PLUGINS}
      components={components}
      className={className}
    >
      {body}
    </MessageMarkdown>
  );
}

export interface ComposerHighlightSegment {
  key: string;
  text: string;
  highlighted: boolean;
}

const COMPOSER_TOKEN_RE =
  /\[[^\]\n]+\]\((\/(?:project|projects|spaces|channels|thread|apps|tasks|boards|agents|skills|routines|attention)\/[^\s)]+)\)|(^|[\s(])(@[\p{L}\p{N}_-]+(?:\.[\p{L}\p{N}_-]+)*|#[a-zA-Z0-9][a-zA-Z0-9_-]*)/gu;

export function findComposerHighlightSpans(
  draft: string,
  profiles: WorkProfile[],
  members: ChannelMember[],
  channels: ChannelSummary[] | null,
  entityNames: string[] = [],
): Array<{ start: number; end: number }> {
  if (!draft) return [];
  const spans: Array<{ start: number; end: number }> = [];

  // Match multi-word entity & mention names FIRST (longest match wins) so
  // "@Factory Coder (Pi ACP)" or "@Alice Example" is one atomic span rather than
  // getting truncated at the first space.
  const cleanEntityNames = Array.from(
    new Set(entityNames.map((n) => n.trim()).filter((n) => n.length > 0)),
  ).sort((a, b) => b.length - a.length);

  if (cleanEntityNames.length > 0) {
    const escapeRe = (s: string) => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
    const entityRe = new RegExp(
      `(^|[\\s(])(@(?:${cleanEntityNames.map(escapeRe).join("|")}))(?=$|[\\s.,!?:;)\\]])`,
      "gi",
    );
    let em: RegExpExecArray | null;
    while ((em = entityRe.exec(draft)) !== null) {
      const start = em.index + (em[1]?.length ?? 0);
      const end = start + (em[2]?.length ?? 0);
      const overlaps = spans.some((s) => start < s.end && end > s.start);
      if (!overlaps) spans.push({ start, end });
    }
  }

  COMPOSER_TOKEN_RE.lastIndex = 0;
  let match: RegExpExecArray | null;
  while ((match = COMPOSER_TOKEN_RE.exec(draft)) !== null) {
    const full = match[0];
    const linkPath = match[1];
    const leading = match[2] ?? "";
    const token = match[3];

    if (linkPath) {
      const start = match.index;
      const end = match.index + full.length;
      if (!spans.some((s) => start < s.end && end > s.start)) {
        spans.push({ start, end });
      }
      continue;
    }

    if (!token) continue;
    const tokenStart = match.index + leading.length;
    const tokenEnd = tokenStart + token.length;
    if (spans.some((s) => tokenStart < s.end && tokenEnd > s.start)) continue;

    const rawHandle = token.slice(1);
    const lowerHandle = rawHandle.toLowerCase();
    const isRecognized = token.startsWith("@")
      ? lowerHandle === "channel" ||
        lowerHandle === "here" ||
        Boolean(findMatchingProfile(profiles, rawHandle) || findMatchingMember(members, rawHandle))
      : Boolean(findMatchingChannel(channels, rawHandle));

    if (!isRecognized) continue;
    spans.push({ start: tokenStart, end: tokenEnd });
  }

  spans.sort((a, b) => a.start - b.start);
  return spans;
}

/** Splits composer draft text into plain and highlighted entity segments (`@mentions`, `@projects`/`@spaces`, `#channels`, internal links). */
export function buildChannelComposerSegments(
  draft: string,
  profiles: WorkProfile[],
  members: ChannelMember[],
  channels: ChannelSummary[] | null,
  entityNames: string[] = [],
): ComposerHighlightSegment[] | null {
  const spans = findComposerHighlightSpans(draft, profiles, members, channels, entityNames);
  if (spans.length === 0) return null;

  const segments: ComposerHighlightSegment[] = [];
  let cursor = 0;
  for (const span of spans) {
    if (span.start < cursor) continue;
    if (span.start > cursor) {
      segments.push({ key: `p-${cursor}`, text: draft.slice(cursor, span.start), highlighted: false });
    }
    segments.push({ key: `h-${span.start}`, text: draft.slice(span.start, span.end), highlighted: true });
    cursor = span.end;
  }
  if (cursor < draft.length) {
    segments.push({ key: `p-${cursor}`, text: draft.slice(cursor), highlighted: false });
  }
  return segments;
}

/**
 * Transparent overlay backdrop rendered directly behind a channel composer `<textarea>`
 * to highlight recognized `@mentions`, `@projects`/`@spaces`, `#channels`, and internal Guild links as you type.
 * Must share exact padding, font, and line-height classes with the `<textarea>`.
 */
export function ChannelComposerBackdrop({
  draft,
  members,
  backdropRef,
  className,
}: {
  draft: string;
  members: ChannelMember[];
  backdropRef: RefObject<HTMLDivElement | null>;
  className: string;
}) {
  const { profiles } = useWorkProfiles();
  const channels = useChannelList();
  const projects = projectsStore.use();
  const { spaces } = useSpaces();

  const entityNames = useMemo(
    () => [
      ...profiles.map((p) => p.label),
      ...members.map((m) => memberMentionHandle(m)),
      ...(projects ?? []).map((p) => p.name),
      ...spaces.map((s) => s.name),
    ],
    [profiles, members, projects, spaces],
  );

  const segments = useMemo(
    () => buildChannelComposerSegments(draft, profiles, members, channels, entityNames),
    [draft, profiles, members, channels, entityNames],
  );

  if (!segments) return null;

  return (
    <div
      ref={backdropRef}
      aria-hidden="true"
      className={`pointer-events-none absolute inset-0 overflow-hidden whitespace-pre-wrap [overflow-wrap:break-word] text-transparent ${className}`}
    >
      {segments.map((seg) =>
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
      {draft.endsWith("\n") ? "\u200b" : null}
    </div>
  );
}
