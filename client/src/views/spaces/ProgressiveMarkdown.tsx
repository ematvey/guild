// Progressive Markdown renderer for large extracted documents (PDFs, Office
// files, long notes). Short documents render directly with zero overhead;
// long documents (> 28 KB) split cleanly at paragraph boundaries outside
// fenced code blocks and reveal ~24 KB slices on demand.

import { memo, useEffect, useMemo, useRef, useState } from "react";
import Markdown, { type Components } from "react-markdown";
import { ArrowDown01Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { ContentImage } from "../genui/image";
import { CHAT_MD_PLUGINS, chatUrlTransform, MD_CLASS, MD_TABLE_CLASS, mdComponents } from "../markdown";
import { AuthedSpaceImage } from "./editor/SpaceAssetImage";
import { parseGuildAssetUrl } from "./editor/space-asset-url";
import { applyInlineCitationHighlight } from "./file-helpers";

export const PROGRESSIVE_MARKDOWN_THRESHOLD = 28_000;
export const DEFAULT_MARKDOWN_SLICE_CHARS = 24_000;

interface TextSpan {
  start: number;
  end: number;
}

const OPEN_BACKTICK_FENCE = /^ {0,3}(`{3,})[^`]*$/;
const OPEN_TILDE_FENCE = /^ {0,3}(~{3,})/;
const CLOSE_BACKTICK_FENCE = /^ {0,3}(`{3,})\s*$/;
const CLOSE_TILDE_FENCE = /^ {0,3}(~{3,})\s*$/;

/**
 * Splits long Markdown into slices of roughly `sliceChars` characters along
 * blank-line (`\n\n`) boundaries while never splitting inside a fenced code
 * block (backtick or tilde). Short strings are returned untouched as a single
 * slice.
 */
export function splitMarkdownSlices(content: string, sliceChars = DEFAULT_MARKDOWN_SLICE_CHARS): string[] {
  const target = Math.max(1, Math.floor(sliceChars));
  const passthroughLimit = sliceChars === DEFAULT_MARKDOWN_SLICE_CHARS ? PROGRESSIVE_MARKDOWN_THRESHOLD : target;

  if (content.length <= passthroughLimit) {
    return [content];
  }

  const blocks: TextSpan[] = [];
  let fenceChar: "`" | "~" | null = null;
  let fenceLen = 0;

  let blockStart = -1;
  let blockEnd = -1;
  let offset = 0;
  const len = content.length;

  while (offset < len) {
    const nl = content.indexOf("\n", offset);
    const lineEnd = nl === -1 ? len : nl;
    const rawLine = content.slice(offset, lineEnd);
    const line = rawLine.endsWith("\r") ? rawLine.slice(0, -1) : rawLine;

    const wasInFence = fenceChar !== null;
    if (fenceChar === null) {
      const bt = OPEN_BACKTICK_FENCE.exec(line);
      if (bt) {
        fenceChar = "`";
        fenceLen = bt[1].length;
      } else {
        const ti = OPEN_TILDE_FENCE.exec(line);
        if (ti) {
          fenceChar = "~";
          fenceLen = ti[1].length;
        }
      }
    } else {
      const closeMatch = fenceChar === "`" ? CLOSE_BACKTICK_FENCE.exec(line) : CLOSE_TILDE_FENCE.exec(line);
      if (closeMatch && closeMatch[1].length >= fenceLen) {
        fenceChar = null;
        fenceLen = 0;
      }
    }

    const isBlank = line.trim().length === 0;
    if (!wasInFence && fenceChar === null && isBlank) {
      if (blockStart !== -1) {
        blocks.push({ start: blockStart, end: blockEnd });
        blockStart = -1;
        blockEnd = -1;
      }
    } else {
      if (blockStart === -1) {
        blockStart = offset;
      }
      blockEnd = lineEnd;
    }

    if (nl === -1) break;
    offset = nl + 1;
  }

  if (blockStart !== -1) {
    blocks.push({ start: blockStart, end: blockEnd });
  }

  if (blocks.length <= 1) {
    return [content];
  }

  const slices: string[] = [];
  let sliceStart = blocks[0].start;
  let sliceEnd = blocks[0].end;

  for (let i = 1; i < blocks.length; i++) {
    const blk = blocks[i];
    if (blk.end - sliceStart > target && sliceEnd > sliceStart) {
      slices.push(content.slice(sliceStart, sliceEnd));
      sliceStart = blk.start;
      sliceEnd = blk.end;
    } else {
      sliceEnd = blk.end;
    }
  }
  slices.push(content.slice(sliceStart, sliceEnd));

  return slices;
}

const deletedMdComponents: Components = {
  ...mdComponents,
  img: ({ node: _node, src, alt }) => {
    const rawSrc = typeof src === "string" ? src : undefined;
    if (rawSrc && parseGuildAssetUrl(rawSrc)) {
      return (
        <AuthedSpaceImage
          src={rawSrc}
          alt={alt}
          includeDeleted
          className="my-3 max-w-full rounded-lg border border-border"
        />
      );
    }
    return (
      <ContentImage
        src={rawSrc}
        alt={alt}
        className="my-2 max-h-[28rem] max-w-full rounded-lg border border-border object-contain"
      />
    );
  },
};

const MarkdownSlice = memo(function MarkdownSlice({
  source,
  includeDeleted = false,
}: {
  source: string;
  includeDeleted?: boolean;
}) {
  return (
    <Markdown
      remarkPlugins={CHAT_MD_PLUGINS}
      urlTransform={chatUrlTransform}
      components={includeDeleted ? deletedMdComponents : mdComponents}
    >
      {source}
    </Markdown>
  );
});

export interface ProgressiveMarkdownProps {
  content: string;
  className?: string;
  highlightText?: string | null;
  includeDeleted?: boolean;
}

export function ProgressiveMarkdown({
  content,
  className,
  highlightText,
  includeDeleted = false,
}: ProgressiveMarkdownProps) {
  const slices = useMemo(() => splitMarkdownSlices(content), [content]);
  const [visibleSlices, setVisibleSlices] = useState(1);
  const articleRef = useRef<HTMLElement | null>(null);

  useEffect(() => {
    setVisibleSlices(1);
  }, [content]);

  // If a cited passage sits in a later slice, expand automatically so it can be highlighted inline.
  useEffect(() => {
    if (!highlightText || slices.length <= 1) return;
    const probe = highlightText.trim().slice(0, 60).toLowerCase();
    if (probe.length < 8) return;
    const idx = slices.findIndex((s) => s.toLowerCase().includes(probe));
    if (idx >= 0) {
      setVisibleSlices((prev) => Math.max(prev, idx + 1));
    }
  }, [highlightText, slices]);

  useEffect(() => {
    const el = articleRef.current;
    if (!el) return;
    return applyInlineCitationHighlight(el, highlightText);
  }, [highlightText, content, visibleSlices]);

  const articleClass =
    className ??
    `min-w-0 space-y-3 break-words text-base leading-[1.75] text-foreground [&_pre]:max-w-full [&_pre]:overflow-x-auto ${MD_CLASS} ${MD_TABLE_CLASS}`;

  if (slices.length <= 1) {
    return (
      <article ref={articleRef} className={articleClass}>
        <MarkdownSlice source={content} includeDeleted={includeDeleted} />
      </article>
    );
  }

  const shownCount = Math.min(visibleSlices, slices.length);
  const truncated = shownCount < slices.length;

  let shownChars = 0;
  let totalChars = 0;
  for (let i = 0; i < slices.length; i++) {
    totalChars += slices[i].length;
    if (i < shownCount) shownChars += slices[i].length;
  }
  const percent = totalChars > 0 ? Math.max(1, Math.min(99, Math.round((shownChars / totalChars) * 100))) : 100;

  return (
    <div className="min-w-0 space-y-6">
      <article ref={articleRef} className={articleClass}>
        {slices.slice(0, shownCount).map((slice, idx) => (
          <MarkdownSlice key={`${idx}-${slice.length}`} source={slice} includeDeleted={includeDeleted} />
        ))}
      </article>

      {truncated && (
        <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-border bg-muted/30 px-4 py-3">
          <span className="text-sm font-medium text-muted-foreground tabular-nums">
            Showing {percent}% of extracted text
          </span>
          <div className="flex flex-wrap items-center gap-2">
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="h-8 gap-1.5 text-sm"
              onClick={() => setVisibleSlices((prev) => Math.min(slices.length, prev + 2))}
            >
              <Icon icon={ArrowDown01Icon} className="size-3.5" />
              Load more
            </Button>
            <Button
              type="button"
              variant="ghost"
              size="sm"
              className="h-8 text-sm"
              onClick={() => setVisibleSlices(slices.length)}
            >
              Show all
            </Button>
          </div>
        </div>
      )}
    </div>
  );
}
