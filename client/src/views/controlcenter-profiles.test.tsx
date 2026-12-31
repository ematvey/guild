// @vitest-environment happy-dom
import { parseServerFrame } from "@guild/wire/parse";
import type { AdminProfileRow } from "@guild/wire/rest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ProfilesSection } from "./org/runtime/ProfilesSection";
import { ControlSettings } from "./org/OrgSettings";
import { applyAdminProfiles, resetAdminProfiles } from "./org/runtime/profiles-store";
import { routeMessage } from "../lib/socket-client";
import { routePath } from "./thread/hooks/use-thread-route";
import { applyRoutePatch, canonicalRoute, parseChatRoute } from "./thread/route";

const sampleAdminProfile = (overrides: Partial<AdminProfileRow> = {}): AdminProfileRow => ({
  id: "018f0b7c-0000-7000-8000-000000000091",
  org_id: "018f0b7c-0000-7000-8000-000000000001",
  slug: "default-assistant",
  label: "Default Assistant",
  description: "General organization assistant",
  harness_id: "018f0b7c-0000-7000-8000-000000000090",
  model_route: "gpt-5",
  system_prompt: "",
  mcp_policy: { mode: "all_allowed" },
  egress_profile: {},
  subagent_policy: { enabled: true },
  allowed_teams: [],
  available_in_work: true,
  is_default_thread: true,
  is_default_routine: true,
  revision: 1,
  created_at: "2026-01-01T00:00:00Z",
  updated_at: "2026-01-01T00:00:00Z",
  ...overrides,
});

describe("Control Center Profiles live WebSocket push", () => {
  afterEach(() => {
    cleanup();
    resetAdminProfiles();
    vi.restoreAllMocks();
  });

  it("parses and routes admin_profiles server frames into profilesStore without HTTP polling", () => {
    const fetchSpy = vi.spyOn(globalThis, "fetch");
    const first = sampleAdminProfile();
    const frame = parseServerFrame(JSON.stringify({ type: "admin_profiles", profiles: [first] }));
    expect(frame).not.toBeNull();
    if (!frame) throw new Error("expected admin_profiles frame");
    expect(frame.type).toBe("admin_profiles");

    render(<ProfilesSection />);

    // Mount must NOT issue mount-only HTTP GETs to /api/v1/org/profiles or /api/v1/org/harnesses.
    expect(fetchSpy).not.toHaveBeenCalled();

    // Deliver initial pushed WebSocket admin_profiles frame.
    act(() => {
      routeMessage(frame, {
        onAdminProfiles: applyAdminProfiles,
        onThreadList: () => {},
        onChatStatus: () => {},
        onFrame: () => {},
        onSync: () => {},
      });
    });
    expect(screen.getByText("Default Assistant")).toBeTruthy();

    // Subsequent server push updates the rendered registry reactively.
    const second = sampleAdminProfile({
      id: "018f0b7c-0000-7000-8000-000000000092",
      slug: "ops-runner",
      label: "Ops Runner",
      is_default_thread: false,
      is_default_routine: false,
    });
    act(() => {
      applyAdminProfiles([first, second]);
    });
    expect(screen.getByText("Ops Runner")).toBeTruthy();
    expect(fetchSpy).not.toHaveBeenCalled();
  });
});

describe("Control Center Profile configuration", () => {
  afterEach(() => {
    cleanup();
    resetAdminProfiles();
    vi.restoreAllMocks();
  });

  it("shows the Agents workspace handoff for a retired Harnesses bookmark", () => {
    const pathname = "/control/settings/harnesses/new";
    const route = parseChatRoute(pathname);
    const patch = canonicalRoute(route, { pathname, hasEngine: false, role: "admin" });
    expect(routePath(applyRoutePatch(route, patch ?? {}))).toBe("/org/profiles");

    const pushRoute = vi.fn();
    applyAdminProfiles([sampleAdminProfile()]);
    const { container } = render(<ControlSettings route={route} pushRoute={pushRoute} />);
    const page = within(container);
    expect(page.getByRole("heading", { name: "Agents & Swarms" })).toBeTruthy();
    expect(page.getByRole("heading", { name: "Managed in the Agents workspace" })).toBeTruthy();
    fireEvent.click(page.getByRole("button", { name: "Open Agents workspace" }));
    expect(pushRoute).toHaveBeenCalledWith({
      tab: "chats",
      agents: null,
      agentsPage: true,
      agentsProfileId: null,
    });
  });

  it("submits a new profile without a harness binding", async () => {
    const fetchSpy = vi.spyOn(globalThis, "fetch").mockResolvedValueOnce(new Response(null, { status: 201 }));
    const onDetailChange = vi.fn();
    applyAdminProfiles([]);
    render(<ProfilesSection detail="new" onDetailChange={onDetailChange} />);

    expect(screen.queryByText(/harness|sandbox image/i)).toBeNull();
    expect(screen.queryByText(/lifecycle hooks/i)).toBeNull();
    fireEvent.change(screen.getByPlaceholderText("e.g. Default Assistant"), { target: { value: "Research" } });
    fireEvent.click(screen.getByRole("button", { name: "Create profile" }));

    await waitFor(() => expect(onDetailChange).toHaveBeenCalledWith(null));
    expect(fetchSpy).toHaveBeenCalledTimes(1);
    const [url, request] = fetchSpy.mock.calls[0];
    expect(url).toBe("/api/v1/org/profiles");
    expect(request?.method).toBe("POST");
    const payload = JSON.parse(String(request?.body));
    expect(payload).toMatchObject({ slug: "research", label: "Research" });
    expect(payload).not.toHaveProperty("harness_id");
  });

  it("edits a profile while preserving its existing harness binding", async () => {
    const fetchSpy = vi.spyOn(globalThis, "fetch").mockResolvedValueOnce(new Response(null, { status: 200 }));
    const profile = sampleAdminProfile();
    const onDetailChange = vi.fn();
    applyAdminProfiles([profile]);
    render(<ProfilesSection detail={profile.id} onDetailChange={onDetailChange} />);

    expect(screen.queryByText(/harness|sandbox image/i)).toBeNull();
    fireEvent.change(screen.getByDisplayValue(profile.label), { target: { value: "Updated assistant" } });
    fireEvent.click(screen.getByRole("button", { name: "Save profile" }));

    await waitFor(() => expect(onDetailChange).toHaveBeenCalledWith(null));
    expect(fetchSpy).toHaveBeenCalledTimes(1);
    const [url, request] = fetchSpy.mock.calls[0];
    expect(url).toBe(`/api/v1/org/profiles/${profile.id}`);
    expect(request?.method).toBe("PUT");
    expect(JSON.parse(String(request?.body))).toMatchObject({
      slug: profile.slug,
      label: "Updated assistant",
      harness_id: profile.harness_id,
    });
  });
});
