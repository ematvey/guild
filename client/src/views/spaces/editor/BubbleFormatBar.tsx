// Notion-style floating formatting toolbar for selected text inside
// RichMarkdownEditor (edit mode only), featuring a "Turn into" block dropdown,
// inline formatting marks, and inline link editing.

import { FadeText } from "@guild/ui/components/fade-text";
import type { Editor } from "@tiptap/core";
import { NodeSelection } from "@tiptap/pm/state";
import { BubbleMenu } from "@tiptap/react/menus";
import {
  ArrowDown01Icon,
  Cancel01Icon,
  CheckmarkSquare02Icon,
  CodeIcon,
  Heading01Icon,
  Heading02Icon,
  Heading03Icon,
  HighlighterIcon,
  LeftToRightListBulletIcon,
  LeftToRightListNumberIcon,
  Link01Icon,
  ParagraphIcon,
  QuoteDownIcon,
  SourceCodeIcon,
  TextBoldIcon,
  TextItalicIcon,
  TextStrikethroughIcon,
  Tick02Icon,
  Unlink01Icon,
} from "@hugeicons/core-free-icons";
import { Icon, type IconData } from "@guild/ui/components/icon";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";

export interface BubbleFormatBarProps {
  editor: Editor;
  disabled?: boolean;
}

interface BlockTypeOption {
  id: string;
  label: string;
  shortLabel: string;
  icon: IconData;
  isActive: (editor: Editor) => boolean;
  apply: (editor: Editor) => void;
}

const BLOCK_TYPE_OPTIONS: BlockTypeOption[] = [
  {
    id: "paragraph",
    label: "Text",
    shortLabel: "Text",
    icon: ParagraphIcon,
    isActive: (ed) =>
      ed.isActive("paragraph") &&
      !ed.isActive("bulletList") &&
      !ed.isActive("orderedList") &&
      !ed.isActive("taskList") &&
      !ed.isActive("blockquote"),
    apply: (ed) => {
      ed.chain().focus().clearNodes().setParagraph().run();
    },
  },
  {
    id: "h1",
    label: "Heading 1",
    shortLabel: "Heading 1",
    icon: Heading01Icon,
    isActive: (ed) => ed.isActive("heading", { level: 1 }),
    apply: (ed) => {
      ed.chain().focus().clearNodes().setHeading({ level: 1 }).run();
    },
  },
  {
    id: "h2",
    label: "Heading 2",
    shortLabel: "Heading 2",
    icon: Heading02Icon,
    isActive: (ed) => ed.isActive("heading", { level: 2 }),
    apply: (ed) => {
      ed.chain().focus().clearNodes().setHeading({ level: 2 }).run();
    },
  },
  {
    id: "h3",
    label: "Heading 3",
    shortLabel: "Heading 3",
    icon: Heading03Icon,
    isActive: (ed) => ed.isActive("heading", { level: 3 }),
    apply: (ed) => {
      ed.chain().focus().clearNodes().setHeading({ level: 3 }).run();
    },
  },
  {
    id: "bullet-list",
    label: "Bulleted list",
    shortLabel: "Bulleted list",
    icon: LeftToRightListBulletIcon,
    isActive: (ed) => ed.isActive("bulletList"),
    apply: (ed) => {
      ed.chain().focus().toggleBulletList().run();
    },
  },
  {
    id: "ordered-list",
    label: "Numbered list",
    shortLabel: "Numbered list",
    icon: LeftToRightListNumberIcon,
    isActive: (ed) => ed.isActive("orderedList"),
    apply: (ed) => {
      ed.chain().focus().toggleOrderedList().run();
    },
  },
  {
    id: "task-list",
    label: "To-do list",
    shortLabel: "To-do",
    icon: CheckmarkSquare02Icon,
    isActive: (ed) => ed.isActive("taskList"),
    apply: (ed) => {
      ed.chain().focus().toggleTaskList().run();
    },
  },
  {
    id: "blockquote",
    label: "Quote",
    shortLabel: "Quote",
    icon: QuoteDownIcon,
    isActive: (ed) => ed.isActive("blockquote"),
    apply: (ed) => {
      ed.chain().focus().toggleBlockquote().run();
    },
  },
  {
    id: "code-block",
    label: "Code block",
    shortLabel: "Code",
    icon: SourceCodeIcon,
    isActive: (ed) => ed.isActive("codeBlock"),
    apply: (ed) => {
      ed.chain().focus().toggleCodeBlock().run();
    },
  },
];

