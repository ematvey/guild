// Notion-style left-gutter "+" block inserter for RichMarkdownEditor.
// Quietly appears in the left margin beside the hovered/active body block and
// opens a clean popover to insert headings, lists, tables, images, code blocks,
// quotes, dividers, or wiki-links without needing to memorize `/` shortcuts.

import { FadeText } from "@guild/ui/components/fade-text";
import type { Editor } from "@tiptap/core";
import {
  Add01Icon,
  Album02Icon,
  CheckmarkSquare02Icon,
  File01Icon,
  Heading01Icon,
  Heading02Icon,
  Heading03Icon,
  LeftToRightListBulletIcon,
  LeftToRightListNumberIcon,
  MinusSignIcon,
  ParagraphIcon,
  QuoteDownIcon,
  SourceCodeIcon,
  TableIcon,
} from "@hugeicons/core-free-icons";
import { Icon, type IconData } from "@guild/ui/components/icon";
import { useCallback, useEffect, useRef, useState } from "react";

export interface BlockGutterMenuProps {
  editor: Editor;
  containerRef: React.RefObject<HTMLDivElement | null>;
  editable: boolean;
  disabled?: boolean;
  onTriggerImageUpload: (range: { from: number; to: number }) => void;
}

interface HoveredBlock {
  top: number;
  blockPos: number;
  blockEnd: number;
  isEmptyParagraph: boolean;
}

interface InsertItem {
  id: string;
  section: "basic" | "media";
  label: string;
  description: string;
  icon: IconData;
  run: (
    editor: Editor,
    target: HoveredBlock,
    triggerImageUpload: (range: { from: number; to: number }) => void,
  ) => void;
}

function focusTargetBlock(editor: Editor, target: HoveredBlock) {
  if (target.isEmptyParagraph) {
    return editor
      .chain()
      .focus()
      .setTextSelection(target.blockPos + 1);
  }
  const insertAt = Math.min(target.blockEnd, editor.state.doc.content.size);
  return editor
    .chain()
    .focus()
    .insertContentAt(insertAt, { type: "paragraph" })
    .setTextSelection(insertAt + 1);
}

