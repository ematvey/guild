// @vitest-environment happy-dom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { installTouchContextMenu, LONG_PRESS_MS, MOVE_TOLERANCE_PX } from "./touch-context-menu";

function touchEvent(type: string, touches: Array<{ clientX: number; clientY: number }>): Event {
  const event = new Event(type, { bubbles: true, cancelable: true });
  Object.defineProperty(event, "touches", {
    value: touches.map((t) => ({
      clientX: t.clientX,
      clientY: t.clientY,
      screenX: t.clientX,
      screenY: t.clientY,
    })),
  });
  return event;
}

describe("installTouchContextMenu", () => {
  let uninstall: (() => void) | null = null;

  beforeEach(() => {
    vi.useFakeTimers();
    document.body.innerHTML = "";
    uninstall = installTouchContextMenu(window);
  });

  afterEach(() => {
    uninstall?.();
    uninstall = null;
    vi.useRealTimers();
  });

  it("dispatches contextmenu on long-press and suppresses the trailing tap click", () => {
    const row = document.createElement("button");
    document.body.appendChild(row);

    const seen: Array<{ x: number; y: number }> = [];
    row.addEventListener("contextmenu", (e) => {
      e.preventDefault();
      seen.push({ x: e.clientX, y: e.clientY });
    });

    const clicks = vi.fn();
    row.addEventListener("click", clicks);

    row.dispatchEvent(touchEvent("touchstart", [{ clientX: 84, clientY: 192 }]));
    vi.advanceTimersByTime(LONG_PRESS_MS - 1);
    expect(seen).toHaveLength(0);

    vi.advanceTimersByTime(1);
    expect(seen).toEqual([{ x: 84, y: 192 }]);

    const end = touchEvent("touchend", []);
    row.dispatchEvent(end);
    expect(end.defaultPrevented).toBe(true);

    // Trailing synthetic click right after lifting finger is swallowed.
    row.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true }));
    expect(clicks).not.toHaveBeenCalled();

    // A fresh tap starts with touchstart and clicks normally (e.g. picking a menu item).
    row.dispatchEvent(touchEvent("touchstart", [{ clientX: 90, clientY: 220 }]));
    row.dispatchEvent(touchEvent("touchend", []));
    row.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true }));
    expect(clicks).toHaveBeenCalledTimes(1);
  });

  it("cancels long-press if the finger moves beyond the tolerance", () => {
    const row = document.createElement("div");
    document.body.appendChild(row);
    const onCtx = vi.fn((e: Event) => e.preventDefault());
    row.addEventListener("contextmenu", onCtx);

    row.dispatchEvent(touchEvent("touchstart", [{ clientX: 50, clientY: 50 }]));
    row.dispatchEvent(touchEvent("touchmove", [{ clientX: 50, clientY: 50 + MOVE_TOLERANCE_PX + 2 }]));
    vi.advanceTimersByTime(LONG_PRESS_MS + 100);

    expect(onCtx).not.toHaveBeenCalled();
  });

  it("cancels long-press on early touchend", () => {
    const row = document.createElement("div");
    document.body.appendChild(row);
    const onCtx = vi.fn((e: Event) => e.preventDefault());
    row.addEventListener("contextmenu", onCtx);

    row.dispatchEvent(touchEvent("touchstart", [{ clientX: 20, clientY: 20 }]));
    vi.advanceTimersByTime(LONG_PRESS_MS / 2);
    row.dispatchEvent(touchEvent("touchend", []));
    vi.advanceTimersByTime(LONG_PRESS_MS);

    expect(onCtx).not.toHaveBeenCalled();
  });

  it("ignores editable inputs so native selection and paste menus stay intact", () => {
    const input = document.createElement("textarea");
    document.body.appendChild(input);
    const onCtx = vi.fn((e: Event) => e.preventDefault());
    input.addEventListener("contextmenu", onCtx);

    input.dispatchEvent(touchEvent("touchstart", [{ clientX: 30, clientY: 30 }]));
    vi.advanceTimersByTime(LONG_PRESS_MS + 100);

    expect(onCtx).not.toHaveBeenCalled();
  });

  it("does not suppress touchend or clicks when no handler claims contextmenu", () => {
    const text = document.createElement("p");
    document.body.appendChild(text);
    const clicks = vi.fn();
    text.addEventListener("click", clicks);

    text.dispatchEvent(touchEvent("touchstart", [{ clientX: 40, clientY: 40 }]));
    vi.advanceTimersByTime(LONG_PRESS_MS + 10);

    const end = touchEvent("touchend", []);
    text.dispatchEvent(end);
    expect(end.defaultPrevented).toBe(false);

    text.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true }));
    expect(clicks).toHaveBeenCalledTimes(1);
    expect(document.documentElement.dataset.touchContextHolding).toBeUndefined();
  });

  it("holds the menu active while the finger stays down and blocks drag/select until release", () => {
    const row = document.createElement("button");
    document.body.appendChild(row);
    row.addEventListener("contextmenu", (e) => e.preventDefault());

    row.dispatchEvent(touchEvent("touchstart", [{ clientX: 60, clientY: 120 }]));
    vi.advanceTimersByTime(LONG_PRESS_MS);
    expect(document.documentElement.dataset.touchContextHolding).toBe("1");

    // Continuing to hold for 2 seconds keeps the holding flag active and blocks
    // native dragstart / selectstart while the finger is still down.
    vi.advanceTimersByTime(2000);
    expect(document.documentElement.dataset.touchContextHolding).toBe("1");

    const drag = new Event("dragstart", { bubbles: true, cancelable: true });
    row.dispatchEvent(drag);
    expect(drag.defaultPrevented).toBe(true);

    const select = new Event("selectstart", { bubbles: true, cancelable: true });
    row.dispatchEvent(select);
    expect(select.defaultPrevented).toBe(true);

    // Lifting the finger clears the holding flag after the brief grace window
    // (or immediately when a new touch begins).
    const end = touchEvent("touchend", []);
    row.dispatchEvent(end);
    expect(end.defaultPrevented).toBe(true);
    expect(document.documentElement.dataset.touchContextHolding).toBe("1");

    vi.advanceTimersByTime(300);
    expect(document.documentElement.dataset.touchContextHolding).toBeUndefined();
  });
});
