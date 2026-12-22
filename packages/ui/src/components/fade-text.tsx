import {
  createElement,
  useEffect,
  useRef,
  useState,
  type ComponentPropsWithoutRef,
  type ElementType,
  type ReactNode,
} from "react";

import { cn } from "../lib/utils";

type FadeTextProps<T extends ElementType> = {
  as?: T;
  children?: ReactNode;
  className?: string;
  fadeWidth?: number;
} & Omit<ComponentPropsWithoutRef<T>, "as" | "children" | "className">;

/** Text that fades out at its trailing edge when it overflows its box,
 * instead of showing an ellipsis. The mask appears only while the text
 * actually overflows, so short labels stay fully opaque. */
export function FadeText<T extends ElementType = "span">({
  as,
  children,
  className,
  fadeWidth = 12,
  style,
  ...rest
}: FadeTextProps<T>) {
  const ref = useRef<HTMLElement>(null);
  const [overflowing, setOverflowing] = useState(false);

  useEffect(() => {
    const el = ref.current;
    if (!el) return;
    const check = () => setOverflowing(el.scrollWidth > el.clientWidth);
    check();
    if (typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(check);
    observer.observe(el);
    return () => observer.disconnect();
  }, [children]);

  const mask = `linear-gradient(to right, black calc(100% - ${fadeWidth}px), transparent)`;
  const defaultBlock = !as || as === "span";
  return createElement(
    as ?? "span",
    {
      ...rest,
      ref,
      className: cn(defaultBlock && "block", "min-w-0 overflow-hidden whitespace-nowrap", className),
      style: overflowing ? { ...style, maskImage: mask, WebkitMaskImage: mask } : style,
    },
    children,
  );
}