const INSERT_ITEMS: InsertItem[] = [
  {
    id: "text",
    section: "basic",
    label: "Text",
    description: "Plain paragraph",
    icon: ParagraphIcon,
    run: (ed, target) => {
      focusTargetBlock(ed, target).setParagraph().run();
    },
  },
  {
    id: "h1",
    section: "basic",
    label: "Heading 1",
    description: "Big section heading",
    icon: Heading01Icon,
    run: (ed, target) => {
      focusTargetBlock(ed, target).setHeading({ level: 1 }).run();
    },
  },
  {
    id: "h2",
    section: "basic",
    label: "Heading 2",
    description: "Medium section heading",
    icon: Heading02Icon,
    run: (ed, target) => {
      focusTargetBlock(ed, target).setHeading({ level: 2 }).run();
    },
  },
  {
    id: "h3",
    section: "basic",
    label: "Heading 3",
    description: "Small subsection heading",
    icon: Heading03Icon,
    run: (ed, target) => {
      focusTargetBlock(ed, target).setHeading({ level: 3 }).run();
    },
  },
  {
    id: "bullet-list",
    section: "basic",
    label: "Bulleted list",
    description: "Simple bullet list",
    icon: LeftToRightListBulletIcon,
    run: (ed, target) => {
      focusTargetBlock(ed, target).toggleBulletList().run();
    },
  },
  {
    id: "ordered-list",
    section: "basic",
    label: "Numbered list",
    description: "Sequential numbered list",
    icon: LeftToRightListNumberIcon,
    run: (ed, target) => {
      focusTargetBlock(ed, target).toggleOrderedList().run();
    },
  },
  {
    id: "task-list",
    section: "basic",
    label: "To-do list",
    description: "Checkboxes for tasks",
    icon: CheckmarkSquare02Icon,
    run: (ed, target) => {
      focusTargetBlock(ed, target).toggleTaskList().run();
    },
  },
  {
    id: "quote",
    section: "basic",
    label: "Quote / Callout",
    description: "Highlighted note or quote",
    icon: QuoteDownIcon,
    run: (ed, target) => {
      focusTargetBlock(ed, target).toggleBlockquote().run();
    },
  },
  {
    id: "divider",
    section: "basic",
    label: "Divider",
    description: "Visual horizontal rule",
    icon: MinusSignIcon,
    run: (ed, target) => {
      focusTargetBlock(ed, target).setHorizontalRule().run();
    },
  },
  {
    id: "table",
    section: "media",
    label: "Table",
    description: "3×3 table with header row",
    icon: TableIcon,
    run: (ed, target) => {
      focusTargetBlock(ed, target).insertTable({ rows: 3, cols: 3, withHeaderRow: true }).run();
    },
  },
  {
    id: "image",
    section: "media",
    label: "Image",
    description: "Upload image to space",
    icon: Album02Icon,
    run: (ed, target, triggerImageUpload) => {
      if (target.isEmptyParagraph) {
        const pos = target.blockPos + 1;
        ed.chain().focus().setTextSelection(pos).run();
        triggerImageUpload({ from: pos, to: pos });
      } else {
        const insertAt = Math.min(target.blockEnd, ed.state.doc.content.size);
        ed.chain()
          .focus()
          .insertContentAt(insertAt, { type: "paragraph" })
          .setTextSelection(insertAt + 1)
          .run();
        triggerImageUpload({ from: insertAt + 1, to: insertAt + 1 });
      }
    },
  },
  {
    id: "code-block",
    section: "media",
    label: "Code block",
    description: "Syntax-highlighted code",
    icon: SourceCodeIcon,
    run: (ed, target) => {
      focusTargetBlock(ed, target).toggleCodeBlock().run();
    },
  },
  {
    id: "wiki-link",
    section: "media",
    label: "Link to page",
    description: "Reference another document",
    icon: File01Icon,
    run: (ed, target) => {
      focusTargetBlock(ed, target).insertContent("[[").run();
    },
  },
];

function resolveTopLevelBlockInfo(editor: Editor, containerEl: HTMLElement, blockEl: HTMLElement): HoveredBlock | null {
  try {
    const rawPos = editor.view.posAtDOM(blockEl, 0);
    const clampedPos = Math.max(0, Math.min(rawPos, editor.state.doc.content.size));
    const $pos = editor.state.doc.resolve(clampedPos);
    const topIndex = $pos.depth >= 1 ? $pos.index(0) : 0;
    const node = editor.state.doc.child(topIndex);

    let blockPos = 0;
    for (let i = 0; i < topIndex; i += 1) {
      blockPos += editor.state.doc.child(i).nodeSize;
    }
    const blockEnd = blockPos + node.nodeSize;
    const isEmptyParagraph = node.type.name === "paragraph" && node.content.size === 0;

    const blockRect = blockEl.getBoundingClientRect();
    const containerRect = containerEl.getBoundingClientRect();
    const top = blockRect.top - containerRect.top + Math.min(4, Math.max(0, (blockRect.height - 24) / 2));

    return { top, blockPos, blockEnd, isEmptyParagraph };
  } catch {
    return null;
  }
}

