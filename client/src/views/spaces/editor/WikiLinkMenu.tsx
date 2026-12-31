// `[[` Wiki-link autocomplete menu for linking to documents within the same Space.
// Inserts standard Markdown links `[Title](/spaces/<spaceId>/doc/<docId>)` that
// render as interactive inline links inside the editor and reader.

import { FadeText } from "@guild/ui/components/fade-text";
import type { Editor } from "@tiptap/core";
import { File01Icon, Layers01Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";

export interface WikiDocItem {
  id: string;
  title: string;
  filename: string;
  is_markdown: boolean;
}

export interface WikiLinkTriggerMatch {
  query: string;
  range: { from: number; to: number };
}

const WIKI_TRIGGER_RE = /\[\[([^[\]\n]*)$/;

/** Detects an active `[[query` sequence immediately before the collapsed caret. */
export function findWikiLinkTrigger(editor: Editor): WikiLinkTriggerMatch | null {
  if (!editor.isEditable) return null;
  const { selection } = editor.state;
  if (!selection.empty) return null;
  if (editor.isActive("codeBlock") || editor.isActive("code")) return null;

  const { $from } = selection;
  const textBefore = $from.parent.textBetween(0, $from.parentOffset, "\0", "\0");
  const match = WIKI_TRIGGER_RE.exec(textBefore);
  if (!match) return null;

  const query = match[1] ?? "";
  const from = $from.pos - query.length - 2;
  const to = $from.pos;
  if (from < 0) return null;
  return { query, range: { from, to } };
}

export interface WikiLinkMenuProps {
  editor: Editor;
  spaceId: string;
  trigger: WikiLinkTriggerMatch | null;
  docs: WikiDocItem[];
  currentDocId?: string;
  onClose: () => void;
  keyHandlerRef: React.MutableRefObject<((event: KeyboardEvent) => boolean) | null>;
}

const MENU_WIDTH = 300;
const MENU_MAX_HEIGHT = 280;

export function WikiLinkMenu({
  editor,
  spaceId,
  trigger,
  docs,
  currentDocId,
  onClose,
  keyHandlerRef,
}: WikiLinkMenuProps) {
  const [selectedIndex, setSelectedIndex] = useState(0);
  const [coords, setCoords] = useState<{ top: number; left: number } | null>(null);
  const listRef = useRef<HTMLDivElement | null>(null);

  const filtered = useMemo(() => {
    if (!trigger) return [];
    const q = trigger.query.trim().toLowerCase();
    const candidates = docs.filter((d) => d.id !== currentDocId);
    if (!q) return candidates.slice(0, 12);

    const scored: Array<{ doc: WikiDocItem; score: number }> = [];
    for (const doc of candidates) {
      const title = doc.title.toLowerCase();
      const filename = doc.filename.toLowerCase();
      if (title.startsWith(q)) {
        scored.push({ doc, score: 0 });
      } else if (filename.startsWith(q)) {
        scored.push({ doc, score: 1 });
      } else if (title.includes(q)) {
        scored.push({ doc, score: 2 });
      } else if (filename.includes(q)) {
        scored.push({ doc, score: 3 });
      }
    }
    scored.sort((a, b) => a.score - b.score || a.doc.title.localeCompare(b.doc.title));
    return scored.slice(0, 12).map((s) => s.doc);
  }, [currentDocId, docs, trigger]);

  useEffect(() => {
    setSelectedIndex(0);
  }, [trigger?.query, trigger?.range.from]);

  useEffect(() => {
    if (!trigger) {
      setCoords(null);
      return;
    }
    try {
      const rect = editor.view.coordsAtPos(trigger.range.from);
      const viewportW = window.innerWidth;
      const viewportH = window.innerHeight;
      const left = Math.max(12, Math.min(rect.left, viewportW - MENU_WIDTH - 12));
      const spaceBelow = viewportH - rect.bottom;
      const top =
        spaceBelow < MENU_MAX_HEIGHT + 16 && rect.top > MENU_MAX_HEIGHT + 16
          ? Math.max(12, rect.top - MENU_MAX_HEIGHT - 8)
          : rect.bottom + 6;
      setCoords({ top, left });
    } catch {
      setCoords(null);
    }
  }, [editor, trigger]);

  const selectDoc = useCallback(
    (doc: WikiDocItem) => {
      if (!trigger) return;
      const label = doc.title.trim() || doc.filename;
      editor
        .chain()
        .focus()
        .deleteRange(trigger.range)
        .insertContent([
          {
            type: "text",
            text: label,
            marks: [{ type: "link", attrs: { href: `/spaces/${spaceId}/doc/${doc.id}` } }],
          },
          {
            type: "text",
            text: " ",
          },
        ])
        .run();
      onClose();
    },
    [editor, onClose, spaceId, trigger],
  );

  useEffect(() => {
    if (!trigger) {
      keyHandlerRef.current = null;
      return;
    }
    keyHandlerRef.current = (event: KeyboardEvent) => {
      if (event.key === "Escape") {
        event.preventDefault();
        onClose();
        return true;
      }
      if (filtered.length === 0) return false;
      if (event.key === "ArrowDown") {
        event.preventDefault();
        setSelectedIndex((prev) => (prev + 1) % filtered.length);
        return true;
      }
      if (event.key === "ArrowUp") {
        event.preventDefault();
        setSelectedIndex((prev) => (prev - 1 + filtered.length) % filtered.length);
        return true;
      }
      if (event.key === "Enter" || event.key === "Tab") {
        event.preventDefault();
        const chosen = filtered[selectedIndex] ?? filtered[0];
        if (chosen) selectDoc(chosen);
        return true;
      }
      return false;
    };
    return () => {
      keyHandlerRef.current = null;
    };
  }, [filtered, keyHandlerRef, onClose, selectDoc, selectedIndex, trigger]);

  useEffect(() => {
    const active = listRef.current?.querySelector<HTMLElement>('[data-selected="true"]');
    active?.scrollIntoView({ block: "nearest" });
  }, [selectedIndex]);

  if (!trigger || !coords) return null;

  return (
    <div
      role="listbox"
      aria-label="Link to document"
      style={{ top: coords.top, left: coords.left, width: MENU_WIDTH }}
      className="fixed z-50 overflow-hidden rounded-lg border border-border bg-card text-foreground shadow-lg"
    >
      <div className="flex items-center justify-between border-b border-border/70 px-3 py-2 text-sm font-medium text-muted-foreground">
        <span>Link to document</span>
        <span className="font-mono text-sm">[[</span>
      </div>
      <div ref={listRef} data-scrollable className="max-h-60 space-y-0.5 overflow-y-auto p-1.5">
        {filtered.length === 0 ? (
          <div className="px-3 py-3 text-sm text-muted-foreground">
            {docs.length <= 1 ? "No other documents in this space" : "No matching documents"}
          </div>
        ) : (
          filtered.map((doc, idx) => {
            const isSelected = idx === selectedIndex;
            const title = doc.title.trim() || doc.filename;
            return (
              <button
                key={doc.id}
                type="button"
                role="option"
                aria-selected={isSelected}
                data-selected={isSelected ? "true" : "false"}
                onMouseDown={(e) => {
                  e.preventDefault();
                  selectDoc(doc);
                }}
                onMouseEnter={() => setSelectedIndex(idx)}
                className={`flex w-full items-center gap-2.5 rounded-md px-2.5 py-2 text-left transition-colors ${
                  isSelected ? "bg-accent text-accent-foreground" : "text-foreground hover:bg-muted/60"
                }`}
              >
                {doc.is_markdown ? (
                  <Icon icon={Layers01Icon} className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                ) : (
                  <Icon icon={File01Icon} className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                )}
                <span className="flex min-w-0 flex-1 flex-col gap-0.5">
                  <FadeText fadeWidth={12} className="block text-sm font-medium leading-snug">
                    {title}
                  </FadeText>
                  {doc.filename && doc.filename !== title && (
                    <FadeText fadeWidth={12} className="block text-sm leading-snug text-muted-foreground">
                      {doc.filename}
                    </FadeText>
                  )}
                </span>
              </button>
            );
          })
        )}
      </div>
    </div>
  );
}
