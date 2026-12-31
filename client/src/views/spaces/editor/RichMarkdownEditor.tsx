// MIT TipTap v3 rich Markdown editor for Guild Spaces.
// Uses @tiptap/markdown as the single source of truth so WYSIWYG editing,
// raw Markdown source mode, wiki-links (`/spaces/<spaceId>/doc/<docId>`), and
// authenticated space images (`guild-asset://`) round-trip cleanly.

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
import { Cancel01Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Spinner } from "@guild/ui/components/spinner";
import { useCallback, useEffect, useRef, useState } from "react";
import { openExternal } from "../../../lib/open-external";
import { parseSpaceDocCitation } from "../../markdown";
import { applyInlineCitationHighlight } from "../file-helpers";
import { BlockGutterMenu } from "./BlockGutterMenu";
import { BubbleFormatBar } from "./BubbleFormatBar";
import { findSlashTrigger, SlashCommandMenu, type SlashTriggerMatch } from "./SlashCommandMenu";
import { SpaceImageExtension, type SpaceImageExtensionOptions } from "./SpaceAssetImage";
import { extractImageFiles, uploadSpaceImageAsset } from "./space-asset-url";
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
  spaceId?: string;
  docId: string;
  initialMarkdown: string;
  editable: boolean;
  /** Compact inline-field mode: omits left gutter chrome, space uploads, and wiki-links. */
  compact?: boolean;
  ariaLabel?: string;
  minHeightClassName?: string;
  className?: string;
  rawSourceMode?: boolean;
  includeDeleted?: boolean;
  spaceDocs?: WikiDocItem[];
  onChangeMarkdown?: (markdown: string) => void;
  onSaveImmediate?: (markdown: string) => void;
  onOpenDocLink?: (docId: string, opts?: { spaceId?: string; chunk?: number; page?: number }) => void;
  onHeadingsChange?: (headings: TocHeading[]) => void;
  placeholder?: string;
  /** Optional cited chunk content to highlight inline in View mode. */
  highlightText?: string | null;
  /** Registers an imperative callback so the enclosing editing canvas can embed dropped images. */
  onRegisterImageDropHandler?: (
    handler: ((files: File[], coords?: { clientX: number; clientY: number }) => void) | null,
  ) => void;
  /** Notifies the enclosing surface when ProseMirror consumes a dropped image directly. */
  onImageDropHandled?: () => void;
}

const lowlight = createLowlight(common);

