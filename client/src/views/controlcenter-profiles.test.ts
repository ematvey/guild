// @vitest-environment happy-dom
import { describe, expect, it } from "vitest";
import { buildProfileUpsertPayload, draftFromProfile } from "../../../controlcenter/src/runtime/ProfilesSection";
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
});
