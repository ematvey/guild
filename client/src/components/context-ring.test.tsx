// @vitest-environment happy-dom
// The context meter reads strictly from the pushed Harness occupancy report
// (tokens + context_limit > 0): it never fetches and never falls back to a
// static model catalog window.
import { act, render } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { applyContextUsage, clearContextUsage } from "../lib/context-usage-store";
import { applyModelList, clearModelList } from "../lib/models-store";
import { ContextRing } from "./context-ring";

const label = (container: HTMLElement) =>
  container.querySelector("[data-context-ring]")?.getAttribute("aria-label") ?? "";

describe("ContextRing", () => {
  afterEach(() => {
    clearContextUsage();
    clearModelList();
    vi.unstubAllGlobals();
  });

  it("paints strictly from Harness tokens and context_limit without fetching", () => {
    const fetch = vi.fn();
    vi.stubGlobal("fetch", fetch);
    const { container } = render(<ContextRing chatId="c1" />);
    expect(label(container)).toBe("");

    act(() =>
      applyContextUsage("c1", {
        tokens: 2_500,
        context_limit: 10_000,
        usage_model: "m",
        usage_model_alias: "Model",
      }),
    );
    expect(label(container)).toBe("Context: ~2.5K / 10K tokens (25%)");

    // Invalidation after compaction or Session replacement hides the meter.
    act(() =>
      applyContextUsage("c1", {
        tokens: null,
        context_limit: null,
        usage_model: null,
        usage_model_alias: null,
      }),
    );
    expect(label(container)).toBe("");
    expect(fetch).not.toHaveBeenCalled();
  });

  it("hides the meter when context_limit is absent or non-positive even if models exist", () => {
    applyModelList([{ id: "m", alias: "Model", context_window: 10_000 }]);
    applyContextUsage("c1", { tokens: 5_000, usage_model: "m", usage_model_alias: "Model" });
    const { container } = render(<ContextRing chatId="c1" />);
    expect(label(container)).toBe("");

    act(() =>
      applyContextUsage("c1", {
        tokens: 5_000,
        context_limit: 0,
        usage_model: "m",
        usage_model_alias: "Model",
      }),
    );
    expect(label(container)).toBe("");
  });
});
