// @vitest-environment happy-dom
import type { Editor } from "@tiptap/core";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { BubbleFormatBar } from "./BubbleFormatBar";

let capturedBubbleMenuOptions: { onHide?: () => void } | undefined;
const seenBubbleMenuOptions: Array<unknown> = [];

afterEach(() => {
  cleanup();
  capturedBubbleMenuOptions = undefined;
  seenBubbleMenuOptions.length = 0;
});

vi.mock("@tiptap/react/menus", () => ({
  BubbleMenu: ({
    children,
    options,
  }: {
    children: React.ReactNode;
    options?: { onHide?: () => void };
  }) => {
    capturedBubbleMenuOptions = options;
    seenBubbleMenuOptions.push(options);
    return <div data-testid="bubble-menu">{children}</div>;
  },
}));

function makeMockEditor(opts?: { linkHref?: string }) {
  const focus = vi.fn();
  const setLink = vi.fn().mockReturnThis();
  const unsetLink = vi.fn().mockReturnThis();
  const toggleBold = vi.fn().mockReturnThis();
  const run = vi.fn();
  const dispatch = vi.fn();
  const setMeta = vi.fn((key: string, value: unknown) => ({ meta: [key, value] }));
  const listeners = new Map<string, Set<(payload?: unknown) => void>>();

  const chainApi = {
    focus: vi.fn().mockReturnThis(),
    clearNodes: vi.fn().mockReturnThis(),
    setParagraph: vi.fn().mockReturnThis(),
    toggleBold,
    unsetLink,
    extendMarkRange: vi.fn().mockReturnThis(),
    setLink,
    run,
  };

  const editor = {
    isEditable: true,
    isDestroyed: false,
    state: {
      selection: { empty: false },
      tr: { setMeta },
    },
    view: {
      dom: document.createElement("div"),
      dispatch,
    },
    on: vi.fn((event: string, fn: (payload?: unknown) => void) => {
      let set = listeners.get(event);
      if (!set) {
        set = new Set();
        listeners.set(event, set);
      }
      set.add(fn);
    }),
    off: vi.fn((event: string, fn: (payload?: unknown) => void) => {
      listeners.get(event)?.delete(fn);
    }),
    isActive: vi.fn((name: string) => name === "link" && Boolean(opts?.linkHref)),
    getAttributes: vi.fn((name: string) => (name === "link" && opts?.linkHref ? { href: opts.linkHref } : {})),
    commands: { focus },
    chain: vi.fn(() => chainApi),
  } as unknown as Editor & { isEditable: boolean };

  const emit = (event: string, payload?: unknown) => {
    for (const fn of listeners.get(event) ?? []) {
      fn(payload);
    }
  };

  return { editor, focus, setLink, unsetLink, toggleBold, run, dispatch, setMeta, emit };
}

