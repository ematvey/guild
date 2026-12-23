// The composer's state and its persistence: per-chat drafts, attachment
// previews, the `/` mention menu, and the account-scoped file store that
// carries unsent sends across a reload.
import { useCallback, useEffect, useMemo, useRef, useState, type RefObject } from "react";
import type { SpaceRef } from "@guild/wire/rest";
import { toast } from "sonner";
import { daemonFs } from "../../../lib/fs-bridge";
import { listSkills } from "../../../lib/skills";
import { applyMention, detectMention, type MentionSpan } from "../../../lib/skill-mention";
import { useSpaces } from "../../spaces/spaces-store";
import { useMachines } from "../../../lib/machines-store";
import { projectsStore } from "../chat-stores";
import { BrowserSendStore } from "../../../lib/browser-send-store";
import {
  canPersistDraft,
  clearDrafts,
  completeDraftInventory,
  gcDrafts,
  readDraft,
  scopedDraftStorage,
  writeDraft,
} from "../../../lib/drafts";
import {
  clearCommands,
  forgetCommand,
  matchesCommandDraft,
  restoreCommands,
  selectRestoredCommand,
  type DraftAttachment,
  type OutgoingCommand,
} from "../../../lib/outgoing-command";
import { fetchInstalls } from "../../skills/skills-api";
import { rpcCall } from "../../../lib/machine-rpc";
import { apiUrl } from "../../../lib/session";
import { BUILTIN_COMMANDS, composerSkills, mentionCandidates, type ComposerSkill } from "../mentions";
import { modalityOf } from "../attachments";
import { HAS_ENGINE } from "../../../lib/session";

/** One Space, Project workspace, or approved paired-Machine folder that can be referenced inline with `@Name`. */
export interface MentionableSpace {
  id: string;
  name: string;
  description?: string;
  kind: "space" | "project" | "folder";
  projectId?: string;
  documentCount?: number;
  machineName?: string;
  machineOnline?: boolean;
}

/** An explicitly picked `@` mention from the picker, preserving exact resource ID across duplicate names. */
export interface PickedSpaceMention {
  spaceId: string;
  name: string;
  kind: "space" | "project" | "folder";
  projectId?: string;
}

/** One matched `@Name` span inside the composer prompt text. */
export interface InlineSpaceMentionMatch {
  start: number;
  end: number;
  item: MentionableSpace;
}

/**
 * Detects an open `@query` space/project mention ending at `caret`: the `@` must be
 * at text start or right after whitespace, so email addresses never trigger it.
 */
export function detectSpaceMention(text: string, caret: number): MentionSpan | null {
  let i = caret;
  while (i > 0 && !/\s/.test(text[i - 1]!)) i -= 1;
  if (i >= caret || text[i] !== "@") return null;
  if (i > 0 && !/\s/.test(text[i - 1]!)) return null;
  return { start: i, end: caret, query: text.slice(i + 1, caret) };
}

/**
 * Finds all non-overlapping `@Name` spans in `text` matching known Spaces or
 * Projects, matching longest names first on word/punctuation boundaries.
 * Explicitly picked mentions are matched first in order by case-insensitive
 * name so resources sharing a display name resolve to their exact picked ID.
 */
