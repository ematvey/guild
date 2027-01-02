import { useEffect, useState } from "react";
import { Input } from "@guild/ui/components/input";
import { getProfile, type MCPPolicy, type ProfileRow, type UpsertProfileInput } from "../org/runtime/runtime-api";
import { CompactMarkdownEditor } from "../spaces/editor/CompactMarkdownEditor";

export type Choice = { value: string; label: string };

export function memberInput(profile?: ProfileRow): UpsertProfileInput {
  return {
    label: profile?.label ?? "",
    slug: profile?.slug ?? "",
    description: profile?.description ?? "",
    system_prompt: profile?.system_prompt ?? "",
    model_route: profile?.model_route ?? "",
    runtime_kind: profile?.runtime_kind || "guild",
    external_harness: profile?.external_harness ?? "",
    machine_pool: profile?.machine_pool ?? "",
    harness_id: profile?.harness_id || undefined,
    mcp_policy: profile?.mcp_policy ?? {
      mode: "all_allowed",
      include_machine_tools: true,
      include_space_tools: true,
      include_guild_history_tools: true,
    },
    egress_profile: profile?.egress_profile,
    subagent_policy: profile?.subagent_policy ?? { enabled: false },
    default_space_ids: profile?.default_space_ids,
    can_invoke: profile?.can_invoke,
    sponsor_id: profile?.sponsor_id,
    dream_enabled: profile?.dream_enabled,
    dream_interval_hours: profile?.dream_interval_hours,
    dream_min_events: profile?.dream_min_events,
    session_mode: "per_task",
    available_in_work: false,
    allowed_teams: profile?.swarm_id ? profile.allowed_teams : [],
    is_default_thread: false,
    is_default_routine: false,
  };
}

