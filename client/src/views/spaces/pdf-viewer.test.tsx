// @vitest-environment happy-dom

import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const { getDocumentMock } = vi.hoisted(() => ({
  getDocumentMock: vi.fn(),
}));

vi.mock("pdfjs-dist", () => ({
  GlobalWorkerOptions: { workerSrc: "" },
  getDocument: getDocumentMock,
}));

import { computeFitScale, PdfViewer } from "./PdfViewer";

class FakeIntersectionObserver {
  static instances: FakeIntersectionObserver[] = [];
  observed = new Set<Element>();
  constructor(private readonly callback: IntersectionObserverCallback) {
    FakeIntersectionObserver.instances.push(this);
  }
  observe(el: Element) {
    this.observed.add(el);
  }
  unobserve(el: Element) {
    this.observed.delete(el);
  }
  disconnect() {
    this.observed.clear();
  }
  takeRecords(): IntersectionObserverEntry[] {
    return [];
  }
  notify(entries: Array<{ target: Element; isIntersecting: boolean }>) {
    this.callback(entries as unknown as IntersectionObserverEntry[], this as unknown as IntersectionObserver);
  }
}

function makeFakePdfDoc(numPages = 5, pageWidth = 612, pageHeight = 792) {
  const getPage = vi.fn().mockResolvedValue({
    getViewport: ({ scale }: { scale: number }) => ({ width: pageWidth * scale, height: pageHeight * scale }),
    render: () => ({
      promise: Promise.resolve(),
      cancel: vi.fn(),
    }),
  });
  return {
    numPages,
    cleanup: vi.fn().mockResolvedValue(undefined),
    getPage,
  };
}