export function findInlineSpaceMentions(
  text: string,
  items: readonly MentionableSpace[],
  pickedMentions: readonly PickedSpaceMention[] = [],
): InlineSpaceMentionMatch[] {
  if (!text || (items.length === 0 && pickedMentions.length === 0) || !text.includes("@")) return [];

  const byId = new Map<string, MentionableSpace>();
  for (const item of items) {
    byId.set(item.id, item);
  }

  const candidateNames = new Map<string, { name: string; fallback: MentionableSpace }>();
  for (const item of items) {
    const trimmed = item.name.trim();
    if (!trimmed) continue;
    const key = item.name.toLowerCase();
    if (!candidateNames.has(key)) {
      candidateNames.set(key, { name: item.name, fallback: item });
    }
  }
  for (const picked of pickedMentions) {
    const trimmed = picked.name.trim();
    if (!trimmed) continue;
    const key = picked.name.toLowerCase();
    if (!candidateNames.has(key)) {
      candidateNames.set(key, {
        name: picked.name,
        fallback: byId.get(picked.spaceId) ?? {
          id: picked.spaceId,
          name: picked.name,
          kind: picked.kind,
          ...(picked.projectId ? { projectId: picked.projectId } : {}),
        },
      });
    }
  }

  const sortedNames = [...candidateNames.values()].sort((a, b) => b.name.length - a.name.length);
  if (sortedNames.length === 0) return [];

  const remainingPicked = [...pickedMentions];
  const matches: InlineSpaceMentionMatch[] = [];
  let pos = 0;
  while (pos < text.length) {
    const at = text.indexOf("@", pos);
    if (at === -1) break;
    if (at > 0 && !/[\s(["']/.test(text[at - 1]!)) {
      pos = at + 1;
      continue;
    }
    let matchedCandidate: { name: string; fallback: MentionableSpace } | null = null;
    for (const candidate of sortedNames) {
      const end = at + 1 + candidate.name.length;
      if (end > text.length) continue;
      if (text.slice(at + 1, end).toLowerCase() !== candidate.name.toLowerCase()) continue;
      if (end < text.length && !/[\s.,;:!?)\]}"']/.test(text[end]!)) continue;
      matchedCandidate = candidate;
      break;
    }
    if (matchedCandidate) {
      const end = at + 1 + matchedCandidate.name.length;
      const key = matchedCandidate.name.toLowerCase();
      const pickIdx = remainingPicked.findIndex((p) => p.name.toLowerCase() === key);
      let resolved = matchedCandidate.fallback;
      if (pickIdx >= 0) {
        const picked = remainingPicked.splice(pickIdx, 1)[0]!;
        resolved = byId.get(picked.spaceId) ?? {
          id: picked.spaceId,
          name: picked.name,
          kind: picked.kind,
          ...(picked.projectId ? { projectId: picked.projectId } : {}),
        };
      }
      matches.push({ start: at, end, item: resolved });
      pos = end;
    } else {
      pos = at + 1;
    }
  }
  return matches;
}

/** Derives deduplicated `SpaceRef[]` directly from inline `@Name` tokens in `text`. */
export function extractSpaceRefsFromPrompt(
  text: string,
  items: readonly MentionableSpace[],
  pickedMentions: readonly PickedSpaceMention[] = [],
): SpaceRef[] {
  const matches = findInlineSpaceMentions(text, items, pickedMentions);
  if (matches.length === 0) return [];
  const seen = new Set<string>();
  const refs: SpaceRef[] = [];
  for (const m of matches) {
    if (m.item.kind === "folder") continue;
    if (seen.has(m.item.id)) continue;
    seen.add(m.item.id);
    refs.push({ kind: "space", id: m.item.id, label: m.item.name });
  }
  return refs;
}

/** Returns all Spaces, Project workspaces, and approved paired-Machine folders the caller can `@`-mention. */
export function useMentionableSpaces(): MentionableSpace[] {
  const { spaces } = useSpaces();
  const projects = projectsStore.use();
  const machines = useMachines();
  return useMemo<MentionableSpace[]>(() => {
    const byId = new Map<string, MentionableSpace>();
    for (const s of spaces) {
      byId.set(s.id, {
        id: s.id,
        name: s.name,
        description: s.description || undefined,
        kind: "space",
        documentCount: s.document_count,
      });
    }
    for (const p of projects ?? []) {
      if (!p.space_id || byId.has(p.space_id)) continue;
      byId.set(p.space_id, {
        id: p.space_id,
        name: p.name,
        description: p.description || p.folder || undefined,
        kind: "project",
        projectId: p.id,
        documentCount: p.doc_count,
      });
    }
    for (const m of machines ?? []) {
      for (const r of m.roots ?? []) {
        const rootKey = `root:${r.id}`;
        if (byId.has(rootKey)) continue;
        byId.set(rootKey, {
          id: rootKey,
          name: `${m.name}/${r.label}`,
          description: r.folder,
          kind: "folder",
          machineName: m.name,
          machineOnline: m.connected,
        });
      }
    }
    return [...byId.values()].sort((a, b) => a.name.localeCompare(b.name, undefined, { sensitivity: "base" }));
  }, [spaces, projects, machines]);
}

export function useComposer({
  email,
  chatId,
  compactionAvailable = false,
  onSignOut,
  openChatIdRef,
}: {
  email: string;
  chatId: string | null;
  compactionAvailable?: boolean;
  onSignOut: () => void;
  openChatIdRef: RefObject<string | null>;
}) {
  const outgoingScope = `${apiUrl("")}\n${email}`;
  const draftStorage = useMemo(() => scopedDraftStorage(localStorage, outgoingScope), [outgoingScope]);
  const [fileStore] = useState(() => new BrowserSendStore(outgoingScope));
  const storageWarningRef = useRef(false);
  const [filesReady, setFilesReady] = useState(false);
  const deliveringRef = useRef(new Set<string>());
  const observedUserIdsRef = useRef(new Set<string>());
  const mountedRef = useRef(true);
  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);
  const storageFailure = (reason?: unknown) => {
    console.error("Browser send storage write failed:", reason);
    if (!storageWarningRef.current && mountedRef.current) {
      storageWarningRef.current = true;
      toast.error("Attachments won't survive a reload on this browser");
    }
  };
  const persistCommand = async (command: OutgoingCommand) => {
    if (!mountedRef.current) throw new Error("Chat session closed");
    try {
      await fileStore.saveCommand(command);
    } catch (e) {
      storageFailure(e);
    }
  };
  const persistFiles = (target: string | null, files: readonly DraftAttachment[]) => {
    void fileStore.saveDraft(target, files).catch(storageFailure);
  };

  // Sign-out hygiene: drafts can hold sensitive composer text, so they are
  // cleared with the session — a shared browser's next account must not
  // inherit them. Every sign-out path in this view goes through here.
  const signOut = useCallback(() => {
    mountedRef.current = false;
    clearDrafts(draftStorage);
    clearCommands(localStorage, outgoingScope);
    void fileStore
      .clear()
      .catch(() => {})
      .finally(onSignOut);
  }, [onSignOut, draftStorage, fileStore, outgoingScope]);

  const [prompt, setPromptState] = useState("");
  const promptRef = useRef(prompt);
  promptRef.current = prompt;

  const [pickedMentions, setPickedMentionsState] = useState<PickedSpaceMention[]>([]);
  const pickedMentionsRef = useRef<PickedSpaceMention[]>(pickedMentions);
  pickedMentionsRef.current = pickedMentions;

  const updatePickedMentions = useCallback(
    (next: PickedSpaceMention[] | ((prev: PickedSpaceMention[]) => PickedSpaceMention[])) => {
      const resolved = typeof next === "function" ? next(pickedMentionsRef.current) : next;
      pickedMentionsRef.current = resolved;
      setPickedMentionsState(resolved);
    },
    [],
  );

  const setPrompt = useCallback((next: string | ((prev: string) => string)) => {
    setPromptState((prev) => {
      const resolved = typeof next === "function" ? next(prev) : next;
      if (!resolved.includes("@") && pickedMentionsRef.current.length > 0) {
        pickedMentionsRef.current = [];
        setPickedMentionsState([]);
      }
      return resolved;
    });
  }, []);

  const [restoredOutgoing] = useState(() => restoreCommands(localStorage, outgoingScope));
  const outgoingRef = useRef(restoredOutgoing);
  const restoredCommandRef = useRef(new Map<string | null, string>());
  const [, refreshOutgoing] = useState(0);
  // The chat the chatId effect last restored a draft for (undefined = no
  // restore ran yet): the persist effect below writes only for this chat.
  const restoredForRef = useRef<string | null | undefined>(undefined);
  // Composer text persists per chat (localStorage, draftKey): every edit
  // writes the open chat's draft; the chatId effect swaps it on navigation
  // and sending overwrites it with "".
  useEffect(() => {
    // The gate: persist only after the chatId effect restored THIS chat's
    // draft. On a switch this effect runs first with the new chatId while
    // prompt still holds the previous chat's text — writing then would
    // clobber the destination chat's saved draft before its restore reads
    // it.
    if (!canPersistDraft(restoredForRef.current, chatId)) return;
    writeDraft(draftStorage, chatId, prompt);
  }, [prompt, chatId]);

  // ---- skill mentions: / opens the autocomplete (skills design §3) ----
  const [skills, setSkills] = useState<ComposerSkill[] | null>(null);
  const [caret, setCaret] = useState(0);
  const [mentionDismissed, setMentionDismissed] = useState(false);
  const [mentionIndex, setMentionIndex] = useState(0);
  const ta = useRef<HTMLTextAreaElement>(null);
  const autoGrow = () => {
    const el = ta.current;
    if (!el) return;
    el.style.height = "auto";
    el.style.height = `${Math.min(el.scrollHeight, 160)}px`;
  };
  useEffect(() => {
    let cancelled = false;
    // The /-autocomplete pool = local + installed org skills (spec §2.3):
    // local rows exist only on Tauri (the fs bridge); org installs come
    // from the server in both modes — uninstalled org skills are never
    // fetched, so they can never be mentioned.
    const fs = HAS_ENGINE ? daemonFs(rpcCall) : null;
    const local = fs
      ? fs
          .scopes()
          .then((scopes) => listSkills(fs, scopes))
          .catch(() => null)
      : Promise.resolve(null);
    Promise.all([local, fetchInstalls().catch(() => null)])
      .then(([rows, installs]) => {
        if (!cancelled) setSkills(composerSkills(rows as ComposerSkill[] | null, installs));
      })
      .catch(() => {
        /* skills are optional composer sugar — silence */
      });
    return () => {
      cancelled = true;
    };
  }, []);
  const mention = useMemo(
    () => (!mentionDismissed ? detectMention(prompt, caret) : null),
    [prompt, caret, mentionDismissed],
  );
  const mentionMatches = useMemo(
    () => (mention ? mentionCandidates(compactionAvailable ? BUILTIN_COMMANDS : [], skills, mention.query) : []),
    [mention, skills, compactionAvailable],
  );
  // a fresh token re-opens the menu after Esc; typing within one stays closed
  useEffect(() => {
    setMentionDismissed(false);
  }, [mention?.start]);
  const acceptMention = useCallback(
    (name: string) => {
      const r = applyMention(prompt, caret, name);
      setPrompt(r.text);
      setCaret(r.caret);
      setMentionIndex(0);
      requestAnimationFrame(() => {
        ta.current?.focus();
        ta.current?.setSelectionRange(r.caret, r.caret);
        autoGrow();
      });
    },
    [prompt, caret],
  );

  // ---- space & project context scoping: inline `@` mentions + `+` picker ----
  const mentionableSpaces = useMentionableSpaces();
  const mentionableSpacesRef = useRef<MentionableSpace[]>(mentionableSpaces);
  mentionableSpacesRef.current = mentionableSpaces;

  const inlineSpaceMatches = useMemo(
    () => findInlineSpaceMentions(prompt, mentionableSpaces, pickedMentions),
    [prompt, mentionableSpaces, pickedMentions],
  );
  const spaceRefs = useMemo(
    () => extractSpaceRefsFromPrompt(prompt, mentionableSpaces, pickedMentions),
    [prompt, mentionableSpaces, pickedMentions],
  );
  const getSpaceRefs = useCallback(
    () => extractSpaceRefsFromPrompt(promptRef.current, mentionableSpacesRef.current, pickedMentionsRef.current),
    [],
  );

  const insertPickedMentionAt = useCallback(
    (beforeText: string, item: Pick<MentionableSpace, "id" | "name" | "kind" | "projectId">) => {
      const nameLower = item.name.toLowerCase();
      const priorMatches = findInlineSpaceMentions(
        beforeText,
        mentionableSpacesRef.current,
        pickedMentionsRef.current,
      ).filter((m) => m.item.name.toLowerCase() === nameLower);
      const entry: PickedSpaceMention = {
        spaceId: item.id,
        name: item.name,
        kind: item.kind,
        ...(item.projectId ? { projectId: item.projectId } : {}),
      };
      updatePickedMentions((prev) => {
        const next = [...prev];
        let seenSameName = 0;
        let insertIdx = next.length;
        for (let i = 0; i < next.length; i += 1) {
          if (next[i]!.name.toLowerCase() === nameLower) {
            if (seenSameName === priorMatches.length) {
              insertIdx = i;
              break;
            }
            seenSameName += 1;
          }
        }
        next.splice(insertIdx, 0, entry);
        return next;
      });
    },
    [updatePickedMentions],
  );

  const [spaceMentionDismissed, setSpaceMentionDismissed] = useState(false);
  const [spaceMentionIndex, setSpaceMentionIndex] = useState(0);
  const spaceMention = useMemo(
    () => (!spaceMentionDismissed && mentionableSpaces.length > 0 ? detectSpaceMention(prompt, caret) : null),
    [prompt, caret, spaceMentionDismissed, mentionableSpaces.length],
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
    setSpaceMentionDismissed(false);
    setSpaceMentionIndex(0);
  }, [spaceMention?.start]);

  const acceptSpaceMention = useCallback(
    (item: Pick<MentionableSpace, "id" | "name" | "kind" | "projectId">) => {
      const span = detectSpaceMention(promptRef.current, caret);
      if (span) {
        const before = promptRef.current.slice(0, span.start);
        const after = promptRef.current.slice(span.end);
        const token = `@${item.name}`;
        const trailing = after.startsWith(" ") ? "" : " ";
        const nextText = `${before}${token}${trailing}${after}`;
        const nextCaret = before.length + token.length + 1;
        insertPickedMentionAt(before, item);
        promptRef.current = nextText;
        setPrompt(nextText);
        setCaret(nextCaret);
        requestAnimationFrame(() => {
          ta.current?.focus();
          ta.current?.setSelectionRange(nextCaret, nextCaret);
          autoGrow();
        });
      }
      setSpaceMentionIndex(0);
    },
    [caret, insertPickedMentionAt, setPrompt],
  );

  const toggleSpaceMentionInline = useCallback(
    (item: MentionableSpace) => {
      const current = promptRef.current;
      const matches = findInlineSpaceMentions(current, mentionableSpacesRef.current, pickedMentionsRef.current).filter(
        (m) => m.item.id === item.id,
      );
      if (matches.length > 0) {
        let nextText = current;
        for (let i = matches.length - 1; i >= 0; i -= 1) {
          const m = matches[i]!;
          const before = nextText.slice(0, m.start);
          const after = nextText.slice(m.end);
          if (before.endsWith(" ") && after.startsWith(" ")) {
            nextText = before + after.slice(1);
          } else if (before === "" && after.startsWith(" ")) {
            nextText = after.slice(1);
          } else if (after === "" && before.endsWith(" ")) {
            nextText = before.slice(0, -1);
          } else {
            nextText = before + after;
          }
        }
        updatePickedMentions((prev) => prev.filter((p) => p.spaceId !== item.id));
        const nextCaret = Math.min(caret, nextText.length);
        promptRef.current = nextText;
        setPrompt(nextText);
        setCaret(nextCaret);
        requestAnimationFrame(() => {
          ta.current?.focus();
          ta.current?.setSelectionRange(nextCaret, nextCaret);
          autoGrow();
        });
        return;
      }
      const pos = Math.max(0, Math.min(caret, current.length));
      const before = current.slice(0, pos);
      const after = current.slice(pos);
      const leading = before.length > 0 && !/\s$/.test(before) ? " " : "";
      const token = `@${item.name}`;
      const trailing = after.startsWith(" ") ? "" : " ";
      const nextText = `${before}${leading}${token}${trailing}${after}`;
      const nextCaret = before.length + leading.length + token.length + 1;
      insertPickedMentionAt(before, item);
      promptRef.current = nextText;
      setPrompt(nextText);
      setCaret(nextCaret);
      requestAnimationFrame(() => {
        ta.current?.focus();
        ta.current?.setSelectionRange(nextCaret, nextCaret);
        autoGrow();
      });
    },
    [caret, insertPickedMentionAt, setPrompt, updatePickedMentions],
  );

  // Composer attachments: strip of previews above the input — image
  // thumbnails with an overlay ✕, file chips with an icon.
  const [pending, renderPending] = useState<DraftAttachment[]>([]);
  const pendingRef = useRef(pending);
  const [restoredAttachmentDrafts] = useState(() => {
    const drafts = new Map<string | null, DraftAttachment[]>();
    for (const command of restoredOutgoing.values()) {
      const target = command.chatId ?? command.originChatId;
      if (!drafts.has(target) && readDraft(draftStorage, target) === command.text) {
        drafts.set(target, command.attachments);
        restoredCommandRef.current.set(target, command.id);
      }
    }
    return drafts;
  });
  const pendingDraftsRef = useRef(restoredAttachmentDrafts);
  const pendingChatRef = useRef<string | null>(chatId);
  const setPending = (update: DraftAttachment[] | ((old: DraftAttachment[]) => DraftAttachment[])) => {
    const next = typeof update === "function" ? update(pendingRef.current) : update;
    pendingRef.current = next;
    pendingDraftsRef.current.set(pendingChatRef.current, next);
    persistFiles(pendingChatRef.current, next);
    renderPending(next);
  };
  useEffect(
    () => () => {
      const urls = new Set<string>();
      for (const files of pendingDraftsRef.current.values())
        for (const a of files) if (a.previewUrl) urls.add(a.previewUrl);
      for (const command of outgoingRef.current.values())
        for (const a of command.attachments) if (a.previewUrl) urls.add(a.previewUrl);
      for (const url of urls) URL.revokeObjectURL(url);
    },
    [],
  );
  const fileInput = useRef<HTMLInputElement | null>(null);
  // Drag-and-drop target state: the whole chat pane accepts attachment
  // drops, with a drop-hint overlay.
  const [dragOver, setDragOver] = useState(false);

  const addFiles = (files: File[]) => {
    setPending((p) => [
      ...p,
      ...files.map((f) => ({
        id: `local-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`,
        filename: f.name,
        content_type: f.type || "application/octet-stream",
        size_bytes: f.size,
        modality: modalityOf(f.type),
        file: f,
        previewUrl: f.type.startsWith("image/") ? URL.createObjectURL(f) : undefined,
      })),
    ]);
  };

  /** Swaps the composer to the destination chat's saved draft and files.
   *  Runs from the chatId effect, which owns navigation. */
  const restoreForChat = (cid: string | null) => {
    const restored = readDraft(draftStorage, cid);
    updatePickedMentions([]);
    promptRef.current = restored;
    pendingChatRef.current = cid;
    pendingRef.current = pendingDraftsRef.current.get(cid) ?? [];
    renderPending(pendingRef.current);
    setPrompt(restored);
    setCaret(restored.length);
    restoredForRef.current = cid;
    if (restored) requestAnimationFrame(autoGrow);
  };

  // One account-scoped instance; navigation/edits are resolved through refs.
  useEffect(() => {
    let active = true;
    void fileStore
      .restore()
      .then(({ drafts, commands }) => {
        if (!active || !mountedRef.current) {
          for (const files of drafts.values())
            for (const file of files) if (file.previewUrl) URL.revokeObjectURL(file.previewUrl);
          for (const command of commands.values())
            for (const file of command.attachments) if (file.previewUrl) URL.revokeObjectURL(file.previewUrl);
          return;
        }
        for (const [target, files] of drafts) pendingDraftsRef.current.set(target, files);
        pendingRef.current = pendingDraftsRef.current.get(openChatIdRef.current) ?? [];
        renderPending(pendingRef.current);
        for (const [id, loaded] of commands) {
          // The synchronous fallback records the exact submitted body even
          // when an IndexedDB checkpoint failed; never replace it with an
          // earlier upload/context snapshot.
          const existing = outgoingRef.current.get(id);
          const command = selectRestoredCommand(existing, loaded);
          if (command !== loaded)
            for (const file of loaded.attachments) if (file.previewUrl) URL.revokeObjectURL(file.previewUrl);
          if (observedUserIdsRef.current.has(id)) {
            void fileStore.forgetCommand(id).catch(storageFailure);
            forgetCommand(localStorage, outgoingScope, id);
            for (const file of command.attachments) if (file.previewUrl) URL.revokeObjectURL(file.previewUrl);
            continue;
          }
          outgoingRef.current.set(id, command);
          // Unfinished sends remain in their retry card. Composer records,
          // including intentionally emptied drafts, retain their own state.
        }
        // Files and text may both have been saved before a send detached its
        // composer. Keep their relationship so acceptance clears only that draft.
        for (const command of outgoingRef.current.values()) {
          const target = command.chatId ?? command.originChatId;
          const text = target === openChatIdRef.current ? promptRef.current : readDraft(draftStorage, target);
          if (matchesCommandDraft(command, text, pendingDraftsRef.current.get(target) ?? []))
            restoredCommandRef.current.set(target, command.id);
        }
        refreshOutgoing((n) => n + 1);
        setFilesReady(true);
      })
      .catch(() => {
        if (active) {
          storageFailure();
          setFilesReady(true);
        }
      });
    return () => {
      active = false;
    };
    // One restore per file store; the refs and setters it reads live as long.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [fileStore]);

  /** Drops the draft keys of chats that left the sidebar lists. Unloaded
   *  lists prune nothing; observed chats and unresolved sends keep theirs. */
  const knownDraftChatsRef = useRef(new Set<string>());
  const gcDraftKeys = (
    chats: ReadonlyArray<{ id: string }> | null,
    archivedChats: ReadonlyArray<{ id: string }> | null,
  ) => {
    const keep = completeDraftInventory(chats, archivedChats, openChatIdRef.current);
    for (const chat of [...(chats ?? []), ...(archivedChats ?? [])]) knownDraftChatsRef.current.add(chat.id);
    if (keep) {
      for (const id of knownDraftChatsRef.current) keep.add(id);
      for (const command of outgoingRef.current.values()) if (command.chatId) keep.add(command.chatId);
      gcDrafts(draftStorage, keep);
    }
  };

  return {
    draftStorage,
    fileStore,
    filesReady,
    mountedRef,
    storageFailure,
    persistCommand,
    persistFiles,
    signOut,
    prompt,
    setPrompt,
    promptRef,
    restoredOutgoing,
    outgoingRef,
    restoredCommandRef,
    refreshOutgoing,
    restoredForRef,
    skills,
    caret,
    setCaret,
    mentionDismissed,
    setMentionDismissed,
    mentionIndex,
    setMentionIndex,
    mention,
    mentionMatches,
    acceptMention,
    mentionableSpaces,
    inlineSpaceMatches,
    spaceRefs,
    getSpaceRefs,
    toggleSpaceMentionInline,
    spaceMention,
    spaceMentionMatches,
    spaceMentionIndex,
    setSpaceMentionIndex,
    setSpaceMentionDismissed,
    acceptSpaceMention,
    ta,
    autoGrow,
    pending,
    setPending,
    pendingRef,
    pendingDraftsRef,
    pendingChatRef,
    fileInput,
    dragOver,
    setDragOver,
    addFiles,
    restoreForChat,
    gcDraftKeys,
    deliveringRef,
    observedUserIdsRef,
  };
}

/** One composer: its draft, attachments, mention picker and stored queue. */
export type ComposerHandle = ReturnType<typeof useComposer>;