export function BlockGutterMenu({
  editor,
  containerRef,
  editable,
  disabled = false,
  onTriggerImageUpload,
}: BlockGutterMenuProps) {
  const [hovered, setHovered] = useState<HoveredBlock | null>(null);
  const [menuOpen, setMenuOpen] = useState(false);
  const [menuCoords, setMenuCoords] = useState<{ top: number; left: number } | null>(null);
  const buttonRef = useRef<HTMLButtonElement | null>(null);
  const menuRef = useRef<HTMLDivElement | null>(null);
  const hideTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  const cancelPendingHide = useCallback(() => {
    if (hideTimerRef.current !== null) {
      clearTimeout(hideTimerRef.current);
      hideTimerRef.current = null;
    }
  }, []);

  const scheduleHide = useCallback(() => {
    cancelPendingHide();
    hideTimerRef.current = setTimeout(() => {
      hideTimerRef.current = null;
      setHovered(null);
    }, 180);
  }, [cancelPendingHide]);

  useEffect(() => cancelPendingHide, [cancelPendingHide]);

  // Track hovered top-level block in the editor canvas (including the left gutter).
  useEffect(() => {
    if (disabled || !editable) {
      cancelPendingHide();
      setHovered(null);
      setMenuOpen(false);
      return;
    }
    const containerEl = containerRef.current;
    if (!containerEl) return;

    const handleMouseMove = (event: MouseEvent) => {
      if (menuOpen) return;
      cancelPendingHide();
      // Keep the active "+" button pinned while the pointer is directly over it.
      if (buttonRef.current?.contains(event.target as Node)) return;

      const pmEl = editor.view.dom as HTMLElement;
      const children = Array.from(pmEl.children) as HTMLElement[];
      if (children.length === 0) return;

      const y = event.clientY;
      let matched: HTMLElement | null = null;
      for (const child of children) {
        const rect = child.getBoundingClientRect();
        if (y >= rect.top - 8 && y <= rect.bottom + 8) {
          matched = child;
          break;
        }
      }
      if (!matched) return;

      const info = resolveTopLevelBlockInfo(editor, containerEl, matched);
      setHovered(info);
    };

    const handleMouseLeave = (event: MouseEvent) => {
      if (menuOpen) return;
      const related = event.relatedTarget as Node | null;
      if (
        related &&
        (containerEl.contains(related) || buttonRef.current?.contains(related) || menuRef.current?.contains(related))
      ) {
        return;
      }
      scheduleHide();
    };

    containerEl.addEventListener("mousemove", handleMouseMove);
    containerEl.addEventListener("mouseleave", handleMouseLeave);
    return () => {
      containerEl.removeEventListener("mousemove", handleMouseMove);
      containerEl.removeEventListener("mouseleave", handleMouseLeave);
    };
  }, [cancelPendingHide, containerRef, disabled, editable, editor, menuOpen, scheduleHide]);

  // Also show "+" on the active caret block when editing an empty paragraph.
  useEffect(() => {
    if (disabled || !editable) return;
    const syncFromCaret = () => {
      if (menuOpen) return;
      const containerEl = containerRef.current;
      if (!containerEl) return;
      const { $from } = editor.state.selection;
      if ($from.depth < 1) return;
      const topIndex = $from.index(0);
      const node = editor.state.doc.child(topIndex);
      if (node.type.name === "paragraph" && node.content.size === 0) {
        const pmEl = editor.view.dom as HTMLElement;
        const blockEl = pmEl.children[topIndex] as HTMLElement | undefined;
        if (blockEl) {
          const info = resolveTopLevelBlockInfo(editor, containerEl, blockEl);
          if (info) setHovered(info);
        }
      }
    };
    editor.on("selectionUpdate", syncFromCaret);
    return () => {
      editor.off("selectionUpdate", syncFromCaret);
    };
  }, [containerRef, disabled, editable, editor, menuOpen]);

  // Close menu on outside click or Escape.
  useEffect(() => {
    if (!menuOpen) return;
    const onMouseDown = (e: MouseEvent) => {
      const target = e.target as Node;
      if (menuRef.current?.contains(target) || buttonRef.current?.contains(target)) return;
      setMenuOpen(false);
    };
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        setMenuOpen(false);
        editor.commands.focus();
      }
    };
    document.addEventListener("mousedown", onMouseDown);
    document.addEventListener("keydown", onKeyDown);
    return () => {
      document.removeEventListener("mousedown", onMouseDown);
      document.removeEventListener("keydown", onKeyDown);
    };
  }, [editor, menuOpen]);

  const toggleMenu = useCallback(() => {
    if (menuOpen) {
      setMenuOpen(false);
      return;
    }
    const btn = buttonRef.current;
    if (!btn) return;
    const rect = btn.getBoundingClientRect();
    const menuWidth = 300;
    const menuMaxH = 360;
    const left = Math.max(12, Math.min(rect.left, window.innerWidth - menuWidth - 12));
    const spaceBelow = window.innerHeight - rect.bottom;
    const top =
      spaceBelow < menuMaxH + 16 && rect.top > menuMaxH + 16 ? Math.max(12, rect.top - menuMaxH - 6) : rect.bottom + 6;
    setMenuCoords({ top, left });
    setMenuOpen(true);
  }, [menuOpen]);

  if (disabled || !editable || !hovered) return null;

  const basicItems = INSERT_ITEMS.filter((i) => i.section === "basic");
  const mediaItems = INSERT_ITEMS.filter((i) => i.section === "media");

  return (
    <>
      <button
        ref={buttonRef}
        type="button"
        title="Add block"
        aria-label="Insert block"
        aria-haspopup="menu"
        aria-expanded={menuOpen}
        onMouseEnter={cancelPendingHide}
        onMouseDown={(e) => {
          e.preventDefault();
          toggleMenu();
        }}
        style={{ top: hovered.top }}
        className={`absolute left-1 z-20 hidden size-6 items-center justify-center rounded-md transition-colors sm:inline-flex ${
          menuOpen ? "bg-secondary text-foreground" : "text-muted-foreground/70 hover:bg-muted hover:text-foreground"
        }`}
      >
        <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
      </button>

      {menuOpen && menuCoords && (
        <div
          ref={menuRef}
          role="menu"
          aria-label="Insert block"
          style={{ top: menuCoords.top, left: menuCoords.left, width: 300 }}
          data-scrollable
          className="fixed z-50 max-h-[22rem] space-y-0.5 overflow-y-auto rounded-lg border border-border bg-card p-1.5 text-foreground shadow-xl"
        >
          <div className="px-2.5 py-1.5 text-sm font-medium text-muted-foreground">Media &amp; data</div>
          {mediaItems.map((item) => (
            <button
              key={item.id}
              type="button"
              role="menuitem"
              onMouseDown={(e) => {
                e.preventDefault();
                setMenuOpen(false);
                item.run(editor, hovered, onTriggerImageUpload);
              }}
              className="flex w-full items-center gap-3 rounded-md px-2.5 py-2 text-left transition-colors hover:bg-accent hover:text-accent-foreground"
            >
              <span className="flex size-7 shrink-0 items-center justify-center rounded-md border border-border/70 bg-background text-muted-foreground">
                <Icon icon={item.icon} className="size-3.5" aria-hidden="true" />
              </span>
              <span className="flex min-w-0 flex-1 flex-col gap-0.5">
                <FadeText fadeWidth={12} className="block text-sm font-medium leading-snug">
                  {item.label}
                </FadeText>
                <FadeText fadeWidth={12} className="block text-sm leading-snug text-muted-foreground">
                  {item.description}
                </FadeText>
              </span>
            </button>
          ))}

          <div className="my-1.5 border-t border-border/60" />
          <div className="px-2.5 py-1.5 text-sm font-medium text-muted-foreground">Basic blocks</div>
          {basicItems.map((item) => (
            <button
              key={item.id}
              type="button"
              role="menuitem"
              onMouseDown={(e) => {
                e.preventDefault();
                setMenuOpen(false);
                item.run(editor, hovered, onTriggerImageUpload);
              }}
              className="flex w-full items-center gap-3 rounded-md px-2.5 py-2 text-left transition-colors hover:bg-accent hover:text-accent-foreground"
            >
              <span className="flex size-7 shrink-0 items-center justify-center rounded-md border border-border/70 bg-background text-muted-foreground">
                <Icon icon={item.icon} className="size-3.5" aria-hidden="true" />
              </span>
              <span className="flex min-w-0 flex-1 flex-col gap-0.5">
                <FadeText fadeWidth={12} className="block text-sm font-medium leading-snug">
                  {item.label}
                </FadeText>
                <FadeText fadeWidth={12} className="block text-sm leading-snug text-muted-foreground">
                  {item.description}
                </FadeText>
              </span>
            </button>
          ))}
        </div>
      )}
    </>
  );
}
