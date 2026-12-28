// @vitest-environment happy-dom

import { describe, expect, it } from "vitest";
import { render } from "@testing-library/react";
import { ChannelMessageBody, findMentionTrigger } from "./ChannelMentions";

describe("findMentionTrigger", () => {
  it("triggers at start of input or after whitespace", () => {
    expect(findMentionTrigger("@", 1)).toEqual({ start: 0, query: "" });
    expect(findMentionTrigger("@ali", 4)).toEqual({ start: 0, query: "ali" });
    expect(findMentionTrigger("hey @code-rev", 13)).toEqual({ start: 4, query: "code-rev" });
    expect(findMentionTrigger("line 1\n@bob", 11)).toEqual({ start: 7, query: "bob" });
  });

  it("does not trigger inside emails or after non-whitespace", () => {
    expect(findMentionTrigger("user@example", 12)).toBeNull();
    expect(findMentionTrigger("foo@bar", 7)).toBeNull();
    expect(findMentionTrigger("hello @alice world", 18)).toBeNull();
  });
});

describe("ChannelMessageBody", () => {
  it("highlights @mentions in plain semantic blue without breaking emails or code blocks", () => {
    const body = [
      "Hey @alice, please ask @code-reviewer. Cc user@example.com.",
      "",
      "Inline `@not-a-mention` stays code.",
      "",
      "```ts",
      "const handle = '@also-not-a-mention';",
      "```",
    ].join("\n");

    const { container } = render(<ChannelMessageBody body={body} />);
    const mentions = Array.from(container.querySelectorAll("span.text-blue-600")).map(
      (el) => el.textContent,
    );
    expect(mentions).toEqual(["@alice", "@code-reviewer"]);

    // Plain semantic text only (no background pill or border).
    for (const el of container.querySelectorAll("span.text-blue-600")) {
      expect(el.className).toContain("font-medium");
      expect(el.className).toContain("dark:text-blue-400");
      expect(el.className).not.toContain("bg-");
      expect(el.className).not.toContain("border");
    }

    // Email and code blocks remain intact.
    expect(container.textContent).toContain("user@example.com");
    const codeText = Array.from(container.querySelectorAll("code"))
      .map((el) => el.textContent)
      .join("\n");
    expect(codeText).toContain("@not-a-mention");
    expect(codeText).toContain("@also-not-a-mention");
  });
});
