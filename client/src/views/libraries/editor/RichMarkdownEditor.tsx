// MIT TipTap v3 rich Markdown editor for Guild Libraries.
// Uses @tiptap/markdown as the single source of truth so WYSIWYG editing,
// raw Markdown source mode, wiki-links (`guild-doc://`), and authenticated
// library images (`guild-asset://`) round-trip cleanly.

import type { AnyExtension, Editor } from "@tiptap/core";
import CodeBlockLowlight from "@tiptap/extension-code-block-lowlight";
import Highlight from "@tiptap/extension-highlight";
import Placeholder from "@tiptap/extension-placeholder";
import { Table } from "@tiptap/extension-table";
import TableCell from "@tiptap/extension-table-cell";
import TableHeader from "@tiptap/extension-table-header";
import TableRow from "@tiptap/extension-table-row";
import TaskItem from "@tiptap/extension-task-item";
import TaskList from "@tiptap/extension-task-list";
import { Markdown } from "@tiptap/markdown";
import type { Node as ProseMirrorNode } from "@tiptap/pm/model";
import type { EditorView } from "@tiptap/pm/view";
import { EditorContent, useEditor } from "@tiptap/react";
import StarterKit from "@tiptap/starter-kit";
import { common, createLowlight } from "lowlight";
import { Loader2, X } from "lucide-react";
import { useCallback, useEffect, useRef, useState } from "react";
import { openExternal } from "../../../lib/open-external";
import { applyInlineCitationHighlight } from "../file-helpers";
import { BlockGutterMenu } from "./BlockGutterMenu";
import { BubbleFormatBar } from "./BubbleFormatBar";
import { LibraryImageExtension, type LibraryImageExtensionOptions } from "./LibraryAssetImage";
import { uploadLibraryImageAsset } from "./library-asset-url";
import { findSlashTrigger, SlashCommandMenu, type SlashTriggerMatch } from "./SlashCommandMenu";
import { TableControls } from "./TableControls";
import { findWikiLinkTrigger, type WikiDocItem, WikiLinkMenu, type WikiLinkTriggerMatch } from "./WikiLinkMenu";

export type { WikiDocItem };
export { ensureMarkdownTitleHeading, extractTitleFromMarkdown } from "./markdown-title";

export interface TocHeading {
  id: string;
  level: number;
  text: string;
  pos: number;
}

export interface RichMarkdownEditorProps {
  libraryId: string;
  docId: string;
  initialMarkdown: string;
  editable: boolean;
  rawSourceMode?: boolean;
  libraryDocs?: WikiDocItem[];
  onChangeMarkdown?: (markdown: string) => void;
  onSaveImmediate?: (markdown: string) => void;
  onOpenDocLink?: (docId: string, opts?: { chunk?: number; page?: number }) => void;
  onHeadingsChange?: (headings: TocHeading[]) => void;
  placeholder?: string;
  /** Optional cited chunk content to highlight inline in View mode. */
  highlightText?: string | null;
}

const lowlight = createLowlight(common);

const GUILD_DOC_SCHEME = "guild-doc://";

/** Creates the canonical TipTap v3 + Markdown extension set for Library documents. */
export function createLibraryMarkdownExtensions(
  placeholder?: string,
  imageOptions?: LibraryImageExtensionOptions,
): AnyExtension[] {
  return [
    StarterKit.configure({
      codeBlock: false,
      link: {
        openOnClick: false,
        autolink: true,
        linkOnPaste: true,
        protocols: ["guild-doc"],
        isAllowedUri: (url, ctx) => url.startsWith(GUILD_DOC_SCHEME) || ctx.defaultValidate(url),
        HTMLAttributes: {
          target: null,
          rel: "noopener noreferrer",
        },
      },
    }),
    CodeBlockLowlight.configure({
      lowlight,
    }),
    Table.configure({
      resizable: false,
    }),
    TableRow,
    TableHeader,
    TableCell,
    TaskList,
    TaskItem.configure({
      nested: true,
    }),
    Highlight.configure({
      multicolor: false,
    }),
    Placeholder.configure({
      showOnlyWhenEditable: true,
      showOnlyCurrent: false,
      placeholder: ({ editor: ed, node, pos }) => {
        if (ed.state.doc.childCount === 1 && node.type.name === "paragraph" && pos === 0) {
          return placeholder ?? "Start writing, type '/' for commands, or click '+' to insert tables & images…";
        }
        return "";
      },
    }),
    imageOptions ? LibraryImageExtension.configure(imageOptions) : LibraryImageExtension,
    Markdown.configure({
      markedOptions: {
        gfm: true,
        breaks: false,
      },
    }),
  ];
}