describe("BubbleFormatBar", () => {
  it("intercepts Escape in window capture before document capture when Turn-into menu is open", () => {
    const { editor, focus } = makeMockEditor();
    const docCaptureListener = vi.fn();
    document.addEventListener("keydown", docCaptureListener, { capture: true });
    try {
      render(<BubbleFormatBar editor={editor} />);

      const trigger = screen.getByRole("button", { name: "Turn into block type" });
      fireEvent.mouseDown(trigger);
      expect(screen.getByRole("menu", { name: "Turn into" })).toBeTruthy();

      const ev = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
      act(() => {
        document.body.dispatchEvent(ev);
      });

      expect(screen.queryByRole("menu", { name: "Turn into" })).toBeNull();
      expect(docCaptureListener).not.toHaveBeenCalled();
      expect(ev.defaultPrevented).toBe(true);
      expect(focus).toHaveBeenCalledTimes(1);
    } finally {
      document.removeEventListener("keydown", docCaptureListener, { capture: true });
    }
  });

  it("intercepts Escape in window capture before document capture when link input is open", () => {
    const { editor, focus } = makeMockEditor();
    const docCaptureListener = vi.fn();
    document.addEventListener("keydown", docCaptureListener, { capture: true });
    try {
      render(<BubbleFormatBar editor={editor} />);

      const linkBtn = screen.getByRole("button", { name: "Link" });
      fireEvent.mouseDown(linkBtn);
      const input = screen.getByLabelText("Link URL");
      expect(input).toBeTruthy();

      const ev = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
      act(() => {
        input.dispatchEvent(ev);
      });

      expect(screen.queryByLabelText("Link URL")).toBeNull();
      expect(docCaptureListener).not.toHaveBeenCalled();
      expect(ev.defaultPrevented).toBe(true);
      expect(focus).toHaveBeenCalledTimes(1);
    } finally {
      document.removeEventListener("keydown", docCaptureListener, { capture: true });
    }
  });

  it("closes linkMode and releases the window capture Escape listener on outside click", () => {
    const { editor } = makeMockEditor();
    const docCaptureListener = vi.fn();
    document.addEventListener("keydown", docCaptureListener, { capture: true });
    try {
      render(
        <div>
          <BubbleFormatBar editor={editor} />
          <button type="button">Outside target</button>
        </div>,
      );

      fireEvent.mouseDown(screen.getByRole("button", { name: "Link" }));
      expect(screen.getByLabelText("Link URL")).toBeTruthy();

      fireEvent.mouseDown(screen.getByRole("button", { name: "Outside target" }));
      expect(screen.queryByLabelText("Link URL")).toBeNull();

      const ev = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
      act(() => {
        document.body.dispatchEvent(ev);
      });

      expect(docCaptureListener).toHaveBeenCalledTimes(1);
      expect(ev.defaultPrevented).toBe(false);
    } finally {
      document.removeEventListener("keydown", docCaptureListener, { capture: true });
    }
  });

  it("closes linkMode and releases Escape listener on blur outside the bar and editor", () => {
    const { editor } = makeMockEditor();
    const docCaptureListener = vi.fn();
    document.addEventListener("keydown", docCaptureListener, { capture: true });
    try {
      render(
        <div>
          <BubbleFormatBar editor={editor} />
          <button type="button">Outside focusable</button>
        </div>,
      );

      fireEvent.mouseDown(screen.getByRole("button", { name: "Link" }));
      const input = screen.getByLabelText("Link URL");
      const applyBtn = screen.getByRole("button", { name: "Apply link" });
      const outsideBtn = screen.getByRole("button", { name: "Outside focusable" });

      // Focusing another control inside the bar keeps linkMode open.
      fireEvent.blur(input, { relatedTarget: applyBtn });
      expect(screen.getByLabelText("Link URL")).toBeTruthy();

      // Blurring outside both bar and editor closes linkMode and releases Escape.
      fireEvent.blur(input, { relatedTarget: outsideBtn });
      expect(screen.queryByLabelText("Link URL")).toBeNull();

      const ev = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
      act(() => {
        document.body.dispatchEvent(ev);
      });

      expect(docCaptureListener).toHaveBeenCalledTimes(1);
      expect(ev.defaultPrevented).toBe(false);
    } finally {
      document.removeEventListener("keydown", docCaptureListener, { capture: true });
    }
  });

  it("resets linkMode and releases Escape listener when disabled", () => {
    const { editor } = makeMockEditor();
    const docCaptureListener = vi.fn();
    document.addEventListener("keydown", docCaptureListener, { capture: true });
    try {
      const { rerender } = render(<BubbleFormatBar editor={editor} />);

      fireEvent.mouseDown(screen.getByRole("button", { name: "Link" }));
      expect(screen.getByLabelText("Link URL")).toBeTruthy();

      rerender(<BubbleFormatBar editor={editor} disabled />);
      expect(screen.queryByLabelText("Link URL")).toBeNull();

      const ev = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
      act(() => {
        document.body.dispatchEvent(ev);
      });

      expect(docCaptureListener).toHaveBeenCalledTimes(1);
      expect(ev.defaultPrevented).toBe(false);
    } finally {
      document.removeEventListener("keydown", docCaptureListener, { capture: true });
    }
  });

  it("prevents mousedown blur on Apply link, Remove link, and Cancel so link actions complete in WebKit/Safari", () => {
    const { editor, setLink, unsetLink, run } = makeMockEditor({ linkHref: "https://example.org" });
    render(<BubbleFormatBar editor={editor} />);

    // Apply link: mousedown is prevented, synthetic null-relatedTarget blur does not unmount form, submit applies link.
    fireEvent.mouseDown(screen.getByRole("button", { name: "Link" }));
    const input = screen.getByLabelText("Link URL");
    fireEvent.change(input, { target: { value: "example.com/docs" } });

    const applyBtn = screen.getByRole("button", { name: "Apply link" });
    const applyMouseDown = new MouseEvent("mousedown", { bubbles: true, cancelable: true });
    act(() => {
      applyBtn.dispatchEvent(applyMouseDown);
    });
    expect(applyMouseDown.defaultPrevented).toBe(true);

    // Simulate WKWebView/Safari null-relatedTarget blur between mousedown and click.
    fireEvent.blur(input, { relatedTarget: null });
    expect(screen.getByLabelText("Link URL")).toBeTruthy();

    fireEvent.mouseUp(window);
    fireEvent.click(applyBtn);
    expect(setLink).toHaveBeenCalledWith({ href: "https://example.com/docs" });
    expect(run).toHaveBeenCalled();
    expect(screen.queryByLabelText("Link URL")).toBeNull();

    // Remove link: mousedown is prevented, null-relatedTarget blur keeps form mounted, click unsets link.
    fireEvent.mouseDown(screen.getByRole("button", { name: "Link" }));
    const input2 = screen.getByLabelText("Link URL");
    const removeBtn = screen.getByRole("button", { name: "Remove link" });
    const removeMouseDown = new MouseEvent("mousedown", { bubbles: true, cancelable: true });
    act(() => {
      removeBtn.dispatchEvent(removeMouseDown);
    });
    expect(removeMouseDown.defaultPrevented).toBe(true);

    fireEvent.blur(input2, { relatedTarget: null });
    expect(screen.getByLabelText("Link URL")).toBeTruthy();

    fireEvent.mouseUp(window);
    fireEvent.click(removeBtn);
    expect(unsetLink).toHaveBeenCalledTimes(1);
    expect(screen.queryByLabelText("Link URL")).toBeNull();

    // Cancel: mousedown is prevented and click closes linkMode.
    fireEvent.mouseDown(screen.getByRole("button", { name: "Link" }));
    const cancelBtn = screen.getByRole("button", { name: "Cancel" });
    const cancelMouseDown = new MouseEvent("mousedown", { bubbles: true, cancelable: true });
    act(() => {
      cancelBtn.dispatchEvent(cancelMouseDown);
    });
    expect(cancelMouseDown.defaultPrevented).toBe(true);
    fireEvent.mouseUp(window);
    fireEvent.click(cancelBtn);
    expect(screen.queryByLabelText("Link URL")).toBeNull();
  });

  it("keeps linkMode open when clicking non-focusable padding inside the bar, then closes on subsequent null blur", () => {
    const { editor } = makeMockEditor();
    render(<BubbleFormatBar editor={editor} />);

    fireEvent.mouseDown(screen.getByRole("button", { name: "Link" }));
    const input = screen.getByLabelText("Link URL");
    const bar = screen.getByTestId("bubble-menu").firstElementChild as HTMLElement;

    // Clicking non-focusable bar padding triggers blur with relatedTarget === null; pointerInsideBarRef guards it.
    fireEvent.mouseDown(bar);
    fireEvent.blur(input, { relatedTarget: null });
    expect(screen.getByLabelText("Link URL")).toBeTruthy();

    // Once mouseup clears pointerInsideBarRef, a later null-relatedTarget blur (e.g. window blur) closes linkMode.
    fireEvent.mouseUp(window);
    fireEvent.blur(input, { relatedTarget: null });
    expect(screen.queryByLabelText("Link URL")).toBeNull();
  });

  it("does not swallow Escape and resets popovers when editor.isEditable flips to false without re-render", () => {
    const { editor } = makeMockEditor();
    const docCaptureListener = vi.fn();
    document.addEventListener("keydown", docCaptureListener, { capture: true });
    try {
      render(<BubbleFormatBar editor={editor} />);

      fireEvent.mouseDown(screen.getByRole("button", { name: "Turn into block type" }));
      expect(screen.getByRole("menu", { name: "Turn into" })).toBeTruthy();

      // Imperatively flip editor.isEditable to false (simulating editor.setEditable(false, false)).
      editor.isEditable = false;

      const ev = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
      act(() => {
        document.body.dispatchEvent(ev);
      });

      expect(docCaptureListener).toHaveBeenCalledTimes(1);
      expect(ev.defaultPrevented).toBe(false);
      expect(screen.queryByRole("menu", { name: "Turn into" })).toBeNull();
    } finally {
      document.removeEventListener("keydown", docCaptureListener, { capture: true });
    }
  });

  it("closes Turn-into menu and releases Escape when editor emits blur to a target outside the bar", () => {
    const { editor, emit } = makeMockEditor();
    const docCaptureListener = vi.fn();
    document.addEventListener("keydown", docCaptureListener, { capture: true });
    try {
      render(
        <div>
          <BubbleFormatBar editor={editor} />
          <button type="button">Outside tab target</button>
        </div>,
      );

      fireEvent.mouseDown(screen.getByRole("button", { name: "Turn into block type" }));
      expect(screen.getByRole("menu", { name: "Turn into" })).toBeTruthy();

      const outsideBtn = screen.getByRole("button", { name: "Outside tab target" });
      act(() => {
        emit("blur", { event: new FocusEvent("blur", { relatedTarget: outsideBtn }) });
      });

      expect(screen.queryByRole("menu", { name: "Turn into" })).toBeNull();

      const ev = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
      act(() => {
        document.body.dispatchEvent(ev);
      });

      expect(docCaptureListener).toHaveBeenCalledTimes(1);
      expect(ev.defaultPrevented).toBe(false);
    } finally {
      document.removeEventListener("keydown", docCaptureListener, { capture: true });
    }
  });

  it("keeps linkMode open when editor emits blur moving focus into the bar's link input", () => {
    const { editor, emit } = makeMockEditor();
    render(<BubbleFormatBar editor={editor} />);

    fireEvent.mouseDown(screen.getByRole("button", { name: "Link" }));
    const input = screen.getByLabelText("Link URL");

    act(() => {
      emit("blur", { event: new FocusEvent("blur", { relatedTarget: input }) });
    });

    expect(screen.getByLabelText("Link URL")).toBeTruthy();
  });

  it("clears popovers via stable BubbleMenu options.onHide without changing options identity across renders", () => {
    const { editor } = makeMockEditor();
    const docCaptureListener = vi.fn();
    document.addEventListener("keydown", docCaptureListener, { capture: true });
    try {
      render(<BubbleFormatBar editor={editor} />);
      const initialOptions = capturedBubbleMenuOptions;
      expect(typeof initialOptions?.onHide).toBe("function");

      fireEvent.mouseDown(screen.getByRole("button", { name: "Turn into block type" }));
      expect(screen.getByRole("menu", { name: "Turn into" })).toBeTruthy();

      // BubbleMenu options reference must stay identical across re-renders.
      expect(seenBubbleMenuOptions.length).toBeGreaterThanOrEqual(2);
      for (const opt of seenBubbleMenuOptions) {
        expect(opt).toBe(initialOptions);
      }

      act(() => {
        initialOptions?.onHide?.();
      });

      expect(screen.queryByRole("menu", { name: "Turn into" })).toBeNull();

      const ev = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
      act(() => {
        document.body.dispatchEvent(ev);
      });
      expect(docCaptureListener).toHaveBeenCalledTimes(1);
      expect(ev.defaultPrevented).toBe(false);
    } finally {
      document.removeEventListener("keydown", docCaptureListener, { capture: true });
    }
  });

  it("hides BubbleMenu via setMeta and blocks formatting mutations when disabled or read-only", () => {
    const { editor, toggleBold, dispatch, setMeta } = makeMockEditor();
    const { rerender } = render(<BubbleFormatBar editor={editor} />);

    fireEvent.mouseDown(screen.getByRole("button", { name: "Bold" }));
    expect(toggleBold).toHaveBeenCalledTimes(1);

    rerender(<BubbleFormatBar editor={editor} disabled />);
    expect(setMeta).toHaveBeenCalledWith("guildBubbleFormatBar", "hide");
    expect(dispatch).toHaveBeenCalledTimes(1);

    // Clicking formatting buttons while disabled must not mutate the document.
    fireEvent.mouseDown(screen.getByRole("button", { name: "Bold" }));
    expect(toggleBold).toHaveBeenCalledTimes(1);

    // Imperative read-only flip also blocks formatting mutations.
    rerender(<BubbleFormatBar editor={editor} disabled={false} />);
    editor.isEditable = false;
    fireEvent.mouseDown(screen.getByRole("button", { name: "Bold" }));
    expect(toggleBold).toHaveBeenCalledTimes(1);
  });

  it("dispatches BubbleMenu hide on outside blur from both editor and barRef", () => {
    const { editor, dispatch, setMeta, emit } = makeMockEditor();
    render(<BubbleFormatBar editor={editor} />);

    const outside = document.createElement("input");
    document.body.appendChild(outside);
    try {
      act(() => {
        emit("blur", { event: new FocusEvent("blur", { relatedTarget: outside }) });
      });
      expect(setMeta).toHaveBeenCalledWith("guildBubbleFormatBar", "hide");
      expect(dispatch).toHaveBeenCalledTimes(1);

      // Blurring out of barRef (e.g., Tabbing out of Link URL input) also hides BubbleMenu.
      fireEvent.mouseDown(screen.getByRole("button", { name: "Link" }));
      const input = screen.getByLabelText("Link URL");
      fireEvent.blur(input, { relatedTarget: outside });
      expect(screen.queryByLabelText("Link URL")).toBeNull();
      expect(dispatch).toHaveBeenCalledTimes(2);
    } finally {
      outside.remove();
    }
  });
});
