import { describe, expect, it } from "vitest";
import { PROGRESSIVE_MARKDOWN_THRESHOLD, splitMarkdownSlices } from "./ProgressiveMarkdown";

describe("splitMarkdownSlices", () => {
  it("passes short markdown through unchanged with zero overhead", () => {
    const shortDoc = "# Summary\n\nThis is a concise document.\n\n- Item A\n- Item B";
    expect(splitMarkdownSlices(shortDoc)).toEqual([shortDoc]);
    expect(splitMarkdownSlices("")).toEqual([""]);

    const exactThreshold = "a".repeat(PROGRESSIVE_MARKDOWN_THRESHOLD);
    expect(splitMarkdownSlices(exactThreshold)).toEqual([exactThreshold]);
  });

  it("splits long markdown cleanly at paragraph boundaries", () => {
    const paragraphs = Array.from({ length: 12 }, (_, idx) => `Paragraph ${idx + 1}: ${"word ".repeat(15).trim()}`);
    const content = paragraphs.join("\n\n");

    const slices = splitMarkdownSlices(content, 220);
    expect(slices.length).toBeGreaterThan(3);

    // Every slice is non-empty and rejoining preserves every paragraph in order.
    for (const slice of slices) {
      expect(slice.trim().length).toBeGreaterThan(0);
    }
    expect(slices.join("\n\n")).toBe(content);
  });

  it("never splits inside backtick fenced code blocks even with internal blank lines", () => {
    const intro = `# Architecture\n\n${"Intro prose sentence. ".repeat(8).trim()}`;
    const codeBlock = [
      "```ts",
      "function computeTotal(values: number[]): number {",
      "  const doubled = values.map((v) => v * 2);",
      "",
      "  // Blank line inside fenced code block must never trigger a split.",
      "  return doubled.reduce((acc, v) => acc + v, 0);",
      "",
      "  // Another internal blank line in a long block.",
      "}",
      "```",
    ].join("\n");
    const outro = `${"Outro prose sentence. ".repeat(8).trim()}`;
    const content = [intro, codeBlock, outro].join("\n\n");

    const slices = splitMarkdownSlices(content, 120);
    expect(slices.length).toBeGreaterThanOrEqual(2);

    const codeSlice = slices.find((s) => s.includes("```ts"));
    expect(codeSlice).toBeDefined();
    expect(codeSlice).toContain("function computeTotal");
    expect(codeSlice).toContain("// Another internal blank line");
    expect(codeSlice?.trimEnd().endsWith("```")).toBe(true);
    expect(slices.join("\n\n")).toBe(content);
  });

  it("never splits inside tilde fenced code blocks", () => {
    const before = "Before block paragraph with enough characters to fill a slice.";
    const tildeBlock = "~~~yaml\nservice: alpha\n\nreplicas: 3\n\nmode: fast\n~~~";
    const after = "After block paragraph with enough characters to fill a slice.";
    const content = [before, tildeBlock, after].join("\n\n");

    const slices = splitMarkdownSlices(content, 40);
    expect(slices).toEqual([before, tildeBlock, after]);
  });

  it("splits default-threshold documents above 28 KB into roughly 24 KB slices", () => {
    const para = "This is a synthetic extracted PDF paragraph for pagination testing. ".repeat(15).trim();
    const content = Array.from({ length: 60 }, (_, i) => `## Section ${i + 1}\n\n${para}`).join("\n\n");
    expect(content.length).toBeGreaterThan(PROGRESSIVE_MARKDOWN_THRESHOLD);

    const slices = splitMarkdownSlices(content);
    expect(slices.length).toBeGreaterThanOrEqual(2);
    expect(slices.join("\n\n")).toBe(content);
  });
});
