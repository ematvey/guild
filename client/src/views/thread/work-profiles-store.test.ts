// @vitest-environment happy-dom
import { act, renderHook } from "@testing-library/react";
import type { WorkProfile } from "@guild/wire/rest";
import { afterEach, describe, expect, it } from "vitest";
import { applyWorkProfiles, resetWorkProfiles, useWorkProfiles } from "./work-profiles-store";

const sampleProfile = (overrides: Partial<WorkProfile> = {}): WorkProfile => ({
  id: "018f0b7c-0000-7000-8000-000000000091",
  org_id: "018f0b7c-0000-7000-8000-000000000001",
  slug: "assistant",
  label: "Assistant",
  description: "Default profile",
  harness_id: "018f0b7c-0000-7000-8000-000000000090",
  model_route: "gpt-5",
  available_in_work: true,
  is_default_thread: true,
  is_default_routine: true,
  revision: 1,
  created_at: "2026-01-01T00:00:00Z",
  updated_at: "2026-01-01T00:00:00Z",
  ...overrides,
});

afterEach(() => {
  resetWorkProfiles();
});

describe("work-profiles-store", () => {
  it("updates reactively when pushed over the member WebSocket and resets cleanly", () => {
    const { result } = renderHook(() => useWorkProfiles());
    expect(result.current.loaded).toBe(false);
    expect(result.current.profiles).toEqual([]);

    const first = sampleProfile();
    act(() => {
      applyWorkProfiles([first]);
    });
    expect(result.current.loaded).toBe(true);
    expect(result.current.profiles).toEqual([first]);

    const second = sampleProfile({
      id: "018f0b7c-0000-7000-8000-000000000092",
      slug: "coder",
      label: "Coder",
      is_default_thread: false,
    });
    act(() => {
      applyWorkProfiles([first, second]);
    });
    expect(result.current.profiles.map((p) => p.slug)).toEqual(["assistant", "coder"]);

    act(() => {
      resetWorkProfiles();
    });
    expect(result.current.loaded).toBe(false);
    expect(result.current.profiles).toEqual([]);
  });
});
