// Codemode tool namespaces: the groups the `codemode` prompt section lists
// tools under (`## <namespace>`), and what a script's `describeNamespace()`
// and `searchTools(q, { namespace })` answer. Scripts still call every tool
// flat as `tools.<name>`; a namespace groups tools for discovery only.
//
// pi-durable assigns a tool to the namespace whose prefix is the longest
// one its name starts with. Guild's groups are exact tool lists (built-in
// groups, an integration's tools, a user MCP server's tools), so each
// member becomes its own namespace entry whose prefix is the member's full
// name. Groups differ per conversation (org integrations, the owner's MCP
// servers), so the extension resolves them for each section render and
// each codemode call instead of once at install.

import {
  createCodemodeExtension,
  createCodemodeTool,
  CODEMODE_TOOL_NAME,
  type CodemodeNamespace,
  type CodemodeToolOptions,
} from "@earendil-works/pi-durable/codemode";
import type { Extension, PromptSection, ToolRegistration } from "@earendil-works/pi-durable";
import { singleLineDescription } from "../platform/registry-manifest.js";
import { withSerialCallsHint } from "./codemode-hint.js";

/** A named set of tools that one namespace lists. */
export interface ToolGroup {
  name: string;
  description?: string;
  /** Usage notes returned by `describeNamespace()`. */
  instructions?: string;
  tools: readonly string[];
}

/** Guild's own script-callable tools, grouped. Tools absent from a
 *  conversation's callable set are skipped. */
export const BUILTIN_TOOL_GROUPS: readonly ToolGroup[] = [
  {
    name: "subagents",
    description: "Child agent threads you start, message, read, stop and close.",
    tools: ["spawn", "send", "list", "read_thread", "cancel", "close", "report_work", "hand_back"],
  },
  {
    name: "coordination",
    description: "Accept requests, find work, reply to members, and schedule coordinator wakeups.",
    tools: ["evaluate_event", "accept_work", "find_recent_work", "attach_work", "reply", "schedule_wake", "list_wakes"],
  },
  {
    name: "conversations",
    description: "This agent's own threads, and send_message, which opens a thread with the user.",
    tools: ["conversations_search", "conversations_list", "conversation_read", "send_message", "followed_threads", "set_description"],
  },
  {
    name: "routines",
    description: "This agent's schedules: recurring routines and one-shot reminders.",
    tools: ["list_routines", "create_routine", "update_routine", "delete_routine", "schedule_reminder"],
  },
  {
    name: "chat_history",
    description: "Messages of this chat and the owner's other chats.",
    tools: ["thread_history", "thread_search"],
  },
  {
    name: "guild",
    description:
      "The whole org, for an admin's personal assistant: members, model usage, every member's threads and " +
      "every agent.",
    tools: ["guild_overview", "guild_members", "guild_usage", "guild_threads", "guild_thread_read", "guild_agents"],
  },
  {
    name: "files",
    description: "Files: the chat's files, and files you send to the user.",
    tools: ["download", "send_file"],
  },
  {
    name: "machines",
    description: "Discover the machines paired to this member.",
    tools: ["machine_list"],
  },
  {
    name: "apps",
    description:
      "Guild Apps: discover the ones this member can open, read one with its page, run its data functions, " +
      "publish a version, and share it.",
    tools: ["list_apps", "read_app", "call_app", "publish_app", "set_app_access"],
  },
];

/** The namespace entries for `groups`, restricted to `callable`. A tool in
 *  several groups stays in the first; a group whose name is taken gets a
 *  numeric suffix. An entry whose prefix would also capture a tool outside
 *  its group (`send` and `send_message`) is dropped, leaving its tool
 *  ungrouped rather than misfiled. */
export function codemodeNamespaces(groups: readonly ToolGroup[], callable: readonly string[]): CodemodeNamespace[] {
  const available = new Set(callable);
  const assigned = new Map<string, string>();
  const names = new Set<string>();
  let entries: CodemodeNamespace[] = [];
  for (const group of groups) {
    const members = group.tools.filter((tool) => available.has(tool) && !assigned.has(tool));
    if (members.length === 0) continue;
    let name = group.name;
    for (let n = 2; names.has(name); n++) name = `${group.name}_${n}`;
    names.add(name);
    for (const tool of members) {
      assigned.set(tool, name);
      entries.push({
        name,
        prefix: tool,
        ...(group.description === undefined ? {} : { description: group.description }),
        ...(group.instructions === undefined ? {} : { instructions: group.instructions }),
      });
    }
  }
  for (;;) {
    const before = entries.length;
    for (const tool of callable) {
      const owner = namespaceOf(tool, entries);
      if (owner !== undefined && owner.name !== assigned.get(tool)) {
        entries = entries.filter((entry) => entry !== owner);
      }
    }
    if (entries.length === before) return entries;
  }
}

/** pi-durable's rule: the entry with the longest prefix the name starts with. */
function namespaceOf(name: string, entries: readonly CodemodeNamespace[]): CodemodeNamespace | undefined {
  let found: CodemodeNamespace | undefined;
  for (const entry of entries) {
    if (name.startsWith(entry.prefix) && (found === undefined || entry.prefix.length > found.prefix.length)) {
      found = entry;
    }
  }
  return found;
}

/** The codemode extension with namespaces resolved per conversation:
 *  `groupsFor` gives the conversation's groups (the built-ins included). A
 *  codemode call records its namespaces in its start data, so a call
 *  resumed after a restart keeps the ones it started with. */
export function createNamespacedCodemodeExtension(
  options: Omit<CodemodeToolOptions, "namespaces">,
  groupsFor: (conversationId: number) => Promise<readonly ToolGroup[]>,
): Extension {
  const base = createCodemodeExtension(options);
  const resolved = async (conversationId: number, callable: readonly ToolRegistration[]) => ({
    ...options,
    namespaces: codemodeNamespaces(
      await groupsFor(conversationId),
      callable.map((tool) => tool.name),
    ),
  });
  const tools = (base.tools ?? []).map((tool): ToolRegistration => {
    if (tool.name !== CODEMODE_TOOL_NAME) return tool;
    return {
      ...tool,
      description: tool.description.replace("lists the tools scripts can call, by namespace, as far as space allows.", "lists available tool namespaces and their short descriptions."),
      async execute(args, api, context) {
        const agent = await api.agent(context);
        const namespaced = createCodemodeTool(await resolved(Number(api.conversationId), agent.callable));
        const started = Date.now();
        const result = await namespaced.execute(args as never, api, context);
        return withSerialCallsHint(result, Date.now() - started);
      },
    };
  });
  const sections = (base.sections ?? []).map((section): PromptSection => {
    if (section.key !== "codemode") return section;
    return {
      ...section,
      async render(input) {
        const { namespaces } = await resolved(Number(input.conversationId), input.agent.callable);
        const directory = new Map<string, string>();
        for (const { name, description } of namespaces) {
          directory.set(name, singleLineDescription(description ?? "").slice(0, 160).replaceAll("<", "&lt;").replaceAll(">", "&gt;"));
        }
        if (directory.size === 0) return undefined;
        return [
          "Tool namespaces. When using one, call describeNamespace(name) in codemode and read its usage guidance before running its tools. For broad search, output only hit names (for example, (await searchTools(query, { limit: 5 })).map(hit => hit.name)). Call describeTool(name) for the declaration of a selected tool.",
          ...Array.from(directory, ([name, description]) => description ? `- ${name} — ${description}` : `- ${name}`),
        ].join("\n");
      },
    };
  });
  return { ...base, tools, sections };
}
