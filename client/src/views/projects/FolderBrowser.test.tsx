// @vitest-environment happy-dom
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { FolderBrowser } from "./FolderBrowser";
import { displayPath, expandPath, isWindowsOs, isWindowsPath, linuxCanonical, windowsCanonical } from "./projects";

afterEach(cleanup);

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

  it("preserves native Windows drive paths when browsing and confirming", async () => {
    const listed: string[] = [];
    const onConfirm = vi.fn();
    render(
      <FolderBrowser
        source="win-machine"
        initialRoot="C:\\"
        home={async () => "C:\\Users\\alice"}
        list={async (path) => {
          listed.push(path);
          if (path === "C:\\Users\\alice") return [{ name: "work", is_dir: true }];
          return [];
        }}
        canonical={windowsCanonical}
        onConfirm={onConfirm}
      />,
    );

    await waitFor(() => expect(listed).toEqual(["C:\\Users\\alice"]));
    fireEvent.click(await screen.findByText("work"));
    await waitFor(() => expect(listed).toEqual(["C:\\Users\\alice", "C:\\Users\\alice\\work"]));

    fireEvent.click(screen.getByRole("button", { name: /Add folder/i }));
    expect(onConfirm).toHaveBeenCalledWith("C:\\Users\\alice\\work");
  });

  it("matches Windows OS names without matching darwin and preserves POSIX paths on macOS", () => {
    expect(isWindowsOs("darwin")).toBe(false);
    expect(isWindowsOs("Darwin")).toBe(false);
    expect(isWindowsOs("linux")).toBe(false);
    expect(isWindowsOs("macos")).toBe(false);
    expect(isWindowsOs(null)).toBe(false);
    expect(isWindowsOs(undefined)).toBe(false);
    expect(isWindowsOs("windows")).toBe(true);
    expect(isWindowsOs("Windows 11")).toBe(true);
    expect(isWindowsOs("win32")).toBe(true);
    expect(isWindowsOs("win64")).toBe(true);

    const win = isWindowsOs("darwin");
    const canonical = (inner: string) =>
      win || isWindowsPath(inner) ? windowsCanonical(inner) : linuxCanonical(inner);
    expect(canonical("/Users/alice/work/")).toBe("/Users/alice/work/");
    expect(displayPath("/Users/alice/work/", "/Users/alice/")).toBe("~/work/");
    expect(expandPath("~/work", "/Users/alice/")).toBe("/Users/alice/work/");
  });

  it("disables confirmation while the new source home directory is still resolving", async () => {
    let resolveSecondHome!: (home: string | null) => void;
    const secondHome = new Promise<string | null>((resolve) => {
      resolveSecondHome = resolve;
    });

    const { rerender } = render(
      <FolderBrowser
        source="machine-a"
        home={async () => "/home/alice"}
        list={async () => []}
        canonical={linuxCanonical}
        onConfirm={() => {}}
      />,
    );

    await waitFor(() => expect(screen.getByRole("button", { name: /Add folder/i })).toBeDefined());
    expect((screen.getByRole("button", { name: /Add folder/i }) as HTMLButtonElement).disabled).toBe(false);

    rerender(
      <FolderBrowser
        source="machine-b"
        home={() => secondHome}
        list={async () => []}
        canonical={linuxCanonical}
        onConfirm={() => {}}
      />,
    );

    expect((screen.getByRole("button", { name: /Confirm/i }) as HTMLButtonElement).disabled).toBe(true);
    resolveSecondHome("/home/bob");
    await waitFor(() => expect(screen.getByRole("button", { name: /Add folder/i })).toBeDefined());
  });
});
