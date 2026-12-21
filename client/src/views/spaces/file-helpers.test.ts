import { describe, expect, it } from "vitest";
import { stripHtmlToPlainText, stripSnippetHtml } from "./file-helpers";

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
