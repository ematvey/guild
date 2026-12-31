// The thread's preview pane: the chat on the left, the open file on the
// right, with one tab per file the reader opened. It renders HTML in a
// sandboxed frame (a hostile page gets an opaque origin, not this app's),
// PDFs in a frame, images as images, and text as text; anything else offers
// the download. On a narrow screen the pane is a full-window overlay.
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  ArrowExpand01Icon,
  ArrowShrink01Icon,
  Cancel01Icon,
  Download01Icon,
  File01Icon,
  Layers01Icon,
  LinkSquare02Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import Markdown from "react-markdown";
import { Button } from "@guild/ui/components/button";
import { downloadSpaceOriginal } from "../../../lib/api/spaces";
import { openExternal } from "../../../lib/open-external";
import { HAS_SHELL } from "../../../lib/session";
import {
  CAPTION_BUTTONS_INSET,
  CUSTOM_TITLE_BAR,
  TOP_ROW,
  TRAFFIC_LIGHTS_INSET,
  titleBarDrag,
  titleBarDragDeep,
} from "../../../lib/titlebar";
import { CHAT_MD_PLUGINS, MD_CLASS, MD_TABLE_CLASS, chatUrlTransform, mdComponents } from "../../markdown";
import { SpaceDocumentPreview, type SpaceDocResolvedMeta } from "../../spaces/SpaceDocumentPreview";
import type { PreviewRef } from "../route";
import { usePreviewWidth } from "./use-preview-width";
import { previewViewOf, usePreviewSource, type PreviewMeta, type PreviewSource } from "./use-preview-source";
import { FadeText } from "@guild/ui/components/fade-text";

export interface PreviewTab {
  ref: PreviewRef;
  meta?: PreviewMeta;
}

export interface PreviewPaneProps {
  tabs: PreviewTab[];
  active: PreviewRef | null;
  full: boolean;
  isMobile: boolean;
  onSelect: (ref: PreviewRef) => void;
  onClose: (ref: PreviewRef) => void;
  onCloseAll: () => void;
  onToggleFull: () => void;
  onOpenSpaceDoc?: (spaceId: string, docId: string, chunk?: number | null, page?: number | null) => void;
}

const sameRef = (a: PreviewRef | null, b: PreviewRef | null): boolean =>
  a !== null && b !== null && a.kind === b.kind && a.id === b.id;

/** One file, rendered by kind. */
export function PreviewBody({ source }: { source: PreviewSource | null }) {
  const view = useMemo(
    () => previewViewOf(source?.contentType ?? "", source?.filename ?? ""),
    [source?.contentType, source?.filename],
  );
  // Text and HTML are read into the pane rather than pointed at a URL: a
  // sandboxed frame has an opaque origin, and Chrome refuses to load a
  // `blob:` URL minted by this document into such a frame (it renders blank).
  // `srcdoc` carries the bytes instead, and the sandbox still holds. The body
  // is decoded from the blob itself, never fetched: the app's CSP allows no
  // `blob:` in `connect-src`.
  const text = source?.text ?? null;

  if (source === null) return <PaneNote text="Opening…" />;
  if (source.failed) return <PaneNote text="The file could not be read." />;
  if (source.url === null) return <PaneNote text="Opening…" />;

  if (view === "image") {
    return (
      <div data-scrollable className="flex h-full items-center justify-center overflow-auto bg-secondary/40 p-4 pt-20">
        <img src={source.url} alt={source.filename} className="max-h-full max-w-full object-contain" />
      </div>
    );
  }
  if (view === "pdf") {
    // The desktop shell is WebKitGTK, which has no PDF viewer: a frame there
    // is a blank page. The browser build renders it, so the shell gets the
    // download and the browser instead.
    if (HAS_SHELL) {
      return <PaneNote text="The desktop app cannot show PDFs in place. Use Download, or open it in a browser." />;
    }
    const src = source.link ?? source.url;
    return src === null ? (
      <PaneNote text="Opening…" />
    ) : (
      <iframe src={src} title={source.filename} className="h-full w-full border-0 bg-white pt-16" />
    );
  }
  if (view === "html") {
    // The signed URL is the good path: the server serves it under a `sandbox`
    // policy, so the page keeps its own inline styles and scripts while the
    // frame still runs with an opaque origin. `srcdoc` is the fallback — it
    // inherits this app's policy, so an inline script inside the page is
    // dropped there.
    if (source.link !== null) {
      return <iframe src={source.link} title={source.filename} className="h-full w-full border-0 bg-white pt-16" />;
    }
    return text === null ? (
      <PaneNote text="Opening…" />
    ) : (
      <iframe
        srcDoc={text}
        title={source.filename}
        sandbox="allow-scripts allow-popups allow-forms"
        className="h-full w-full border-0 bg-white pt-16"
      />
    );
  }
  if (view === "markdown") {
    if (text === null) return <PaneNote text="Opening…" />;
    return (
      <div data-scrollable className="h-full overflow-y-auto px-6 pb-8 pt-16">
        <div
          className={`min-w-0 space-y-3.5 break-words text-base leading-[1.75] text-foreground/90 [&_pre]:max-w-full [&_pre]:overflow-x-auto ${MD_CLASS} ${MD_TABLE_CLASS}`}
        >
          <Markdown remarkPlugins={CHAT_MD_PLUGINS} urlTransform={chatUrlTransform} components={mdComponents}>
            {text}
          </Markdown>
        </div>
      </div>
    );
  }
  if (view === "text") {
    return (
      <pre
        data-scrollable
        className="h-full overflow-auto whitespace-pre-wrap break-words px-5 pb-6 pt-20 text-sm text-foreground"
      >
        {text ?? "Opening…"}
      </pre>
    );
  }
  return <PaneNote text="This file type has no preview. Use Download." />;
}

