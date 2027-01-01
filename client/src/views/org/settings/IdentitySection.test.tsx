// @vitest-environment happy-dom
import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import IdentitySection from "./IdentitySection";
import { applyAdminIdentity, resetAdminIdentity } from "./identity-store";

afterEach(() => {
  cleanup();
  resetAdminIdentity();
});

it("opens the native directory from live user and team counts without exposing external setup", () => {
  const onOpenDirectory = vi.fn();
  applyAdminIdentity([], [], "", { users: [], teams: [] });
  render(<IdentitySection detail="scim" onOpenDirectory={onOpenDirectory} />);
  expect(screen.queryByRole("tablist")).toBeNull();
  const users = screen.getByRole("link", { name: /^Users/ });
  const teams = screen.getByRole("link", { name: /^Teams/ });
  expect(users.getAttribute("href")).toBe("/org/users");
  expect(teams.getAttribute("href")).toBe("/org/teams");
  expect(within(teams).getByText("0")).toBeTruthy();
  act(() => {
    applyAdminIdentity([], [], "", { users: [], teams: [{ id: "one", name: "Design", member_count: 0 }] });
  });
  expect(within(teams).getByText("1")).toBeTruthy();
  fireEvent.click(users);
  fireEvent.click(teams);
  expect(onOpenDirectory.mock.calls).toEqual([["users"], ["teams"]]);
});
