// @vitest-environment happy-dom
import { parseServerFrame } from "@guild/wire/parse";
import type { AdminProfileRow } from "@guild/wire/rest";
import { act, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ProfilesSection } from "../../../controlcenter/src/runtime/ProfilesSection";
import { resetHarnesses } from "../../../controlcenter/src/runtime/harnesses-store";
import { applyAdminProfiles, resetAdminProfiles } from "../../../controlcenter/src/runtime/profiles-store";
import { routeMessage } from "../lib/socket-client";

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
  hooks_config: null,
  subagent_policy: { enabled: true },
  allowed_roles: [],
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
    resetAdminProfiles();
    resetHarnesses();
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
