import type { ChannelTask } from "../../lib/api/channel-tasks";
import type { AgentSwarm, SwarmInstance } from "../../lib/api/swarms";

export function activeSwarmRows(templates: AgentSwarm[], tasks: ChannelTask[], directInstances: SwarmInstance[] = []) {
  const templateById = new Map(templates.map((t) => [t.id, t]));
  const seenInstanceIds = new Set<string>();
  const directRows: {
    route: string;
    slug: string;
    personal: boolean;
    detail: string;
    working: number;
    total: number;
    idle: string;
  }[] = [];

  const pushInstance = (instance: SwarmInstance, template?: AgentSwarm) => {
    if (seenInstanceIds.has(instance.id)) return;
    seenInstanceIds.add(instance.id);
    const isPersonal = Boolean(template?.personal || instance.personal);
    const scopeLabel = isPersonal ? "Personal" : template?.team_name || "Team";
    const summary = instance.posts[0]?.body ?? instance.label ?? template?.label ?? instance.slug;
    directRows.push({
      route: "run:" + instance.id,
      slug: instance.label || instance.slug,
      personal: isPersonal,
      detail: `${scopeLabel} · ${summary}`,
      working: instance.peers.filter((p) => p.working || p.status === "working").length,
      total: instance.total_peers ?? instance.peers.length,
      idle: instance.paused ? "Paused" : instance.peers.some((p) => p.status === "failed") ? "Failed" : "Idle",
    });
  };

  for (const instance of directInstances) {
    pushInstance(instance, instance.swarm_id ? templateById.get(instance.swarm_id) : undefined);
  }
  for (const template of templates) {
    for (const instance of template.instances ?? []) {
      pushInstance(instance, template);
    }
  }

  return [
    ...directRows,
    ...tasks.flatMap((task) =>
      task.assignee_type === "swarm" && task.swarm_instance_slug && (task.swarm_total ?? 0) >= 2
        ? [
            {
              route: "task:" + task.id,
              slug: task.swarm_instance_slug,
              personal: false,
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

export function formatTurnElapsed(startedAt?: string | null, nowMs = Date.now()): string {
  if (!startedAt) return "";
  const ms = Date.parse(startedAt);
  if (!Number.isFinite(ms)) return "";
  const diffSec = Math.max(0, Math.floor((nowMs - ms) / 1000));
  if (diffSec < 60) return "<1m";
  const mins = Math.floor(diffSec / 60);
  if (mins < 60) return `${mins}m`;
  const hours = Math.floor(mins / 60);
  const rem = mins % 60;
  return rem > 0 ? `${hours}h ${rem}m` : `${hours}h`;
}

// Split a large Markdown message into opening (head) and closing (tail) blocks
// by dropping the middle, while keeping fenced code blocks intact.
export function splitMiddleDrop(body: string): {
  head: string;
  tail: string;
  omittedLines: number;
  omittedChars: number;
} | null {
  const trimmed = body.trim();
  if (!trimmed) return null;
  const rawLines = trimmed.split(/\r?\n/);
  if (rawLines.length <= 10 && trimmed.length <= 640) return null;

  // Group fenced code blocks as atomic chunks so a fold never slices mid-fence.
  const blocks: { lines: string[]; fenced: boolean }[] = [];
  let inFence: string | null = null;
  let fenceLines: string[] = [];
  for (const line of rawLines) {
    const match = line.match(/^\s*(`{3,}|~{3,})/);
    if (!inFence) {
      if (match) {
        inFence = match[1]![0]!;
        fenceLines = [line];
      } else {
        blocks.push({ lines: [line], fenced: false });
      }
    } else {
      fenceLines.push(line);
      if (match && match[1]![0] === inFence && line.trim().length >= 3) {
        blocks.push({ lines: fenceLines, fenced: true });
        fenceLines = [];
        inFence = null;
      }
    }
  }
  if (fenceLines.length) blocks.push({ lines: fenceLines, fenced: true });

  // Single long prose line fallback (split on word boundaries for head + tail).
  if (blocks.length === 1 && !blocks[0]!.fenced) {
    const text = blocks[0]!.lines[0] ?? "";
    if (text.length <= 640) return null;
    const headEnd = Math.max(180, text.lastIndexOf(" ", 260));
    const tailStart = Math.min(text.length - 180, text.indexOf(" ", text.length - 260));
    if (tailStart <= headEnd + 80) return null;
    const head = text.slice(0, headEnd).trim();
    const tail = text.slice(tailStart).trim();
    return { head, tail, omittedLines: 0, omittedChars: tailStart - headEnd };
  }

  // Pick up to 3 non-fenced lines for head and up to 3 non-fenced lines for tail.
  let headIdx = 0;
  let headChars = 0;
  let headNonEmpty = 0;
  while (headIdx < blocks.length && headNonEmpty < 3 && headChars < 320) {
    const b = blocks[headIdx]!;
    if (b.fenced) break;
    const text = b.lines[0]!;
    headIdx++;
    if (text.trim()) {
      headNonEmpty++;
      headChars += text.length;
    }
  }
  let tailIdx = blocks.length;
  let tailChars = 0;
  let tailNonEmpty = 0;
  while (tailIdx > headIdx && tailNonEmpty < 3 && tailChars < 320) {
    const b = blocks[tailIdx - 1]!;
    if (b.fenced) break;
    const text = b.lines[0]!;
    tailIdx--;
    if (text.trim()) {
      tailNonEmpty++;
      tailChars += text.length;
    }
  }

  // If the entire message is one giant fenced code block or starts/ends with fences,
  // still keep head or tail safe without slicing inside any fence.
  if (headIdx === 0 && tailIdx === blocks.length) return null;
  if (headIdx >= tailIdx) return null;

  const middleBlocks = blocks.slice(headIdx, tailIdx);
  const omittedLines = middleBlocks.reduce((sum, b) => sum + b.lines.length, 0);
  const omittedChars = middleBlocks.reduce((sum, b) => sum + b.lines.join("\n").length, 0);
  if (omittedLines < 3 && omittedChars < 180) return null;

  const head = blocks
    .slice(0, headIdx)
    .flatMap((b) => b.lines)
    .join("\n")
    .trim();
  const tail = blocks
    .slice(tailIdx)
    .flatMap((b) => b.lines)
    .join("\n")
    .trim();
  if (!head && !tail) return null;
  return { head, tail, omittedLines, omittedChars };
}
