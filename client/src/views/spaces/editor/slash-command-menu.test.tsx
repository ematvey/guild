// @vitest-environment happy-dom
import type { Editor } from "@tiptap/core";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { SlashCommandMenu } from "./SlashCommandMenu";

afterEach(cleanup);

function makeMockEditor() {
  const run = vi.fn();
  const chainObj = {
    focus: vi.fn(() => chainObj),
    deleteRange: vi.fn(() => chainObj),
    setHeading: vi.fn(() => chainObj),
    toggleBulletList: vi.fn(() => chainObj),
    toggleOrderedList: vi.fn(() => chainObj),
    toggleTaskList: vi.fn(() => chainObj),
    toggleCodeBlock: vi.fn(() => chainObj),
    insertTable: vi.fn(() => chainObj),
    toggleBlockquote: vi.fn(() => chainObj),
    setHorizontalRule: vi.fn(() => chainObj),
    insertContent: vi.fn(() => chainObj),
    run,
  };
  const editor = {
    view: {
      coordsAtPos: () => ({ top: 100, bottom: 120, left: 200, right: 200 }),
    },
    chain: vi.fn(() => chainObj),
  } as unknown as Editor;
  return { editor, chainObj, run };
}

describe("SlashCommandMenu", () => {
  it("stacks command title and description vertically beside the shortcut badge", () => {
    const keyHandlerRef = { current: null };
    const { editor } = makeMockEditor();
    render(
      <SlashCommandMenu
        editor={editor}
        trigger={{ query: "code", range: { from: 1, to: 5 } }}
        onClose={vi.fn()}
        onTriggerImageUpload={vi.fn()}
        keyHandlerRef={keyHandlerRef}
      />,
    );

    const option = screen.getByRole("option", { name: /Code block/i });
    const title = screen.getByText("Code block");
    const description = screen.getByText("Syntax-highlighted code");
    const shortcut = screen.getByText("```");

    expect(title.parentElement).toBe(description.parentElement);
    expect(title.parentElement?.className).toContain("flex-col");
    expect(title.parentElement?.className).toContain("min-w-0");
    expect(title.className.split(/\s+/)).toContain("block");
    expect(description.className.split(/\s+/)).toContain("block");
    expect(shortcut.className.split(/\s+/)).toContain("shrink-0");
    expect(option.contains(shortcut)).toBe(true);
  });

  it("activates an option once on pointerDown without double-firing on mouseDown", () => {
    const keyHandlerRef = { current: null };
    const onClose = vi.fn();
    const { editor, chainObj, run } = makeMockEditor();
    render(
      <SlashCommandMenu
        editor={editor}
        trigger={{ query: "code", range: { from: 1, to: 5 } }}
        onClose={onClose}
        keyHandlerRef={keyHandlerRef}
      />,
    );

    const option = screen.getByRole("option", { name: /Code block/i });

    // Right-click mouse pointerDown should not execute the command.
    fireEvent.pointerDown(option, { pointerType: "mouse", button: 2 });
    expect(run).not.toHaveBeenCalled();

    // Primary pointerDown executes immediately and suppresses a trailing mouseDown.
    fireEvent.pointerDown(option, { pointerType: "mouse", button: 0 });
    fireEvent.mouseDown(option, { button: 0 });

    expect(chainObj.deleteRange).toHaveBeenCalledWith({ from: 1, to: 5 });
    expect(chainObj.toggleCodeBlock).toHaveBeenCalledTimes(1);
    expect(run).toHaveBeenCalledTimes(1);
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it("does not execute on non-primary pointerDown + mouseDown (right or middle click)", () => {
    const keyHandlerRef = { current: null };
    const onClose = vi.fn();
    const { editor, run } = makeMockEditor();
    render(
      <SlashCommandMenu
        editor={editor}
        trigger={{ query: "code", range: { from: 1, to: 5 } }}
        onClose={onClose}
        keyHandlerRef={keyHandlerRef}
      />,
    );

    const option = screen.getByRole("option", { name: /Code block/i });

    // Paired right-click pointerDown + mouseDown must not execute.
    fireEvent.pointerDown(option, { pointerType: "mouse", button: 2 });
    fireEvent.mouseDown(option, { button: 2 });
    expect(run).not.toHaveBeenCalled();
    expect(onClose).not.toHaveBeenCalled();

    // Paired middle-click pointerDown + mouseDown must not execute.
    fireEvent.pointerDown(option, { pointerType: "mouse", button: 1 });
    fireEvent.mouseDown(option, { button: 1 });
    expect(run).not.toHaveBeenCalled();
    expect(onClose).not.toHaveBeenCalled();
  });

  it("allows touch panning on touch pointerDown and executes on compatibility mouseDown", () => {
    const keyHandlerRef = { current: null };
    const onClose = vi.fn();
    const { editor, chainObj, run } = makeMockEditor();
    render(
      <SlashCommandMenu
        editor={editor}
        trigger={{ query: "code", range: { from: 1, to: 5 } }}
        onClose={onClose}
        keyHandlerRef={keyHandlerRef}
      />,
    );

    const option = screen.getByRole("option", { name: /Code block/i });

    // Touch finger-down must not preventDefault or execute immediately so scrolling works.
    const notPrevented = fireEvent.pointerDown(option, { pointerType: "touch", button: 0 });
    expect(notPrevented).toBe(true);
    expect(run).not.toHaveBeenCalled();
    expect(onClose).not.toHaveBeenCalled();

    // A genuine tap dispatches compatibility mouseDown (button: 0) which executes the item.
    fireEvent.mouseDown(option, { button: 0 });
    expect(chainObj.deleteRange).toHaveBeenCalledWith({ from: 1, to: 5 });
    expect(chainObj.toggleCodeBlock).toHaveBeenCalledTimes(1);
    expect(run).toHaveBeenCalledTimes(1);
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it("supports synthetic mouseDown activation when no prior pointerDown occurred", () => {
    const keyHandlerRef = { current: null };
    const onClose = vi.fn();
    const { editor, run } = makeMockEditor();
    render(
      <SlashCommandMenu
        editor={editor}
        trigger={{ query: "code", range: { from: 2, to: 6 } }}
        onClose={onClose}
        keyHandlerRef={keyHandlerRef}
      />,
    );

    const option = screen.getByRole("option", { name: /Code block/i });
    fireEvent.mouseDown(option, { button: 0 });

    expect(run).toHaveBeenCalledTimes(1);
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it("intercepts Escape in window capture before document capture listeners", () => {
    const keyHandlerRef = { current: null };
    const onClose = vi.fn();
    const docCaptureListener = vi.fn();
    const { editor } = makeMockEditor();

    document.addEventListener("keydown", docCaptureListener, { capture: true });
    try {
      render(
        <SlashCommandMenu
          editor={editor}
          trigger={{ query: "", range: { from: 1, to: 2 } }}
          onClose={onClose}
          keyHandlerRef={keyHandlerRef}
        />,
      );

      const ev = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
      document.body.dispatchEvent(ev);

      expect(onClose).toHaveBeenCalledTimes(1);
      expect(docCaptureListener).not.toHaveBeenCalled();
      expect(ev.defaultPrevented).toBe(true);
    } finally {
      document.removeEventListener("keydown", docCaptureListener, { capture: true });
    }
  });

  it("stops wheel and touchmove propagation on the scrollable list container", () => {
    const keyHandlerRef = { current: null };
    const docWheelListener = vi.fn();
    const docTouchMoveListener = vi.fn();
    const { editor } = makeMockEditor();

    document.addEventListener("wheel", docWheelListener);
    document.addEventListener("touchmove", docTouchMoveListener);
    try {
      render(
        <SlashCommandMenu
          editor={editor}
          trigger={{ query: "", range: { from: 1, to: 2 } }}
          onClose={vi.fn()}
          keyHandlerRef={keyHandlerRef}
        />,
      );

      const listbox = screen.getByRole("listbox", { name: "Insert block" });
      const scrollable = listbox.querySelector<HTMLElement>("[data-scrollable]");
      expect(scrollable).not.toBeNull();
      expect(scrollable?.className).toContain("overscroll-contain");

      const wheelEv = new Event("wheel", { bubbles: true, cancelable: true });
      scrollable!.dispatchEvent(wheelEv);
      expect(docWheelListener).not.toHaveBeenCalled();

      const touchEv = new Event("touchmove", { bubbles: true, cancelable: true });
      scrollable!.dispatchEvent(touchEv);
      expect(docTouchMoveListener).not.toHaveBeenCalled();

      // Outer listbox pointerDown should not preventDefault (preserves scrollbar dragging / touch panning).
      const pointerEv = new Event("pointerdown", { bubbles: true, cancelable: true });
      listbox.dispatchEvent(pointerEv);
      expect(pointerEv.defaultPrevented).toBe(false);
    } finally {
      document.removeEventListener("wheel", docWheelListener);
      document.removeEventListener("touchmove", docTouchMoveListener);
    }
  });
});
