// @vitest-environment happy-dom
import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { PageHeader } from "../../../components/page-header";
import { extractImageOnlyDropFiles, isImageFile, isImageOnlyDrag } from "./space-asset-url";

function makeFileList(files: File[]): FileList {
  const list = {
    length: files.length,
    item: (index: number) => files[index] ?? null,
    [Symbol.iterator]: function* () {
      yield* files;
    },
  } as unknown as FileList;
  for (let i = 0; i < files.length; i += 1) {
    (list as unknown as Record<number, File>)[i] = files[i];
  }
  return list;
}

describe("editor image drop helpers", () => {
  it("recognizes supported inline-asset images and leaves unsupported image types to document upload", () => {
    expect(isImageFile(new File(["x"], "diagram.png", { type: "image/png" }))).toBe(true);
    expect(isImageFile(new File(["x"], "photo.webp", { type: "" }))).toBe(true);
    expect(isImageFile(new File(["x"], "icon.svg", { type: "image/svg+xml" }))).toBe(true);
    expect(isImageFile(new File(["x"], "modern.avif", { type: "image/avif" }))).toBe(false);
    expect(isImageFile(new File(["x"], "bitmap.bmp", { type: "image/bmp" }))).toBe(false);
    expect(isImageFile(new File(["x"], "report.pdf", { type: "application/pdf" }))).toBe(false);
  });

  it("identifies image-only drags and rejects mixed or non-image payloads", () => {
    const png = new File(["x"], "shot.png", { type: "image/png" });
    const pdf = new File(["x"], "doc.pdf", { type: "application/pdf" });

    expect(isImageOnlyDrag({ files: makeFileList([png]) } as unknown as DataTransfer)).toBe(true);
    expect(isImageOnlyDrag({ files: makeFileList([png, pdf]) } as unknown as DataTransfer)).toBe(false);
    expect(extractImageOnlyDropFiles({ files: makeFileList([png]) } as unknown as DataTransfer)).toEqual([png]);
    expect(extractImageOnlyDropFiles({ files: makeFileList([png, pdf]) } as unknown as DataTransfer)).toEqual([]);
  });
});

describe("PageHeader compact work header", () => {
  it("uses the same text-sm font-bold title sizing as the thread header", () => {
    render(<PageHeader variant="work" compact title="Customer map" back={{ label: "Apps", onClick: () => {} }} />);
    const heading = screen.getByRole("heading", { name: "Customer map" });
    const classes = heading.className.split(/\s+/);
    expect(classes).toContain("text-sm");
    expect(classes).toContain("font-bold");
    expect(classes).not.toContain("text-lg");
  });
});
