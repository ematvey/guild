import type { ChannelTask } from "../../lib/api/channel-tasks";
import type { AgentSwarm } from "../../lib/api/swarms";

export function activeSwarmRows(templates: AgentSwarm[], tasks: ChannelTask[]) {
  return [
    ...templates.flatMap((template) =>
      (template.instances ?? []).map((instance) => ({
        route: "run:" + instance.id,
        slug: instance.slug,
        detail: template.team_name + " · " + (instance.posts[0]?.body ?? template.label),
        working: instance.peers.filter((p) => p.working).length,
        total: instance.peers.length,
        idle: "Idle",
      })),
    ),
    ...tasks.flatMap((task) =>
      task.assignee_type === "swarm" && task.swarm_instance_slug && (task.swarm_total ?? 0) >= 2
        ? [
            {
              route: "task:" + task.id,
              slug: task.swarm_instance_slug,
              detail: task.title,
              working: task.swarm_working ?? 0,
              total: task.swarm_total ?? 0,
              idle: task.swarm_paused ? "Paused" : task.swarm_failed ? "Failed" : "Idle",
            },
          ]
        : [],
    ),
  ];
}

export function templateMembers(template?: AgentSwarm) {
  return Array.from(new Map(template?.participants?.map((p) => [p.id, p])).values());
}

// Keep the role and instance number even when every participant has the same role.
export function swarmDisplayHandle(handles: string[]) {
  const parts = handles.map((handle) => handle.split("-"));
  let prefix = 0;
  while (parts.length > 1 && parts.every((p) => p.length > prefix + 2 && p[prefix] === parts[0]?.[prefix])) prefix++;
  const shared = parts[0]?.slice(0, prefix).join("-");
  return (handle: string) => (shared && handle.startsWith(`${shared}-`) ? handle.slice(shared.length + 1) : handle);
}

// Only edit standalone handles. Preserve addresses and quoted code in the draft.
export function swarmDraftRecipients(draft: string, remove: string[] = []) {
  const handles = new Set<string>();
  const text = draft.replace(
    /```[\s\S]*?(?:```|$)|`[^`\n]*(?:`|$)|(?<![\p{L}\p{N}_.-])@([\p{L}\p{N}_-]+) ?/gu,
    (token, handle?: string) => {
      if (!handle) return token;
      const name = handle.toLowerCase();
      handles.add(name);
      return remove.includes(name) ? "" : token;
    },
  );
  return { handles, text };
}
