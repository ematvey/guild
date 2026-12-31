// @vitest-environment happy-dom
import { render } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import {
  HARNESS_DISPLAY_NAMES,
  HarnessIcon,
  formatHarnessName,
  normalizeHarness,
} from "./HarnessIcon";

describe("HarnessIcon", () => {
  const cases: Array<[string, string]> = [
    ["agy", "agy"],
    ["AGY", "agy"],
    ["antigravity", "agy"],
    ["Antigravity", "agy"],
    ["claude", "claude"],
    ["claude-code", "claude"],
    ["CLAUDE-CODE", "claude"],
    ["codex", "codex"],
    ["openai", "codex"],
    ["OpenAI", "codex"],
    ["pi", "pi"],
    ["pi-agent", "pi"],
    ["gemini", "gemini"],
    ["GEMINI", "gemini"],
    ["guild", "guild"],
    ["unknown-runtime", "guild"],
  ];

  it.each(cases)("renders [data-harness-icon=%j] for %j", (input, expected) => {
    const { container } = render(<HarnessIcon harness={input} />);
    const el = container.querySelector(`[data-harness-icon="${expected}"]`);
    expect(el).not.toBeNull();
    expect(el?.getAttribute("aria-hidden")).toBe("true");
    expect(el?.getAttribute("class")).toContain("size-3.5");
    expect(el?.getAttribute("class")).toContain("shrink-0");
  });

  it("supports custom className and accessible title", () => {
    const { container } = render(
      <HarnessIcon harness="claude" className="size-5 text-amber-500" title="Claude Code" />,
    );
    const el = container.querySelector('[data-harness-icon="claude"]');
    expect(el).not.toBeNull();
    expect(el?.getAttribute("aria-hidden")).toBe("false");
    expect(el?.getAttribute("alt")).toBe("Claude Code");
    expect(el?.getAttribute("title")).toBe("Claude Code");
    expect(el?.getAttribute("class")).toContain("size-5");
    expect(el?.getAttribute("class")).not.toContain("size-3.5");
  });
});

describe("HARNESS_DISPLAY_NAMES and formatHarnessName", () => {
  it("exports canonical display names without parenthesized suffixes", () => {
    expect(HARNESS_DISPLAY_NAMES.agy).toBe("Antigravity");
    expect(HARNESS_DISPLAY_NAMES.claude).toBe("Claude Code");
    expect(HARNESS_DISPLAY_NAMES.codex).toBe("Codex CLI");
    expect(HARNESS_DISPLAY_NAMES.pi).toBe("Pi");
    expect(HARNESS_DISPLAY_NAMES.gemini).toBe("Gemini CLI");
  });

  it("formats recognized aliases cleanly without (id) suffixes", () => {
    expect(formatHarnessName("agy")).toBe("Antigravity");
    expect(formatHarnessName("Antigravity")).toBe("Antigravity");
    expect(formatHarnessName("claude")).toBe("Claude Code");
    expect(formatHarnessName("claude-code")).toBe("Claude Code");
    expect(formatHarnessName("codex")).toBe("Codex CLI");
    expect(formatHarnessName("openai")).toBe("Codex CLI");
    expect(formatHarnessName("pi")).toBe("Pi");
    expect(formatHarnessName("pi-agent")).toBe("Pi");
    expect(formatHarnessName("gemini")).toBe("Gemini CLI");
    expect(formatHarnessName("guild")).toBe("Guild");
    expect(formatHarnessName("custom-agent")).toBe("Custom Agent");
    expect(formatHarnessName("")).toBe("Guild");
  });

  it("normalizes harness identifiers case-insensitively", () => {
    expect(normalizeHarness("  AGY ")).toBe("agy");
    expect(normalizeHarness("OpenAI")).toBe("codex");
    expect(normalizeHarness("pi-agent")).toBe("pi");
    expect(normalizeHarness("something-else")).toBe("guild");
  });
});
