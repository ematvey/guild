// @vitest-environment happy-dom
import { renderHook } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { useMobileGestures } from "./use-mobile-gestures";

function setMetrics(
  el: HTMLElement,
  metrics: {
    scrollTop?: number;
    scrollHeight?: number;
    clientHeight?: number;
    scrollLeft?: number;
    scrollWidth?: number;
    clientWidth?: number;
  },
) {
  for (const [key, value] of Object.entries(metrics)) {
    Object.defineProperty(el, key, { value, configurable: true, writable: true });
  }
}

function fireTouch(target: Element, type: "touchstart" | "touchmove", clientX: number, clientY: number): Event {
  const ev = new Event(type, { bubbles: true, cancelable: true });
  Object.defineProperty(ev, "touches", {
    value: [{ clientX, clientY }],
    configurable: true,
  });
  target.dispatchEvent(ev);
  return ev;
}

describe("useMobileGestures", () => {
  it("blocks touchmove outside any [data-scrollable] container", () => {
    const shell = document.createElement("div");
    const child = document.createElement("div");
    shell.appendChild(child);
    document.body.appendChild(shell);

    const { unmount } = renderHook(() =>
      useMobileGestures({ isMobile: true, shell: { current: shell }, onEdgeSwipe: vi.fn() }),
    );

    fireTouch(child, "touchstart", 100, 300);
    const move = fireTouch(child, "touchmove", 100, 250);
    expect(move.defaultPrevented).toBe(true);

    unmount();
    shell.remove();
  });

  it("walks up past a non-overflowing inner [data-scrollable] to an overflowing outer [data-scrollable]", () => {
    const shell = document.createElement("div");
    const outer = document.createElement("div");
    outer.setAttribute("data-scrollable", "");
    const inner = document.createElement("div");
    inner.setAttribute("data-scrollable", "");
    const content = document.createElement("p");

    inner.appendChild(content);
    outer.appendChild(inner);
    shell.appendChild(outer);
    document.body.appendChild(shell);

    // On mobile, inner desktop pane does not overflow, while outer page scroller does.
    setMetrics(inner, { scrollTop: 0, clientHeight: 1200, scrollHeight: 1200 });
    setMetrics(outer, { scrollTop: 0, clientHeight: 600, scrollHeight: 1200 });

    const { unmount } = renderHook(() =>
      useMobileGestures({ isMobile: true, shell: { current: shell }, onEdgeSwipe: vi.fn() }),
    );

    // Drag up (dy < 0) at scrollTop = 0: outer can scroll down -> allowed.
    fireTouch(content, "touchstart", 100, 300);
    expect(fireTouch(content, "touchmove", 100, 240).defaultPrevented).toBe(false);

    // Drag down (dy > 0) at scrollTop = 0: outer is at top edge -> blocked.
    fireTouch(content, "touchstart", 100, 300);
    expect(fireTouch(content, "touchmove", 100, 360).defaultPrevented).toBe(true);

    // Mid-scroll: both directions allowed.
    setMetrics(outer, { scrollTop: 200, clientHeight: 600, scrollHeight: 1200 });
    fireTouch(content, "touchstart", 100, 300);
    expect(fireTouch(content, "touchmove", 100, 360).defaultPrevented).toBe(false);
    fireTouch(content, "touchstart", 100, 300);
    expect(fireTouch(content, "touchmove", 100, 240).defaultPrevented).toBe(false);

    // At bottom edge: drag up blocked, drag down allowed.
    setMetrics(outer, { scrollTop: 600, clientHeight: 600, scrollHeight: 1200 });
    fireTouch(content, "touchstart", 100, 300);
    expect(fireTouch(content, "touchmove", 100, 240).defaultPrevented).toBe(true);
    fireTouch(content, "touchstart", 100, 300);
    expect(fireTouch(content, "touchmove", 100, 360).defaultPrevented).toBe(false);

    unmount();
    shell.remove();
  });

  it("allows horizontal scrolling on horizontally overflowing [data-scrollable] containers and vertical fallback to outer scroller", () => {
    const shell = document.createElement("div");
    const outerV = document.createElement("div");
    outerV.setAttribute("data-scrollable", "");
    const innerH = document.createElement("div");
    innerH.setAttribute("data-scrollable", "");
    const card = document.createElement("div");

    innerH.appendChild(card);
    outerV.appendChild(innerH);
    shell.appendChild(outerV);
    document.body.appendChild(shell);

    setMetrics(outerV, {
      scrollTop: 0,
      clientHeight: 600,
      scrollHeight: 1400,
      scrollLeft: 0,
      clientWidth: 390,
      scrollWidth: 390,
    });
    setMetrics(innerH, {
      scrollTop: 0,
      clientHeight: 300,
      scrollHeight: 300,
      scrollLeft: 0,
      clientWidth: 390,
      scrollWidth: 1200,
    });

    const { unmount } = renderHook(() =>
      useMobileGestures({ isMobile: true, shell: { current: shell }, onEdgeSwipe: vi.fn() }),
    );

    // Horizontal drag left (dx < 0) at scrollLeft = 0 -> allowed.
    fireTouch(card, "touchstart", 200, 200);
    expect(fireTouch(card, "touchmove", 120, 210).defaultPrevented).toBe(false);

    // Horizontal drag right (dx > 0) at scrollLeft = 0 -> blocked.
    fireTouch(card, "touchstart", 200, 200);
    expect(fireTouch(card, "touchmove", 280, 210).defaultPrevented).toBe(true);

    // Horizontal drag right when scrolled -> allowed.
    setMetrics(innerH, { scrollLeft: 100 });
    fireTouch(card, "touchstart", 200, 200);
    expect(fireTouch(card, "touchmove", 280, 210).defaultPrevented).toBe(false);

    // Vertical drag up (dy < 0) inside horizontal-only child falls back to outerV -> allowed.
    fireTouch(card, "touchstart", 200, 300);
    expect(fireTouch(card, "touchmove", 205, 220).defaultPrevented).toBe(false);

    unmount();
    shell.remove();
  });
});
