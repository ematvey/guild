// Channel and thread file attachments: inline image previews, compact file rows
// with per-type icons (no pills or badges), and staged composer uploads with
// paste and drag-and-drop support.

import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ChangeEvent,
  type ClipboardEvent,
  type DragEvent,
  type MouseEvent,
} from "react";
import { Cancel01Icon, Download01Icon, Image01Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { FadeText } from "@guild/ui/components/fade-text";
import { Spinner } from "@guild/ui/components/spinner";
import { toast } from "sonner";
import { fetchChannelAttachmentBlobUrl, uploadChannelAttachment, type ChannelAttachment } from "../../lib/api/channels";
import { formatBytes } from "../../lib/format";
import { openExternal } from "../../lib/open-external";
import { HAS_SHELL } from "../../lib/session";
import { registerSessionReset } from "../../lib/session-reset";
import { FileTypeIcon } from "../spaces/SpaceSidebar";

const INLINE_IMAGE_TYPES = new Set(["image/png", "image/jpeg", "image/webp", "image/gif"]);

export function withAttachmentLinks(body: string, uploaded: ChannelAttachment[]) {
  const attachmentLines = uploaded.map((att) =>
    isInlineImageType(att.content_type) ? `![${att.filename}](${att.url})` : `[${att.filename}](${att.url})`,
  );
  return [body, ...attachmentLines].filter(Boolean).join("\n\n");
}

export function isInlineImageType(contentType: string): boolean {
  const normalized = contentType.split(";", 1)[0]?.trim().toLowerCase() ?? "";
  return INLINE_IMAGE_TYPES.has(normalized);
}

function isDirectUrl(url: string): boolean {
  return url.startsWith("http://") || url.startsWith("https://") || url.startsWith("blob:") || url.startsWith("data:");
}

// Small LRU cache for authenticated relative attachment URLs so re-renders and
// thread drawer opens do not re-fetch or flicker. Active mounted consumers hold
// a reference count so evicted URLs stay valid until their last consumer unmounts.
const BLOB_CACHE_MAX = 64;
const blobCache = new Map<string, string>();
const blobInflight = new Map<string, Promise<string | null>>();
const blobRefCounts = new Map<string, number>();
const pendingRevocations = new Set<string>();
let blobCacheGen = 0;

function retainBlobUrl(objectUrl: string): void {
  pendingRevocations.delete(objectUrl);
  blobRefCounts.set(objectUrl, (blobRefCounts.get(objectUrl) ?? 0) + 1);
}

function releaseBlobUrl(objectUrl: string): void {
  const next = (blobRefCounts.get(objectUrl) ?? 0) - 1;
  if (next > 0) {
    blobRefCounts.set(objectUrl, next);
    return;
  }
  blobRefCounts.delete(objectUrl);
  if (pendingRevocations.delete(objectUrl)) {
    URL.revokeObjectURL(objectUrl);
  }
}

function revokeOrDeferBlobUrl(objectUrl: string): void {
  if ((blobRefCounts.get(objectUrl) ?? 0) > 0) {
    pendingRevocations.add(objectUrl);
    return;
  }
  pendingRevocations.delete(objectUrl);
  URL.revokeObjectURL(objectUrl);
}

function clearChannelAttachmentBlobCache(): void {
  blobCacheGen += 1;
  for (const objectUrl of blobCache.values()) {
    revokeOrDeferBlobUrl(objectUrl);
  }
  blobCache.clear();
  blobInflight.clear();
}

registerSessionReset(clearChannelAttachmentBlobCache);

function evictOneBlobCacheEntry(): void {
  // Prefer evicting the oldest unreferenced entry before evicting a live one.
  for (const [key, objectUrl] of blobCache) {
    if ((blobRefCounts.get(objectUrl) ?? 0) === 0) {
      blobCache.delete(key);
      revokeOrDeferBlobUrl(objectUrl);
      return;
    }
  }
  const oldest = blobCache.keys().next().value;
  if (oldest === undefined) return;
  const stale = blobCache.get(oldest);
  blobCache.delete(oldest);
  if (stale) revokeOrDeferBlobUrl(stale);
}

function getCachedBlobUrl(url: string): Promise<string | null> {
  const hit = blobCache.get(url);
  if (hit !== undefined) {
    blobCache.delete(url);
    blobCache.set(url, hit);
    return Promise.resolve(hit);
  }
  const existing = blobInflight.get(url);
  if (existing) return existing;
  const gen = blobCacheGen;
  const req = fetchChannelAttachmentBlobUrl(url)
    .then((objectUrl) => {
      if (gen !== blobCacheGen) {
        if (objectUrl) URL.revokeObjectURL(objectUrl);
        return null;
      }
      if (objectUrl) {
        while (blobCache.size >= BLOB_CACHE_MAX) {
          evictOneBlobCacheEntry();
        }
        blobCache.set(url, objectUrl);
      }
      return objectUrl;
    })
    .finally(() => {
      if (blobInflight.get(url) === req) blobInflight.delete(url);
    });
  blobInflight.set(url, req);
  return req;
}

function useResolvedAttachmentUrl(url: string, eager: boolean): string | null {
  const direct = isDirectUrl(url) ? url : null;
  const [resolved, setResolved] = useState<string | null>(() => {
    if (direct) return direct;
    return eager && url ? (blobCache.get(url) ?? null) : null;
  });

  useEffect(() => {
    if (direct) {
      setResolved(direct);
      return;
    }
    if (!eager || !url) {
      setResolved(null);
      return;
    }
    let cancelled = false;
    let retainedUrl: string | null = null;
    const apply = (next: string | null) => {
      if (cancelled) return;
      if (next && next.startsWith("blob:")) {
        retainBlobUrl(next);
        retainedUrl = next;
      }
      setResolved(next);
    };
    const hit = blobCache.get(url);
    if (hit) {
      apply(hit);
    } else {
      void getCachedBlobUrl(url).then((next) => {
        apply(next);
      });
    }
    return () => {
      cancelled = true;
      if (retainedUrl) {
        releaseBlobUrl(retainedUrl);
      }
    };
  }, [url, direct, eager]);

  return direct ?? resolved;
}

function triggerDownload(href: string, filename: string): void {
  const anchor = document.createElement("a");
  anchor.href = href;
  anchor.download = filename;
  anchor.rel = "noopener noreferrer";
  anchor.hidden = true;
  document.body.append(anchor);
  try {
    anchor.click();
  } finally {
    anchor.remove();
  }
}

function ChannelImageAttachment({ att }: { att: ChannelAttachment }) {
  const src = useResolvedAttachmentUrl(att.url, true);
  const [lightboxOpen, setLightboxOpen] = useState(false);

  useEffect(() => {
    if (!lightboxOpen) return;
    const onKeyDown = (event: globalThis.KeyboardEvent) => {
      if (event.key === "Escape") setLightboxOpen(false);
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [lightboxOpen]);

  const handleClick = (event: MouseEvent<HTMLAnchorElement>) => {
    if (!src) {
      event.preventDefault();
      return;
    }
    if (HAS_SHELL) {
      event.preventDefault();
      if (src.startsWith("blob:") || src.startsWith("data:")) {
        setLightboxOpen(true);
      } else {
        openExternal(src, { link: true });
      }
    }
  };

  if (!src) {
    return (
      <div className="flex h-36 w-52 items-center justify-center rounded-lg border border-border/50 bg-muted/40 text-muted-foreground">
        <Icon icon={Image01Icon} className="size-5 opacity-60" aria-hidden="true" />
      </div>
    );
  }

  return (
    <>
      <a
        href={src}
        target="_blank"
        rel="noopener noreferrer"
        title={att.filename}
        onClick={handleClick}
        className="block w-fit max-w-full"
      >
        <img
          src={src}
          alt={att.filename}
          loading="lazy"
          className="max-h-72 max-w-full rounded-lg border border-border/50 object-contain transition-opacity hover:opacity-95"
        />
      </a>
      {lightboxOpen && (
        <div
          role="dialog"
          aria-modal="true"
          aria-label={att.filename}
          className="fixed inset-0 z-50 flex flex-col items-center justify-center bg-black/80 p-6"
          onClick={() => setLightboxOpen(false)}
        >
          <div
            className="mb-3 flex w-full max-w-5xl items-center justify-between gap-3 text-sm text-white/90"
            onClick={(e) => e.stopPropagation()}
          >
            <span className="min-w-0 flex-1 overflow-hidden whitespace-nowrap">{att.filename}</span>
            <div className="flex items-center gap-2">
              <button
                type="button"
                onClick={() => triggerDownload(src, att.filename)}
                className="inline-flex items-center gap-1.5 rounded-md px-2.5 py-1 text-xs text-white/90 hover:bg-white/10"
              >
                <Icon icon={Download01Icon} className="size-3.5" />
                Download
              </button>
              <button
                type="button"
                onClick={() => setLightboxOpen(false)}
                aria-label="Close image preview"
                className="inline-flex items-center justify-center rounded-md p-1.5 text-white/90 hover:bg-white/10"
              >
                <Icon icon={Cancel01Icon} className="size-4" />
              </button>
            </div>
          </div>
          <img
            src={src}
            alt={att.filename}
            onClick={(e) => e.stopPropagation()}
            className="max-h-[82vh] max-w-[92vw] rounded-lg object-contain"
          />
        </div>
      )}
    </>
  );
}

function ChannelFileAttachment({ att }: { att: ChannelAttachment }) {
  const [downloading, setDownloading] = useState(false);

  const handleDownload = async (event: MouseEvent<HTMLAnchorElement>) => {
    if (isDirectUrl(att.url)) {
      if (HAS_SHELL) {
        event.preventDefault();
        openExternal(att.url, { link: true });
      }
      return;
    }
    event.preventDefault();
    if (downloading) return;
    setDownloading(true);
    try {
      const objectUrl = await getCachedBlobUrl(att.url);
      if (!objectUrl) {
        toast.error(`Could not download ${att.filename}.`);
        return;
      }
      triggerDownload(objectUrl, att.filename);
    } finally {
      setDownloading(false);
    }
  };

  return (
    <a
      href={isDirectUrl(att.url) ? att.url : "#"}
      download={att.filename}
      target={isDirectUrl(att.url) ? "_blank" : undefined}
      rel={isDirectUrl(att.url) ? "noopener noreferrer" : undefined}
      title={`Download ${att.filename}`}
      onClick={(e) => void handleDownload(e)}
      className="group/file flex max-w-sm items-center gap-2 rounded-lg border border-border/60 bg-muted/30 px-2.5 py-1.5 text-sm text-foreground transition-colors hover:bg-muted/60"
    >
      <FileTypeIcon filename={att.filename} contentType={att.content_type} className="size-4" />
      <FadeText className="min-w-0 flex-1 text-sm text-foreground">{att.filename}</FadeText>
      <span className="shrink-0 text-xs text-muted-foreground">{formatBytes(att.size_bytes)}</span>
      {downloading ? (
        <Spinner className="size-3.5 shrink-0 text-muted-foreground" />
      ) : (
        <Icon
          icon={Download01Icon}
          className="size-3.5 shrink-0 text-muted-foreground transition-colors group-hover/file:text-foreground"
          aria-hidden="true"
        />
      )}
    </a>
  );
}

/** Renders image and file attachments on a channel message or thread reply. */
export function ChannelAttachments({ attachments }: { attachments?: ChannelAttachment[] }) {
  if (!attachments || attachments.length === 0) return null;

  const images = attachments.filter((att) => isInlineImageType(att.content_type));
  const files = attachments.filter((att) => !isInlineImageType(att.content_type));

  return (
    <div className="mt-1.5 flex flex-col gap-1.5">
      {images.length > 0 && (
        <div className="flex flex-wrap gap-2">
          {images.map((att) => (
            <ChannelImageAttachment key={att.id} att={att} />
          ))}
        </div>
      )}
      {files.length > 0 && (
        <div className="flex flex-col gap-1.5">
          {files.map((att) => (
            <ChannelFileAttachment key={att.id} att={att} />
          ))}
        </div>
      )}
    </div>
  );
}

export interface StagedChannelAttachment {
  localId: string;
  file: File;
  previewUrl: string | null;
  status: "uploading" | "uploaded";
  uploaded?: ChannelAttachment;
}

/** Renders pending and uploaded staged attachments inside a channel or thread composer. */
export function ChannelComposerAttachments({
  items,
  onRemove,
}: {
  items: readonly StagedChannelAttachment[];
  onRemove: (localId: string) => void;
}) {
  if (items.length === 0) return null;

  return (
    <div className="flex flex-wrap items-center gap-1.5 px-2 pb-1.5 pt-1">
      {items.map((item) => (
        <div
          key={item.localId}
          className="flex max-w-[240px] items-center gap-2 rounded-lg border border-border/60 bg-background/80 px-2 py-1 text-xs"
        >
          {item.previewUrl ? (
            <img src={item.previewUrl} alt={item.file.name} className="size-7 shrink-0 rounded object-cover" />
          ) : (
            <FileTypeIcon filename={item.file.name} contentType={item.file.type} className="size-4" />
          )}
          <div className="min-w-0 flex-1">
            <FadeText className="text-xs text-foreground">{item.file.name}</FadeText>
            <span className="block text-2xs text-muted-foreground">
              {item.status === "uploading" ? "Uploading…" : formatBytes(item.file.size)}
            </span>
          </div>
          {item.status === "uploading" && <Spinner className="size-3.5 shrink-0 text-muted-foreground" />}
          <button
            type="button"
            aria-label={`Remove ${item.file.name}`}
            title="Remove attachment"
            onClick={() => onRemove(item.localId)}
            className="flex size-5 shrink-0 items-center justify-center rounded-full text-muted-foreground transition-colors hover:bg-foreground/10 hover:text-foreground"
          >
            <Icon icon={Cancel01Icon} className="size-3" aria-hidden="true" />
          </button>
        </div>
      ))}
    </div>
  );
}

function makeLocalId(): string {
  return typeof crypto !== "undefined" && typeof crypto.randomUUID === "function"
    ? crypto.randomUUID()
    : `att-${Date.now()}-${Math.random().toString(36).slice(2)}`;
}

/** Shared hook for staging, uploading, pasting, and dropping attachments in a channel composer. */
export function useChannelComposerAttachments(channelId: string | null, scopeKey?: string) {
  const [staged, setStaged] = useState<StagedChannelAttachment[]>([]);
  const [isDragging, setIsDragging] = useState(false);
  const fileInputRef = useRef<HTMLInputElement>(null);
  const dragDepthRef = useRef(0);
  const stagedRef = useRef<StagedChannelAttachment[]>([]);
  stagedRef.current = staged;

  // Reset staged attachments when switching channels or thread roots.
  const effectiveScope = scopeKey ?? channelId ?? "";
  useEffect(() => {
    for (const item of stagedRef.current) {
      if (item.previewUrl) URL.revokeObjectURL(item.previewUrl);
    }
    setStaged([]);
    setIsDragging(false);
    dragDepthRef.current = 0;
  }, [effectiveScope]);

  // Revoke remaining object URLs on unmount.
  useEffect(() => {
    return () => {
      for (const item of stagedRef.current) {
        if (item.previewUrl) URL.revokeObjectURL(item.previewUrl);
      }
    };
  }, []);

  const addFiles = useCallback(
    (incoming: FileList | readonly File[]) => {
      if (!channelId) return;
      const files = Array.from(incoming);
      if (files.length === 0) return;

      const entries: StagedChannelAttachment[] = files.map((file) => ({
        localId: makeLocalId(),
        file,
        previewUrl: isInlineImageType(file.type) ? URL.createObjectURL(file) : null,
        status: "uploading",
      }));

      setStaged((prev) => [...prev, ...entries]);

      for (const entry of entries) {
        void uploadChannelAttachment(channelId, entry.file)
          .then((uploaded) => {
            setStaged((prev) =>
              prev.map((item) => (item.localId === entry.localId ? { ...item, status: "uploaded", uploaded } : item)),
            );
          })
          .catch((err) => {
            if (entry.previewUrl) URL.revokeObjectURL(entry.previewUrl);
            setStaged((prev) => prev.filter((item) => item.localId !== entry.localId));
            toast.error(err instanceof Error ? err.message : `Could not upload ${entry.file.name}.`);
          });
      }
    },
    [channelId],
  );

  const removeAttachment = useCallback((localId: string) => {
    setStaged((prev) => {
      const target = prev.find((item) => item.localId === localId);
      if (target?.previewUrl) URL.revokeObjectURL(target.previewUrl);
      return prev.filter((item) => item.localId !== localId);
    });
  }, []);

  const openFilePicker = useCallback(() => {
    fileInputRef.current?.click();
  }, []);

  const handleFileInputChange = useCallback(
    (event: ChangeEvent<HTMLInputElement>) => {
      if (event.target.files && event.target.files.length > 0) {
        addFiles(event.target.files);
      }
      event.target.value = "";
    },
    [addFiles],
  );

  const handlePaste = useCallback(
    (event: ClipboardEvent<HTMLTextAreaElement>) => {
      const dt = event.clipboardData;
      if (!dt) return;
      const files: File[] = [];
      if (dt.items && dt.items.length > 0) {
        for (const item of Array.from(dt.items)) {
          if (item.kind === "file") {
            const file = item.getAsFile();
            if (file) files.push(file);
          }
        }
      } else if (dt.files && dt.files.length > 0) {
        files.push(...Array.from(dt.files));
      }
      if (files.length === 0) return;
      addFiles(files);
      if (!dt.getData("text/plain")) {
        event.preventDefault();
      }
    },
    [addFiles],
  );

  const handleDragEnter = useCallback((event: DragEvent<HTMLElement>) => {
    if (!event.dataTransfer?.types?.includes("Files")) return;
    event.preventDefault();
    dragDepthRef.current += 1;
    setIsDragging(true);
  }, []);

  const handleDragOver = useCallback((event: DragEvent<HTMLElement>) => {
    if (!event.dataTransfer?.types?.includes("Files")) return;
    event.preventDefault();
    event.dataTransfer.dropEffect = "copy";
  }, []);

  const handleDragLeave = useCallback((event: DragEvent<HTMLElement>) => {
    if (!event.dataTransfer?.types?.includes("Files")) return;
    event.preventDefault();
    dragDepthRef.current = Math.max(0, dragDepthRef.current - 1);
    if (dragDepthRef.current === 0) setIsDragging(false);
  }, []);

  const handleDrop = useCallback(
    (event: DragEvent<HTMLElement>) => {
      if (!event.dataTransfer?.files?.length) return;
      event.preventDefault();
      dragDepthRef.current = 0;
      setIsDragging(false);
      addFiles(event.dataTransfer.files);
    },
    [addFiles],
  );

  const takeForSend = useCallback((): StagedChannelAttachment[] => {
    const current = stagedRef.current;
    setStaged([]);
    return current;
  }, []);

  const releaseTaken = useCallback((items: readonly StagedChannelAttachment[]) => {
    for (const item of items) {
      if (item.previewUrl) URL.revokeObjectURL(item.previewUrl);
    }
  }, []);

  const restoreFailedSend = useCallback((items: readonly StagedChannelAttachment[]) => {
    if (items.length === 0) return;
    setStaged((prev) => [...items, ...prev]);
  }, []);

  const hasUploading = useMemo(() => staged.some((item) => item.status === "uploading"), [staged]);

  const uploadedAttachments = useMemo(
    () =>
      staged
        .filter(
          (item): item is StagedChannelAttachment & { uploaded: ChannelAttachment } =>
            item.status === "uploaded" && item.uploaded !== undefined,
        )
        .map((item) => item.uploaded),
    [staged],
  );

  return {
    staged,
    uploadedAttachments,
    hasUploading,
    isDragging,
    fileInputRef,
    openFilePicker,
    removeAttachment,
    handleFileInputChange,
    handlePaste,
    dragHandlers: {
      onDragEnter: handleDragEnter,
      onDragOver: handleDragOver,
      onDragLeave: handleDragLeave,
      onDrop: handleDrop,
    },
    takeForSend,
    releaseTaken,
    restoreFailedSend,
  };
}
