// Clean Markdown editor for Library documents with Write / Split / Preview
// modes, minimal formatting toolbar, version note input, and Cmd/Ctrl+S save.

import { useCallback, useEffect, useRef, useState } from "react";
import Markdown from "react-markdown";
import {
  Bold,
  Code,
  Columns2,
  Eye,
  Heading2,
  Italic,
  Link2,
  List,
  Loader2,
  PencilLine,
  Quote,
  Save,
  Table2,
} from "lucide-react";
import { Button } from "@guild/ui/components/button";
import { Input } from "@guild/ui/components/input";
import { CHAT_MD_PLUGINS, MD_CLASS, MD_TABLE_CLASS, mdComponents } from "../markdown";

type EditorViewMode = "write" | "split" | "preview";

export interface MarkdownEditorProps {
  initialTitle: string;
  initialContent: string;
  saving?: boolean;
  onSave: (title: string, content: string, note: string) => Promise<void> | void;
  onCancel: () => void;
}

export function MarkdownEditor({
  initialTitle,
  initialContent,
  saving = false,
  onSave,
  onCancel,
}: MarkdownEditorProps) {
  const [title, setTitle] = useState(initialTitle);
  const [content, setContent] = useState(initialContent);
  const [note, setNote] = useState("");
  const [viewMode, setViewMode] = useState<EditorViewMode>("split");
  const textareaRef = useRef<HTMLTextAreaElement | null>(null);

  const isDirty = title !== initialTitle || content !== initialContent;
  const canSave = !saving && title.trim() !== "";

  const handleSave = useCallback(() => {
    if (!canSave) return;
    void onSave(title.trim(), content, note.trim());
  }, [canSave, content, note, onSave, title]);

  // Support Cmd+S / Ctrl+S anywhere inside the editor.
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "s") {
        e.preventDefault();
        handleSave();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [handleSave]);

  const applyFormat = (before: string, after = "", placeholder = "") => {
    const el = textareaRef.current;
    if (!el) {
      setContent((prev) => `${prev}${before}${placeholder}${after}`);
      return;
    }
    const start = el.selectionStart;
    const end = el.selectionEnd;
    const selected = content.slice(start, end) || placeholder;
    const next = `${content.slice(0, start)}${before}${selected}${after}${content.slice(end)}`;
    setContent(next);
    const cursorStart = start + before.length;
    const cursorEnd = cursorStart + selected.length;
    requestAnimationFrame(() => {
      el.focus();
      el.setSelectionRange(cursorStart, cursorEnd);
    });
  };

  const insertBlock = (snippet: string) => {
    const el = textareaRef.current;
    if (!el) {
      setContent((prev) => (prev ? `${prev}\n\n${snippet}` : snippet));
      return;
    }
    const start = el.selectionStart;
    const end = el.selectionEnd;
    const prefix = start > 0 && content[start - 1] !== "\n" ? "\n\n" : "";
    const next = `${content.slice(0, start)}${prefix}${snippet}${content.slice(end)}`;
    setContent(next);
    const pos = start + prefix.length + snippet.length;
    requestAnimationFrame(() => {
      el.focus();
      el.setSelectionRange(pos, pos);
    });
  };

  return (
    <div className="flex min-h-0 flex-1 flex-col bg-background">
      {/* Title + View Switcher */}
      <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-border px-3 py-2.5 sm:px-5 sm:py-3">
        <div className="flex min-w-0 flex-1 items-center gap-2">
          <Input
            type="text"
            aria-label="Document title"
            placeholder="Document title"
            value={title}
            disabled={saving}
            onChange={(e) => setTitle(e.target.value)}
            className="h-9 min-w-0 max-w-md border-transparent bg-transparent px-2 text-base font-semibold shadow-none hover:border-border focus-visible:border-border focus-visible:bg-background"
          />
          {isDirty && (
            <span className="inline-flex shrink-0 items-center gap-1 rounded-full border border-amber-500/30 bg-amber-500/10 px-2 py-0.5 text-2xs font-medium text-amber-700 dark:text-amber-300">
              Unsaved
            </span>
          )}
        </div>

        <div className="inline-flex shrink-0 items-center rounded-md border border-border bg-muted/40 p-0.5">
          {(
            [
              { id: "write", label: "Write", icon: PencilLine },
              { id: "split", label: "Split", icon: Columns2 },
              { id: "preview", label: "Preview", icon: Eye },
            ] as const
          ).map(({ id, label, icon: Icon }) => {
            const visibilityClass = id === "split" ? "hidden md:inline-flex" : "inline-flex";
            const activeClass =
              viewMode === id
                ? "bg-background text-foreground shadow-xs"
                : id === "write" && viewMode === "split"
                  ? "bg-background text-foreground shadow-xs md:bg-transparent md:text-muted-foreground md:shadow-none md:hover:text-foreground"
                  : "text-muted-foreground hover:text-foreground";
            return (
              <button
                key={id}
                type="button"
                onClick={() => setViewMode(id)}
                className={`${visibilityClass} items-center gap-1.5 rounded px-2.5 py-1 text-xs font-medium transition-colors ${activeClass}`}
              >
                <Icon className="size-3.5" />
                {label}
              </button>
            );
          })}
        </div>
      </div>

      {/* Formatting Toolbar (horizontally scrollable on narrow screens) */}
      <div className="flex shrink-0 items-center gap-0.5 overflow-x-auto border-b border-border bg-muted/20 px-3 py-1.5 sm:px-4">
        <Button
          type="button"
          variant="ghost"
          size="icon"
          className="size-7 shrink-0 pointer-coarse:size-10"
          title="Heading"
          aria-label="Heading"
          disabled={viewMode === "preview"}
          onClick={() => applyFormat("## ", "", "Section heading")}
        >
          <Heading2 className="size-3.5" />
        </Button>
        <Button
          type="button"
          variant="ghost"
          size="icon"
          className="size-7 shrink-0 pointer-coarse:size-10"
          title="Bold"
          aria-label="Bold"
          disabled={viewMode === "preview"}
          onClick={() => applyFormat("**", "**", "bold text")}
        >
          <Bold className="size-3.5" />
        </Button>
        <Button
          type="button"
          variant="ghost"
          size="icon"
          className="size-7 shrink-0 pointer-coarse:size-10"
          title="Italic"
          aria-label="Italic"
          disabled={viewMode === "preview"}
          onClick={() => applyFormat("_", "_", "italic text")}
        >
          <Italic className="size-3.5" />
        </Button>
        <Button
          type="button"
          variant="ghost"
          size="icon"
          className="size-7 shrink-0 pointer-coarse:size-10"
          title="Inline code"
          aria-label="Inline code"
          disabled={viewMode === "preview"}
          onClick={() => applyFormat("`", "`", "code")}
        >
          <Code className="size-3.5" />
        </Button>
        <Button
          type="button"
          variant="ghost"
          size="icon"
          className="size-7 shrink-0 pointer-coarse:size-10"
          title="Link"
          aria-label="Link"
          disabled={viewMode === "preview"}
          onClick={() => applyFormat("[", "](https://example.com)", "link text")}
        >
          <Link2 className="size-3.5" />
        </Button>
        <Button
          type="button"
          variant="ghost"
          size="icon"
          className="size-7 shrink-0 pointer-coarse:size-10"
          title="Bullet list"
          aria-label="Bullet list"
          disabled={viewMode === "preview"}
          onClick={() => applyFormat("- ", "", "List item")}
        >
          <List className="size-3.5" />
        </Button>
        <Button
          type="button"
          variant="ghost"
          size="icon"
          className="size-7 shrink-0 pointer-coarse:size-10"
          title="Quote"
          aria-label="Quote"
          disabled={viewMode === "preview"}
          onClick={() => applyFormat("> ", "", "Quoted note")}
        >
          <Quote className="size-3.5" />
        </Button>
        <Button
          type="button"
          variant="ghost"
          size="icon"
          className="size-7 shrink-0 pointer-coarse:size-10"
          title="Insert table"
          aria-label="Insert table"
          disabled={viewMode === "preview"}
          onClick={() => insertBlock("| Column A | Column B |\n| --- | --- |\n| Value 1 | Value 2 |")}
        >
          <Table2 className="size-3.5" />
        </Button>
      </div>

      {/* Editor & Preview Panes */}
      <div className="flex min-h-0 flex-1 md:divide-x md:divide-border">
        {viewMode !== "preview" && (
          <div className="flex min-h-0 min-w-0 flex-1 flex-col">
            <textarea
              ref={textareaRef}
              data-scrollable
              aria-label="Markdown content"
              value={content}
              disabled={saving}
              onChange={(e) => setContent(e.target.value)}
              placeholder="Write in Markdown…"
              spellCheck
              className="min-h-0 flex-1 resize-none bg-background px-4 py-4 font-mono text-sm leading-relaxed text-foreground outline-none placeholder:text-muted-foreground sm:px-6 sm:py-5"
            />
          </div>
        )}

        {viewMode !== "write" && (
          <div
            data-scrollable
            className={`${viewMode === "split" ? "hidden md:block" : "block"} min-h-0 min-w-0 flex-1 overflow-y-auto px-4 py-5 sm:px-7 sm:py-6`}
          >
            <div className="mx-auto min-w-0 max-w-3xl">
              {content.trim() === "" ? (
                <p className="text-sm text-muted-foreground">Nothing to preview yet.</p>
              ) : (
                <article
                  className={`min-w-0 space-y-3 break-words text-base leading-[1.75] text-foreground [&_pre]:max-w-full [&_pre]:overflow-x-auto ${MD_CLASS} ${MD_TABLE_CLASS}`}
                >
                  <Markdown remarkPlugins={CHAT_MD_PLUGINS} components={mdComponents}>
                    {content}
                  </Markdown>
                </article>
              )}
            </div>
          </div>
        )}
      </div>

      {/* Footer: Version Note + Save/Cancel */}
      <div className="flex shrink-0 flex-col gap-2 border-t border-border bg-muted/20 px-3 py-2.5 sm:flex-row sm:items-center sm:justify-between sm:px-5">
        <div className="flex min-w-0 flex-1 items-center gap-2">
          <Input
            type="text"
            aria-label="Version note"
            placeholder="Version note (optional)"
            value={note}
            disabled={saving}
            onChange={(e) => setNote(e.target.value)}
            className="h-8 w-full text-xs sm:w-64"
          />
          <span className="hidden shrink-0 text-2xs text-muted-foreground sm:inline">⌘S to save</span>
        </div>

        <div className="flex items-center justify-end gap-2">
          <Button type="button" variant="ghost" size="sm" disabled={saving} onClick={onCancel} className="text-sm">
            Cancel
          </Button>
          <Button type="button" size="sm" disabled={!canSave} onClick={handleSave} className="text-sm">
            {saving ? <Loader2 className="size-3.5 animate-spin" /> : <Save className="size-3.5" />}
            Save
          </Button>
        </div>
      </div>
    </div>
  );
}