function ToolbarButton({
  active = false,
  danger = false,
  label,
  onClick,
  children,
}: {
  active?: boolean;
  danger?: boolean;
  label: string;
  onClick: () => void;
  children: React.ReactNode;
}) {
  return (
    <button
      type="button"
      title={label}
      aria-label={label}
      aria-pressed={active}
      onMouseDown={(e) => {
        e.preventDefault();
        onClick();
      }}
      className={`inline-flex size-7 items-center justify-center rounded-md text-sm transition-colors ${
        active
          ? "bg-secondary text-foreground"
          : danger
            ? "text-muted-foreground hover:bg-destructive/10 hover:text-destructive"
            : "text-muted-foreground hover:bg-muted hover:text-foreground"
      }`}
    >
      {children}
    </button>
  );
}

const BUBBLE_MENU_OPTIONS = { placement: "top", offset: 10 } as const;

export function BubbleFormatBar({ editor, disabled = false }: BubbleFormatBarProps) {
  const [turnIntoOpen, setTurnIntoOpen] = useState(false);
  const [linkMode, setLinkMode] = useState(false);
  const [linkUrl, setLinkUrl] = useState("");
  const [, setTick] = useState(0);
  const barRef = useRef<HTMLDivElement | null>(null);
  const pointerInsideBarRef = useRef(false);
  const pointerResetCleanupRef = useRef<(() => void) | null>(null);
  const disabledRef = useRef(disabled);
  disabledRef.current = disabled;
  const isEditable = editor.isEditable;

  const markPointerInsideBar = useCallback(() => {
    pointerResetCleanupRef.current?.();
    pointerInsideBarRef.current = true;
    const reset = () => {
      pointerInsideBarRef.current = false;
      window.removeEventListener("mouseup", reset, true);
      window.clearTimeout(timerId);
      if (pointerResetCleanupRef.current === reset) {
        pointerResetCleanupRef.current = null;
      }
    };
    const timerId = window.setTimeout(reset, 0);
    window.addEventListener("mouseup", reset, { once: true, capture: true });
    pointerResetCleanupRef.current = reset;
  }, []);

  useEffect(() => {
    return () => {
      pointerResetCleanupRef.current?.();
    };
  }, []);

  const onHideRef = useRef<() => void>(() => {});
  onHideRef.current = () => {
    setTurnIntoOpen(false);
    setLinkMode(false);
  };

  const bubbleMenuOptions = useMemo(
    () => ({
      ...BUBBLE_MENU_OPTIONS,
      onHide: () => {
        onHideRef.current();
      },
    }),
    [],
  );

  const hideBubbleMenu = useCallback(() => {
    if (editor.isDestroyed) return;
    try {
      const view = editor.view;
      const tr = editor.state?.tr;
      if (view && tr) {
        view.dispatch(tr.setMeta("guildBubbleFormatBar", "hide"));
      }
    } catch {
      // Editor view may not be mounted yet or already torn down.
    }
  }, [editor]);

  const canEdit = useCallback(() => !disabledRef.current && editor.isEditable, [editor]);

  const shouldShow = useCallback(
    ({ editor: ed, state }: { editor: Editor; state: Editor["state"] }) => {
      if (disabledRef.current || !ed.isEditable) return false;
      if (state.selection instanceof NodeSelection) return false;
      if (ed.isActive("codeBlock")) return false;
      return !state.selection.empty;
    },
    [],
  );

  // Re-render toolbar active states on editor transactions (skipping
  // BubbleMenu's own meta-only option-update dispatches).
  useEffect(() => {
    const bump = (payload?: { transaction?: { docChanged?: boolean; selectionSet?: boolean; storedMarksSet?: boolean } }) => {
      const tr = payload?.transaction;
      if (tr && !tr.docChanged && !tr.selectionSet && !tr.storedMarksSet) return;
      setTick((t) => t + 1);
    };
    editor.on("selectionUpdate", bump);
    editor.on("transaction", bump);
    return () => {
      editor.off("selectionUpdate", bump);
      editor.off("transaction", bump);
    };
  }, [editor]);

  // Close popovers when selection collapses.
  useEffect(() => {
    const onSelectionUpdate = () => {
      if (editor.state.selection.empty) {
        setLinkMode(false);
        setTurnIntoOpen(false);
      }
    };
    editor.on("selectionUpdate", onSelectionUpdate);
    return () => {
      editor.off("selectionUpdate", onSelectionUpdate);
    };
  }, [editor]);

  // Reset popovers and hide the bubble overlay when disabled or read-only.
  useEffect(() => {
    if (disabled || !isEditable) {
      setTurnIntoOpen(false);
      setLinkMode(false);
      hideBubbleMenu();
    }
  }, [disabled, hideBubbleMenu, isEditable]);

  // Close popovers and dismiss the bubble overlay when the editor loses focus
  // to anything outside the bar (e.g., keyboard Tab out of ProseMirror, or
  // clicking outside after an earlier toolbar button left preventHide armed).
  useEffect(() => {
    const onEditorBlur = (payload?: { event?: FocusEvent }) => {
      const nextTarget = (payload?.event?.relatedTarget as Node | null) ?? null;
      if (nextTarget && barRef.current?.contains(nextTarget)) return;
      if (!nextTarget) {
        if (pointerInsideBarRef.current) return;
        const activeEl = document.activeElement;
        if (activeEl && barRef.current?.contains(activeEl)) return;
      }
      setTurnIntoOpen(false);
      setLinkMode(false);
      hideBubbleMenu();
    };
    editor.on("blur", onEditorBlur);
    return () => {
      editor.off("blur", onEditorBlur);
    };
  }, [editor, hideBubbleMenu]);

  // Close "Turn into" dropdown and link input on outside click.
  useEffect(() => {
    if (!turnIntoOpen && !linkMode) return;
    const onPointerDown = (e: MouseEvent) => {
      const target = e.target as Node | null;
      if (barRef.current && target && !barRef.current.contains(target)) {
        setTurnIntoOpen(false);
        setLinkMode(false);
        let editorDom: Node | null = null;
        try {
          editorDom = editor.view?.dom ?? null;
        } catch {
          editorDom = null;
        }
        if (!editorDom?.contains(target)) {
          hideBubbleMenu();
        }
      }
    };
    document.addEventListener("mousedown", onPointerDown);
    return () => {
      document.removeEventListener("mousedown", onPointerDown);
    };
  }, [editor, hideBubbleMenu, linkMode, turnIntoOpen]);

  // Intercept Escape in window capture phase (before Radix DismissableLayer's
  // document listener) so closing the Turn-into popover or link input never
  // dismisses a parent Dialog.
  useEffect(() => {
    if (disabled || !isEditable || (!turnIntoOpen && !linkMode)) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      if (disabledRef.current || !editor.isEditable) {
        setTurnIntoOpen(false);
        setLinkMode(false);
        return;
      }
      e.preventDefault();
      e.stopPropagation();
      e.stopImmediatePropagation();
      setTurnIntoOpen(false);
      setLinkMode(false);
      editor.commands.focus();
    };
    window.addEventListener("keydown", onKeyDown, { capture: true });
    return () => {
      window.removeEventListener("keydown", onKeyDown, { capture: true });
    };
  }, [disabled, editor, isEditable, linkMode, turnIntoOpen]);

  const openLinkInput = () => {
    if (!canEdit()) return;
    const existing = editor.getAttributes("link").href;
    setLinkUrl(typeof existing === "string" ? existing : "");
    setTurnIntoOpen(false);
    setLinkMode(true);
  };

  const applyLink = () => {
    if (!canEdit()) {
      setLinkMode(false);
      return;
    }
    const trimmed = linkUrl.trim();
    if (!trimmed) {
      editor.chain().focus().unsetLink().run();
      setLinkMode(false);
      return;
    }
    const href = /^(?:https?:\/\/|mailto:|\/(?!\/))/i.test(trimmed) ? trimmed : `https://${trimmed}`;
    editor.chain().focus().extendMarkRange("link").setLink({ href }).run();
    setLinkMode(false);
  };

  const isLinkActive = editor.isActive("link");
  const activeOption = BLOCK_TYPE_OPTIONS.find((opt) => opt.isActive(editor)) ?? BLOCK_TYPE_OPTIONS[0];

  return (
    <BubbleMenu
      editor={editor}
      pluginKey="guildBubbleFormatBar"
      updateDelay={80}
      options={bubbleMenuOptions}
      shouldShow={shouldShow}
    >
      <div
        ref={barRef}
        onMouseDown={() => {
          if (linkMode || turnIntoOpen) {
            markPointerInsideBar();
          }
        }}
        onBlur={(e) => {
          const nextTarget = e.relatedTarget as Node | null;
          if (nextTarget && barRef.current?.contains(nextTarget)) return;
          if (nextTarget) {
            let editorDom: Node | null = null;
            try {
              editorDom = editor.view?.dom ?? null;
            } catch {
              editorDom = null;
            }
            if (editorDom?.contains(nextTarget)) return;
          }
          if (!nextTarget && pointerInsideBarRef.current) return;
          setTurnIntoOpen(false);
          setLinkMode(false);
          hideBubbleMenu();
        }}
        className="relative flex items-center gap-0.5 rounded-lg border border-border bg-card p-1 text-foreground shadow-lg"
      >
        {linkMode ? (
          <form
            className="flex items-center gap-1 px-1"
            onSubmit={(e) => {
              e.preventDefault();
              applyLink();
            }}
          >
            <input
              type="text"
              value={linkUrl}
              onChange={(e) => setLinkUrl(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Escape") {
                  if (disabledRef.current || !editor.isEditable) {
                    setLinkMode(false);
                    return;
                  }
                  e.preventDefault();
                  e.stopPropagation();
                  setLinkMode(false);
                  editor.commands.focus();
                }
              }}
              placeholder="https://example.com"
              aria-label="Link URL"
              autoFocus
              className="h-7 w-48 rounded-md border border-border bg-background px-2 text-sm text-foreground placeholder:text-muted-foreground focus:outline-none"
            />
            <button
              type="submit"
              title="Apply link"
              aria-label="Apply link"
              onMouseDown={(e) => e.preventDefault()}
              className="inline-flex size-7 items-center justify-center rounded-md bg-secondary text-foreground hover:bg-accent"
            >
              <Icon icon={Tick02Icon} className="size-3.5" aria-hidden="true" />
            </button>
            {isLinkActive && (
              <button
                type="button"
                title="Remove link"
                aria-label="Remove link"
                onMouseDown={(e) => e.preventDefault()}
                onClick={() => {
                  if (!canEdit()) {
                    setLinkMode(false);
                    return;
                  }
                  editor.chain().focus().unsetLink().run();
                  setLinkMode(false);
                }}
                className="inline-flex size-7 items-center justify-center rounded-md text-muted-foreground hover:bg-destructive/10 hover:text-destructive"
              >
                <Icon icon={Unlink01Icon} className="size-3.5" aria-hidden="true" />
              </button>
            )}
            <button
              type="button"
              title="Cancel"
              aria-label="Cancel"
              onMouseDown={(e) => e.preventDefault()}
              onClick={() => {
                setLinkMode(false);
                editor.commands.focus();
              }}
              className="inline-flex size-7 items-center justify-center rounded-md text-muted-foreground hover:bg-muted hover:text-foreground"
            >
              <Icon icon={Cancel01Icon} className="size-3.5" aria-hidden="true" />
            </button>
          </form>
        ) : (
          <>
            {/* Notion-style "Turn into" block type dropdown */}
            <div className="relative">
              <button
                type="button"
                aria-label="Turn into block type"
                aria-haspopup="menu"
                aria-expanded={turnIntoOpen}
                onMouseDown={(e) => {
                  e.preventDefault();
                  if (!canEdit()) return;
                  setTurnIntoOpen((open) => !open);
                }}
                className={`inline-flex h-7 items-center gap-1 rounded-md px-2 text-sm font-medium whitespace-nowrap transition-colors ${
                  turnIntoOpen
                    ? "bg-secondary text-foreground"
                    : "text-foreground/90 hover:bg-muted hover:text-foreground"
                }`}
              >
                <span>{activeOption.shortLabel}</span>
                <Icon icon={ArrowDown01Icon} className="size-3 text-muted-foreground" aria-hidden="true" />
              </button>

              {turnIntoOpen && (
                <div
                  role="menu"
                  aria-label="Turn into"
                  className="absolute top-full left-0 z-50 mt-1.5 w-48 overflow-hidden rounded-lg border border-border bg-card p-1 text-foreground shadow-xl"
                >
                  <div className="px-2 py-1 text-sm font-medium text-muted-foreground">Turn into</div>
                  {BLOCK_TYPE_OPTIONS.map((opt) => {
                    const active = opt.id === activeOption.id;
                    return (
                      <button
                        key={opt.id}
                        type="button"
                        role="menuitemradio"
                        aria-checked={active}
                        onMouseDown={(e) => {
                          e.preventDefault();
                          if (!canEdit()) {
                            setTurnIntoOpen(false);
                            return;
                          }
                          opt.apply(editor);
                          setTurnIntoOpen(false);
                        }}
                        className={`flex w-full items-center gap-2 rounded-md px-2 py-1.5 text-left text-sm transition-colors ${
                          active ? "bg-accent text-accent-foreground font-medium" : "text-foreground hover:bg-muted/70"
                        }`}
                      >
                        <Icon icon={opt.icon} className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                        <FadeText fadeWidth={12} className="flex-1">
                          {opt.label}
                        </FadeText>
                        {active && (
                          <Icon icon={Tick02Icon} className="size-3 shrink-0 text-foreground" aria-hidden="true" />
                        )}
                      </button>
                    );
                  })}
                </div>
              )}
            </div>

            <span className="mx-0.5 h-4 w-px bg-border" aria-hidden="true" />

            <ToolbarButton
              label="Bold"
              active={editor.isActive("bold")}
              onClick={() => {
                if (!canEdit()) return;
                editor.chain().focus().toggleBold().run();
              }}
            >
              <Icon icon={TextBoldIcon} className="size-3.5" aria-hidden="true" />
            </ToolbarButton>
            <ToolbarButton
              label="Italic"
              active={editor.isActive("italic")}
              onClick={() => {
                if (!canEdit()) return;
                editor.chain().focus().toggleItalic().run();
              }}
            >
              <Icon icon={TextItalicIcon} className="size-3.5" aria-hidden="true" />
            </ToolbarButton>
            <ToolbarButton
              label="Strikethrough"
              active={editor.isActive("strike")}
              onClick={() => {
                if (!canEdit()) return;
                editor.chain().focus().toggleStrike().run();
              }}
            >
              <Icon icon={TextStrikethroughIcon} className="size-3.5" aria-hidden="true" />
            </ToolbarButton>
            <ToolbarButton
              label="Inline code"
              active={editor.isActive("code")}
              onClick={() => {
                if (!canEdit()) return;
                editor.chain().focus().toggleCode().run();
              }}
            >
              <Icon icon={CodeIcon} className="size-3.5" aria-hidden="true" />
            </ToolbarButton>
            <ToolbarButton
              label="Highlight"
              active={editor.isActive("highlight")}
              onClick={() => {
                if (!canEdit()) return;
                editor.chain().focus().toggleHighlight().run();
              }}
            >
              <Icon icon={HighlighterIcon} className="size-3.5" aria-hidden="true" />
            </ToolbarButton>
            <ToolbarButton label="Link" active={isLinkActive} onClick={openLinkInput}>
              <Icon icon={Link01Icon} className="size-3.5" aria-hidden="true" />
            </ToolbarButton>
          </>
        )}
      </div>
    </BubbleMenu>
  );
}
