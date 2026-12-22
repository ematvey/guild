// @vitest-environment happy-dom
import type { Editor } from "@tiptap/core";
import { render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { SlashCommandMenu } from "./SlashCommandMenu";

function makeMockEditor(): Editor {
  return {
    view: {
      coordsAtPos: () => ({ top: 100, bottom: 120, left: 200, right: 200 }),
    },
  } as unknown as Editor;
}

describe("SlashCommandMenu", () => {
  it("stacks command title and description vertically beside the shortcut badge", () => {
    const keyHandlerRef = { current: null };
    render(
      <SlashCommandMenu
        editor={makeMockEditor()}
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
});
