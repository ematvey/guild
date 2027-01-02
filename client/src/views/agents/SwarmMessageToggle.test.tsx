// @vitest-environment happy-dom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it } from "vitest";
import { SwarmRunView } from "./SwarmRunView";

afterEach(cleanup);
it("reveals the same formatted message without replacing its preview", () => {
  render(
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
    />,
  );
  const toggle = screen.getByRole("button", { name: /Builder/ });
  const message = screen.getByText("results");
  expect(message.tagName).toBe("STRONG");
  for (const expanded of [true, false]) {
    fireEvent.click(toggle);
    expect(toggle.getAttribute("aria-expanded")).toBe(String(expanded));
    expect(screen.getByText("results")).toBe(message);
    expect(message.closest(".guild-message-body")?.classList.contains("overflow-clip")).toBe(!expanded);
  }
});
