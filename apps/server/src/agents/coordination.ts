import { ApiError } from "../platform/errors.js";
import type { AgentStore } from "./store.js";
import type { Agent, AgentThread } from "./types.js";

export function coordinationSettings(agent: Pick<Agent, "resources" | "is_personal" | "model">) {
  const raw = agent.resources["assistant"];
  const value = raw !== null && typeof raw === "object" && !Array.isArray(raw) ? (raw as Record<string, unknown>) : {};
  return {
    enabled: typeof value["enabled"] === "boolean" ? value["enabled"] : agent.is_personal,
    worker_model: typeof value["worker_model"] === "string" && value["worker_model"] !== "" ? value["worker_model"] : agent.model,
  };
}

export function coordinationAdmission(agent: Pick<Agent, "resources">) {
  const assistant = agent.resources["assistant"];
  const policy = assistant && typeof assistant === "object" && !Array.isArray(assistant)
    ? (assistant as Record<string, unknown>)["admission"]
    : undefined;
  const record = policy && typeof policy === "object" && !Array.isArray(policy)
    ? policy as Record<string, unknown>
    : {};
  const mode = record["mode"] === "auto" || record["mode"] === "observe" ? record["mode"] : "off";
  const sources = Array.isArray(record["sources"])
    ? record["sources"].filter((name): name is string => typeof name === "string" && /^[a-z][a-z0-9_-]{0,63}$/.test(name))
    : [];
  const rules = Object.entries(
    record["rules"] && typeof record["rules"] === "object" && !Array.isArray(record["rules"])
      ? record["rules"] : {},
  ).filter((entry): entry is [string, string] => /^[a-z][a-z0-9_-]{0,63}$/.test(entry[0])
    && typeof entry[1] === "string" && entry[1].trim().length > 0 && entry[1].length <= 4000);
  return { mode, sources, rules, policy: record };
}

/** Serializes first creation across processes. Coordinator history is an
 *  internal chat; member-facing inboxes are separate ordinary Threads. */
export async function ensureCoordinationThread(
  store: AgentStore,
  agent: Agent,
  userId: string,
  role: "coordinator" | "inbox",
): Promise<AgentThread> {
  if (role === "inbox" && agent.is_personal) throw ApiError.badRequest("The personal Assistant inbox is disabled");
  return store.threads.createThread(
    agent.id,
    role === "coordinator" ? agent.owner_user_id : userId,
    role === "coordinator" ? "Coordinator" : agent.name,
    "user",
    { executionRole: role, internal: role === "coordinator" },
  );
}
