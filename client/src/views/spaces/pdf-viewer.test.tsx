// @vitest-environment happy-dom

import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const { getDocumentMock } = vi.hoisted(() => ({
  getDocumentMock: vi.fn(),
}));

vi.mock("pdfjs-dist", () => ({
  GlobalWorkerOptions: { workerSrc: "" },
  getDocument: getDocumentMock,
}));

import { PdfViewer } from "./PdfViewer";

function makeFakePdfDoc(numPages = 5) {
  return {
    numPages,
    cleanup: vi.fn().mockResolvedValue(undefined),
    getPage: vi.fn().mockResolvedValue({
      getViewport: ({ scale }: { scale: number }) => ({ width: 600 * scale, height: 800 * scale }),
      render: () => ({
        promise: Promise.resolve(),
        cancel: vi.fn(),
      }),
    }),
  };
}

describe("PdfViewer", () => {
  beforeEach(() => {
    getDocumentMock.mockReset();
    getDocumentMock.mockImplementation(() => ({
      promise: Promise.resolve(makeFakePdfDoc(5)),
      destroy: vi.fn().mockResolvedValue(undefined),
    }));
  });

  afterEach(() => {
    cleanup();
  });

  it("emits onPageChange on discrete user navigation and syncs initialPage without looping", async () => {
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

    // Next page button
    fireEvent.click(screen.getByLabelText("Next page"));
    expect(pageInput.value).toBe("2");
    expect(onPageChange).toHaveBeenCalledTimes(1);
    expect(onPageChange).toHaveBeenLastCalledWith(2);

    // Parent reflects URL ?page=2 back via initialPage — must NOT re-fire onPageChange.
    rerender(<PdfViewer data={bytes} initialPage={2} highlights={highlights} onPageChange={onPageChange} />);
    expect(pageInput.value).toBe("2");
    expect(onPageChange).toHaveBeenCalledTimes(1);

    // Highlighted-page jump button
    fireEvent.click(screen.getByRole("button", { name: "p. 4" }));
    expect(pageInput.value).toBe("4");
    expect(onPageChange).toHaveBeenCalledTimes(2);
    expect(onPageChange).toHaveBeenLastCalledWith(4);

    // Page-number input submit (clamped to numPages=5) + subsequent blur must not duplicate call
    fireEvent.change(pageInput, { target: { value: "99" } });
    fireEvent.keyDown(pageInput, { key: "Enter" });
    expect(pageInput.value).toBe("5");
    expect(onPageChange).toHaveBeenCalledTimes(3);
    expect(onPageChange).toHaveBeenLastCalledWith(5);

    fireEvent.blur(pageInput);
    expect(onPageChange).toHaveBeenCalledTimes(3);

    // Previous page button
    fireEvent.click(screen.getByLabelText("Previous page"));
    expect(pageInput.value).toBe("4");
    expect(onPageChange).toHaveBeenCalledTimes(4);
    expect(onPageChange).toHaveBeenLastCalledWith(4);

    // Browser Back removes ?page= (initialPage transitions 2 -> null) — resets to page 1 without firing onPageChange.
    rerender(<PdfViewer data={bytes} initialPage={null} highlights={highlights} onPageChange={onPageChange} />);
    await waitFor(() => {
      expect(pageInput.value).toBe("1");
    });
    expect(onPageChange).toHaveBeenCalledTimes(4);
  });
});
