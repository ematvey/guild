import { MarkdownManager } from "@tiptap/markdown";
import { describe, expect, it } from "vitest";
import { ensureMarkdownTitleHeading, extractTitleFromMarkdown } from "./markdown-title";
import { createSpaceMarkdownExtensions } from "./RichMarkdownEditor";
import { formatGuildAssetUrl, GUILD_ASSET_PREFIX, parseGuildAssetUrl } from "./space-asset-url";

const SPACE_ID = "11111111-1111-1111-1111-111111111111";
const ASSET_ID = "22222222-2222-2222-2222-222222222222";
const DOC_ID = "33333333-3333-3333-3333-333333333333";

describe("space-asset-url helpers", () => {
  it("formats and parses canonical guild-asset:// URLs", () => {
    const uri = formatGuildAssetUrl(SPACE_ID, ASSET_ID);
    expect(uri).toBe(`${GUILD_ASSET_PREFIX}${SPACE_ID}/${ASSET_ID}`);
    expect(parseGuildAssetUrl(uri)).toEqual({
      spaceId: SPACE_ID,
      assetId: ASSET_ID,
    });
  });

  it("parses REST space asset paths as well", () => {
    expect(parseGuildAssetUrl(`/api/v1/spaces/${SPACE_ID}/assets/${ASSET_ID}`)).toEqual({
      spaceId: SPACE_ID,
      assetId: ASSET_ID,
    });
    expect(parseGuildAssetUrl(`https://guild.example.com/api/v1/spaces/${SPACE_ID}/assets/${ASSET_ID}?v=1`)).toEqual({
      spaceId: SPACE_ID,
      assetId: ASSET_ID,
    });
  });

  it("rejects non-asset URLs and malformed IDs", () => {
    expect(parseGuildAssetUrl("")).toBeNull();
    expect(parseGuildAssetUrl("https://example.com/image.png")).toBeNull();
    expect(parseGuildAssetUrl("guild-asset://not-a-uuid/also-bad")).toBeNull();
    expect(parseGuildAssetUrl(`/spaces/${SPACE_ID}/doc/${DOC_ID}`)).toBeNull();
  });
});

describe("TipTap v3 @tiptap/markdown round-trip", () => {
  const manager = new MarkdownManager({
    extensions: createSpaceMarkdownExtensions(),
  });

  it("round-trips headings, inline formatting, and wiki-links", () => {
    const input = [
      "# Architecture Overview",
      "",
      "## Design Goals",
      "",
      "### References",
      "",
      `Read **Alice's** *notes*, ==key decisions==, and see [Onboarding Guide](/spaces/${SPACE_ID}/doc/${DOC_ID}).`,
    ].join("\n");

    const doc = manager.parse(input);
    const out = manager.serialize(doc);

    expect(out).toContain("# Architecture Overview");
    expect(out).toContain("## Design Goals");
    expect(out).toContain("### References");
    expect(out).toContain("**Alice's**");
    expect(out).toContain("*notes*");
    expect(out).toContain("==key decisions==");
    expect(out).toContain(`[Onboarding Guide](/spaces/${SPACE_ID}/doc/${DOC_ID})`);
  });

  it("round-trips GFM tables cleanly", () => {
    const input = [
      "| Service | Owner | Status |",
      "| --- | --- | --- |",
      "| Gateway | Alice | Ready |",
      "| Worker | Bob | Active |",
    ].join("\n");

    const doc = manager.parse(input);
    const out = manager.serialize(doc);

    expect(out).toMatch(/\|\s*Service\s*\|\s*Owner\s*\|\s*Status\s*\|/);
    expect(out).toMatch(/\|\s*Gateway\s*\|\s*Alice\s*\|\s*Ready\s*\|/);
    expect(out).toMatch(/\|\s*Worker\s*\|\s*Bob\s*\|\s*Active\s*\|/);
    expect(manager.parse(out)).toEqual(doc);
  });

  it("round-trips GFM task lists cleanly", () => {
    const input = ["- [x] Provision sandbox", "- [ ] Verify backup"].join("\n");

    const doc = manager.parse(input);
    const out = manager.serialize(doc);

    expect(out).toContain("- [x] Provision sandbox");
    expect(out).toContain("- [ ] Verify backup");
  });

  it("round-trips fenced code blocks with language tags", () => {
    const input = ["```ts", 'export const greeting = "hello";', "```"].join("\n");

    const doc = manager.parse(input);
    const out = manager.serialize(doc);

    expect(out).toContain("```ts");
    expect(out).toContain('export const greeting = "hello";');
    expect(out).toContain("```");
  });

  it("round-trips guild-asset:// space images cleanly", () => {
    const assetUri = formatGuildAssetUrl(SPACE_ID, ASSET_ID);
    const input = `![System diagram](${assetUri})`;

    const doc = manager.parse(input);
    const out = manager.serialize(doc);

    expect(out.trim()).toBe(`![System diagram](${assetUri})`);
  });
});

describe("inline Markdown canvas title helpers", () => {
  it("prepends an H1 heading when missing without duplicating existing H1s", () => {
    expect(ensureMarkdownTitleHeading("", "Untitled")).toBe("# \n\n");
    expect(ensureMarkdownTitleHeading("Body paragraph", "Design Spec")).toBe("# Design Spec\n\nBody paragraph");
    expect(ensureMarkdownTitleHeading("# Existing Title\n\nBody", "Design Spec")).toBe("# Existing Title\n\nBody");
  });

  it("extracts title from the first H1 heading and ignores code fences", () => {
    expect(extractTitleFromMarkdown("# Architecture Overview\n\nDetails", "Fallback")).toBe("Architecture Overview");
    expect(extractTitleFromMarkdown("```md\n# Not a title\n```\n\n# Real Title\n", "Fallback")).toBe("Real Title");
    expect(extractTitleFromMarkdown(`# [Spec](/spaces/${SPACE_ID}/doc/${DOC_ID}) **v2**\n`, "Fallback")).toBe(
      "Spec v2",
    );
    expect(extractTitleFromMarkdown("# \n\n", "Untitled")).toBe("Untitled");
  });
});
