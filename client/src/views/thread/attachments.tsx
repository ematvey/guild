// Attachment widgets shared by the composer strip and the user bubbles:
// image thumbnails and file chips, both backed by an authed blob fetch.
import { useEffect, useState } from "react";
import { FileText, FilmStrip, Image as ImageIcon, MusicNote, X as XIcon } from "@phosphor-icons/react";
import { openExternal } from "../../lib/open-external";
import { formatBytes } from "../../lib/format";
import {
  cachedAttachmentBlobUrl,
  peekCachedAttachmentBlobUrl,
  retainCachedAttachmentBlobUrl,
} from "../../lib/api/chats";
import { usePreview } from "./preview/PreviewContext";
import type { MessageAttachmentMeta } from "../../lib/thread-events";
import { FadeText } from "@guild/ui/components/fade-text";

export function modalityOf(contentType: string): string {
  if (contentType.startsWith("image/")) return "image";
  if (contentType.startsWith("audio/")) return "audio";
  if (contentType.startsWith("video/")) return "video";
  return "document";
}

/** Icon for a non-image attachment by modality/type. */
function AttachmentFileIcon({ att }: { att: MessageAttachmentMeta }) {
  if (att.modality === "video" || att.content_type.startsWith("video/"))
    return <FilmStrip className="size-3.5 shrink-0 text-muted-foreground" />;
  if (att.modality === "audio" || att.content_type.startsWith("audio/"))
    return <MusicNote className="size-3.5 shrink-0 text-muted-foreground" />;
  return <FileText className="size-3.5 shrink-0 text-muted-foreground" />;
}

/** Authed blob fetch → object URL for a stored attachment (thumbnails and
 * downloads). `null` while loading; renders the file icon meanwhile. */
function useAttachmentPreview(att: MessageAttachmentMeta & { previewUrl?: string }): string | null {
  const canFetch = !att.previewUrl && !att.id.startsWith("pending-") && att.modality === "image";
  const cached = canFetch ? peekCachedAttachmentBlobUrl(att.id) : null;
  const [url, setUrl] = useState<string | null>(() => att.previewUrl ?? cached);
  useEffect(() => {
    if (att.previewUrl) {
      setUrl(att.previewUrl);
      return;
    }
    if (att.id.startsWith("pending-") || att.modality !== "image") {
      setUrl(null);
      return;
    }
    const release = retainCachedAttachmentBlobUrl(att.id);
    const hit = peekCachedAttachmentBlobUrl(att.id);
    if (hit !== null) {
      setUrl(hit);
      return release;
    }
    let dead = false;
    void cachedAttachmentBlobUrl(att.id).then((u) => {
      if (!dead) setUrl(u);
    });
    return () => {
      dead = true;
      release();
    };
  }, [att.id, att.modality, att.previewUrl]);
  return att.previewUrl ?? cached ?? url;
}

/** Image attachment: 56px rounded thumbnail (preview when available, icon
 * fallback otherwise) with an overlaid ✕ when removable. */
export function AttachmentImageThumb({
  att,
  onRemove,
}: {
  att: MessageAttachmentMeta & { previewUrl?: string };
  onRemove?: () => void;
}) {
  const url = useAttachmentPreview(att);
  const openPreview = usePreview();
  const img = (
    <button
      type="button"
      title={att.filename}
      className="group relative size-14 shrink-0 overflow-hidden rounded-lg border border-border bg-secondary"
      onClick={() => {
        if (onRemove) return;
        if (att.id.startsWith("pending-")) {
          if (url) openExternal(url);
          return;
        }
        openPreview({ kind: "attachment", id: att.id }, { filename: att.filename, contentType: att.content_type });
      }}
    >
      {url ? (
        <img src={url} alt={att.filename} className="size-full object-cover" />
      ) : (
        <span className="flex size-full items-center justify-center text-muted-foreground">
          <ImageIcon className="size-4" />
        </span>
      )}
    </button>
  );
  return (
    <span className="relative">
      {img}
      {onRemove && (
        <button
          type="button"
          title="Remove"
          className="absolute -right-1.5 -top-1.5 flex size-4.5 items-center justify-center rounded-full bg-foreground/80 text-background shadow hover:bg-foreground"
          onClick={onRemove}
        >
          <XIcon className="size-3" />
        </button>
      )}
    </span>
  );
}

/** Non-image attachment: compact chip with a type icon, name, size and an
 * optional ✕ (composer state). */
export function AttachmentFileChip({
  att,
  onRemove,
}: {
  att: MessageAttachmentMeta & { previewUrl?: string };
  onRemove?: () => void;
}) {
  const openPreview = usePreview();
  const body = (
    <>
      <AttachmentFileIcon att={att} />
      <FadeText className="max-w-56 ">{att.filename}</FadeText>
      <span className="shrink-0 text-muted-foreground">{formatBytes(att.size_bytes)}</span>
      {onRemove && (
        <button
          type="button"
          title="Remove"
          className="ml-0.5 rounded-full p-0.5 text-muted-foreground hover:bg-foreground/10 hover:text-foreground"
          onClick={onRemove}
        >
          <XIcon className="size-3" />
        </button>
      )}
    </>
  );
  const cls = "flex max-w-full items-center gap-1.5 rounded-lg border border-border bg-secondary px-2 py-1";
  if (onRemove) {
    return <span className={cls}>{body}</span>;
  }
  return (
    <button
      type="button"
      title={`Open ${att.filename}`}
      className={`${cls} hover:bg-accent`}
      onClick={() => {
        if (att.id.startsWith("pending-")) return;
        openPreview({ kind: "attachment", id: att.id }, { filename: att.filename, contentType: att.content_type });
      }}
    >
      {body}
    </button>
  );
}
