// Shared markdown rendering for thread content and the skill editor's
// read-only preview: the body styling classes plus the link/image anchor
// components (internal Guild links navigate via SPA; external links open
// externally; model-controlled images render as placeholders instead of
// loading) and the Generated UI blocks.

import type { ComponentPropsWithoutRef } from "react";
import {
  Activity01Icon,
  BubbleChatIcon,
  Calendar03Icon,
  DashboardSquare01Icon,
  File01Icon,
  Folder01Icon,
  HashtagIcon,
  InboxIcon,
  KanbanIcon,
  Layers01Icon,
  PackageIcon,
  Plug01Icon,
  Robot01Icon,
  Settings01Icon,
  Task01Icon,
  UserGroupIcon,
} from "@hugeicons/core-free-icons";
import { Icon, type IconData } from "@guild/ui/components/icon";
import { cn } from "@guild/ui/lib/utils";
import Markdown, { defaultUrlTransform, type Components, type Options, type UrlTransform } from "react-markdown";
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
export const INTERNAL_GUILD_PATH_RE =
  /^\/(?:task\/[^/]+|tasks|boards|work|channels|thread\/[^/]+|chats|agents|project\/[^/]+|projects|spaces|apps|skills|routines|attention|inbox|connections|settings|org|control|activity|runs|traces|onboard|device|install)(?:\/.*)?$/i;

/**
 * Parses a same-origin or relative internal Guild route path (preserving query
 * parameters and `#hash` fragments) for in-app SPA navigation.
 */
export function parseInternalGuildPath(href: string | undefined): string | null {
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

  if (!INTERNAL_GUILD_PATH_RE.test(url.pathname)) return null;
  return `${url.pathname}${url.search}${url.hash}`;
}

export function navigateInternalGuildPath(path: string): void {
  if (typeof window === "undefined") return;
  const prevPathname = window.location.pathname;
  const prevSearch = window.location.search;
  const prevHash = window.location.hash;
  const prevUrl = `${prevPathname}${prevSearch}${prevHash}`;

  let nextPathname = prevPathname;
  let nextSearch = prevSearch;
  let nextHash = prevHash;
  try {
    const parsed = new URL(path, window.location.origin || "https://guild.invalid");
    nextPathname = parsed.pathname;
    nextSearch = parsed.search;
    nextHash = parsed.hash;
  } catch {
    // Keep defaults if path cannot be parsed.
  }

  const nextUrl = `${nextPathname}${nextSearch}${nextHash}`;
  if (nextUrl !== prevUrl) {
    window.history.pushState(null, "", path);
  }
  window.dispatchEvent(new PopStateEvent("popstate"));
  if (nextPathname === prevPathname && nextHash !== "" && (nextHash !== prevHash || nextUrl === prevUrl)) {
    const hashEvt =
      typeof HashChangeEvent === "function"
        ? new HashChangeEvent("hashchange", { oldURL: prevUrl, newURL: nextUrl })
        : new Event("hashchange");
    window.dispatchEvent(hashEvt);
  }
}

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

export type InternalGuildLinkKind =
  | "project"
  | "space"
  | "space_doc"
  | "channel"
  | "app"
  | "task"
  | "board"
  | "thread"
  | "agent"
  | "swarm"
  | "swarm_instance"
  | "skill"
  | "routine"
  | "attention"
  | "connection"
  | "activity"
  | "settings";

export interface InternalGuildLink {
  path: string;
  kind: InternalGuildLinkKind;
}

