// Notion/Linear-style `/` slash command popover for inserting blocks,
// checklists, tables, images, and wiki-links in RichMarkdownEditor.

import { FadeText } from "@guild/ui/components/fade-text";
import type { Editor } from "@tiptap/core";
import {
  Album02Icon,
  CheckmarkSquare02Icon,
  File01Icon,
  Heading01Icon,
  Heading02Icon,
  Heading03Icon,
  LeftToRightListBulletIcon,
  LeftToRightListNumberIcon,
  MinusSignIcon,
  QuoteDownIcon,
  SourceCodeIcon,
  TableIcon,
} from "@hugeicons/core-free-icons";
import { Icon, type IconData } from "@guild/ui/components/icon";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";

export interface SlashTriggerMatch {
  query: string;
  range: { from: number; to: number };
}

export interface SlashCommandItem {
  id: string;
  title: string;
  description: string;
  keywords: string[];
  icon: IconData;
  shortcut?: string;
  run: (editor: Editor, range: { from: number; to: number }) => void;
}

const SLASH_TRIGGER_RE = /(?:^|\s)\/([^\s/]*)$/;

/** Detects an active `/` command query immediately before the collapsed caret. */
export function findSlashTrigger(editor: Editor): SlashTriggerMatch | null {
  if (!editor.isEditable) return null;
  const { selection } = editor.state;
  if (!selection.empty) return null;
  if (editor.isActive("codeBlock") || editor.isActive("code")) return null;

  const { $from } = selection;
  const textBefore = $from.parent.textBetween(0, $from.parentOffset, "\0", "\0");
  const match = SLASH_TRIGGER_RE.exec(textBefore);
  if (!match) return null;

  const query = match[1] ?? "";
  const from = $from.pos - query.length - 1;
  const to = $from.pos;
  if (from < 0) return null;
  return { query, range: { from, to } };
}

export interface SlashCommandMenuProps {
  editor: Editor;
  trigger: SlashTriggerMatch | null;
  onClose: () => void;
  onTriggerImageUpload: (range: { from: number; to: number }) => void;
  keyHandlerRef: React.MutableRefObject<((event: KeyboardEvent) => boolean) | null>;
}

const MENU_WIDTH = 320;
const MENU_MAX_HEIGHT = 320;

