// Authenticated space image component and TipTap NodeView extension.
// Renders `guild-asset://<spaceId>/<assetId>` images via authenticated blob
// URLs while preserving canonical Markdown serialization `![alt](guild-asset://...)`.
// Includes Notion-style hover/selection block controls (Caption, Replace,
// Download, Delete) when editing.

import { FadeText } from "@guild/ui/components/fade-text";
import Image from "@tiptap/extension-image";
import { type NodeViewProps, NodeViewWrapper, ReactNodeViewRenderer } from "@tiptap/react";
import {
  ClosedCaptionIcon,
  Delete02Icon,
  Download01Icon,
  ImageNotFound01Icon,
  RefreshIcon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Spinner } from "@guild/ui/components/spinner";
import { useEffect, useRef, useState } from "react";
import { useWorkspaceIdentity } from "../../../lib/workspace-store";
import { ContentImage } from "../../genui/image";
import { fetchSpaceAssetBlobUrl, parseGuildAssetUrl } from "./space-asset-url";

const REMOTE_IMAGE_SCHEME_RE = /^https?:\/\//i;
const DIRECT_LOCAL_IMAGE_SCHEME_RE = /^(?:data:image\/[a-z0-9.+-]+[;,]|blob:)/i;

export interface AuthedSpaceImageProps {
  src: string;
  alt?: string;
  className?: string;
  includeDeleted?: boolean;
  onResolvedUrl?: (url: string | null) => void;
}

/** Renders a space image asset (`guild-asset://` or `/api/v1/spaces/.../assets/...`)
 *  via authenticated fetch, or renders safe direct image URLs directly. */
export function AuthedSpaceImage({
  src,
  alt,
  className,
  includeDeleted = false,
  onResolvedUrl,
}: AuthedSpaceImageProps) {
  const trimmedSrc = src.trim();
  const parsed = parseGuildAssetUrl(trimmedSrc);
  const isRemote = !parsed && REMOTE_IMAGE_SCHEME_RE.test(trimmedSrc);
  const isDirectLocal = !parsed && !isRemote && DIRECT_LOCAL_IMAGE_SCHEME_RE.test(trimmedSrc);
  const remotePolicy = useWorkspaceIdentity()?.remote_images ?? "auto";

  const [blobUrl, setBlobUrl] = useState<string | null>(null);
  const [loading, setLoading] = useState<boolean>(parsed !== null);
  const [failed, setFailed] = useState<boolean>(false);

  const spaceId = parsed?.spaceId ?? null;
  const assetId = parsed?.assetId ?? null;
  const onResolvedRef = useRef(onResolvedUrl);
  onResolvedRef.current = onResolvedUrl;

  useEffect(() => {
    setFailed(false);
    if (!spaceId || !assetId) {
      setBlobUrl(null);
      setLoading(false);
      if (isDirectLocal) {
        onResolvedRef.current?.(trimmedSrc);
      } else if (isRemote && remotePolicy === "auto") {
        onResolvedRef.current?.(trimmedSrc);
      } else {
        onResolvedRef.current?.(null);
      }
      return;
    }

    let cancelled = false;
    setLoading(true);
    setBlobUrl(null);
    onResolvedRef.current?.(null);

    void fetchSpaceAssetBlobUrl(spaceId, assetId, includeDeleted ? { includeDeleted: true } : undefined)
      .then((url) => {
        if (cancelled) return;
        setBlobUrl(url);
        setLoading(false);
        onResolvedRef.current?.(url);
      })
      .catch(() => {
        if (cancelled) return;
        setFailed(true);
        setLoading(false);
        onResolvedRef.current?.(null);
      });

    return () => {
      cancelled = true;
    };
  }, [spaceId, assetId, includeDeleted, isDirectLocal, isRemote, remotePolicy, trimmedSrc]);

  if (isRemote) {
    return (
      <ContentImage
        src={trimmedSrc}
        alt={alt}
        className={`my-2 block max-h-[32rem] max-w-full rounded-lg border border-border/80 object-contain ${className ?? ""}`}
      />
    );
  }

  if (parsed && loading) {
    return (
      <span
        role="status"
        aria-label="Loading image"
        className={`my-2 flex h-48 w-full max-w-lg animate-pulse items-center justify-center rounded-lg border border-border/70 bg-muted/60 text-sm text-muted-foreground ${className ?? ""}`}
      >
        Loading image…
      </span>
    );
  }

  const resolvedSrc = parsed ? blobUrl : isDirectLocal ? trimmedSrc : null;

  if (failed || !resolvedSrc) {
    return (
      <span
        className={`my-2 inline-flex items-center gap-2 rounded-lg border border-border bg-muted/40 px-3 py-2 text-sm text-muted-foreground ${className ?? ""}`}
      >
        <Icon icon={ImageNotFound01Icon} className="size-3.5 shrink-0" aria-hidden="true" />
        <FadeText fadeWidth={12}>{alt?.trim() || "Image unavailable"}</FadeText>
      </span>
    );
  }

  return (
    <img
      src={resolvedSrc}
      alt={alt ?? ""}
      loading="lazy"
      referrerPolicy="no-referrer"
      onError={() => setFailed(true)}
      className={`my-2 block max-h-[32rem] max-w-full rounded-lg border border-border/80 object-contain ${className ?? ""}`}
    />
  );
}