function PaneNote({ text }: { text: string }) {
  return <div className="flex h-full items-center justify-center p-6 text-sm text-muted-foreground">{text}</div>;
}

/** Inline flat tab strip inside the unified borderless top bar. */
function InlinePreviewTabs({
  tabs,
  active,
  spaceMetaById,
  onSelect,
  onClose,
}: Pick<PreviewPaneProps, "tabs" | "active" | "onSelect" | "onClose"> & {
  spaceMetaById: Record<string, SpaceDocResolvedMeta>;
}) {
  return (
    <div data-scrollable className="flex min-w-0 flex-1 items-center gap-1 overflow-x-auto">
      {tabs.map((tab) => {
        const isActive = sameRef(active, tab.ref);
        const resolvedTitle =
          tab.ref.kind === "space_doc"
            ? (spaceMetaById[tab.ref.id]?.title ?? tab.meta?.filename ?? "Space document")
            : (tab.meta?.filename ?? "Preview");
        return (
          <div
            key={`${tab.ref.kind}:${tab.ref.id}`}
            className={`group flex max-w-52 shrink-0 items-center gap-1.5 rounded-lg px-2.5 py-1 text-sm transition-colors ${
              isActive
                ? "bg-foreground/[0.08] font-medium text-foreground"
                : "text-muted-foreground hover:bg-foreground/[0.04] hover:text-foreground"
            }`}
          >
            {tab.ref.kind === "space_doc" ? (
              <Icon icon={Layers01Icon} className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
            ) : (
              <Icon icon={File01Icon} className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
            )}
            <FadeText
              as="button"
              type="button"
              className="min-w-0 flex-1 text-left"
              title={resolvedTitle}
              onClick={() => onSelect(tab.ref)}
            >
              {resolvedTitle}
            </FadeText>
            <button
              type="button"
              title="Close tab"
              aria-label={`Close ${resolvedTitle}`}
              className={`shrink-0 rounded p-0.5 transition-opacity hover:bg-foreground/10 ${
                isActive ? "opacity-60 hover:opacity-100" : "opacity-0 group-hover:opacity-60 hover:opacity-100"
              }`}
              onClick={() => onClose(tab.ref)}
            >
              <Icon icon={Cancel01Icon} className="size-3" />
            </button>
          </div>
        );
      })}
    </div>
  );
}

