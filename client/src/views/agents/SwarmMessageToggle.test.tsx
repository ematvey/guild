// @vitest-environment happy-dom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it } from "vitest";
import { SwarmRunView } from "./SwarmRunView";

afterEach(cleanup);
it("keeps the same Markdown formatting and reveals omitted middle lines on toggle", () => {
  const longBody = [
    "Read **results** and `output`.",
    "",
    "```text",
    "middle line 1",
    "middle line 2",
    "middle line 3",
    "middle line 4",
    "middle line 5",
    "middle line 6",
    "middle line 7",
    "middle line 8",
    "```",
    "",
    "Final **verdict** ready.",
  ].join("\n");
  render(
    <SwarmRunView
      view="activity"
      peers={[]}
      posts={[
        {
          id: "1",
          created_at: "2026-01-01T00:00:00Z",
          author_label: "Builder",
          body: longBody,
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
  expect(screen.getByText("results").tagName).toBe("STRONG");
  expect(screen.getByText("verdict").tagName).toBe("STRONG");
  expect(screen.queryByText(/middle line 4/)).toBeNull();

  fireEvent.click(screen.getByRole("button", { name: /Show middle/ }));
  expect(screen.getByText("results").tagName).toBe("STRONG");
  expect(screen.getByText("verdict").tagName).toBe("STRONG");
  expect(screen.getByText(/middle line 4/)).toBeTruthy();

  fireEvent.click(screen.getByRole("button", { name: /Hide middle/ }));
  expect(screen.getByText("results").tagName).toBe("STRONG");
  expect(screen.getByText("verdict").tagName).toBe("STRONG");
  expect(screen.queryByText(/middle line 4/)).toBeNull();
});
