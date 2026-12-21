// Authenticated library image component and TipTap NodeView extension.
// Renders `guild-asset://<libraryId>/<assetId>` images via authenticated blob
// URLs while preserving canonical Markdown serialization `![alt](guild-asset://...)`.

import Image from "@tiptap/extension-image";
import { type NodeViewProps, NodeViewWrapper, ReactNodeViewRenderer } from "@tiptap/react";
import { ImageOff } from "lucide-react";
import { useEffect, useState } from "react";
import { fetchLibraryAssetBlobUrl, parseGuildAssetUrl } from "./library-asset-url";

const DIRECT_IMAGE_SCHEME_RE = /^(?:https?:\/\/|data:image\/|blob:)/i;

export interface AuthedLibraryImageProps {
  src: string;
  alt?: string;
  className?: string;
}

/** Renders a library image asset (`guild-asset://` or `/api/v1/libraries/.../assets/...`)
 *  via authenticated fetch, or renders safe direct image URLs directly. */
export function AuthedLibraryImage({ src, alt, className }: AuthedLibraryImageProps) {
  const parsed = parseGuildAssetUrl(src);
  const isDirect = !parsed && DIRECT_IMAGE_SCHEME_RE.test(src.trim());

  const [blobUrl, setBlobUrl] = useState<string | null>(null);
  const [loading, setLoading] = useState<boolean>(parsed !== null);
  const [failed, setFailed] = useState<boolean>(false);

  const libraryId = parsed?.libraryId ?? null;
  const assetId = parsed?.assetId ?? null;

  useEffect(() => {
    setFailed(false);
    if (!libraryId || !assetId) {
      setBlobUrl(null);
      setLoading(false);
      return;
    }

    let cancelled = false;
    setLoading(true);
    setBlobUrl(null);

    void fetchLibraryAssetBlobUrl(libraryId, assetId)
      .then((url) => {
        if (cancelled) return;
        setBlobUrl(url);
        setLoading(false);
      })
      .catch(() => {
        if (cancelled) return;
        setFailed(true);
        setLoading(false);
      });

    return () => {
      cancelled = true;
    };
  }, [libraryId, assetId]);

  if (parsed && loading) {
    return (
      <span
        role="status"
        aria-label="Loading image"
        className={`my-2 flex h-48 w-full max-w-lg animate-pulse items-center justify-center rounded-lg border border-border/70 bg-muted/60 text-xs text-muted-foreground ${className ?? ""}`}
      >
        Loading image…
      </span>
    );
  }

  const resolvedSrc = parsed ? blobUrl : isDirect ? src : null;

  if (failed || !resolvedSrc) {
    return (
      <span
        className={`my-2 inline-flex items-center gap-2 rounded-lg border border-border bg-muted/40 px-3 py-2 text-xs text-muted-foreground ${className ?? ""}`}
      >
        <ImageOff className="size-3.5 shrink-0" aria-hidden="true" />
        <span className="truncate">{alt?.trim() || "Image unavailable"}</span>
      </span>
    );
  }

  return (
    <img
      src={resolvedSrc}
      alt={alt ?? ""}
      loading="lazy"
      onError={() => setFailed(true)}
      className={`my-2 block max-h-[32rem] max-w-full rounded-lg border border-border/80 object-contain ${className ?? ""}`}
    />
  );
}

function LibraryImageNodeView({ node, selected }: NodeViewProps) {
  const src = typeof node.attrs.src === "string" ? node.attrs.src : "";
  const alt = typeof node.attrs.alt === "string" ? node.attrs.alt : undefined;

  return (
    <NodeViewWrapper className="my-3 flex flex-col items-start">
      <div
        className={`inline-block max-w-full rounded-lg transition-shadow ${
          selected ? "ring-2 ring-ring ring-offset-2 ring-offset-background" : ""
        }`}
      >
        <AuthedLibraryImage src={src} alt={alt} className="my-0" />
      </div>
      {alt && alt.trim() !== "" && <span className="mt-1.5 text-xs text-muted-foreground">{alt}</span>}
    </NodeViewWrapper>
  );
}

/** Custom TipTap Image extension that renders `guild-asset://` images live in
 *  the editor while preserving standard Markdown `![alt](src)` round-trip. */
export const LibraryImageExtension = Image.extend({
  addNodeView() {
    return ReactNodeViewRenderer(LibraryImageNodeView);
  },
});
