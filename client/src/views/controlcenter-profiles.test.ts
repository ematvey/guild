// @vitest-environment happy-dom
import { describe, expect, it } from "vitest";
import { buildProfileUpsertPayload, draftFromProfile, emptyDraft } from "./org/runtime/ProfilesSection";
import type { ProfileRow } from "./org/runtime/runtime-api";

describe("Control Center ProfilesSection payload serialization", () => {
  it("preserves unedited policy fields when saving profile edits", () => {
    const existing: ProfileRow = {
      id: "00000000-0000-4000-8000-000000000701",
      org_id: "00000000-0000-4000-8000-000000000001",
      slug: "default-work",
      label: "Default Assistant",
      description: "General work profile",
      harness_id: "00000000-0000-4000-8000-000000000801",
      model_route: "claude-sonnet",
      system_prompt: "You are helpful.",
      mcp_policy: { tool_denylist: ["github__delete_repo"] },
      egress_profile: { name: "restricted", https_allowlist: ["api.github.com"] },
      subagent_policy: { enabled: true, max_depth: 2, max_concurrent: 4, default_timeout_seconds: 300 },
      allowed_teams: ["engineering"],
      available_in_work: true,
      is_default_thread: true,
      is_default_routine: false,
      revision: 3,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    };

    const draft = draftFromProfile(existing);
    draft.label = "Updated Assistant Label";

    const { payload, error } = buildProfileUpsertPayload(draft, existing);
    expect(error).toBeUndefined();
    expect(payload).toBeDefined();
    expect(payload?.label).toBe("Updated Assistant Label");
    expect(payload?.harness_id).toBe(existing.harness_id);
    expect(payload?.mcp_policy).toEqual({ tool_denylist: ["github__delete_repo"] });
    expect(payload?.egress_profile).toEqual({ name: "restricted", https_allowlist: ["api.github.com"] });
    expect(payload?.allowed_teams).toEqual(["engineering"]);
    expect(payload).not.toHaveProperty("hooks_config");
  });

  it("validates required slug and omits harness_id for new profiles", () => {
    const empty = emptyDraft();
    expect(buildProfileUpsertPayload(empty, null).error).toBe("Profile slug is required.");

    const fresh = emptyDraft();
    fresh.slug = "fresh-profile";
    fresh.label = "Fresh Profile";
    const { payload, error } = buildProfileUpsertPayload(fresh, null);
    expect(error).toBeUndefined();
    expect(payload).toMatchObject({
      slug: "fresh-profile",
      label: "Fresh Profile",
      available_in_work: true,
      subagent_policy: { enabled: true, max_depth: 2, max_concurrent: 4, default_timeout_seconds: 300 },
    });
    expect(payload).not.toHaveProperty("harness_id");
    expect(payload).not.toHaveProperty("hooks_config");
  });
});