describe("PdfViewer", () => {
  const originalIO = globalThis.IntersectionObserver;

  beforeEach(() => {
    getDocumentMock.mockReset();
    FakeIntersectionObserver.instances = [];
    globalThis.IntersectionObserver = FakeIntersectionObserver as unknown as typeof IntersectionObserver;
    getDocumentMock.mockImplementation(() => ({
      promise: Promise.resolve(makeFakePdfDoc(5)),
      destroy: vi.fn().mockResolvedValue(undefined),
    }));
  });

  afterEach(() => {
    cleanup();
    globalThis.IntersectionObserver = originalIO;
  });

  it("caps initial fit-width scale at 100% on wide viewports and fits narrow viewports", () => {
    // Letter 612pt -> 816px at 96dpi CSS units
    expect(computeFitScale(1600, 612)).toBe(1.0);
    expect(computeFitScale(816, 612)).toBe(1.0);
    expect(computeFitScale(408, 612)).toBeCloseTo(0.5, 4);
    // Wide 16:9 slide 1920pt -> 2560px at 96dpi
    expect(computeFitScale(1280, 1920)).toBeCloseTo(0.5, 4);
    expect(computeFitScale(0, 612)).toBe(1.0);
  });

  it("renders a continuous scrollable stack of all pages with lazy loading and no per-page switcher arrows", async () => {
    const fakeDoc = makeFakePdfDoc(10);
    getDocumentMock.mockImplementation(() => ({
      promise: Promise.resolve(fakeDoc),
      destroy: vi.fn().mockResolvedValue(undefined),
    }));

    const bytes = new Uint8Array([1, 2, 3, 4]);
    const { container } = render(<PdfViewer data={bytes} />);

    const pageInput = screen.getByLabelText<HTMLInputElement>("Page number");
    await waitFor(() => {
      expect(pageInput.disabled).toBe(false);
    });

    // No per-page previous/next switcher buttons in continuous scroll mode.
    expect(screen.queryByLabelText("Previous page")).toBeNull();
    expect(screen.queryByLabelText("Next page")).toBeNull();

    // All 10 page slots exist in the continuous scroll stack.
    const pageSlots = container.querySelectorAll<HTMLElement>("[data-pdf-page]");
    expect(pageSlots).toHaveLength(10);

    // Only the active window around page 1 (pages 1..2) has mounted canvases initially; page 8 is lazy.
    expect(container.querySelector('[data-pdf-page="1"] canvas')).not.toBeNull();
    expect(container.querySelector('[data-pdf-page="2"] canvas')).not.toBeNull();
    expect(container.querySelector('[data-pdf-page="8"] canvas')).toBeNull();

    // Initial fit-width caps page slot width at 100% of container width.
    const page1 = container.querySelector<HTMLElement>('[data-pdf-page="1"]');
    expect(page1?.style.maxWidth).toBe("100%");

    // Simulate scrolling page 8 into the IntersectionObserver window.
    await waitFor(() => {
      expect(FakeIntersectionObserver.instances.length).toBeGreaterThan(0);
    });
    const io = FakeIntersectionObserver.instances.at(-1);
    const page8 = container.querySelector<HTMLElement>('[data-pdf-page="8"]');
    expect(io).toBeDefined();
    expect(page8).not.toBeNull();
    act(() => {
      io?.notify([{ target: page8 as Element, isIntersecting: true }]);
    });

    await waitFor(() => {
      expect(container.querySelector('[data-pdf-page="8"] canvas')).not.toBeNull();
    });
    expect(container.querySelector('[data-pdf-page="7"] canvas')).not.toBeNull();
    expect(container.querySelector('[data-pdf-page="9"] canvas')).not.toBeNull();

    // Zooming in removes the 100% width cap so users can inspect zoomed detail.
    fireEvent.click(screen.getByLabelText("Zoom in"));
    expect(page1?.style.maxWidth).toBe("");
  });

  it("emits onPageChange on explicit page jumps and syncs initialPage without looping", async () => {
    const onPageChange = vi.fn();
    const bytes = new Uint8Array([1, 2, 3, 4]);
    const highlights = [
      { page: 2, l: 0.1, t: 0.1, r: 0.5, b: 0.2 },
      { page: 4, l: 0.1, t: 0.3, r: 0.5, b: 0.4 },
    ];

    const { rerender } = render(
      <PdfViewer data={bytes} initialPage={null} highlights={highlights} onPageChange={onPageChange} />,
    );

    const pageInput = screen.getByLabelText<HTMLInputElement>("Page number");
    await waitFor(() => {
      expect(pageInput.disabled).toBe(false);
    });
    expect(pageInput.value).toBe("1");
    expect(onPageChange).not.toHaveBeenCalled();

    // Highlighted-page jump button
    fireEvent.click(screen.getByRole("button", { name: "p. 4" }));
    expect(pageInput.value).toBe("4");
    expect(onPageChange).toHaveBeenCalledTimes(1);
    expect(onPageChange).toHaveBeenLastCalledWith(4);

    // Parent reflects URL ?page=4 back via initialPage — must NOT re-fire onPageChange.
    rerender(<PdfViewer data={bytes} initialPage={4} highlights={highlights} onPageChange={onPageChange} />);
    expect(pageInput.value).toBe("4");
    expect(onPageChange).toHaveBeenCalledTimes(1);

    // Page-number input submit (clamped to numPages=5) + subsequent blur must not duplicate call.
    fireEvent.change(pageInput, { target: { value: "99" } });
    fireEvent.keyDown(pageInput, { key: "Enter" });
    expect(pageInput.value).toBe("5");
    expect(onPageChange).toHaveBeenCalledTimes(2);
    expect(onPageChange).toHaveBeenLastCalledWith(5);

    fireEvent.blur(pageInput);
    expect(onPageChange).toHaveBeenCalledTimes(2);

    // Browser Back removes ?page= (initialPage transitions 4 -> null) — resets to page 1 without firing onPageChange.
    rerender(<PdfViewer data={bytes} initialPage={null} highlights={highlights} onPageChange={onPageChange} />);
    await waitFor(() => {
      expect(pageInput.value).toBe("1");
    });
    expect(onPageChange).toHaveBeenCalledTimes(2);
  });

  it("synchronizes scroll-driven page changes via replace without scroll feedback loops", async () => {
    const onPageChange = vi.fn();
    const bytes = new Uint8Array([1, 2, 3, 4]);
    const { container, rerender } = render(<PdfViewer data={bytes} initialPage={1} onPageChange={onPageChange} />);

    const pageInput = screen.getByLabelText<HTMLInputElement>("Page number");
    await waitFor(() => {
      expect(pageInput.disabled).toBe(false);
    });

    const viewport = container.querySelector<HTMLElement>("[data-scrollable]") as HTMLElement;
    const scrollToSpy = vi.fn();
    viewport.scrollTo = scrollToSpy;
    Object.defineProperty(viewport, "clientHeight", { configurable: true, value: 600 });

    const pageSlots = container.querySelectorAll<HTMLElement>("[data-pdf-page]");
    pageSlots.forEach((slot, idx) => {
      Object.defineProperty(slot, "offsetTop", { configurable: true, value: idx * 900 });
      Object.defineProperty(slot, "offsetHeight", { configurable: true, value: 850 });
    });

    // Simulate user scrolling to page 3 (anchorY = 1900 + 180 = 2080, inside page 3 [1800..2650]).
    // Advance clock past the initial programmatic scroll guard window.
    const nowSpy = vi.spyOn(Date, "now").mockReturnValue(Date.now() + 1000);
    Object.defineProperty(viewport, "scrollTop", { configurable: true, value: 1900 });
    fireEvent.scroll(viewport);

    await waitFor(() => {
      expect(onPageChange).toHaveBeenCalledWith(3, { replace: true });
    });
    expect(pageInput.value).toBe("3");

    // Parent echoes ?page=3 back via initialPage — must NOT trigger programmatic scrollTo.
    scrollToSpy.mockClear();
    rerender(<PdfViewer data={bytes} initialPage={3} onPageChange={onPageChange} />);
    expect(scrollToSpy).not.toHaveBeenCalled();

    nowSpy.mockRestore();
  });

  it("resets the viewport scroll and page indicator when loading another PDF, and honors explicit initialPage", async () => {
    const bytesA = new Uint8Array([1, 2, 3, 4]);
    const bytesB = new Uint8Array([5, 6, 7, 8]);
    const bytesC = new Uint8Array([9, 10, 11, 12]);

    const { container, rerender } = render(<PdfViewer data={bytesA} initialPage={null} />);
    const pageInput = screen.getByLabelText<HTMLInputElement>("Page number");
    await waitFor(() => {
      expect(pageInput.disabled).toBe(false);
    });

    const viewport = container.querySelector<HTMLElement>("[data-scrollable]") as HTMLElement;
    const scrollToSpy = vi.fn();
    viewport.scrollTo = scrollToSpy as unknown as typeof viewport.scrollTo;
    Object.defineProperty(viewport, "clientHeight", { configurable: true, value: 600 });

    const pageSlots = container.querySelectorAll<HTMLElement>("[data-pdf-page]");
    pageSlots.forEach((slot, idx) => {
      Object.defineProperty(slot, "offsetTop", { configurable: true, value: idx * 900 });
      Object.defineProperty(slot, "offsetHeight", { configurable: true, value: 850 });
    });

    // Scroll down to page 4 before switching documents.
    const nowSpy = vi.spyOn(Date, "now").mockReturnValue(Date.now() + 1000);
    viewport.scrollTop = 2800;
    fireEvent.scroll(viewport);
    await waitFor(() => {
      expect(pageInput.value).toBe("4");
    });
    nowSpy.mockRestore();
    scrollToSpy.mockClear();

    // Loading another PDF resets the viewport to the top and the indicator to page 1.
    rerender(<PdfViewer data={bytesB} initialPage={null} />);
    await waitFor(() => {
      expect(getDocumentMock).toHaveBeenCalledTimes(2);
      expect(pageInput.value).toBe("1");
    });
    expect(scrollToSpy).toHaveBeenCalledWith({ top: 0, behavior: "auto" });

    // An explicit initialPage positions the new document at that page.
    scrollToSpy.mockClear();
    rerender(<PdfViewer data={bytesC} initialPage={3} />);
    await waitFor(() => {
      expect(getDocumentMock).toHaveBeenCalledTimes(3);
      expect(pageInput.value).toBe("3");
    });
    expect(scrollToSpy).toHaveBeenCalledWith({ top: 1800 - 16, behavior: "auto" });
  });
});
