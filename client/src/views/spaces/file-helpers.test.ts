import { describe, expect, it } from "vitest";
import {
  classifyDocument,
  isDelimitedFile,
  resolveActiveVersionMetadata,
  stripHtmlToPlainText,
  stripSnippetHtml,
} from "./file-helpers";

describe("stripHtmlToPlainText & stripSnippetHtml", () => {
  it("strips normal HTML tags and comments cleanly", () => {
    expect(stripSnippetHtml("<p>hello</p>")).toBe("hello");
    expect(stripSnippetHtml("<!-- page: 1 --><div data-x='a>b'>world</div>")).toBe("world");
    expect(stripHtmlToPlainText("<p>foo</p><p>bar</p>", " ").trim()).toBe("foo  bar");
  });

  it("strips nested HTML comments and nested tag-like payloads without leaving angle brackets", () => {
    expect(stripSnippetHtml("<!-- <!-- --> -->")).toBe("");
    expect(stripSnippetHtml("before <!-- outer <!-- inner --> still comment --> after")).toBe("before  after");
    expect(stripSnippetHtml("<!-- unclosed comment")).toBe("");

    const nestedScript = stripSnippetHtml("<scr<script>ipt>");
    expect(nestedScript).not.toContain("<");
    expect(nestedScript).not.toContain(">");
    expect(nestedScript.toLowerCase()).not.toContain("script");
    expect(nestedScript).toBe("ipt");
  });
});

describe("resolveActiveVersionMetadata", () => {
  it("classifies a historical CSV version as tabular delimited even when the latest document is a PDF", () => {
    const latestPdfDoc = {
      filename: "report.pdf",
      content_type: "application/pdf",
      file_ext: ".pdf",
      is_markdown: false,
    };
    const historicalCsvVersion = {
      filename: "report.csv",
      content_type: "text/csv",
    };

    const latestMeta = resolveActiveVersionMetadata(latestPdfDoc, historicalCsvVersion, false);
    expect(classifyDocument(latestMeta)).toBe("pdf");
    expect(isDelimitedFile(latestMeta)).toBe(false);

    const historicalMeta = resolveActiveVersionMetadata(latestPdfDoc, historicalCsvVersion, true);
    expect(historicalMeta).toEqual({
      filename: "report.csv",
      content_type: "text/csv",
      file_ext: "csv",
      is_markdown: false,
    });
    expect(classifyDocument(historicalMeta)).toBe("tabular");
    expect(isDelimitedFile(historicalMeta)).toBe(true);
  });

  it("derives markdown and non-markdown historical metadata independently from the latest document", () => {
    const latestMarkdownDoc = {
      filename: "spec.md",
      content_type: "text/markdown",
      file_ext: ".md",
      is_markdown: true,
    };
    const historicalPngMeta = resolveActiveVersionMetadata(
      latestMarkdownDoc,
      { filename: "spec.png", content_type: "image/png" },
      true,
    );
    expect(historicalPngMeta.is_markdown).toBe(false);
    expect(classifyDocument(historicalPngMeta)).toBe("image");

    const latestPdfDoc = {
      filename: "spec.pdf",
      content_type: "application/pdf",
      file_ext: ".pdf",
      is_markdown: false,
    };
    const historicalMdMeta = resolveActiveVersionMetadata(
      latestPdfDoc,
      { filename: "spec.md", content_type: "text/markdown; charset=utf-8" },
      true,
    );
    expect(historicalMdMeta.is_markdown).toBe(true);
    expect(classifyDocument(historicalMdMeta)).toBe("markdown");
  });
});
