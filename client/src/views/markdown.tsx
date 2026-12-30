// Shared markdown rendering for thread content and the skill editor's
// read-only preview: the body styling classes plus the link/image anchor
// components (links open externally; model-controlled images render as
// placeholders instead of loading) and the Generated UI blocks.

import type { ComponentPropsWithoutRef } from "react";
import { Layers01Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { defaultUrlTransform, type Components, type UrlTransform } from "react-markdown";
import remarkBreaks from "remark-breaks";
import remarkGfm from "remark-gfm";
import { openExternal } from "../lib/open-external";
import { GenuiBlock, isGenuiLanguage } from "./genui/genui-block";
import { ContentImage } from "./genui/image";
import { AuthedSpaceImage } from "./spaces/editor/SpaceAssetImage";
import { parseGuildAssetUrl } from "./spaces/editor/space-asset-url";
import { useOptionalPreview } from "./thread/preview/PreviewContext";

const UUID_PATTERN = "[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}";
const SPACE_DOC_PATH_RE = new RegExp(`^/spaces/(${UUID_PATTERN})/doc/(${UUID_PATTERN})/?$`, "i");
const PROJECT_DOC_PATH_RE = new RegExp(`^/project/(${UUID_PATTERN})/workspace/doc/(${UUID_PATTERN})/?$`, "i");

export interface SpaceDocCitation {
  id: string;
  spaceId?: string;
  projectId?: string;
  chunk?: number;
  page?: number;
}

/**
 * Parses a canonical Space or Project workspace document URL:
 * - `/spaces/<spaceId>/doc/<docId>[?chunk=<n>&page=<p>]`
 * - `/project/<projectId>/workspace/doc/<docId>[?chunk=<n>&page=<p>]`
 * - Same-origin `http(s)://` URLs with either pathname.
 */
export function parseSpaceDocCitation(href: string | undefined): SpaceDocCitation | null {
  if (!href) return null;
  let url: URL;
  if (href.startsWith("/") && !href.startsWith("//")) {
    try {
      url = new URL(href, "https://guild.invalid");
    } catch {
      return null;
    }
  } else if (/^https?:\/\//i.test(href)) {
    try {
      url = new URL(href);
    } catch {
      return null;
    }
    if (typeof window !== "undefined" && window.location?.origin && url.origin !== window.location.origin) {
      return null;
    }
  } else {
    return null;
  }

  let citation: SpaceDocCitation | null = null;
  const spaceMatch = SPACE_DOC_PATH_RE.exec(url.pathname);
  if (spaceMatch) {
    citation = { id: spaceMatch[2], spaceId: spaceMatch[1] };
  } else {
    const projectMatch = PROJECT_DOC_PATH_RE.exec(url.pathname);
    if (projectMatch) {
      citation = { id: projectMatch[2], projectId: projectMatch[1] };
    }
  }
  if (!citation) return null;

  const rawChunk = url.searchParams.get("chunk");
  if (rawChunk !== null && /^\d+$/.test(rawChunk)) {
    const n = Number.parseInt(rawChunk, 10);
    if (Number.isSafeInteger(n)) citation.chunk = n;
  }
  const rawPage = url.searchParams.get("page");
  if (rawPage !== null && /^\d+$/.test(rawPage)) {
    const n = Number.parseInt(rawPage, 10);
    if (Number.isSafeInteger(n)) citation.page = n;
  }
  return citation;
}

/** Allows `guild-asset://` space images through react-markdown's URL sanitizer. */
export const chatUrlTransform: UrlTransform = (url, key) => {
  if (key === "src" && url.startsWith("guild-asset://")) return url;
  return defaultUrlTransform(url);
};

function MarkdownAnchor({ node: _node, href, children, ...rest }: ComponentPropsWithoutRef<"a"> & { node?: unknown }) {
  const openPreview = useOptionalPreview();
  const citation = parseSpaceDocCitation(href);
  if (citation !== null) {
    return (
      <a
        {...rest}
        href={href}
        data-space-citation="true"
        onClick={(e) => {
          if (openPreview && !e.metaKey && !e.ctrlKey && !e.shiftKey && !e.altKey && e.button === 0) {
            e.preventDefault();
            openPreview({
              kind: "space_doc",
              id: citation.id,
              ...(citation.chunk !== undefined ? { chunk: citation.chunk } : {}),
              ...(citation.page !== undefined ? { page: citation.page } : {}),
            });
          }
        }}
        className="inline-flex cursor-pointer items-center gap-1 rounded px-1 py-0.5 align-baseline text-sm font-medium text-foreground/90 underline decoration-border underline-offset-2 transition-colors hover:bg-muted/60 hover:text-foreground"
      >
        <Icon icon={Layers01Icon} className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
        <span>{children}</span>
      </a>
    );
  }
  return (
    <a
      {...rest}
      href={href}
      onClick={(e) => {
        if (href) {
          e.preventDefault();
          openExternal(href);
        }
      }}
    >
      {children}
    </a>
  );
}

interface HastNode {
  type: string;
  tagName?: string;
  value?: string;
  properties?: { className?: unknown };
  children?: HastNode[];
}

/** A fenced block's language class and text, read from the `pre` node. */
function fencedCode(node: HastNode | undefined): { className: string; text: string } | null {
  const code = node?.children?.find((c) => c.type === "element" && c.tagName === "code");
  if (!code) return null;
  const cls = code.properties?.className;
  const className = Array.isArray(cls) ? cls.join(" ") : typeof cls === "string" ? cls : "";
  const text = (code.children ?? []).map((c) => (c.type === "text" ? (c.value ?? "") : "")).join("");
  return { className, text };
}

/// Plugin set for chat text: GFM tables and task lists, plus a line break at
/// every newline the model wrote. CommonMark folds a single newline into a
/// space, which turns a list written with plain bullet characters into one
/// paragraph. A message is prose on a screen, not a document: its lines stay
/// lines.
export const CHAT_MD_PLUGINS = [remarkGfm, remarkBreaks];

/// Anchor for markdown content: every link routes through `openExternal`.
/// Images load by the deployment's remote-image policy.
export const mdComponents: Components = {
  // A fenced `openui` block is Generated UI: it renders as components.
  pre: ({ node, children, ...rest }) => {
    const code = fencedCode(node as HastNode | undefined);
    if (code !== null && isGenuiLanguage(code.className)) return <GenuiBlock source={code.text} />;
    return <pre {...rest}>{children}</pre>;
  },
  a: MarkdownAnchor,
  // Authenticated space images (`guild-asset://`) load through AuthedSpaceImage;
  // other images follow the deployment's remote-image policy (see genui/image.tsx).
  img: ({ node: _node, src, alt }) => {
    const rawSrc = typeof src === "string" ? src : undefined;
    if (rawSrc && parseGuildAssetUrl(rawSrc)) {
      return <AuthedSpaceImage src={rawSrc} alt={alt} className="my-3 max-w-full rounded-lg border border-border" />;
    }
    return (
      <ContentImage
        src={rawSrc}
        alt={alt}
        className="my-2 max-h-[28rem] max-w-full rounded-lg border border-border object-contain"
      />
    );
  },
  // Keep <table> as a native table inside a scroll wrapper so columns share
  // the container width and wrap properly, while genuinely wide tables still
  // scroll horizontally inside the chat column.
  table: ({ node: _node, children, ...rest }) => (
    <div className="my-2 w-full max-w-full overflow-x-auto">
      <table {...rest}>{children}</table>
    </div>
  ),
};

/// Markdown body class shared by text blocks, tool-card excerpts and the
/// skill editor's preview.
export const MD_CLASS =
  "text-base [overflow-wrap:anywhere] " +
  "[&_a:not([data-space-citation])]:underline [&_blockquote]:my-3 [&_blockquote]:border-l-2 [&_blockquote]:border-border [&_blockquote]:pl-3 [&_code]:rounded [&_code]:bg-muted [&_code]:px-1 [&_code]:py-0.5 [&_code]:font-mono [&_code]:text-[0.875em] [&_h1,&_h2,&_h3]:pt-1 [&_h1,&_h2,&_h3]:font-semibold [&_hr]:my-4 [&_hr]:border-border [&_li]:ml-0 [&_ol]:list-decimal [&_ol]:space-y-1.5 [&_ol]:pl-7 [&_ul]:space-y-1.5 [&_ul]:pl-7 [&_pre]:my-4 [&_pre]:overflow-x-auto [&_pre]:rounded-lg [&_pre]:bg-muted [&_pre]:p-3 [&_pre]:text-[0.875em] [&_pre_code]:bg-transparent [&_pre_code]:p-0 [&_pre_code]:text-[1em] [&_ul]:list-disc";
// Long unbreakable tokens (inline code, URLs) must wrap inside the message
// column, never widen it into a horizontal page scroll. overflow-wrap
// inherits, so the one declaration at the top of MD_CLASS covers every
// child; non-markdown blocks carry WRAP_ANYWHERE explicitly.
export const WRAP_ANYWHERE = "[overflow-wrap:anywhere]";

/// GFM tables: native table layout inside mdComponents' horizontal-scroll
/// wrapper so columns share the chat column width and wrap cleanly.
/// MD_CLASS sets `overflow-wrap:anywhere`, which lets auto table layout crush
/// short prose columns into vertical letters; cells use `break-word` for prose
/// while inline code and links inside cells use `anywhere` so long identifiers
/// and hostnames wrap instead of blowing out column widths.
export const MD_TABLE_CLASS =
  "[&_table]:w-full [&_table]:border-collapse [&_table]:text-[0.9375em] [&_table]:[overflow-wrap:break-word] [&_th]:border-b-2 [&_th]:border-border [&_th]:px-3 [&_th]:py-1.5 [&_th]:text-left [&_th]:font-semibold [&_th_code]:[overflow-wrap:anywhere] [&_td]:border-t [&_td]:border-border [&_td]:px-3 [&_td]:py-1.5 [&_td]:align-top [&_td_code]:[overflow-wrap:anywhere] [&_td_a]:[overflow-wrap:anywhere] [&_tbody_tr:nth-child(even)]:bg-muted/40";
