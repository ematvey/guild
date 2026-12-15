// @vitest-environment happy-dom
import { describe, expect, it } from "vitest";
import {
  buildProfileUpsertPayload,
  draftFromProfile,
  emptyDraft,
} from "../../../controlcenter/src/runtime/ProfilesSection";
import type { ProfileRow } from "../../../controlcenter/src/runtime/runtime-api";

describe("Control Center ProfilesSection lifecycle hook preservation", () => {
  it("preserves unedited hook fields (headers, args_template, inject_as_instructions) when saving profile edits", () => {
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
      hooks_config: {
        hooks: [
          {
            id: "hook-recall-1",
            event: "before_turn",
            mcp_url: "https://memory.example.com/mcp",
            tool_name: "recall_memory",
            timeout_ms: 5000,
            fail_open: true,
            inject_as_instructions: false,
            headers: { Authorization: "Bearer hook-secret-xyz", "X-Tenant": "acme" },
            args_template: { namespace: "org-memory", top_k: 8 },
          },
        ],
      },
      subagent_policy: { enabled: true, max_depth: 2, max_concurrent: 4, default_timeout_seconds: 300 },
      allowed_roles: ["engineering"],
      available_in_work: true,
      is_default_thread: true,
      is_default_routine: false,
      revision: 3,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    };

    const draft = draftFromProfile(existing);
    // Simulate an admin editing ONLY the profile label.
    draft.label = "Updated Assistant Label";

    const { payload, error } = buildProfileUpsertPayload(draft, existing);
    expect(error).toBeUndefined();
    expect(payload).toBeDefined();
    expect(payload?.label).toBe("Updated Assistant Label");
    expect(payload?.mcp_policy).toEqual({ tool_denylist: ["github__delete_repo"] });

    const savedHooks = payload?.hooks_config?.hooks ?? [];
    expect(savedHooks).toHaveLength(1);
    expect(savedHooks[0]).toEqual({
      id: "hook-recall-1",
      event: "before_turn",
      mcp_url: "https://memory.example.com/mcp",
      tool_name: "recall_memory",
      timeout_ms: 5000,
      fail_open: true,
      inject_as_instructions: false,
      headers: { Authorization: "Bearer hook-secret-xyz", "X-Tenant": "acme" },
      args_template: { namespace: "org-memory", top_k: 8 },
    });
  });

  it("preserves hooks_config: null (org inheritance) when editing unrelated fields on a profile", () => {
    const existing: ProfileRow = {
      id: "00000000-0000-4000-8000-000000000702",
      org_id: "00000000-0000-4000-8000-000000000001",
      slug: "inherit-work",
      label: "Inherited Hooks Profile",
      description: "Inherits org lifecycle hooks",
      harness_id: "00000000-0000-4000-8000-000000000801",
      model_route: "",
      system_prompt: "",
      mcp_policy: {},
      egress_profile: {},
      hooks_config: null,
      subagent_policy: { enabled: true, max_depth: 2, max_concurrent: 4, default_timeout_seconds: 300 },
      allowed_roles: [],
      available_in_work: true,
      is_default_thread: false,
      is_default_routine: false,
      revision: 1,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    };

    const draft = draftFromProfile(existing);
    expect(draft.inherit_org_hooks).toBe(true);
    draft.label = "Renamed Inherited Profile";

    const { payload, error } = buildProfileUpsertPayload(draft, existing);
    expect(error).toBeUndefined();
    expect(payload?.hooks_config).toBeNull();

    // Toggling off inheritance explicitly sends { hooks: [] } to disable inherited org hooks.
    draft.inherit_org_hooks = false;
    const overrideRes = buildProfileUpsertPayload(draft, existing);
    expect(overrideRes.error).toBeUndefined();
    expect(overrideRes.payload?.hooks_config).toEqual({ hooks: [] });
  });

  it("preserves explicit empty hooks override ({ hooks: [] }) and defaults new profiles to org inheritance", () => {
    const explicitDisabled: ProfileRow = {
      id: "00000000-0000-4000-8000-000000000703",
      org_id: "00000000-0000-4000-8000-000000000001",
      slug: "no-hooks",
      label: "No Hooks",
      description: "",
      harness_id: "00000000-0000-4000-8000-000000000801",
      model_route: "gpt-5",
      system_prompt: "",
      mcp_policy: {},
      egress_profile: {},
      hooks_config: { hooks: [] },
      subagent_policy: { enabled: false },
      allowed_roles: [],
      available_in_work: true,
      is_default_thread: false,
      is_default_routine: false,
      revision: 1,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    };

    const disabledDraft = draftFromProfile(explicitDisabled);
    expect(disabledDraft.inherit_org_hooks).toBe(false);
    expect(buildProfileUpsertPayload(disabledDraft, explicitDisabled).payload?.hooks_config).toEqual({ hooks: [] });

    const fresh = emptyDraft("00000000-0000-4000-8000-000000000801", "gpt-5");
    fresh.slug = "fresh-profile";
    fresh.label = "Fresh Profile";
    expect(fresh.inherit_org_hooks).toBe(true);
    expect(buildProfileUpsertPayload(fresh, null).payload?.hooks_config).toBeNull();
  });
});
