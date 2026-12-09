// Client for the persistent-agents API. Shapes mirror the server's data
// model; every
// response is the server's keyed envelope (`{agents: [...]}`, `{agent}`).

import type {
  Agent,
  AgentRoutine,
  AgentThread,
  AgentRun as WireAgentRun,
  AgentRunStep,
  ConversationRow as WireConversationRow,
  ConversationSnapshot,
} from "@guild/wire/rest";
import { request, requestResponse } from "../../lib/api/request";

/** Authed binary/blob request (file preview and download). */
export function agentFileResponse(path: string): Promise<Response> {
  return requestResponse("GET", path);
}

/** The wire shapes: the agent, thread, run and routine rows the REST
 *  envelopes and the agent socket frames carry. */
export type { Agent, AgentThread, AgentRoutine, AgentRunStep };

/** A run as the run-detail endpoint returns it: the wire row plus its
 *  derived steps and the files they wrote. */
export interface AgentRun extends WireAgentRun {
  steps?: AgentRunStep[];
  files?: string[];
}

export interface AgentRoutineOccurrence {
  id: string;
  routine_id: string;
  scheduled_for: string;
  run_id?: string | null;
  status: "pending" | "claimed" | "done" | "failed" | "skipped";
  attempts: number;
  last_error?: string | null;
}

export interface CreateAgentInput {
  name: string;
  description?: string;
  model: string;
  /** The org's display name for the model ("Auto"); the id is the fallback. */
  model_alias?: string | null;
  tools: string[];
  /** `all` follows the org's enabled tools; `selected` uses `tools`. */
  tools_mode?: "selected" | "all";
}

export interface UpdateAgentInput {
  resources?: Record<string, unknown>;
  name?: string;
  description?: string;
  model?: string;
  tools?: string[];
  /** `all` follows the org's enabled tools; `selected` uses `tools`. */
  tools_mode?: "selected" | "all";
  /** Replies may carry Generated UI. */
  generative_ui?: boolean;
  /** The agent's whole Integration list; omitted leaves it unchanged. */
  integrations?: { slug: string; ceiling: "read" | "write" | "admin" }[];
}

const agentBase = (id: string) => `/api/v1/agents/${encodeURIComponent(id)}`;

export interface TeamOption {
  id: string;
  name: string;
}

export async function listMyTeams(): Promise<TeamOption[]> {
  const body = await request<{ teams: TeamOption[] }>("GET", "/api/v1/skills/teams");
  return body.teams;
}

export async function createAgent(input: CreateAgentInput): Promise<Agent> {
  return (await request<{ agent: Agent }>("POST", "/api/v1/agents", input)).agent;
}

export async function updateAgent(id: string, input: UpdateAgentInput): Promise<Agent> {
  return (await request<{ agent: Agent }>("PATCH", agentBase(id), input)).agent;
}

export async function archiveAgent(id: string): Promise<Agent> {
  return (await request<{ agent: Agent }>("POST", `${agentBase(id)}/archive`)).agent;
}

export async function restoreAgent(id: string): Promise<Agent> {
  return (await request<{ agent: Agent }>("POST", `${agentBase(id)}/restore`)).agent;
}

export async function exportAgent(id: string): Promise<unknown> {
  const body = await request<{ export: unknown }>("GET", `${agentBase(id)}/export`);
  return body.export;
}

export async function deleteAgent(id: string): Promise<void> {
  await request<void>("DELETE", agentBase(id));
}

export async function listAgentThreads(id: string): Promise<AgentThread[]> {
  return (await request<{ threads: AgentThread[] }>("GET", `${agentBase(id)}/threads`)).threads;
}

export type ChildThreadAction = "cancel" | "close";

export type ChildThreadActionResult =
  | { ok: true }
  | { ok: false; unavailable: true }
  | { ok: false; unavailable: false; error: string };

