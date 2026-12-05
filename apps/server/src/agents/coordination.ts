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