const SPACE_DOC_LINK_RE = /^\/spaces\/[^/]+\/doc\/[^/]+\/?$/i;
const PROJECT_DOC_LINK_RE = /^\/project\/[^/]+\/workspace\/doc\/[^/]+\/?$/i;
const PROJECT_THREAD_LINK_RE = /^\/project\/[^/]+\/thread\/[^/]+\/?$/i;
const PROJECT_TASK_LINK_RE = /^\/project\/[^/]+\/tasks\/[^/]+\/?$/i;
const SPACE_LINK_RE = /^\/spaces(?:\/.*)?$/i;
const PROJECT_LINK_RE = /^\/project\/[^/]+(?:\/.*)?$/i;
const PROJECTS_LINK_RE = /^\/projects(?:\/.*)?$/i;
const CHANNEL_LINK_RE = /^\/channels(?:\/.*)?$/i;
const APP_LINK_RE = /^\/apps(?:\/.*)?$/i;
const BOARD_TASK_LINK_RE = /^\/boards\/[^/]+\/tasks\/[^/]+\/?$/i;
const BOARD_LINK_RE = /^\/boards(?:\/.*)?$/i;
const TASK_LINK_ENTITY_RE = /^\/(?:task\/[^/]+|tasks|work)(?:\/.*)?$/i;
const THREAD_LINK_RE = /^\/(?:thread\/[^/]+|chats)(?:\/.*)?$/i;
const SWARM_INSTANCE_LINK_RE = /^\/agents\/swarm(?::|%3a)(?:run|task|start)(?::|%3a)[^/?#]+(?:\/.*)?$/i;
const SWARM_TEMPLATE_LINK_RE = /^\/agents\/swarm(?::|%3a)[^/?#]+(?:\/.*)?$/i;
const AGENT_LINK_RE = /^\/agents(?:\/.*)?$/i;
const SKILL_LINK_RE = /^\/skills(?:\/.*)?$/i;
const ROUTINE_LINK_RE = /^\/routines(?:\/.*)?$/i;
const ATTENTION_LINK_RE = /^\/(?:attention|inbox)(?:\/.*)?$/i;
const CONNECTION_LINK_RE = /^\/connections(?:\/.*)?$/i;
const ACTIVITY_LINK_RE = /^\/(?:activity|runs|traces)(?:\/.*)?$/i;

/** Parses an internal Guild pathname or same-origin URL and classifies its entity kind for SPA navigation. */
export function parseInternalGuildLink(href: string | undefined): InternalGuildLink | null {
  const path = parseInternalGuildPath(href);
  if (path === null) return null;
  let pathname: string;
  try {
    pathname = new URL(path, "https://guild.invalid").pathname;
  } catch {
    return null;
  }

  if (SPACE_DOC_LINK_RE.test(pathname) || PROJECT_DOC_LINK_RE.test(pathname)) {
    return { path, kind: "space_doc" };
  }
  if (PROJECT_THREAD_LINK_RE.test(pathname)) {
    return { path, kind: "thread" };
  }
  if (PROJECT_TASK_LINK_RE.test(pathname)) {
    return { path, kind: "task" };
  }
  if (SPACE_LINK_RE.test(pathname)) {
    return { path, kind: "space" };
  }
  if (PROJECT_LINK_RE.test(pathname) || PROJECTS_LINK_RE.test(pathname)) {
    return { path, kind: "project" };
  }
  if (CHANNEL_LINK_RE.test(pathname)) {
    return { path, kind: "channel" };
  }
  if (APP_LINK_RE.test(pathname)) {
    return { path, kind: "app" };
  }
  if (BOARD_TASK_LINK_RE.test(pathname) || TASK_LINK_ENTITY_RE.test(pathname)) {
    return { path, kind: "task" };
  }
  if (BOARD_LINK_RE.test(pathname)) {
    return { path, kind: "board" };
  }
  if (THREAD_LINK_RE.test(pathname)) {
    return { path, kind: "thread" };
  }
  if (SWARM_INSTANCE_LINK_RE.test(pathname)) {
    return { path, kind: "swarm_instance" };
  }
  if (SWARM_TEMPLATE_LINK_RE.test(pathname)) {
    return { path, kind: "swarm" };
  }
  if (AGENT_LINK_RE.test(pathname)) {
    return { path, kind: "agent" };
  }
  if (SKILL_LINK_RE.test(pathname)) {
    return { path, kind: "skill" };
  }
  if (ROUTINE_LINK_RE.test(pathname)) {
    return { path, kind: "routine" };
  }
  if (ATTENTION_LINK_RE.test(pathname)) {
    return { path, kind: "attention" };
  }
  if (CONNECTION_LINK_RE.test(pathname)) {
    return { path, kind: "connection" };
  }
  if (ACTIVITY_LINK_RE.test(pathname)) {
    return { path, kind: "activity" };
  }
  return { path, kind: "settings" };
}

export const INTERNAL_GUILD_LINK_ICONS: Record<InternalGuildLinkKind, IconData> = {
  project: Folder01Icon,
  space: Layers01Icon,
  space_doc: File01Icon,
  channel: HashtagIcon,
  app: DashboardSquare01Icon,
  task: Task01Icon,
  board: KanbanIcon,
  thread: BubbleChatIcon,
  agent: Robot01Icon,
  swarm: UserGroupIcon,
  swarm_instance: UserGroupIcon,
  skill: PackageIcon,
  routine: Calendar03Icon,
  attention: InboxIcon,
  connection: Plug01Icon,
  activity: Activity01Icon,
  settings: Settings01Icon,
};

/** Shared inline link styling for in-message entity widgets (task refs, doc citations, mentions, entity links).
 *  Uses `inline` flow with zero background/border/padding so long labels wrap naturally with surrounding prose
 *  and never offset line-height. */
export const INLINE_ENTITY_LINK_CLASS =
  "inline cursor-pointer font-medium text-foreground underline decoration-foreground/25 decoration-1 underline-offset-[3px] transition-colors hover:decoration-foreground/70 focus:outline-none";

/** Shared inline icon styling paired with `INLINE_ENTITY_LINK_CLASS`. */
export const INLINE_ENTITY_ICON_CLASS = "inline size-[0.95em] align-[-0.15em] mr-1 text-muted-foreground";

function MarkdownAnchor({ node: _node, href, children, ...rest }: ComponentPropsWithoutRef<"a"> & { node?: unknown }) {
  const openPreview = useOptionalPreview();
  const citation = parseSpaceDocCitation(href);
  const internal = parseInternalGuildLink(href);
  if (citation !== null) {
    return (
      <a
        {...rest}
        href={internal?.path ?? href}
        data-space-citation="true"
        data-internal-entity="space_doc"
        onClick={(e) => {
          if (!e.metaKey && !e.ctrlKey && !e.shiftKey && !e.altKey && e.button === 0) {
            if (openPreview) {
              e.preventDefault();
              openPreview({
                kind: "space_doc",
                id: citation.id,
                ...(citation.chunk !== undefined ? { chunk: citation.chunk } : {}),
                ...(citation.page !== undefined ? { page: citation.page } : {}),
              });
            } else if (internal !== null) {
              e.preventDefault();
              navigateInternalGuildPath(internal.path);
            }
          }
        }}
        className={INLINE_ENTITY_LINK_CLASS}
      >
        <Icon icon={Layers01Icon} className={INLINE_ENTITY_ICON_CLASS} aria-hidden="true" />
        {children}
      </a>
    );
  }
  if (internal !== null) {
    const icon = INTERNAL_GUILD_LINK_ICONS[internal.kind];
    return (
      <a
        {...rest}
        href={internal.path}
        data-internal-entity={internal.kind}
        onClick={(e) => {
          if (!e.metaKey && !e.ctrlKey && !e.shiftKey && !e.altKey && e.button === 0) {
            e.preventDefault();
            navigateInternalGuildPath(internal.path);
          }
        }}
        className={INLINE_ENTITY_LINK_CLASS}
      >
        <Icon icon={icon} className={INLINE_ENTITY_ICON_CLASS} aria-hidden="true" />
        {children}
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
export const CHAT_MD_PLUGINS: NonNullable<Options["remarkPlugins"]> = [
  [remarkGfm, { singleTilde: false }],
  remarkBreaks,
];

/// Anchor for markdown content: internal Guild routes navigate via SPA,
/// external links route through `openExternal`. Images load by the
/// deployment's remote-image policy.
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
    <div data-scrollable className="my-2 w-full max-w-full overflow-x-auto">
      <table {...rest}>{children}</table>
    </div>
  ),
};

/// Markdown body class shared by text blocks, tool-card excerpts and the
/// skill editor's preview. Font-size-agnostic so callers choose their step
/// from docs/type-scale.md (e.g. `text-base` for reading prose, `text-sm` for
/// chrome/excerpts) without colliding with MD_CLASS.
export const MD_CLASS =
  "[overflow-wrap:anywhere] " +
  "[&_a:not([data-space-citation])]:underline [&_blockquote]:my-3 [&_blockquote]:border-l-2 [&_blockquote]:border-border [&_blockquote]:pl-3 [&_code]:font-mono [&_code]:text-sm [&_h1,&_h2,&_h3]:pt-1 [&_h1,&_h2,&_h3]:font-semibold [&_hr]:my-4 [&_hr]:border-border [&_li]:ml-0 [&_ol]:list-decimal [&_ol]:space-y-1.5 [&_ol]:pl-7 [&_ul]:space-y-1.5 [&_ul]:pl-7 [&_pre]:my-4 [&_pre]:overflow-x-auto [&_pre]:rounded-lg [&_pre]:bg-muted [&_pre]:p-3 [&_pre]:text-sm [&_pre_code]:bg-transparent [&_pre_code]:p-0 [&_pre_code]:text-sm [&_ul]:list-disc";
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
  "[&_table]:w-full [&_table]:border-collapse [&_table]:text-sm [&_table]:[overflow-wrap:break-word] [&_th]:border-b-2 [&_th]:border-border [&_th]:px-3 [&_th]:py-1.5 [&_th]:text-left [&_th]:font-semibold [&_th_code]:[overflow-wrap:anywhere] [&_td]:border-t [&_td]:border-border [&_td]:px-3 [&_td]:py-1.5 [&_td]:align-top [&_td_code]:[overflow-wrap:anywhere] [&_td_a]:[overflow-wrap:anywhere] [&_tbody_tr:nth-child(even)]:bg-muted/40";

/// Unified message prose container shared by Chats (`thread-pane.tsx`) and
/// Channels / Task Comments (`ChannelMentions.tsx`) so typography, spacing,
/// inline code, lists, and tables stay 100% synchronized from one source.
export const MESSAGE_BODY_CLASS = `guild-message-body max-w-none space-y-4 text-base leading-[1.85] ${MD_CLASS} ${MD_TABLE_CLASS}`;

export interface MessageMarkdownProps {
  children: string;
  className?: string;
  remarkPlugins?: Options["remarkPlugins"];
  components?: Components;
}

export function MessageMarkdown({
  children,
  className,
  remarkPlugins = CHAT_MD_PLUGINS,
  components = mdComponents,
}: MessageMarkdownProps) {
  return (
    <div className={cn(MESSAGE_BODY_CLASS, className)}>
      <Markdown remarkPlugins={remarkPlugins} components={components} urlTransform={chatUrlTransform}>
        {children}
      </Markdown>
    </div>
  );
}
