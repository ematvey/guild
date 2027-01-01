// @vitest-environment happy-dom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { applyAdminIdentity, resetAdminIdentity } from "./identity-store";
import UsersSection from "./UsersSection";
import TeamsSection from "./TeamsSection";
import { clearSettingsCaches } from "../../settings/use-cached-api";

beforeEach(() => {
  vi.spyOn(globalThis, "fetch").mockImplementation(async () => Response.json({ rows: [] }));
  applyAdminIdentity([], [], "", {
    users: [
      {
        id: "alice",
        email: "alice@example.com",
        display_name: "Alice",
        role: "member",
        identity_type: "managed",
        active: true,
        teams: ["Design"],
      },
    ],
    teams: [
      { id: "design", name: "Design", member_count: 1 },
      { id: "ops", name: "Operations", member_count: 0 },
    ],
  });
});
afterEach(() => {
  cleanup();
  resetAdminIdentity();
  clearSettingsCaches();
  vi.restoreAllMocks();
});
it("keeps user creation separate from directory search", () => {
  const change = vi.fn();
  const view = render(<UsersSection detail={null} onDetailChange={change} />);
  expect(screen.queryByLabelText("Password")).toBeNull();
  const field = screen.getByRole("searchbox");
  fireEvent.change(field, { target: { value: "finance" } });
  expect(screen.queryByText("Alice")).toBeNull();
  fireEvent.change(field, { target: { value: "design" } });
  fireEvent.click(screen.getByText("Alice"));
  expect(change).toHaveBeenCalledWith("alice");
  fireEvent.click(screen.getByRole("button", { name: "New user" }));
  expect(change).toHaveBeenCalledWith("new");
  view.rerender(<UsersSection detail="new" onDetailChange={change} />);
  expect(screen.getByLabelText("Email")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  expect(change).toHaveBeenLastCalledWith(null);
});
it("shows membership actions and defers password change to a deliberate action", () => {
  render(<UsersSection detail="alice" onDetailChange={vi.fn()} />);
  expect(screen.getByRole("combobox", { name: "Add to team" })).toBeTruthy();
  expect(screen.getByRole("button", { name: "Remove Design" })).toBeTruthy();
  expect(screen.queryByPlaceholderText("At least 15 characters")).toBeNull();
  fireEvent.click(screen.getByText("Change password"));
  expect(screen.getByLabelText("Password")).toBeTruthy();
});
it("uses a dedicated team creation route", () => {
  const change = vi.fn();
  const view = render(<TeamsSection onDetailChange={change} />);
  expect(screen.queryByLabelText("Team name")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "New team" }));
  expect(change).toHaveBeenCalledWith("new");
  view.rerender(<TeamsSection detail="new" onDetailChange={change} />);
  expect(screen.getByLabelText("Team name")).toBeTruthy();
});
