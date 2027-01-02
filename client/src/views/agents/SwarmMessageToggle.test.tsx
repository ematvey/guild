// @vitest-environment happy-dom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { SwarmRunView } from "./SwarmRunView";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});
function renderMessage(height: number) {
  vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockReturnValue(height);
  render(
    <>
      <style>{".guild-message-body { line-height:26px }"}</style>
      <SwarmRunView
        view="activity"
        peers={[]}
        posts={[
          {
            id: "1",
            created_at: "2026-01-01T00:00:00Z",
            author_label: "Builder",
            body: "Read **results** and `output`.",
          },
        ]}
        display={(h) => h}
        members={[]}
        composerHeight={80}
        mention={() => {}}
        change={() => {}}
        onTask={() => {}}
      />
      ,
    </>,
  );
  return screen.getByRole("button", { name: /Builder/ });
}
it("leaves short messages fully visible and interactive", () => {
  const toggle = renderMessage(52);
  expect(toggle.hasAttribute("aria-expanded")).toBe(false);
  const panel = document.getElementById(toggle.getAttribute("aria-controls")!);
  expect(panel?.inert).toBe(false);
  expect(panel?.style.maskImage).toBeFalsy();
});
it("reveals the same formatted message without replacing its preview", () => {
  const toggle = renderMessage(300);
  const message = screen.getByText("results");
  expect(message.tagName).toBe("STRONG");
  for (const expanded of [true, false]) {
    fireEvent.click(toggle);
    expect(toggle.getAttribute("aria-expanded")).toBe(String(expanded));
    expect(screen.getByText("results")).toBe(message);
    const panel = document.getElementById(toggle.getAttribute("aria-controls")!);
    expect(Boolean(panel?.style.maskImage)).toBe(!expanded);
    expect(message.closest(".guild-message-body")?.classList.contains("overflow-clip")).toBe(!expanded);
  }
});