export function PreviewPane(props: PreviewPaneProps) {
  const { tabs, active, full, isMobile, onSelect, onClose, onCloseAll, onToggleFull, onOpenSpaceDoc } = props;
  const pane = useRef<HTMLElement | null>(null);
  const { width, resizing, startDrag, resetWidth } = usePreviewWidth(pane);
  const [spaceMetaById, setSpaceMetaById] = useState<Record<string, SpaceDocResolvedMeta>>({});
  const handleSpaceMeta = useCallback((meta: SpaceDocResolvedMeta) => {
    setSpaceMetaById((prev) => {
      const existing = prev[meta.docId];
      if (
        existing &&
        existing.title === meta.title &&
        existing.filename === meta.filename &&
        existing.spaceId === meta.spaceId &&
        existing.spaceName === meta.spaceName &&
        existing.isProjectSpace === meta.isProjectSpace
      ) {
        return prev;
      }
      return { ...prev, [meta.docId]: meta };
    });
  }, []);
  // The address can name a file this session never opened — a deep link, a
  // reload, a link from a teammate. The pane shows it as a tab of its own
  // rather than rendering nothing.
  const shown = active !== null && !tabs.some((t) => sameRef(t.ref, active)) ? [...tabs, { ref: active }] : tabs;
  const tab = shown.find((t) => sameRef(t.ref, active)) ?? shown[0];
  // Prefer `active` when it names the same tab so clicking another citation in
  // the same space document updates `chunk` and `page` immediately.
  const activeRef = tab !== undefined && active !== null && sameRef(tab.ref, active) ? active : (tab?.ref ?? null);
  const isSpaceDoc = activeRef?.kind === "space_doc";
  const activeSpaceMeta = isSpaceDoc && activeRef ? spaceMetaById[activeRef.id] : undefined;
  const source = usePreviewSource(activeRef, tab?.meta);
  const download = useCallback(() => {
    if (source === null || source.url === null) return;
    const a = document.createElement("a");
    a.href = source.url;
    a.download = source.filename;
    a.click();
  }, [source]);

  // Escape leaves full screen; a second Escape closes the pane.
  useEffect(() => {
    const onKey = (event: KeyboardEvent): void => {
      if (event.key !== "Escape") return;
      if (full) onToggleFull();
      else if (isMobile) onCloseAll();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [full, isMobile, onToggleFull, onCloseAll]);

  if (tab === undefined) return null;

  const activeTitle = isSpaceDoc
    ? (activeSpaceMeta?.title ?? tab.meta?.filename ?? "Space document")
    : (source?.filename ?? "Preview");

  const body = (
    <div className="relative flex h-full min-h-0 flex-col bg-background dark:bg-[#0f0f0f]">
      {/* Unified liquid-glass top bar: floats above the scrolling reading
          sheet while clearing Windows caption buttons (and macOS traffic
          lights in fullscreen/mobile) via the shared titlebar insets. */}
      <div
        {...titleBarDragDeep}
        className={`guild-liquid-glass-header [--guild-header-glass-bg:var(--background)] dark:[--guild-header-glass-bg:#0f0f0f] flex ${TOP_ROW} shrink-0 items-center gap-2 px-3 ${CAPTION_BUTTONS_INSET} ${full || isMobile ? TRAFFIC_LIGHTS_INSET : ""}`}
      >
        {shown.length > 1 ? (
          <InlinePreviewTabs
            tabs={shown}
            active={tab.ref}
            spaceMetaById={spaceMetaById}
            onSelect={onSelect}
            onClose={onClose}
          />
        ) : (
          <div className="flex min-w-0 flex-1 items-center gap-2">
            {isSpaceDoc ? (
              <Icon icon={Layers01Icon} className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
            ) : (
              <Icon icon={File01Icon} className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
            )}
            <FadeText className="min-w-0 flex-1 text-sm font-medium text-foreground" title={activeTitle}>
              {activeTitle}
            </FadeText>
          </div>
        )}
        <div
          role="group"
          aria-label="Preview controls"
          className={`flex shrink-0 items-center gap-0.5 ${CUSTOM_TITLE_BAR ? "mr-2" : ""}`}
        >
          {!isSpaceDoc ? (
            <>
              <Button
                variant="ghost"
                size="sm"
                className="size-7 rounded-lg px-0 text-muted-foreground hover:bg-foreground/[0.07] hover:text-foreground pointer-coarse:size-9"
                onClick={download}
                title="Download"
              >
                <Icon icon={Download01Icon} className="size-4" />
              </Button>
              <Button
                variant="ghost"
                size="sm"
                className="size-7 rounded-lg px-0 text-muted-foreground hover:bg-foreground/[0.07] hover:text-foreground pointer-coarse:size-9"
                title="Open in a new window"
                onClick={() => source?.url !== null && source !== null && openExternal(source.url)}
              >
                <Icon icon={LinkSquare02Icon} className="size-4" />
              </Button>
            </>
          ) : (
            activeSpaceMeta && (
              <>
                {onOpenSpaceDoc && activeRef && (
                  <Button
                    variant="ghost"
                    size="sm"
                    className="size-7 rounded-lg px-0 text-muted-foreground hover:bg-foreground/[0.07] hover:text-foreground pointer-coarse:size-9"
                    title={activeSpaceMeta.isProjectSpace ? "Open in Workspace" : "Open in Space"}
                    onClick={() =>
                      onOpenSpaceDoc(activeSpaceMeta.spaceId, activeSpaceMeta.docId, activeRef.chunk, activeRef.page)
                    }
                  >
                    <Icon icon={LinkSquare02Icon} className="size-4" />
                  </Button>
                )}
                <Button
                  variant="ghost"
                  size="sm"
                  className="size-7 rounded-lg px-0 text-muted-foreground hover:bg-foreground/[0.07] hover:text-foreground pointer-coarse:size-9"
                  title="Download original"
                  onClick={() => void downloadSpaceOriginal(activeSpaceMeta.docId, activeSpaceMeta.filename)}
                >
                  <Icon icon={Download01Icon} className="size-4" />
                </Button>
              </>
            )
          )}
          <Button
            variant="ghost"
            size="sm"
            className="size-7 rounded-lg px-0 text-muted-foreground hover:bg-foreground/[0.07] hover:text-foreground pointer-coarse:size-9"
            title={full ? "Leave full screen" : "Full screen"}
            onClick={onToggleFull}
          >
            {full ? (
              <Icon icon={ArrowShrink01Icon} className="size-4" />
            ) : (
              <Icon icon={ArrowExpand01Icon} className="size-4" />
            )}
          </Button>
          <Button
            variant="ghost"
            size="sm"
            className="size-7 rounded-lg px-0 text-muted-foreground hover:bg-foreground/[0.07] hover:text-foreground pointer-coarse:size-9"
            title="Close preview"
            onClick={onCloseAll}
          >
            <Icon icon={Cancel01Icon} className="size-4" />
          </Button>
        </div>
      </div>
      <div className="relative min-h-0 flex-1">
        {activeRef?.kind === "space_doc" ? (
          <SpaceDocumentPreview
            docId={activeRef.id}
            chunk={activeRef.chunk}
            page={activeRef.page}
            onResolved={handleSpaceMeta}
          />
        ) : (
          <PreviewBody source={source} />
        )}
      </div>
    </div>
  );

  if (full) {
    return (
      <div {...titleBarDrag} className="fixed inset-0 z-50 bg-background dark:bg-[#0f0f0f]">
        {body}
      </div>
    );
  }
  if (isMobile) {
    return (
      <div className="fixed inset-0 z-50 flex flex-col bg-background pt-[env(safe-area-inset-top)] pb-[env(safe-area-inset-bottom)] dark:bg-[#0f0f0f]">
        {body}
      </div>
    );
  }
  // The pane's width is its own: the drag handle on the left edge sets it, and
  // the chat column keeps the width it has. The 22rem minimum clears the
  // unified header, inline tabs, action buttons, and 138px Windows caption
  // buttons inset; the cap stops the pane at 900px or at the row less 28rem.
  return (
    <aside
      ref={pane}
      className={`relative flex h-full shrink-0 flex-col border-l border-foreground/[0.07] max-w-[min(900px,calc(100%-28rem))] md:min-w-[22rem] ${
        resizing ? "" : "transition-[width] duration-150"
      }`}
      style={{ width }}
    >
      {body}
      {/* The strip starts below the header row, at TOP_ROW's height, so the
          header keeps its whole drag region and only this 4 px edge resizes
          the pane. */}
      <div
        className="absolute bottom-0 left-0 top-[44px] z-10 w-1 cursor-col-resize bg-transparent transition-colors hover:bg-ring"
        title="Drag to resize, double-click to reset"
        onMouseDown={startDrag}
        onDoubleClick={resetWidth}
      />
    </aside>
  );
}
