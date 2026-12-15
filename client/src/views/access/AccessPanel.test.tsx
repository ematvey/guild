// @vitest-environment happy-dom
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { AccessEntry, AccessList, AccessPerson } from "@guild/wire/rest";

const accessApi = vi.hoisted(() => ({
  getAccess: vi.fn<() => Promise<AccessList>>(),
  putAccess: vi.fn<() => Promise<AccessList>>(),
  listAccessPeople: vi.fn<() => Promise<AccessPerson[]>>(),
  listAccessTeams: vi.fn(async () => []),
}));
vi.mock("./access-api", () => accessApi);

import { AccessPanel } from "./AccessPanel";

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe("AccessPanel", () => {
  it("renders user entries with avatar initials and secondary email when distinct from label", async () => {
    accessApi.getAccess.mockResolvedValueOnce({
      can_edit: true,
      entries: [
        {
          subject_kind: "user",
          subject_id: "u1",
          subject_label: "Ada Lovelace",
          subject_email: "ada@example.com",
          subject_avatar_url: null,
          level: "read",
        },
        {
          subject_kind: "user",
          subject_id: "u2",
          subject_label: "bob@example.com",
          subject_email: "bob@example.com",
          subject_avatar_url: "https://cdn.example.com/bob.png",
          level: "edit",
        },
      ],
    });
    accessApi.listAccessPeople.mockResolvedValueOnce([]);

    render(<AccessPanel kind="app" id="app-1" />);

    expect(await screen.findByText("Ada Lovelace")).toBeTruthy();
    expect(screen.getByText("ada@example.com")).toBeTruthy();
    // Initials fallback avatar for Ada Lovelace (no photo)
    expect(screen.getByText("AL")).toBeTruthy();
    // Bob has identical label and email so email is not duplicated
    expect(screen.getAllByText("bob@example.com")).toHaveLength(1);
    const img = document.querySelector('img[src="https://cdn.example.com/bob.png"]');
    expect(img).toBeTruthy();
  });

  it("shows avatar, display name, and email in Add a person picker and preserves them optimistically", async () => {
    accessApi.getAccess.mockResolvedValueOnce({
      can_edit: true,
      entries: [],
    });
    accessApi.listAccessPeople.mockResolvedValueOnce([
      {
        id: "u3",
        label: "Grace Hopper",
        email: "grace@example.com",
        avatar_url: null,
      },
    ]);
    let resolvePut!: (value: AccessList) => void;
    accessApi.putAccess.mockImplementationOnce(
      () =>
        new Promise<AccessList>((resolve) => {
          resolvePut = resolve;
        }),
    );

    render(<AccessPanel kind="app" id="app-2" />);

    const addBtn = await screen.findByRole("button", { name: "Add a person" });
    fireEvent.pointerDown(addBtn, { button: 0, ctrlKey: false });
    fireEvent.click(addBtn);

    const item = await screen.findByRole("menuitem");
    expect(item.textContent).toContain("Grace Hopper");
    expect(item.textContent).toContain("grace@example.com");
    expect(item.textContent).toContain("GH");

    fireEvent.click(item);

    // Before putAccess resolves, optimistic entry already renders avatar initials, label, and email
    await waitFor(() => {
      expect(screen.getByRole("listitem")).toBeTruthy();
    });
    const row = screen.getByRole("listitem");
    expect(row.textContent).toContain("GH");
    expect(row.textContent).toContain("Grace Hopper");
    expect(row.textContent).toContain("grace@example.com");

    const savedEntry: AccessEntry = {
      subject_kind: "user",
      subject_id: "u3",
      subject_label: "Grace Hopper",
      subject_email: "grace@example.com",
      subject_avatar_url: null,
      level: "read",
    };
    resolvePut({ can_edit: true, entries: [savedEntry] });
    await waitFor(() => expect(accessApi.putAccess).toHaveBeenCalledTimes(1));
  });
});
