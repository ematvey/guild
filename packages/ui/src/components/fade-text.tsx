import type * as React from "react";
import { useEffect, useRef, useState } from "react";

import { cn } from "../lib/utils";

type FadeTextElement = "span" | "div" | "p" | "h1" | "h2" | "h3" | "dd";

const resizeListeners = new WeakMap<Element, () => void>();
let sharedObserver: ResizeObserver | null = null;

function observeResize(el: Element, cb: () => void): () => void {
  if (typeof ResizeObserver === "undefined") return () => {};
  if (!sharedObserver) {
    sharedObserver = new ResizeObserver((entries) => {
      for (const entry of entries) {
        resizeListeners.get(entry.target)?.();
      }
    });
  }
  resizeListeners.set(el, cb);
  sharedObserver.observe(el);
  return () => {
    resizeListeners.delete(el);
    sharedObserver?.unobserve(el);
  };
}

export interface FadeTextProps {
  children: React.ReactNode;
  as?: FadeTextElement;
  className?: string;
  fadeWidth?: number;
  title?: string;
}

/**
 * Single-line label that fades its trailing edge when overflowing instead of
 * showing a CSS ellipsis (`docs/work-ui.md`). Preserves the full text in the
 * DOM for assistive technology and exposes a native title tooltip when
 * overflowing string content has no explicit `title`.
 */
export function FadeText({ children, as = "span", className, fadeWidth = 18, title }: FadeTextProps) {
  const ref = useRef<HTMLElement | null>(null);
  const [overflowing, setOverflowing] = useState(false);

  // Re-check overflow whenever the rendered content or fade width changes.
  useEffect(() => {
    const el = ref.current;
    if (!el) return;
    const check = () => {
      const next = el.scrollWidth > el.clientWidth + 1;
      setOverflowing((prev) => (prev === next ? prev : next));
    };
    check();
    return observeResize(el, check);
  }, [children, fadeWidth]);

  const fadeStyle = overflowing
    ? {
        maskImage: `linear-gradient(to right, black calc(100% - ${fadeWidth}px), transparent)`,
        WebkitMaskImage: `linear-gradient(to right, black calc(100% - ${fadeWidth}px), transparent)`,
      }
    : undefined;

  const resolvedTitle = title ?? (overflowing && typeof children === "string" ? children : undefined);
  const Tag = as;

  return (
    <Tag
      ref={ref as React.RefObject<never>}
      title={resolvedTitle}
      className={cn("block min-w-0 overflow-hidden whitespace-nowrap", className)}
      style={fadeStyle}
    >
      {children}
    </Tag>
  );
}
