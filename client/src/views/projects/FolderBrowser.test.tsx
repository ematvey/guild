// @vitest-environment happy-dom
import { render, waitFor } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { FolderBrowser } from "./FolderBrowser";
import { linuxCanonical } from "./projects";

describe("FolderBrowser", () => {
  it("opens at the source home directory", async () => {
    const listed: string[] = [];
    const { container } = render(
      <FolderBrowser
        source="11111111-1111-4111-8111-111111111111"
        home={async () => "/home/me"}
        list={async (path) => {
          listed.push(path);
          return [];
        }}
        canonical={linuxCanonical}
        onConfirm={() => {}}
      />,
    );
    await waitFor(() => expect(listed).toEqual(["/home/me/"]));
    const field = container.querySelector("input") as HTMLInputElement;
    expect(field.value).toBe("~");
    expect(container.textContent).toContain("~");
    expect(container.textContent).not.toContain("11111111-1111-4111-8111-111111111111");
  });

  it("falls back to the root when home is unavailable", async () => {
    const listed: string[] = [];
    render(
      <FolderBrowser
        source="machine-a"
        home={async () => null}
        list={async (path) => {
          listed.push(path);
          return [];
        }}
        canonical={linuxCanonical}
        onConfirm={() => {}}
      />,
    );
    await waitFor(() => expect(listed).toEqual(["/"]));
  });
});