/** Creates the canonical TipTap v3 + Markdown extension set for Space documents. */
export function createSpaceMarkdownExtensions(
  placeholder?: string,
  imageOptions?: SpaceImageExtensionOptions,
): AnyExtension[] {
  return [
    StarterKit.configure({
      codeBlock: false,
      link: {
        openOnClick: false,
        autolink: true,
        linkOnPaste: true,
        isAllowedUri: (url, ctx) =>
          url.startsWith("/spaces/") || url.startsWith("/project/") || ctx.defaultValidate(url),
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
    imageOptions ? SpaceImageExtension.configure(imageOptions) : SpaceImageExtension,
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

interface SpaceDocLinkTarget {
  docId: string;
  spaceId?: string;
  projectId?: string;
  chunk?: number;
  page?: number;
}

function parseSpaceDocLink(href: string): SpaceDocLinkTarget | null {
  const citation = parseSpaceDocCitation(href);
  if (!citation) return null;
  return {
    docId: citation.id,
    ...(citation.spaceId !== undefined ? { spaceId: citation.spaceId } : {}),
    ...(citation.projectId !== undefined ? { projectId: citation.projectId } : {}),
    ...(citation.chunk !== undefined ? { chunk: citation.chunk } : {}),
    ...(citation.page !== undefined ? { page: citation.page } : {}),
  };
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

export function RichMarkdownEditor({
  spaceId = "",
  docId,
  initialMarkdown,
  editable,
  compact = false,
  ariaLabel,
  minHeightClassName,
  className,
  rawSourceMode = false,
  includeDeleted = false,
  spaceDocs = [],
  onChangeMarkdown,
  onSaveImmediate,
  onOpenDocLink,
  onHeadingsChange,
  placeholder,
  highlightText,
  onRegisterImageDropHandler,
  onImageDropHandled,
}: RichMarkdownEditorProps) {
  const allowSpaceAssets = Boolean(spaceId) && !compact;
  const allowSpaceAssetsRef = useRef(allowSpaceAssets);
  allowSpaceAssetsRef.current = allowSpaceAssets;
  const [rawMarkdown, setRawMarkdown] = useState(initialMarkdown);
  const [slashTrigger, setSlashTrigger] = useState<SlashTriggerMatch | null>(null);
  const [wikiTrigger, setWikiTrigger] = useState<WikiLinkTriggerMatch | null>(null);
  const [uploadingCount, setUploadingCount] = useState(0);
  const [uploadError, setUploadError] = useState<string | null>(null);

  const editorRef = useRef<Editor | null>(null);
  const containerRef = useRef<HTMLDivElement | null>(null);
  const rawTextareaRef = useRef<HTMLTextAreaElement | null>(null);
  const isMountedRef = useRef(true);
  useEffect(() => {
    isMountedRef.current = true;
    return () => {
      isMountedRef.current = false;
    };
  }, []);
  const onImageDropHandledRef = useRef(onImageDropHandled);
  onImageDropHandledRef.current = onImageDropHandled;
  const fileInputRef = useRef<HTMLInputElement | null>(null);
  const pendingImageRangeRef = useRef<{ from: number; to: number } | null>(null);
  const slashKeyHandlerRef = useRef<((event: KeyboardEvent) => boolean) | null>(null);
  const wikiKeyHandlerRef = useRef<((event: KeyboardEvent) => boolean) | null>(null);
  const dismissedSlashFromRef = useRef<number | null>(null);
  const dismissedWikiFromRef = useRef<number | null>(null);

  // Sync refs so ProseMirror callbacks always read fresh props without recreating the editor.
  const editableRef = useRef(editable);
  editableRef.current = editable;
  const spaceIdRef = useRef(spaceId);
  spaceIdRef.current = spaceId;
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
  const lastSeedMarkdownRef = useRef(initialMarkdown);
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

    if (allowSpaceAssetsRef.current) {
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
    async (
      files: File[],
      opts?: { replaceRange?: { from: number; to: number }; dropPos?: number; appendToEnd?: boolean },
    ) => {
      if (!editableRef.current || files.length === 0) return;

      const targetSpaceId = spaceIdRef.current;
      const targetDocId = docIdRef.current;
      const rawInsertOffset =
        rawSourceModeRef.current && rawTextareaRef.current && typeof rawTextareaRef.current.selectionEnd === "number"
          ? rawTextareaRef.current.selectionEnd
          : null;
      setUploadError(null);
      setUploadingCount((c) => c + files.length);

      try {
        const uploadedItems: Array<{ assetUrl: string; alt: string }> = [];
        for (const file of files) {
          const uploaded = await uploadSpaceImageAsset(targetSpaceId, file, targetDocId);
          if (!isMountedRef.current || spaceIdRef.current !== targetSpaceId || docIdRef.current !== targetDocId) {
            return;
          }
          const alt = uploaded.filename.replace(/\.[^.]+$/, "");
          uploadedItems.push({ assetUrl: uploaded.assetUrl, alt });
        }
        if (
          uploadedItems.length === 0 ||
          !isMountedRef.current ||
          !editableRef.current ||
          spaceIdRef.current !== targetSpaceId ||
          docIdRef.current !== targetDocId
        ) {
          return;
        }

        if (rawSourceModeRef.current) {
          const snippet = uploadedItems.map((u) => `![${u.alt}](${u.assetUrl})`).join("\n\n");
          const prev = rawMarkdownRef.current;
          let next: string;
          if (rawInsertOffset !== null) {
            const insertAt = Math.min(rawInsertOffset, prev.length);
            const prefix = insertAt > 0 && prev[insertAt - 1] !== "\n" ? "\n" : "";
            const suffix = insertAt < prev.length && prev[insertAt] !== "\n" ? "\n" : "";
            next = `${prev.slice(0, insertAt)}${prefix}${snippet}${suffix}${prev.slice(insertAt)}`;
          } else {
            next = prev.trimEnd() ? `${prev.trimEnd()}\n\n${snippet}\n` : `${snippet}\n`;
          }
          rawMarkdownRef.current = next;
          setRawMarkdown(next);
          onChangeRef.current?.(next);
          return;
        }

        const currentEditor = editorRef.current;
        if (!currentEditor || currentEditor.isDestroyed) return;
        const uploadedNodes = uploadedItems.map((u) => ({
          type: "image",
          attrs: { src: u.assetUrl, alt: u.alt },
        }));

        if (opts?.replaceRange) {
          if (opts.replaceRange.from < opts.replaceRange.to) {
            currentEditor.chain().focus().deleteRange(opts.replaceRange).insertContent(uploadedNodes).run();
          } else {
            const safePos = Math.min(opts.replaceRange.from, currentEditor.state.doc.content.size);
            currentEditor.chain().focus().setTextSelection(safePos).insertContent(uploadedNodes).run();
          }
        } else if (typeof opts?.dropPos === "number") {
          currentEditor.chain().focus().insertContentAt(opts.dropPos, uploadedNodes).run();
        } else if (opts?.appendToEnd) {
          const endPos = currentEditor.state.doc.content.size;
          currentEditor.chain().focus().insertContentAt(endPos, uploadedNodes).run();
        } else {
          currentEditor.chain().focus().insertContent(uploadedNodes).run();
        }
      } catch (err) {
        if (!isMountedRef.current) return;
        const message = err instanceof Error ? err.message : "Failed to upload image";
        setUploadError(message);
      } finally {
        if (isMountedRef.current) {
          setUploadingCount((c) => Math.max(0, c - files.length));
        }
      }
    },
    [],
  );

  useEffect(() => {
    if (!onRegisterImageDropHandler) return;
    onRegisterImageDropHandler((files, coords) => {
      if (!editableRef.current || files.length === 0) return;
      const currentEditor = editorRef.current;
      if (!rawSourceModeRef.current && currentEditor && !currentEditor.isDestroyed && coords) {
        const pos = currentEditor.view.posAtCoords({ left: coords.clientX, top: coords.clientY });
        if (pos) {
          void uploadAndInsertImages(files, { dropPos: pos.pos });
          return;
        }
      }
      void uploadAndInsertImages(files, { appendToEnd: true });
    });
    return () => {
      onRegisterImageDropHandler(null);
    };
  }, [onRegisterImageDropHandler, uploadAndInsertImages]);

  const editor = useEditor({
    extensions: createSpaceMarkdownExtensions(placeholder, {
      includeDeleted,
      onReplaceImage:
        compact || !spaceId
          ? undefined
          : async (file) => {
              const targetSpaceId = spaceIdRef.current;
              if (!targetSpaceId) {
                throw new Error("Space image replacement is unavailable outside a space.");
              }
              const uploaded = await uploadSpaceImageAsset(targetSpaceId, file, docIdRef.current);
              return { assetUrl: uploaded.assetUrl, filename: uploaded.filename };
            },
    }),
    content: initialMarkdown,
    contentType: "markdown",
    editable,
    editorProps: {
      attributes: {
        class: compact
          ? `guild-tiptap guild-tiptap-compact outline-none focus:outline-none ${minHeightClassName ?? ""}`.trim()
          : "guild-tiptap outline-none focus:outline-none",
        spellcheck: "true",
        ...(ariaLabel ? { "aria-label": ariaLabel } : {}),
      },
      handleKeyDown: (_view: EditorView, event: KeyboardEvent) => {
        if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === "s") {
          if (onSaveRef.current) {
            event.preventDefault();
            event.stopPropagation();
            const current = editorRef.current?.getMarkdown() ?? rawMarkdownRef.current;
            onSaveRef.current(current);
            return true;
          }
          return false;
        }
        if (wikiKeyHandlerRef.current?.(event)) return true;
        if (slashKeyHandlerRef.current?.(event)) return true;
        return false;
      },
      handlePaste: (_view: EditorView, event: ClipboardEvent) => {
        if (!editableRef.current) return false;
        const clipboard = event.clipboardData;
        if (!clipboard) return false;

        if (allowSpaceAssetsRef.current) {
          const imageFiles = extractImageFiles(clipboard.files, clipboard.items);
          if (imageFiles.length > 0) {
            event.preventDefault();
            void uploadAndInsertImages(imageFiles);
            return true;
          }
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
        if (moved || !editableRef.current || !allowSpaceAssetsRef.current) return false;
        const allCount = event.dataTransfer?.files?.length ?? 0;
        const imageFiles = extractImageFiles(event.dataTransfer?.files, event.dataTransfer?.items);
        if (imageFiles.length === 0 || (allCount > 0 && imageFiles.length !== allCount)) return false;

        event.preventDefault();
        event.stopPropagation();
        onImageDropHandledRef.current?.();
        const coords = view.posAtCoords({ left: event.clientX, top: event.clientY });
        void uploadAndInsertImages(imageFiles, coords ? { dropPos: coords.pos } : undefined);
        return true;
      },
      handleDOMEvents: {
        click: (_view: EditorView, event: MouseEvent) => {
          const anchor = closestLinkFromEvent(event);
          if (!anchor) return false;

          const href = anchor.getAttribute("href") ?? "";
          const targetLink = parseSpaceDocLink(href);
          if (targetLink) {
            if (!editableRef.current) {
              if (!event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey && event.button === 0) {
                event.preventDefault();
                event.stopPropagation();
                onOpenDocLinkRef.current?.(targetLink.docId, {
                  spaceId: targetLink.spaceId,
                  chunk: targetLink.chunk,
                  page: targetLink.page,
                });
                return true;
              }
              return false;
            }

            event.preventDefault();
            if (event.metaKey || event.ctrlKey) {
              event.stopPropagation();
              onOpenDocLinkRef.current?.(targetLink.docId, {
                spaceId: targetLink.spaceId,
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

  // Sync external document switches or genuine incoming seed resets (e.g. version restore)
  // without clobbering active typing or raw-source mode switches on the current document.
  useEffect(() => {
    const docSwitched = docId !== lastDocIdRef.current;
    const seedChanged = initialMarkdown !== lastSeedMarkdownRef.current;
    const externalReset = seedChanged && initialMarkdown !== lastEmittedMarkdownRef.current;
    if (!docSwitched && !externalReset) {
      lastSeedMarkdownRef.current = initialMarkdown;
      return;
    }

    lastDocIdRef.current = docId;
    lastSeedMarkdownRef.current = initialMarkdown;
    lastEmittedMarkdownRef.current = initialMarkdown;
    setRawMarkdown(initialMarkdown);
    setSlashTrigger(null);
    setWikiTrigger(null);
    setUploadError(null);

    if (editor && !editor.isDestroyed) {
      editor.commands.setContent(initialMarkdown, { contentType: "markdown", emitUpdate: false });
      reportHeadings(extractHeadingsFromDoc(editor.state.doc));
    } else if (rawSourceModeRef.current) {
      reportHeadings(extractHeadingsFromMarkdown(initialMarkdown));
    }
  }, [docId, editor, initialMarkdown, reportHeadings]);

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
    <div
      ref={containerRef}
      className={`relative flex min-h-0 flex-1 flex-col ${compact ? "" : "sm:-ml-8 sm:pl-8"} ${className ?? ""}`.trim()}
    >
      {allowSpaceAssets && (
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
      )}

      {uploadingCount > 0 && (
        <div
          role="status"
          className="mb-3 inline-flex items-center gap-2 self-start rounded-md border border-border bg-card px-2.5 py-1 text-sm text-muted-foreground shadow-xs"
        >
          <Spinner className="size-3.5" aria-hidden="true" />
          <span>{uploadingCount === 1 ? "Uploading image…" : `Uploading ${uploadingCount} images…`}</span>
        </div>
      )}

      {uploadError && (
        <div
          role="alert"
          className="mb-3 flex items-center justify-between gap-2 rounded-md border border-destructive/30 bg-destructive/10 px-3 py-1.5 text-sm text-destructive"
        >
          <span>{uploadError}</span>
          <button
            type="button"
            aria-label="Dismiss upload error"
            onClick={() => setUploadError(null)}
            className="inline-flex size-5 items-center justify-center rounded hover:bg-destructive/15"
          >
            <Icon icon={Cancel01Icon} className="size-3.5" aria-hidden="true" />
          </button>
        </div>
      )}

      {rawSourceMode ? (
        <textarea
          ref={rawTextareaRef}
          data-scrollable
          aria-label={ariaLabel ?? "Markdown source"}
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
              {!compact && (
                <BlockGutterMenu
                  editor={editor}
                  containerRef={containerRef}
                  editable={editable}
                  disabled={slashTrigger !== null || wikiTrigger !== null}
                  onTriggerImageUpload={handleTriggerImageUpload}
                />
              )}
              <TableControls
                editor={editor}
                containerRef={containerRef}
                editable={editable}
                disabled={slashTrigger !== null || wikiTrigger !== null}
              />
              <BubbleFormatBar editor={editor} disabled={!editable || slashTrigger !== null || wikiTrigger !== null} />
              <SlashCommandMenu
                editor={editor}
                trigger={slashTrigger}
                onClose={closeSlashMenu}
                onTriggerImageUpload={allowSpaceAssets ? handleTriggerImageUpload : undefined}
                allowImageUpload={allowSpaceAssets}
                allowWikiLinks={allowSpaceAssets}
                keyHandlerRef={slashKeyHandlerRef}
              />
              {allowSpaceAssets && (
                <WikiLinkMenu
                  editor={editor}
                  spaceId={spaceId}
                  trigger={wikiTrigger}
                  docs={spaceDocs}
                  currentDocId={docId}
                  onClose={closeWikiMenu}
                  keyHandlerRef={wikiKeyHandlerRef}
                />
              )}
            </>
          )}
          <EditorContent editor={editor} className="min-h-0 flex-1" />
        </>
      )}
    </div>
  );
}

export default RichMarkdownEditor;