function slugifyHeading(text: string): string {
  const slug = text
    .toLowerCase()
    .replace(/[^a-z0-9\s-]/g, "")
    .trim()
    .replace(/\s+/g, "-");
  return slug || "section";
}

function extractHeadingsFromDoc(doc: ProseMirrorNode): TocHeading[] {
  const headings: TocHeading[] = [];
  const slugCounts = new Map<string, number>();

  doc.descendants((node, pos) => {
    if (node.type.name === "heading") {
      const level = Number(node.attrs.level ?? 1);
      if (level >= 1 && level <= 3) {
        const text = node.textContent.trim();
        if (text) {
          const base = slugifyHeading(text);
          const count = slugCounts.get(base) ?? 0;
          slugCounts.set(base, count + 1);
          const id = count === 0 ? base : `${base}-${count + 1}`;
          headings.push({ id, level, text, pos });
        }
      }
      return false;
    }
    return true;
  });

  return headings;
}

function extractHeadingsFromMarkdown(markdown: string): TocHeading[] {
  const headings: TocHeading[] = [];
  const slugCounts = new Map<string, number>();
  let inFence = false;
  let offset = 0;

  for (const line of markdown.split("\n")) {
    if (/^\s*(?:```|~~~)/.test(line)) {
      inFence = !inFence;
    } else if (!inFence) {
      const m = /^(#{1,3})\s+(.+?)\s*#*$/.exec(line);
      if (m) {
        const level = m[1].length;
        const text = m[2].trim();
        if (text) {
          const base = slugifyHeading(text);
          const count = slugCounts.get(base) ?? 0;
          slugCounts.set(base, count + 1);
          const id = count === 0 ? base : `${base}-${count + 1}`;
          headings.push({ id, level, text, pos: offset });
        }
      }
    }
    offset += line.length + 1;
  }

  return headings;
}

function headingsEqual(a: TocHeading[], b: TocHeading[]): boolean {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i += 1) {
    if (a[i].id !== b[i].id || a[i].level !== b[i].level || a[i].text !== b[i].text || a[i].pos !== b[i].pos) {
      return false;
    }
  }
  return true;
}

interface GuildDocLinkTarget {
  docId: string;
  chunk?: number;
  page?: number;
}

function parseGuildDocLink(href: string): GuildDocLinkTarget | null {
  if (!href.startsWith(GUILD_DOC_SCHEME)) return null;
  const rest = href.slice(GUILD_DOC_SCHEME.length);
  const queryIdx = rest.indexOf("?");
  const hashIdx = rest.indexOf("#");
  const stopIdx = queryIdx === -1 ? hashIdx : hashIdx === -1 ? queryIdx : Math.min(queryIdx, hashIdx);
  const docId = (stopIdx === -1 ? rest : rest.slice(0, stopIdx)).replace(/\/+$/, "");
  if (!docId) return null;

  const target: GuildDocLinkTarget = { docId };
  if (queryIdx !== -1 && (hashIdx === -1 || queryIdx < hashIdx)) {
    const queryStr = hashIdx === -1 ? rest.slice(queryIdx + 1) : rest.slice(queryIdx + 1, hashIdx);
    const params = new URLSearchParams(queryStr);
    const rawChunk = params.get("chunk");
    if (rawChunk !== null && /^\d+$/.test(rawChunk)) {
      const n = Number.parseInt(rawChunk, 10);
      if (Number.isSafeInteger(n)) target.chunk = n;
    }
    const rawPage = params.get("page");
    if (rawPage !== null && /^\d+$/.test(rawPage)) {
      const n = Number.parseInt(rawPage, 10);
      if (Number.isSafeInteger(n)) target.page = n;
    }
  }
  return target;
}

function closestLinkFromEvent(event: Event): HTMLAnchorElement | null {
  const targetEl =
    event.target instanceof Element ? event.target : event.target instanceof Node ? event.target.parentElement : null;
  return targetEl?.closest<HTMLAnchorElement>("a[href]") ?? null;
}

/** Heuristic for detecting plain-text Markdown paste when clipboard has no HTML. */
function looksLikeMarkdown(text: string): boolean {
  if (!text.trim()) return false;
  return (
    /^#{1,6}\s+\S/m.test(text) ||
    /^```/m.test(text) ||
    /^\s*[-*+]\s+\[[ xX]\]\s+/m.test(text) ||
    /^\s*\|.+\|\s*\n\s*\|?[\s:-]+\|[\s|:-]*$/m.test(text) ||
    /^\s*>\s+\S/m.test(text) ||
    /(?:^|\n)\s*(?:[-*+]|\d+\.)\s+\S.+\n\s*(?:[-*+]|\d+\.)\s+\S/.test(text) ||
    /!\[[^\]]*\]\([^)]+\)/.test(text) ||
    /\[[^\]]+\]\([^)]+\)/.test(text) ||
    /\*\*[^*\n]+\*\*/.test(text)
  );
}