export function SwarmMemberEditor({
  id,
  value,
  existing,
  templateId,
  onChange,
  modelChoices,
  integrations,
}: {
  id: string;
  value?: UpsertProfileInput;
  existing: boolean;
  templateId?: string;
  onChange: (value: UpsertProfileInput) => void;
  modelChoices: Choice[];
  integrations: Choice[];
}) {
  const [loaded, setLoaded] = useState<UpsertProfileInput>();
  const [error, setError] = useState(false);
  const [customSlug, setCustomSlug] = useState(Boolean(value?.slug));
  const hasDraft = Boolean(value);
  useEffect(() => {
    if (hasDraft) return;
    let cancelled = false;
    void getProfile(id)
      .then((profile) => {
        if (!cancelled) {
          if (existing && (!templateId || profile.swarm_id !== templateId)) {
            setError(true);
            return;
          }
          setLoaded(memberInput(profile));
          setCustomSlug(true);
        }
      })
      .catch(() => {
        if (!cancelled) setError(true);
      });
    return () => {
      cancelled = true;
    };
  }, [id, hasDraft, existing, templateId]);
  const member = value ?? loaded;
  if (!member)
    return (
      <p className="py-3 text-sm text-muted-foreground">
        {error ? "Could not load this agent. Close and reopen to retry." : "Loading agent…"}
      </p>
    );
  const change = (patch: Partial<UpsertProfileInput>) => onChange({ ...member, ...patch });
  const policy = member.mcp_policy ?? {};
  const setTools = (patch: MCPPolicy) => change({ mcp_policy: { ...policy, ...patch } });
  const selected = policy.integrations ?? [];
  const mode =
    policy.mode === "allowlist" ? "selected" : policy.mode === "all" ? "all_allowed" : policy.mode || "all_allowed";
  const field = "flex min-w-0 flex-col gap-1 text-xs text-muted-foreground";
  const select = "h-8 min-w-0 bg-background text-sm text-foreground";
  return (
    <div className="space-y-4 pb-5 pt-2">
      <div className="grid gap-3 sm:grid-cols-2">
        <label className={field}>
          Name
          <Input
            value={member.label}
            placeholder="Reviewer"
            onChange={(e) => {
              const label = e.target.value;
              change({
                label,
                ...(!customSlug && !existing
                  ? {
                      slug: label
                        .toLowerCase()
                        .replace(/[^a-z0-9_-]+/g, "-")
                        .replace(/^-+|-+$/g, "")
                        .slice(0, 64),
                    }
                  : {}),
              });
            }}
          />
        </label>
        <label className={field}>
          Handle
          <Input
            value={member.slug}
            disabled={existing}
            placeholder="reviewer"
            onChange={(e) => {
              setCustomSlug(true);
              change({ slug: e.target.value });
            }}
          />
        </label>
      </div>
      <div className="space-y-1">
        <div className="text-xs text-muted-foreground">Agent instructions</div>
        <CompactMarkdownEditor
          docKey={"participant:" + id}
          ariaLabel="Agent instructions"
          value={member.system_prompt}
          editable
          onChange={(system_prompt) => change({ system_prompt })}
          placeholder="Describe this agent’s role and how it should work."
        />
      </div>
      <div className="grid gap-3 sm:grid-cols-2">
        <label className={field}>
          Model
          <Input
            list={"models-" + id}
            value={member.model_route}
            placeholder="Default model"
            onChange={(e) => change({ model_route: e.target.value })}
          />
          <datalist id={"models-" + id}>
            {member.runtime_kind !== "external_harness" &&
              modelChoices.map((c) => (
                <option key={c.value} value={c.value}>
                  {c.label}
                </option>
              ))}
          </datalist>
        </label>
        <label className={field}>
          MCP integrations
          <select className={select} value={mode} onChange={(e) => setTools({ mode: e.target.value })}>
            <option value="all_allowed">All allowed</option>
            <option value="selected">Selected only</option>
            <option value="denylist">All except blocked</option>
            <option value="none">None</option>
          </select>
        </label>
      </div>
      {(mode === "selected" || mode === "denylist") && (
        <fieldset className="flex flex-wrap gap-3">
          <legend className="mb-2 text-xs text-muted-foreground">
            {mode === "selected" ? "Allowed integrations" : "Blocked integrations"}
          </legend>
          {integrations.length === 0 && (
            <span className="text-sm text-muted-foreground">No workspace integrations</span>
          )}
          {integrations.map(({ value: key, label }) => (
            <label key={key} className="flex items-center gap-2 text-sm">
              <input
                type="checkbox"
                checked={selected.includes(key)}
                onChange={(e) =>
                  setTools({ integrations: e.target.checked ? [...selected, key] : selected.filter((x) => x !== key) })
                }
              />
              {label}
            </label>
          ))}
        </fieldset>
      )}
      <fieldset className="flex flex-wrap gap-x-5 gap-y-2">
        <legend className="mb-2 text-xs text-muted-foreground">Built-in tools</legend>
        {(
          [
            ["include_machine_tools", "Machine"],
            ["include_space_tools", "Spaces"],
            ["include_guild_history_tools", "History"],
          ] as const
        ).map(([key, label]) => (
          <label key={key} className="flex items-center gap-2 text-sm">
            <input
              type="checkbox"
              checked={policy[key] ?? key !== "include_machine_tools"}
              onChange={(e) => setTools({ [key]: e.target.checked })}
            />
            {label}
          </label>
        ))}
      </fieldset>
      <div className="grid gap-3 sm:grid-cols-2">
        {(
          [
            ["tool_allowlist", "Allowed tools"],
            ["tool_denylist", "Blocked tools"],
          ] as const
        ).map(([key, label]) => (
          <label key={key} className={field}>
            {label}
            <Input
              defaultValue={(policy[key] ?? []).join(", ")}
              placeholder="Comma-separated names"
              onChange={(e) =>
                setTools({
                  [key]: e.target.value
                    .split(",")
                    .map((t) => t.trim())
                    .filter(Boolean),
                })
              }
            />
          </label>
        ))}
      </div>
    </div>
  );
}