export interface SpaceImageExtensionOptions {
  includeDeleted?: boolean;
  onReplaceImage?: (file: File) => Promise<{ assetUrl: string; filename: string }>;
}

function SpaceImageNodeView({ node, selected, editor, updateAttributes, deleteNode, extension }: NodeViewProps) {
  const src = typeof node.attrs.src === "string" ? node.attrs.src : "";
  const alt = typeof node.attrs.alt === "string" ? node.attrs.alt : "";
  const isEditable = editor.isEditable;
  const options = extension.options as SpaceImageExtensionOptions | undefined;
  const onReplaceImage = options?.onReplaceImage;
  const includeDeleted = Boolean(options?.includeDeleted);

  const [resolvedUrl, setResolvedUrl] = useState<string | null>(null);
  const [editingCaption, setEditingCaption] = useState(false);
  const [captionDraft, setCaptionDraft] = useState(alt);
  const [replacing, setReplacing] = useState(false);
  const replaceInputRef = useRef<HTMLInputElement | null>(null);

  useEffect(() => {
    setCaptionDraft(alt);
  }, [alt]);

  const commitCaption = () => {
    const trimmed = captionDraft.trim();
    if (trimmed !== alt) {
      updateAttributes({ alt: trimmed });
    }
    setEditingCaption(false);
  };

  const handleReplaceFile = async (e: React.ChangeEvent<HTMLInputElement>) => {
    const file = e.target.files?.[0];
    e.target.value = "";
    if (!file || !onReplaceImage) return;
    setReplacing(true);
    try {
      const uploaded = await onReplaceImage(file);
      const nextAlt = alt.trim() || uploaded.filename.replace(/\.[^.]+$/, "");
      updateAttributes({ src: uploaded.assetUrl, alt: nextAlt });
    } finally {
      setReplacing(false);
    }
  };

  const handleDownload = () => {
    if (!resolvedUrl) return;
    const anchor = document.createElement("a");
    anchor.href = resolvedUrl;
    anchor.download = (alt.trim() || "image").replace(/[^a-z0-9._-]+/gi, "-");
    anchor.rel = "noopener noreferrer";
    anchor.target = "_blank";
    anchor.click();
  };

  return (
    <NodeViewWrapper className="my-3 flex flex-col items-start">
      <div
        className={`group relative inline-block max-w-full rounded-lg transition-shadow ${
          selected ? "ring-2 ring-ring ring-offset-2 ring-offset-background" : ""
        }`}
      >
        <AuthedSpaceImage
          src={src}
          alt={alt}
          className="my-0"
          includeDeleted={includeDeleted}
          onResolvedUrl={setResolvedUrl}
        />

        {/* Notion-style hover / selected action pill */}
        <div
          contentEditable={false}
          className={`absolute top-2 right-2 flex items-center gap-0.5 rounded-md border border-border/80 bg-card/95 p-0.5 text-foreground shadow-md backdrop-blur-xs transition-opacity ${
            selected || replacing ? "opacity-100" : "opacity-0 group-hover:opacity-100 focus-within:opacity-100"
          }`}
        >
          {isEditable && (
            <button
              type="button"
              title="Edit caption"
              aria-label="Edit image caption"
              onMouseDown={(e) => {
                e.preventDefault();
                e.stopPropagation();
                setEditingCaption((prev) => !prev);
              }}
              className={`inline-flex size-6 items-center justify-center rounded transition-colors ${
                editingCaption
                  ? "bg-secondary text-foreground"
                  : "text-muted-foreground hover:bg-muted hover:text-foreground"
              }`}
            >
              <Icon icon={ClosedCaptionIcon} className="size-3.5" aria-hidden="true" />
            </button>
          )}

          {isEditable && onReplaceImage && (
            <>
              <input
                ref={replaceInputRef}
                type="file"
                accept="image/*"
                tabIndex={-1}
                aria-hidden="true"
                onChange={(e) => void handleReplaceFile(e)}
                className="hidden"
              />
              <button
                type="button"
                title="Replace image"
                aria-label="Replace image"
                disabled={replacing}
                onMouseDown={(e) => {
                  e.preventDefault();
                  e.stopPropagation();
                  replaceInputRef.current?.click();
                }}
                className="inline-flex size-6 items-center justify-center rounded text-muted-foreground transition-colors hover:bg-muted hover:text-foreground disabled:opacity-50"
              >
                {replacing ? (
                  <Spinner className="size-3.5" aria-hidden="true" />
                ) : (
                  <Icon icon={RefreshIcon} className="size-3.5" aria-hidden="true" />
                )}
              </button>
            </>
          )}

          {resolvedUrl && (
            <button
              type="button"
              title="Download image"
              aria-label="Download image"
              onMouseDown={(e) => {
                e.preventDefault();
                e.stopPropagation();
                handleDownload();
              }}
              className="inline-flex size-6 items-center justify-center rounded text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
            >
              <Icon icon={Download01Icon} className="size-3.5" aria-hidden="true" />
            </button>
          )}

          {isEditable && (
            <button
              type="button"
              title="Delete image"
              aria-label="Delete image"
              onMouseDown={(e) => {
                e.preventDefault();
                e.stopPropagation();
                deleteNode();
              }}
              className="inline-flex size-6 items-center justify-center rounded text-muted-foreground transition-colors hover:bg-destructive/10 hover:text-destructive"
            >
              <Icon icon={Delete02Icon} className="size-3.5" aria-hidden="true" />
            </button>
          )}
        </div>
      </div>

      {/* Inline caption editor (Notion-style subtle caption directly beneath image) */}
      {isEditable && editingCaption ? (
        <input
          type="text"
          value={captionDraft}
          onChange={(e) => setCaptionDraft(e.target.value)}
          onBlur={commitCaption}
          onKeyDown={(e) => {
            if (e.key === "Enter") {
              e.preventDefault();
              commitCaption();
            } else if (e.key === "Escape") {
              e.preventDefault();
              setCaptionDraft(alt);
              setEditingCaption(false);
            }
          }}
          placeholder="Write a caption…"
          aria-label="Image caption"
          autoFocus
          contentEditable={false}
          className="mt-1.5 w-full max-w-lg border-0 bg-transparent text-sm text-muted-foreground outline-none placeholder:text-muted-foreground/60"
        />
      ) : alt.trim() !== "" ? (
        <button
          type="button"
          disabled={!isEditable}
          onClick={() => {
            if (isEditable) setEditingCaption(true);
          }}
          className="mt-1.5 text-left text-sm text-muted-foreground hover:text-foreground disabled:cursor-default disabled:hover:text-muted-foreground"
        >
          {alt}
        </button>
      ) : null}
    </NodeViewWrapper>
  );
}

/** Custom TipTap Image extension that renders `guild-asset://` images live in
 *  the editor while preserving standard Markdown `![alt](src)` round-trip. */
export const SpaceImageExtension = Image.extend<SpaceImageExtensionOptions>({
  addOptions() {
    return {
      ...this.parent?.(),
      includeDeleted: false,
      onReplaceImage: undefined,
    };
  },
  addNodeView() {
    return ReactNodeViewRenderer(SpaceImageNodeView);
  },
});