export async function createAgentThread(id: string, title?: string): Promise<AgentThread> {
  return (await request<{ thread: AgentThread }>("POST", `${agentBase(id)}/threads`, title ? { title } : {})).thread;
}

/** Sends one message into an agent thread. The server may stream SSE; this
 *  client consumes the stream to completion and the durable thread events
 *  arrive on the member socket. */
export async function sendAgentTurn(
  id: string,
  input: {
    thread_id?: string;
    message: string;
    attachment_ids?: string[];
    user_message_id?: string;
    send_mode?: "queue" | "stop_and_send";
  },
): Promise<void> {
  const res = await requestResponse("POST", `${agentBase(id)}/turns`, {
    body: JSON.stringify(input),
    headers: {
      "content-type": "application/json",
      accept: "text/event-stream, application/json",
    },
  });
  // Drain an SSE body so the server-side turn settles; JSON responses have
  // no body to drain.
  const reader = res.body?.getReader();
  if (reader) {
    while (!(await reader.read()).done) {
      // Frames are rendered from the durable socket lane.
    }
  }
}

export async function listAgentRuns(id: string): Promise<AgentRun[]> {
  return (await request<{ runs: AgentRun[] }>("GET", `${agentBase(id)}/runs`)).runs;
}

export async function getRun(runId: string): Promise<{ run: AgentRun; thread: RunThread | null }> {
  const body = await request<{ run: AgentRun; thread?: RunThread | null }>(
    "GET",
    `/api/v1/runs/${encodeURIComponent(runId)}`,
  );
  return { run: body.run, thread: body.thread ?? null };
}

export async function listRoutines(id: string): Promise<AgentRoutine[]> {
  return (await request<{ routines: AgentRoutine[] }>("GET", `${agentBase(id)}/routines`)).routines;
}

/** The updated routine comes back over the member socket. */
export async function updateRoutine(
  id: string,
  routineId: string,
  changes: Partial<Pick<AgentRoutine, "delivery" | "enabled">>,
): Promise<void> {
  await request("PATCH", `${agentBase(id)}/routines/${encodeURIComponent(routineId)}`, changes);
}

export function runRoutine(id: string, routineId: string): Promise<{ run: AgentRun; chat_id: string | null }> {
  return request("POST", `${agentBase(id)}/routines/${encodeURIComponent(routineId)}/run`);
}

export function migrateRoutine(id: string, routineId: string): Promise<{ routine: AgentRoutine }> {
  return request("POST", `${agentBase(id)}/routines/${encodeURIComponent(routineId)}/migrate`);
}

export function getScheduledTaskDeliveryChat(agentId: string, taskId: string): Promise<{ chat_id: string | null }> {
  return request("GET", `${agentBase(agentId)}/routines/${encodeURIComponent(taskId)}/delivery-chat`);
}

export async function listRoutineRuns(id: string, routineId: string): Promise<AgentRun[]> {
  return (await request<{ runs: AgentRun[] }>("GET", `${agentBase(id)}/routines/${encodeURIComponent(routineId)}/runs`))
    .runs;
}

// ---- Member-owned Routines (`/api/v1/routines*`) ----

export interface MemberRoutineInput {
  name: string;
  schedule: string;
  timezone: string;
  prompt: string;
  delivery?: "thread" | "new_chat";
  enabled?: boolean;
}

export async function listMemberRoutines(): Promise<AgentRoutine[]> {
  const res = await request<{ routines: AgentRoutine[] }>("GET", "/api/v1/routines");
  return res.routines ?? [];
}

export async function createMemberRoutine(input: MemberRoutineInput): Promise<AgentRoutine> {
  const res = await request<{ routine?: AgentRoutine } & Partial<AgentRoutine>>("POST", "/api/v1/routines", input);
  return (res.routine ?? res) as AgentRoutine;
}