export function SlashCommandMenu({
  editor,
  trigger,
  onClose,
  onTriggerImageUpload,
  keyHandlerRef,
}: SlashCommandMenuProps) {
  const [selectedIndex, setSelectedIndex] = useState(0);
  const [coords, setCoords] = useState<{ top: number; left: number } | null>(null);
  const listRef = useRef<HTMLDivElement | null>(null);

  const commands = useMemo<SlashCommandItem[]>(
    () => [
      {
        id: "h1",
        title: "Heading 1",
        description: "Large document title",
        keywords: ["h1", "heading", "title", "#"],
        icon: Heading01Icon,
        shortcut: "#",
        run: (ed, range) => ed.chain().focus().deleteRange(range).setHeading({ level: 1 }).run(),
      },
      {
        id: "h2",
        title: "Heading 2",
        description: "Section heading",
        keywords: ["h2", "heading", "section", "##"],
        icon: Heading02Icon,
        shortcut: "##",
        run: (ed, range) => ed.chain().focus().deleteRange(range).setHeading({ level: 2 }).run(),
      },
      {
        id: "h3",
        title: "Heading 3",
        description: "Subsection heading",
        keywords: ["h3", "heading", "subsection", "###"],
        icon: Heading03Icon,
        shortcut: "###",
        run: (ed, range) => ed.chain().focus().deleteRange(range).setHeading({ level: 3 }).run(),
      },
      {
        id: "bullet-list",
        title: "Bullet list",
        description: "Unordered list of items",
        keywords: ["bullet", "list", "ul", "-"],
        icon: LeftToRightListBulletIcon,
        run: (ed, range) => ed.chain().focus().deleteRange(range).toggleBulletList().run(),
      },
      {
        id: "ordered-list",
        title: "Numbered list",
        description: "Ordered sequential list",
        keywords: ["number", "numbered", "ordered", "list", "ol", "1."],
        icon: LeftToRightListNumberIcon,
        run: (ed, range) => ed.chain().focus().deleteRange(range).toggleOrderedList().run(),
      },
      {
        id: "task-list",
        title: "Task checklist",
        description: "Interactive checkboxes",
        keywords: ["task", "todo", "checklist", "checkbox", "check"],
        icon: CheckmarkSquare02Icon,
        run: (ed, range) => ed.chain().focus().deleteRange(range).toggleTaskList().run(),
      },
      {
        id: "code-block",
        title: "Code block",
        description: "Syntax-highlighted code",
        keywords: ["code", "fence", "snippet", "pre", "```"],
        icon: SourceCodeIcon,
        shortcut: "```",
        run: (ed, range) => ed.chain().focus().deleteRange(range).toggleCodeBlock().run(),
      },
      {
        id: "table",
        title: "Table",
        description: "3×3 table with header row",
        keywords: ["table", "grid", "columns", "rows"],
        icon: TableIcon,
        run: (ed, range) =>
          ed.chain().focus().deleteRange(range).insertTable({ rows: 3, cols: 3, withHeaderRow: true }).run(),
      },
      {
        id: "quote",
        title: "Callout / Quote",
        description: "Highlighted note or quotation",
        keywords: ["quote", "callout", "blockquote", "note", ">"],
        icon: QuoteDownIcon,
        shortcut: ">",
        run: (ed, range) => ed.chain().focus().deleteRange(range).toggleBlockquote().run(),
      },
      {
        id: "divider",
        title: "Divider",
        description: "Horizontal section rule",
        keywords: ["divider", "hr", "line", "separator", "---"],
        icon: MinusSignIcon,
        shortcut: "---",
        run: (ed, range) => ed.chain().focus().deleteRange(range).setHorizontalRule().run(),
      },
      {
        id: "image",
        title: "Image",
        description: "Upload an image to this space",
        keywords: ["image", "img", "photo", "picture", "upload"],
        icon: Album02Icon,
        run: (_ed, range) => {
          onTriggerImageUpload(range);
        },
      },
      {
        id: "wiki-link",
        title: "Link to document",
        description: "Insert a [[ wiki-link to a space doc",
        keywords: ["link", "wiki", "doc", "document", "reference", "[["],
        icon: File01Icon,
        shortcut: "[[",
        run: (ed, range) => ed.chain().focus().deleteRange(range).insertContent("[[").run(),
      },
    ],
    [onTriggerImageUpload],
  );

  const filtered = useMemo(() => {
    if (!trigger) return [];
    const q = trigger.query.trim().toLowerCase();
    if (!q) return commands;
    return commands.filter(
      (item) =>
        item.title.toLowerCase().includes(q) ||
        item.description.toLowerCase().includes(q) ||
        item.keywords.some((kw) => kw.includes(q)),
    );
  }, [commands, trigger]);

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

  const executeItem = useCallback(
    (item: SlashCommandItem) => {
      if (!trigger) return;
      item.run(editor, trigger.range);
      onClose();
    },
    [editor, onClose, trigger],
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
        if (chosen) executeItem(chosen);
        return true;
      }
      return false;
    };
    return () => {
      keyHandlerRef.current = null;
    };
  }, [executeItem, filtered, keyHandlerRef, onClose, selectedIndex, trigger]);

  useEffect(() => {
    const active = listRef.current?.querySelector<HTMLElement>('[data-selected="true"]');
    active?.scrollIntoView({ block: "nearest" });
  }, [selectedIndex]);

  if (!trigger || !coords) return null;

  return (
    <div
      role="listbox"
      aria-label="Insert block"
      style={{ top: coords.top, left: coords.left, width: MENU_WIDTH }}
      className="fixed z-50 overflow-hidden rounded-lg border border-border bg-card text-foreground shadow-lg"
    >
      <div className="border-b border-border/70 px-3 py-2 text-sm font-medium text-muted-foreground">Insert block</div>
      <div ref={listRef} className="max-h-72 space-y-0.5 overflow-y-auto p-1.5">
        {filtered.length === 0 ? (
          <div className="px-3 py-3 text-sm text-muted-foreground">No matching commands</div>
        ) : (
          filtered.map((item, idx) => {
            const isSelected = idx === selectedIndex;
            return (
              <button
                key={item.id}
                type="button"
                role="option"
                aria-selected={isSelected}
                data-selected={isSelected ? "true" : "false"}
                onMouseDown={(e) => {
                  e.preventDefault();
                  executeItem(item);
                }}
                onMouseEnter={() => setSelectedIndex(idx)}
                className={`flex w-full items-center gap-3 rounded-md px-2.5 py-2 text-left transition-colors ${
                  isSelected ? "bg-accent text-accent-foreground" : "text-foreground hover:bg-muted/60"
                }`}
              >
                <span className="flex size-7 shrink-0 items-center justify-center rounded-md border border-border/70 bg-background text-muted-foreground">
                  <Icon icon={item.icon} className="size-3.5" aria-hidden="true" />
                </span>
                <span className="flex min-w-0 flex-1 flex-col gap-0.5">
                  <FadeText fadeWidth={12} className="block text-sm font-medium leading-snug">
                    {item.title}
                  </FadeText>
                  <FadeText fadeWidth={12} className="block text-sm leading-snug text-muted-foreground">
                    {item.description}
                  </FadeText>
                </span>
                {item.shortcut && (
                  <span className="ml-1 shrink-0 rounded bg-muted px-1.5 py-0.5 font-mono text-sm leading-none text-muted-foreground">
                    {item.shortcut}
                  </span>
                )}
              </button>
            );
          })
        )}
      </div>
    </div>
  );
}