function extractImageFiles(list: FileList | null | undefined, items?: DataTransferItemList | null): File[] {
  const files: File[] = [];
  if (list && list.length > 0) {
    for (let i = 0; i < list.length; i += 1) {
      const f = list.item(i);
      if (f?.type.startsWith("image/")) {
        files.push(f);
      }
    }
  }
  if (files.length === 0 && items) {
    for (let i = 0; i < items.length; i += 1) {
      const item = items[i];
      if (item.kind === "file" && item.type.startsWith("image/")) {
        const f = item.getAsFile();
        if (f) files.push(f);
      }
    }
  }
  return files;
}

export function RichMarkdownEditor({
  libraryId,
  docId,
  initialMarkdown,
  editable,
  rawSourceMode = false,
  libraryDocs = [],
  onChangeMarkdown,
  onSaveImmediate,
  onOpenDocLink,
  onHeadingsChange,
  placeholder,
  highlightText,
}: RichMarkdownEditorProps) {
  const [rawMarkdown, setRawMarkdown] = useState(initialMarkdown);
  const [slashTrigger, setSlashTrigger] = useState<SlashTriggerMatch | null>(null);
  const [wikiTrigger, setWikiTrigger] = useState<WikiLinkTriggerMatch | null>(null);
  const [uploadingCount, setUploadingCount] = useState(0);
  const [uploadError, setUploadError] = useState<string | null>(null);

  const editorRef = useRef<Editor | null>(null);
  const containerRef = useRef<HTMLDivElement | null>(null);
  const fileInputRef = useRef<HTMLInputElement | null>(null);
  const pendingImageRangeRef = useRef<{ from: number; to: number } | null>(null);
  const slashKeyHandlerRef = useRef<((event: KeyboardEvent) => boolean) | null>(null);
  const wikiKeyHandlerRef = useRef<((event: KeyboardEvent) => boolean) | null>(null);
  const dismissedSlashFromRef = useRef<number | null>(null);
  const dismissedWikiFromRef = useRef<number | null>(null);

  // Sync refs so ProseMirror callbacks always read fresh props without recreating the editor.
  const editableRef = useRef(editable);
  editableRef.current = editable;
  const libraryIdRef = useRef(libraryId);
  libraryIdRef.current = libraryId;
  const docIdRef = useRef(docId);
  docIdRef.current = docId;
  const rawSourceModeRef = useRef(rawSourceMode);
  rawSourceModeRef.current = rawSourceMode;
  const rawMarkdownRef = useRef(rawMarkdown);
  rawMarkdownRef.current = rawMarkdown;
  const onChangeRef = useRef(onChangeMarkdown);
  onChangeRef.current = onChangeMarkdown;
  const onSaveRef = useRef(onSaveImmediate);
  onSaveRef.current = onSaveImmediate;
  const onOpenDocLinkRef = useRef(onOpenDocLink);
  onOpenDocLinkRef.current = onOpenDocLink;
  const onHeadingsChangeRef = useRef(onHeadingsChange);
  onHeadingsChangeRef.current = onHeadingsChange;

  const lastDocIdRef = useRef(docId);
  const lastEmittedMarkdownRef = useRef(initialMarkdown);
  const lastHeadingsRef = useRef<TocHeading[]>([]);
  const prevRawSourceModeRef = useRef(rawSourceMode);

  const reportHeadings = useCallback((next: TocHeading[]) => {
    if (headingsEqual(lastHeadingsRef.current, next)) return;
    lastHeadingsRef.current = next;
    onHeadingsChangeRef.current?.(next);
  }, []);

  const refreshTriggers = useCallback((ed: Editor) => {
    if (!ed.isEditable) {
      setSlashTrigger(null);
      setWikiTrigger(null);
      return;
    }

    const wiki = findWikiLinkTrigger(ed);
    if (wiki) {
      if (dismissedWikiFromRef.current !== wiki.range.from) {
        dismissedWikiFromRef.current = null;
        setWikiTrigger(wiki);
      } else {
        setWikiTrigger(null);
      }
      setSlashTrigger(null);
      return;
    }
    dismissedWikiFromRef.current = null;
    setWikiTrigger(null);

    const slash = findSlashTrigger(ed);
    if (slash) {
      if (dismissedSlashFromRef.current !== slash.range.from) {
        dismissedSlashFromRef.current = null;
        setSlashTrigger(slash);
      } else {
        setSlashTrigger(null);
      }
    } else {
      dismissedSlashFromRef.current = null;
      setSlashTrigger(null);
    }
  }, []);

  const uploadAndInsertImages = useCallback(
    async (files: File[], opts?: { replaceRange?: { from: number; to: number }; dropPos?: number }) => {
      const ed = editorRef.current;
      if (!ed || !editableRef.current || files.length === 0) return;

      setUploadError(null);
      setUploadingCount((c) => c + files.length);

      try {
        const uploadedNodes: Array<{ type: string; attrs: { src: string; alt: string } }> = [];
        for (const file of files) {
          const uploaded = await uploadLibraryImageAsset(libraryIdRef.current, file, docIdRef.current);
          const alt = uploaded.filename.replace(/\.[^.]+$/, "");
          uploadedNodes.push({
            type: "image",
            attrs: { src: uploaded.assetUrl, alt },
          });
        }

        const currentEditor = editorRef.current;
        if (!currentEditor || currentEditor.isDestroyed || uploadedNodes.length === 0) return;

        if (opts?.replaceRange) {
          if (opts.replaceRange.from < opts.replaceRange.to) {
            currentEditor.chain().focus().deleteRange(opts.replaceRange).insertContent(uploadedNodes).run();
          } else {
            const safePos = Math.min(opts.replaceRange.from, currentEditor.state.doc.content.size);
            currentEditor.chain().focus().setTextSelection(safePos).insertContent(uploadedNodes).run();
          }
        } else if (typeof opts?.dropPos === "number") {
          currentEditor.chain().focus().insertContentAt(opts.dropPos, uploadedNodes).run();
        } else {
          currentEditor.chain().focus().insertContent(uploadedNodes).run();
        }
      } catch (err) {
        const message = err instanceof Error ? err.message : "Failed to upload image";
        setUploadError(message);
      } finally {
        setUploadingCount((c) => Math.max(0, c - files.length));
      }
    },
    [],
  );

  const editor = useEditor({
    extensions: createLibraryMarkdownExtensions(placeholder, {
      onReplaceImage: async (file) => {
        const uploaded = await uploadLibraryImageAsset(libraryIdRef.current, file, docIdRef.current);
        return { assetUrl: uploaded.assetUrl, filename: uploaded.filename };
      },
    }),
    content: initialMarkdown,
    contentType: "markdown",
    editable,
    editorProps: {
      attributes: {
        class: "guild-tiptap focus:outline-none",
        spellcheck: "true",
      },
      handleKeyDown: (_view: EditorView, event: KeyboardEvent) => {
        if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === "s") {
          event.preventDefault();
          const current = editorRef.current?.getMarkdown() ?? rawMarkdownRef.current;
          onSaveRef.current?.(current);
          return true;
        }
        if (wikiKeyHandlerRef.current?.(event)) return true;
        if (slashKeyHandlerRef.current?.(event)) return true;
        return false;
      },
      handlePaste: (_view: EditorView, event: ClipboardEvent) => {
        if (!editableRef.current) return false;
        const clipboard = event.clipboardData;
        if (!clipboard) return false;

        const imageFiles = extractImageFiles(clipboard.files, clipboard.items);
        if (imageFiles.length > 0) {
          event.preventDefault();
          void uploadAndInsertImages(imageFiles);
          return true;
        }

        const html = clipboard.getData("text/html");
        const plain = clipboard.getData("text/plain");
        const ed = editorRef.current;
        if (!html && plain && ed && !ed.isActive("codeBlock") && looksLikeMarkdown(plain)) {
          event.preventDefault();
          ed.commands.insertContent(plain, { contentType: "markdown" });
          return true;
        }

        return false;
      },
      handleDrop: (view: EditorView, event: DragEvent, _slice, moved: boolean) => {
        if (moved || !editableRef.current) return false;
        const imageFiles = extractImageFiles(event.dataTransfer?.files, event.dataTransfer?.items);
        if (imageFiles.length === 0) return false;

        event.preventDefault();
        const coords = view.posAtCoords({ left: event.clientX, top: event.clientY });
        void uploadAndInsertImages(imageFiles, coords ? { dropPos: coords.pos } : undefined);
        return true;
      },
      handleDOMEvents: {
        click: (_view: EditorView, event: MouseEvent) => {
          const anchor = closestLinkFromEvent(event);
          if (!anchor) return false;

          const href = anchor.getAttribute("href") ?? "";
          const targetLink = parseGuildDocLink(href);
          if (targetLink) {
            event.preventDefault();
            event.stopPropagation();
            if (!editableRef.current || event.metaKey || event.ctrlKey) {
              onOpenDocLinkRef.current?.(targetLink.docId, {
                chunk: targetLink.chunk,
                page: targetLink.page,
              });
              return true;
            }
            return false;
          }

          if (/^(?:https?:\/\/|mailto:)/i.test(href)) {
            event.preventDefault();
            if (!editableRef.current || event.metaKey || event.ctrlKey) {
              event.stopPropagation();
              openExternal(href);
              return true;
            }
            return false;
          }

          return false;
        },
        auxclick: (_view: EditorView, event: MouseEvent) => {
          const anchor = closestLinkFromEvent(event);
          if (!anchor) return false;

          const href = anchor.getAttribute("href") ?? "";
          const targetLink = parseGuildDocLink(href);
          if (targetLink) {
            event.preventDefault();
            event.stopPropagation();
            if (event.button === 1) {
              onOpenDocLinkRef.current?.(targetLink.docId, {
                chunk: targetLink.chunk,
                page: targetLink.page,
              });
            }
            return true;
          }
          return false;
        },
      },
    },
    onCreate: ({ editor: ed }) => {
      editorRef.current = ed;
      reportHeadings(extractHeadingsFromDoc(ed.state.doc));
    },
    onUpdate: ({ editor: ed, transaction }) => {
      if (rawSourceModeRef.current || !transaction.docChanged) return;
      const md = ed.getMarkdown();
      lastEmittedMarkdownRef.current = md;
      setRawMarkdown(md);
      onChangeRef.current?.(md);
      reportHeadings(extractHeadingsFromDoc(ed.state.doc));
      refreshTriggers(ed);
    },
    onSelectionUpdate: ({ editor: ed }) => {
      refreshTriggers(ed);
    },
    onBlur: () => {
      setSlashTrigger(null);
      setWikiTrigger(null);
    },
  });

  useEffect(() => {
    editorRef.current = editor;
  }, [editor]);

  // Keep TipTap editable state in sync with prop (without emitting a synthetic doc change).
  useEffect(() => {
    if (!editor || editor.isDestroyed) return;
    if (editor.isEditable !== editable) {
      editor.setEditable(editable, false);
    }
    if (!editable) {
      setSlashTrigger(null);
      setWikiTrigger(null);
    }
  }, [editable, editor]);

  // Sync external document switches or resets (e.g. version restore) without
  // clobbering active typing on the current document.
  useEffect(() => {
    const docSwitched = docId !== lastDocIdRef.current;
    const externalReset = initialMarkdown !== lastEmittedMarkdownRef.current;
    if (!docSwitched && !externalReset) return;

    lastDocIdRef.current = docId;
    lastEmittedMarkdownRef.current = initialMarkdown;
    setRawMarkdown(initialMarkdown);
    setSlashTrigger(null);
    setWikiTrigger(null);
    setUploadError(null);

    if (editor && !editor.isDestroyed) {
      editor.commands.setContent(initialMarkdown, { contentType: "markdown", emitUpdate: false });
      reportHeadings(extractHeadingsFromDoc(editor.state.doc));
    } else if (rawSourceMode) {
      reportHeadings(extractHeadingsFromMarkdown(initialMarkdown));
    }
  }, [docId, editor, initialMarkdown, rawSourceMode, reportHeadings]);

  // Seamlessly preserve edits when toggling between Rich Editor and Raw Markdown source mode.
  useEffect(() => {
    if (prevRawSourceModeRef.current === rawSourceMode) return;
    prevRawSourceModeRef.current = rawSourceMode;

    if (rawSourceMode) {
      setSlashTrigger(null);
      setWikiTrigger(null);
      if (editor && !editor.isDestroyed) {
        const md = editor.getMarkdown();
        lastEmittedMarkdownRef.current = md;
        setRawMarkdown(md);
        reportHeadings(extractHeadingsFromMarkdown(md));
      }
    } else if (editor && !editor.isDestroyed) {
      editor.commands.setContent(rawMarkdownRef.current, { contentType: "markdown", emitUpdate: false });
      reportHeadings(extractHeadingsFromDoc(editor.state.doc));
    }
  }, [editor, rawSourceMode, reportHeadings]);

  // Apply inline amber citation highlight in View mode without mutating the ProseMirror document.
  useEffect(() => {
    const surface = containerRef.current?.querySelector<HTMLElement>(".guild-tiptap");
    if (!surface || editable || rawSourceMode) {
      if (surface) {
        for (const el of surface.querySelectorAll(".guild-cited-block")) {
          el.classList.remove("guild-cited-block");
        }
      }
      return;
    }
    if (!highlightText) return;
    let cleanup = () => {};
    const raf = requestAnimationFrame(() => {
      cleanup = applyInlineCitationHighlight(surface, highlightText);
    });
    return () => {
      cancelAnimationFrame(raf);
      cleanup();
    };
  }, [editor, editable, rawSourceMode, highlightText, initialMarkdown]);

  const handleTriggerImageUpload = useCallback((range: { from: number; to: number }) => {
    pendingImageRangeRef.current = range;
    fileInputRef.current?.click();
  }, []);

  const handleFileInputChange = useCallback(
    (e: React.ChangeEvent<HTMLInputElement>) => {
      const files = extractImageFiles(e.target.files);
      const replaceRange = pendingImageRangeRef.current ?? undefined;
      pendingImageRangeRef.current = null;
      e.target.value = "";
      if (files.length > 0) {
        void uploadAndInsertImages(files, replaceRange ? { replaceRange } : undefined);
      }
    },
    [uploadAndInsertImages],
  );

  const handleRawChange = useCallback(
    (e: React.ChangeEvent<HTMLTextAreaElement>) => {
      const next = e.target.value;
      lastEmittedMarkdownRef.current = next;
      setRawMarkdown(next);
      onChangeRef.current?.(next);
      reportHeadings(extractHeadingsFromMarkdown(next));
    },
    [reportHeadings],
  );

  const handleRawKeyDown = useCallback((e: React.KeyboardEvent<HTMLTextAreaElement>) => {
    if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "s") {
      e.preventDefault();
      onSaveRef.current?.(rawMarkdownRef.current);
    }
  }, []);

  const closeSlashMenu = useCallback(() => {
    if (slashTrigger) {
      dismissedSlashFromRef.current = slashTrigger.range.from;
    }
    setSlashTrigger(null);
  }, [slashTrigger]);

  const closeWikiMenu = useCallback(() => {
    if (wikiTrigger) {
      dismissedWikiFromRef.current = wikiTrigger.range.from;
    }
    setWikiTrigger(null);
  }, [wikiTrigger]);

  return (
    <div ref={containerRef} className="relative flex min-h-0 flex-1 flex-col sm:-ml-8 sm:pl-8">
      <input
        ref={fileInputRef}
        type="file"
        accept="image/*"
        multiple
        tabIndex={-1}
        aria-hidden="true"
        onChange={handleFileInputChange}
        className="hidden"
      />

      {uploadingCount > 0 && (
        <div
          role="status"
          className="mb-3 inline-flex items-center gap-2 self-start rounded-md border border-border bg-card px-2.5 py-1 text-xs text-muted-foreground shadow-xs"
        >
          <Loader2 className="size-3.5 animate-spin" aria-hidden="true" />
          <span>{uploadingCount === 1 ? "Uploading image…" : `Uploading ${uploadingCount} images…`}</span>
        </div>
      )}

      {uploadError && (
        <div
          role="alert"
          className="mb-3 flex items-center justify-between gap-2 rounded-md border border-destructive/30 bg-destructive/10 px-3 py-1.5 text-xs text-destructive"
        >
          <span>{uploadError}</span>
          <button
            type="button"
            aria-label="Dismiss upload error"
            onClick={() => setUploadError(null)}
            className="inline-flex size-5 items-center justify-center rounded hover:bg-destructive/15"
          >
            <X className="size-3.5" aria-hidden="true" />
          </button>
        </div>
      )}

      {rawSourceMode ? (
        <textarea
          data-scrollable
          aria-label="Markdown source"
          value={rawMarkdown}
          readOnly={!editable}
          onChange={handleRawChange}
          onKeyDown={handleRawKeyDown}
          placeholder={placeholder ?? "Write Markdown…"}
          spellCheck
          className="min-h-[24rem] w-full flex-1 resize-none bg-transparent font-mono text-sm leading-relaxed text-foreground outline-none placeholder:text-muted-foreground"
        />
      ) : (
        <>
          {editor && (
            <>
              <BlockGutterMenu
                editor={editor}
                containerRef={containerRef}
                editable={editable}
                disabled={slashTrigger !== null || wikiTrigger !== null}
                onTriggerImageUpload={handleTriggerImageUpload}
              />
              <TableControls
                editor={editor}
                containerRef={containerRef}
                editable={editable}
                disabled={slashTrigger !== null || wikiTrigger !== null}
              />
              <BubbleFormatBar editor={editor} disabled={slashTrigger !== null || wikiTrigger !== null} />
              <SlashCommandMenu
                editor={editor}
                trigger={slashTrigger}
                onClose={closeSlashMenu}
                onTriggerImageUpload={handleTriggerImageUpload}
                keyHandlerRef={slashKeyHandlerRef}
              />
              <WikiLinkMenu
                editor={editor}
                trigger={wikiTrigger}
                docs={libraryDocs}
                currentDocId={docId}
                onClose={closeWikiMenu}
                keyHandlerRef={wikiKeyHandlerRef}
              />
            </>
          )}
          <EditorContent editor={editor} className="min-h-0 flex-1" />
        </>
      )}
    </div>
  );
}

export default RichMarkdownEditor;