export async function updateMemberRoutine(
  routineId: string,
  changes: Partial<MemberRoutineInput>,
): Promise<AgentRoutine> {
  const res = await request<{ routine?: AgentRoutine } & Partial<AgentRoutine>>(
    "PATCH",
    `/api/v1/routines/${encodeURIComponent(routineId)}`,
    changes,
  );
  return (res.routine ?? res) as AgentRoutine;
}

export async function pauseMemberRoutine(routineId: string): Promise<AgentRoutine> {
  const res = await request<{ routine?: AgentRoutine } & Partial<AgentRoutine>>(
    "POST",
    `/api/v1/routines/${encodeURIComponent(routineId)}/pause`,
  );
  return (res.routine ?? res) as AgentRoutine;
}

export async function resumeMemberRoutine(routineId: string): Promise<AgentRoutine> {
  const res = await request<{ routine?: AgentRoutine } & Partial<AgentRoutine>>(
    "POST",
    `/api/v1/routines/${encodeURIComponent(routineId)}/resume`,
  );
  return (res.routine ?? res) as AgentRoutine;
}

export function runMemberRoutine(routineId: string): Promise<{ run?: AgentRun; chat_id: string | null }> {
  return request("POST", `/api/v1/routines/${encodeURIComponent(routineId)}/run`);
}

export async function deleteMemberRoutine(routineId: string): Promise<void> {
  await request("DELETE", `/api/v1/routines/${encodeURIComponent(routineId)}`);
}

export async function listMemberRoutineRuns(routineId: string): Promise<AgentRun[]> {
  const res = await request<{ runs: AgentRun[] }>("GET", `/api/v1/routines/${encodeURIComponent(routineId)}/runs`);
  return res.runs ?? [];
}

/** A conversation read over HTTP includes optional analytics, defaulted to zero. */
export interface ConversationRow extends WireConversationRow {
  tokens_in: number;
  tokens_out: number;
  cost_usd: number;
  errors: number;
  calls: number;
  tool_calls: number;
}

export interface ConversationDetail extends ConversationSnapshot {
  conversation: ConversationRow;
}

/** The thread behind a run, with its parent thread's chat. */
export interface RunThread {
  id: string;
  /** The chat journal that holds the thread's transcript. */
  chat_id: string;
  type: string;
  parent_thread_id: string | null;
  parent_chat_id: string | null;
  parent_title: string | null;
}

export interface ActivityQuery {
  background?: boolean;
  from?: string;
  to?: string;
  agent?: string;
  q?: string;
  limit?: number;
  offset?: number;
}

function activityQuery(filters: ActivityQuery): string {
  const query = new URLSearchParams();
  for (const [key, value] of Object.entries(filters)) {
    if (value === undefined || value === "" || value === "all") continue;
    query.set(key, String(value));
  }
  return query.toString() ? `?${query}` : "";
}

export async function listConversations(
  filters: ActivityQuery = {},
): Promise<{ conversations: ConversationRow[]; total: number }> {
  return request<{ conversations: ConversationRow[]; total: number }>(
    "GET",
    `/api/v1/activity/conversations${activityQuery(filters)}`,
  );
}

export async function getConversation(
  conversationId: string,
  opts: { before?: number; limit?: number } = {},
): Promise<ConversationDetail> {
  const query = new URLSearchParams();
  if (opts.before !== undefined) query.set("before", String(opts.before));
  if (opts.limit !== undefined) query.set("limit", String(opts.limit));
  const suffix = query.toString() ? `?${query}` : "";
  return request<ConversationDetail>(
    "GET",
    `/api/v1/activity/conversations/${encodeURIComponent(conversationId)}${suffix}`,
  );
}

/** Opens only this member's visible inbox, never the internal coordinator. */
export function openAssistant(agentId?: string): Promise<{ agent_id: string; chat_id: string; thread_id: string }> {
  return request("POST", "/api/v1/assistant", agentId === undefined ? {} : { agent_id: agentId });
}
