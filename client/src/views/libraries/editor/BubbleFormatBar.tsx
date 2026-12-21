// Floating formatting toolbar for selected text and contextual table controls
// inside RichMarkdownEditor (edit mode only).

import type { Editor } from "@tiptap/core";
import { NodeSelection } from "@tiptap/pm/state";
import { BubbleMenu } from "@tiptap/react/menus";
import {
  Bold,
  Check,
  Code,
  Columns2,
  Heading1,
  Heading2,
  Heading3,
  Highlighter,
  Italic,
  Link2,
  Pilcrow,
  Plus,
  Rows2,
  Strikethrough,
  Trash2,
  Unlink,
  X,
} from "lucide-react";
import { useEffect, useState } from "react";

export interface BubbleFormatBarProps {
  editor: Editor;
  disabled?: boolean;
}

function ToolbarButton({
  active = false,
  danger = false,
  title,
  onClick,
  children,
}: {
  active?: boolean;
  danger?: boolean;
  title: string;
  onClick: () => void;
  children: React.ReactNode;
}) {
  return (
    <button
      type="button"
      title={title}
      aria-label={title}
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

export function BubbleFormatBar({ editor, disabled = false }: BubbleFormatBarProps) {
  const [linkMode, setLinkMode] = useState(false);
  const [linkUrl, setLinkUrl] = useState("");
  const [, setTick] = useState(0);

  // Re-render toolbar active states on editor transactions.
  useEffect(() => {
    const bump = () => setTick((t) => t + 1);
    editor.on("selectionUpdate", bump);
    editor.on("transaction", bump);
    return () => {
      editor.off("selectionUpdate", bump);
      editor.off("transaction", bump);
    };
  }, [editor]);

  // Close inline link editor when selection collapses.
  useEffect(() => {
    const onSelectionUpdate = () => {
      if (editor.state.selection.empty) {
        setLinkMode(false);
      }
    };
    editor.on("selectionUpdate", onSelectionUpdate);
    return () => {
      editor.off("selectionUpdate", onSelectionUpdate);
    };
  }, [editor]);

  const cycleBlockType = () => {
    if (editor.isActive("heading", { level: 1 })) {
      editor.chain().focus().setHeading({ level: 2 }).run();
    } else if (editor.isActive("heading", { level: 2 })) {
      editor.chain().focus().setHeading({ level: 3 }).run();
    } else if (editor.isActive("heading", { level: 3 })) {
      editor.chain().focus().setParagraph().run();
    } else {
      editor.chain().focus().setHeading({ level: 1 }).run();
    }
  };

  const openLinkInput = () => {
    const existing = editor.getAttributes("link").href;
    setLinkUrl(typeof existing === "string" ? existing : "");
    setLinkMode(true);
  };

  const applyLink = () => {
    const trimmed = linkUrl.trim();
    if (!trimmed) {
      editor.chain().focus().unsetLink().run();
      setLinkMode(false);
      return;
    }
    const href = /^(?:https?:\/\/|mailto:|guild-doc:\/\/)/i.test(trimmed) ? trimmed : `https://${trimmed}`;
    editor.chain().focus().extendMarkRange("link").setLink({ href }).run();
    setLinkMode(false);
  };

  const hasSelection = !editor.state.selection.empty;
  const inTable = editor.isActive("table");
  const isLinkActive = editor.isActive("link");

  const activeHeadingIcon = editor.isActive("heading", { level: 1 }) ? (
    <Heading1 className="size-3.5" aria-hidden="true" />
  ) : editor.isActive("heading", { level: 2 }) ? (
    <Heading2 className="size-3.5" aria-hidden="true" />
  ) : editor.isActive("heading", { level: 3 }) ? (
    <Heading3 className="size-3.5" aria-hidden="true" />
  ) : (
    <Pilcrow className="size-3.5" aria-hidden="true" />
  );

  const headingLabel = editor.isActive("heading", { level: 1 })
    ? "Heading 1 (click for Heading 2)"
    : editor.isActive("heading", { level: 2 })
      ? "Heading 2 (click for Heading 3)"
      : editor.isActive("heading", { level: 3 })
        ? "Heading 3 (click for Paragraph)"
        : "Paragraph (click for Heading 1)";

  return (
    <BubbleMenu
      editor={editor}
      pluginKey="guildBubbleFormatBar"
      updateDelay={80}
      options={{ placement: "top", offset: 8 }}
      shouldShow={({ editor: ed, state }) => {
        if (disabled || !ed.isEditable) return false;
        if (state.selection instanceof NodeSelection) return false;
        if (ed.isActive("codeBlock")) return false;
        return !state.selection.empty || ed.isActive("table");
      }}
    >
      <div className="flex items-center gap-0.5 rounded-lg border border-border bg-card p-1 text-foreground shadow-lg">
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
                  e.preventDefault();
                  setLinkMode(false);
                  editor.commands.focus();
                }
              }}
              placeholder="https://example.com"
              aria-label="Link URL"
              autoFocus
              className="h-7 w-48 rounded-md border border-border bg-background px-2 text-xs text-foreground placeholder:text-muted-foreground focus:outline-none"
            />
            <button
              type="submit"
              title="Apply link"
              aria-label="Apply link"
              className="inline-flex size-7 items-center justify-center rounded-md bg-secondary text-foreground hover:bg-accent"
            >
              <Check className="size-3.5" aria-hidden="true" />
            </button>
            {isLinkActive && (
              <button
                type="button"
                title="Remove link"
                aria-label="Remove link"
                onClick={() => {
                  editor.chain().focus().unsetLink().run();
                  setLinkMode(false);
                }}
                className="inline-flex size-7 items-center justify-center rounded-md text-muted-foreground hover:bg-destructive/10 hover:text-destructive"
              >
                <Unlink className="size-3.5" aria-hidden="true" />
              </button>
            )}
            <button
              type="button"
              title="Cancel"
              aria-label="Cancel"
              onClick={() => {
                setLinkMode(false);
                editor.commands.focus();
              }}
              className="inline-flex size-7 items-center justify-center rounded-md text-muted-foreground hover:bg-muted hover:text-foreground"
            >
              <X className="size-3.5" aria-hidden="true" />
            </button>
          </form>
        ) : (
          <>
            {hasSelection && (
              <>
                <ToolbarButton title={headingLabel} active={editor.isActive("heading")} onClick={cycleBlockType}>
                  {activeHeadingIcon}
                </ToolbarButton>

                <span className="mx-0.5 h-4 w-px bg-border" aria-hidden="true" />

                <ToolbarButton
                  title="Bold"
                  active={editor.isActive("bold")}
                  onClick={() => editor.chain().focus().toggleBold().run()}
                >
                  <Bold className="size-3.5" aria-hidden="true" />
                </ToolbarButton>
                <ToolbarButton
                  title="Italic"
                  active={editor.isActive("italic")}
                  onClick={() => editor.chain().focus().toggleItalic().run()}
                >
                  <Italic className="size-3.5" aria-hidden="true" />
                </ToolbarButton>
                <ToolbarButton
                  title="Strikethrough"
                  active={editor.isActive("strike")}
                  onClick={() => editor.chain().focus().toggleStrike().run()}
                >
                  <Strikethrough className="size-3.5" aria-hidden="true" />
                </ToolbarButton>
                <ToolbarButton
                  title="Inline code"
                  active={editor.isActive("code")}
                  onClick={() => editor.chain().focus().toggleCode().run()}
                >
                  <Code className="size-3.5" aria-hidden="true" />
                </ToolbarButton>
                <ToolbarButton
                  title="Highlight"
                  active={editor.isActive("highlight")}
                  onClick={() => editor.chain().focus().toggleHighlight().run()}
                >
                  <Highlighter className="size-3.5" aria-hidden="true" />
                </ToolbarButton>
                <ToolbarButton title="Link" active={isLinkActive} onClick={openLinkInput}>
                  <Link2 className="size-3.5" aria-hidden="true" />
                </ToolbarButton>
              </>
            )}

            {inTable && (
              <>
                {hasSelection && <span className="mx-0.5 h-4 w-px bg-border" aria-hidden="true" />}
                <ToolbarButton title="Add row below" onClick={() => editor.chain().focus().addRowAfter().run()}>
                  <span className="relative inline-flex items-center">
                    <Rows2 className="size-3.5" aria-hidden="true" />
                    <Plus className="size-2.5" aria-hidden="true" />
                  </span>
                </ToolbarButton>
                <ToolbarButton title="Add column right" onClick={() => editor.chain().focus().addColumnAfter().run()}>
                  <span className="relative inline-flex items-center">
                    <Columns2 className="size-3.5" aria-hidden="true" />
                    <Plus className="size-2.5" aria-hidden="true" />
                  </span>
                </ToolbarButton>
                <ToolbarButton title="Delete row" danger onClick={() => editor.chain().focus().deleteRow().run()}>
                  <span className="inline-flex items-center text-2xs font-medium">-R</span>
                </ToolbarButton>
                <ToolbarButton title="Delete column" danger onClick={() => editor.chain().focus().deleteColumn().run()}>
                  <span className="inline-flex items-center text-2xs font-medium">-C</span>
                </ToolbarButton>
                <ToolbarButton title="Delete table" danger onClick={() => editor.chain().focus().deleteTable().run()}>
                  <Trash2 className="size-3.5" aria-hidden="true" />
                </ToolbarButton>
              </>
            )}
          </>
        )}
      </div>
    </BubbleMenu>
  );
}
