import { createHash, randomUUID } from "node:crypto";
import { Client, credentials, Metadata, status } from "@grpc/grpc-js";
import type { Logger } from "pino";
import protobuf from "protobufjs";
import {
  insertRoutine, linkedRoutineSchedules, linkRoutineSchedule, projectRoutineSchedule,
  unlinkedRecurringRoutines, type LinkedRoutineSchedule,
} from "../agents/store/routines.js";
import { getRoutine, routineFields, updateRoutine, type CreateRoutineInput, type UpdateRoutineInput } from "../agents/routines.js";
import { ApiError } from "../platform/errors.js";
import type { AgentStore } from "../agents/store.js";
import type { Config, KagentConfig } from "../config.js";
import type { IdpRecheck } from "../platform/idp-recheck.js";
import type { ChatsCtx, IdentityCtx } from "../platform/route-contexts.js";
import { isUuid } from "../platform/time.js";
import { answerText, Kagent, taskUsage } from "./kagent.js";
import type { PlatformPool } from "../platform/db.js";

const service = "/kagent.api.v1.ScheduledRunService/";
const schema = protobuf.parse(`
  syntax = "proto3";
  message GetScheduledRunRequest { string scheduled_run_id = 1; }
  message Timestamp { int64 seconds = 1; int32 nanos = 2; }
  message ResourceReference { string namespace = 1; string name = 2; }
  message Duration { int64 seconds = 1; int32 nanos = 2; }
  message ScheduledRunConfig {
    string name = 1;
    string schedule = 2;
    string time_zone = 3;
    string prompt = 4;
    bool paused = 5;
    Duration execution_timeout = 6;
  }
  message CreateScheduledRunRequest {
    string request_id = 3;
    ScheduledRunConfig config = 4;
    ResourceReference agent = 5;
  }
  message CreateScheduledRunResponse { ScheduledRun scheduled_run = 1; }
  message UpdateScheduledRunRequest {
    string scheduled_run_id = 1;
    string etag = 2;
    ScheduledRunConfig config = 3;
  }
  message UpdateScheduledRunResponse { ScheduledRun scheduled_run = 1; }
  message DeleteScheduledRunRequest { string scheduled_run_id = 1; }
  message DeleteScheduledRunResponse { ScheduledRun scheduled_run = 1; }
  message TriggerScheduledRunRequest { string scheduled_run_id = 1; string request_id = 2; }
  message TriggerScheduledRunResponse { ScheduledRunExecution execution = 1; }
  message ScheduledRun {
    string id = 1;
    string creator = 2;
    ScheduledRunConfig config = 5;
    string etag = 6;
    Timestamp next_execution_time = 7;
    Timestamp deleted_at = 10;
    ResourceReference agent = 11;
  }
  message GetScheduledRunResponse { ScheduledRun scheduled_run = 1; }
  message PageRequest { int32 limit = 1; string page_token = 2; }
  message PageResponse { string next_page_token = 1; }
  message ListScheduledRunExecutionsRequest { string scheduled_run_id = 1; PageRequest page = 2; }
  message ScheduledRunExecution {
    string id = 1;
    string creator = 2;
    string scheduled_run_id = 3;
    Timestamp scheduled_time = 4;
    string prompt = 6;
    Timestamp created_at = 7;
    string session_id = 9;
    int32 state = 10;
    string task_id = 11;
    Timestamp completed_at = 12;
    string failure_reason = 13;
  }
  message ListScheduledRunExecutionsResponse { repeated ScheduledRunExecution executions = 1; PageResponse page = 2; }
`).root;
interface Timestamp { seconds: number; nanos: number }
function date(value?: Timestamp | null): Date | null {
  if (!value) return null;
  const timestamp = new Date(value.seconds * 1_000 + value.nanos / 1_000_000);
  return Number.isFinite(timestamp.getTime()) ? timestamp : null;
}

interface ScheduleResponse {
  scheduledRun?: {
    id: string;
    creator: string;
    etag: string;
    config?: { name: string; schedule: string; timeZone: string; prompt: string; paused: boolean; executionTimeout?: Timestamp };
    nextExecutionTime?: Timestamp;
    agent?: { namespace: string; name: string };
    deletedAt?: Timestamp;
  };
}

interface Execution {
  id: string;
  creator: string;
  scheduledRunId: string;
  scheduledTime?: Timestamp;
  prompt: string;
  createdAt?: Timestamp;
  sessionId: string;
  state: number;
  taskId: string;
  completedAt?: Timestamp;
  failureReason: string;
}

interface ExecutionPage { executions: Execution[]; page?: { nextPageToken: string } }

/** Creates native schedules and projects their status and terminal executions into Guild. */
export class KagentSchedules {
  private readonly client: Client;
  private timer?: NodeJS.Timeout;
  private pending?: Promise<void>;

  constructor(
    private readonly config: KagentConfig,
    private readonly pool: PlatformPool,
    private readonly log: Logger,
    private readonly deps: Pick<ChatsCtx, "chats" | "threads"> & Pick<IdentityCtx, "identity">
      & {
        agents: Pick<AgentStore, "requireAccess" | "runs">;
        oidc: Config["oidc"];
        idpRecheck: Pick<IdpRecheck, "admissionIdToken">;
      },
  ) {
    const url = new URL(config.url);
    this.client = new Client(url.host, url.protocol === "https:" ? credentials.createSsl() : credentials.createInsecure());
  }

  start(): void {
    if (this.timer) return;
    const tick = () => {
      if (this.pending) return;
      this.pending = this.refresh().catch((err: unknown) => this.log.warn({ err }, "kagent schedules unavailable"))
        .finally(() => { this.pending = undefined; });
    };
    this.timer = setInterval(tick, 30_000);
    this.timer.unref();
    tick();
  }

  async close(): Promise<void> {
    clearInterval(this.timer);
    this.client.close();
    await this.pending;
  }

  async refresh(): Promise<void> {
    for (const link of await linkedRoutineSchedules(this.pool)) {
      await this.refreshOne(link).catch((err: unknown) => {
        this.log.warn({ err, routineId: link.id }, "kagent Routine schedule unavailable");
      });
    }
  }

  private async admissionFor(orgId: string, userId: string): Promise<{ token: string; principal: string }> {
    if (!this.deps.oidc) {
      throw ApiError.unauthorized("OIDC authentication is required for hosted schedules");
    }
    const member = await this.deps.identity.getUser(userId);
    if (member.org_id !== orgId) {
      throw ApiError.unauthorized("Session identity mismatch");
    }
    return this.deps.idpRecheck.admissionIdToken(member);
  }

  private request<T>(method: "CreateScheduledRun" | "GetScheduledRun" | "UpdateScheduledRun" | "ListScheduledRunExecutions" | "DeleteScheduledRun" | "TriggerScheduledRun", token: string, payload: object): Promise<T | null> {
    // Allow the channel to connect within the existing RPC deadline.
    const md = new Metadata({ waitForReady: true });
    md.set("authorization", `Bearer ${token}`);
    const requestType = schema.lookupType(method + "Request");
    const responseType = schema.lookupType(method + "Response");
    return new Promise((resolve, reject) => {
      this.client.makeUnaryRequest<object, T>(
        service + method, (data) => Buffer.from(requestType.encode(data).finish()),
        (bytes) => responseType.toObject(responseType.decode(bytes), { longs: Number, defaults: true, arrays: true }) as T,
        payload, md, { deadline: Date.now() + 4_000 },
        (err, value) => err ? (err.code === status.NOT_FOUND ? resolve(null) : reject(err)) : resolve(value ?? null),
      );
    });
  }

  async createRoutine(orgId: string, agent: { id: string; is_personal: boolean }, input: CreateRoutineInput, key?: string) {
    if (input.kind !== "cron") {
      throw ApiError.badRequest("New Routines require a recurring kagent schedule");
    }
    const target = this.config.agents.get(agent.id) ?? (agent.is_personal ? this.config.personalAgent : undefined);
    if (!target) throw ApiError.conflict("agent_not_configured", "This Agent has no kagent mapping");
    const [namespace, name] = target.split("/");
    const { token, principal: owner } = await this.admissionFor(orgId, input.created_by_user_id);
    const fields = routineFields(input);
    const requestId = key
      ? createHash("sha256").update(JSON.stringify([agent.id, key])).digest("hex")
      : randomUUID();
    const response = await this.request<ScheduleResponse>("CreateScheduledRun", token, {
      requestId,
      agent: { namespace, name },
      config: { name: fields.name, prompt: fields.prompt, schedule: fields.schedule,
        timeZone: fields.timezone, paused: !fields.enabled },
    }).catch((error: unknown) => {
      const code = (error as { code?: unknown })?.code;
      if (code === status.UNAUTHENTICATED) throw ApiError.unauthorized("Session authentication expired; please sign in again");
      if (code === status.INVALID_ARGUMENT) throw ApiError.badRequest("kagent rejected the schedule");
      if (code === status.ALREADY_EXISTS || code === status.FAILED_PRECONDITION) {
        throw ApiError.conflict("schedule_conflict", "kagent could not accept this schedule request");
      }
      if (code === status.PERMISSION_DENIED) throw ApiError.forbidden("kagent denied schedule creation");
      throw new ApiError(502, "schedule_unavailable", "Could not confirm schedule creation with kagent");
    });
    const upstream = response?.scheduledRun;
    if (!upstream?.config || !isUuid(upstream.id) || upstream.creator !== owner ||
      upstream.deletedAt || upstream.agent?.namespace !== namespace || upstream.agent?.name !== name) {
      throw new ApiError(502, "schedule_unavailable", "Could not confirm schedule creation with kagent");
    }
    const paused = upstream.config.paused;
    const routine = await insertRoutine(this.pool, agent.id, {
      ...fields,
      id: upstream.id,
      kagent_schedule_id: upstream.id,
      created_by_user_id: input.created_by_user_id,
      enabled: !paused,
      next_run_at: paused ? null : date(upstream.nextExecutionTime)?.toISOString() ?? null,
    });
    if (routine.agent_id !== agent.id || routine.created_by_user_id !== input.created_by_user_id ||
      routine.schedule_managed_by !== "kagent" || routine.delivery !== fields.delivery) {
      throw ApiError.conflict("schedule_conflict", "The schedule request already identifies a different Routine");
    }
    return routine;
  }

  async updateRoutine(orgId: string, userId: string, agentId: string, routineId: string, patch: UpdateRoutineInput) {
    const [link] = await linkedRoutineSchedules(this.pool, routineId);
    if (!link) return updateRoutine(this.pool, agentId, routineId, patch);
    if (link.agent_id !== agentId || link.org_id !== orgId) throw ApiError.notFound("no such routine");
    const { delivery, ...timing } = patch;
    if (!Object.values(timing).some((value) => value !== undefined)) {
      return updateRoutine(this.pool, agentId, routineId, { delivery });
    }
    if (link.user_id !== userId) throw ApiError.forbidden("Only the schedule creator can edit its kagent settings");
    if ((timing.kind !== undefined && timing.kind !== "cron") || timing.run_at != null) {
      throw ApiError.badRequest("kagent Routines require a recurring schedule");
    }
    // Validate delivery before changing the upstream schedule.
    if (delivery != null && delivery !== "thread" && delivery !== "new_chat") {
      throw ApiError.badRequest("delivery must be thread or new_chat");
    }
    const { token, principal: owner } = await this.admissionFor(orgId, userId);
    const respond = async (method: "GetScheduledRun" | "UpdateScheduledRun", payload: object) => {
      const response = await this.request<ScheduleResponse>(method, token, payload).catch((error: unknown) => {
        const code = (error as { code?: unknown })?.code;
        if (code === status.UNAUTHENTICATED) throw ApiError.unauthorized("Session authentication expired; please sign in again");
        if (code === status.INVALID_ARGUMENT) throw ApiError.badRequest("kagent rejected the schedule");
        if (code === status.ABORTED || code === status.FAILED_PRECONDITION) {
          throw ApiError.conflict("schedule_conflict", "The kagent schedule changed. Retry with the latest settings");
        }
        if (code === status.PERMISSION_DENIED) throw ApiError.forbidden("kagent denied schedule access");
        throw new ApiError(502, "schedule_unavailable", "Could not confirm the schedule with kagent");
      });
      const schedule = response?.scheduledRun;
      if (!schedule?.config || schedule.deletedAt) throw ApiError.notFound("no such kagent schedule");
      if (schedule.id !== link.schedule_id || schedule.creator !== owner || !isUuid(schedule.etag)) {
        throw new ApiError(502, "schedule_unavailable", "Could not verify the kagent schedule");
      }
      return { ...schedule, config: schedule.config };
    };
    const current = await respond("GetScheduledRun", { scheduledRunId: link.schedule_id });
    const existing = await getRoutine(this.pool, agentId, routineId);
    const fields = routineFields({
      created_by_user_id: userId, kind: "cron",
      name: timing.name ?? (current.config.name || existing.name),
      schedule: timing.schedule ?? current.config.schedule,
      timezone: timing.timezone ?? current.config.timeZone,
      prompt: timing.prompt ?? current.config.prompt,
      enabled: timing.enabled ?? !current.config.paused,
      delivery: delivery ?? existing.delivery,
    }, timing.schedule == null ? current.config.schedule : undefined);
    const updated = await respond("UpdateScheduledRun", {
      scheduledRunId: current.id, etag: current.etag,
      config: { ...current.config, name: fields.name, schedule: fields.schedule, timeZone: fields.timezone,
        prompt: fields.prompt, paused: !fields.enabled },
    });
    const paused = updated.config.paused;
    await projectRoutineSchedule(this.pool, link, paused, paused ? null : date(updated.nextExecutionTime), updated.config);
    return updateRoutine(this.pool, agentId, routineId, { delivery });
  }

  private async ownedSchedule(orgId: string, userId: string, agentId: string, routineId: string) {
    const [link] = await linkedRoutineSchedules(this.pool, routineId);
    if (!link) return undefined;
    if (link.org_id !== orgId || link.agent_id !== agentId) throw ApiError.notFound("no such routine");
    if (link.user_id !== userId) throw ApiError.forbidden("Only the schedule creator can act on its kagent schedule");
    return link;
  }

  async triggerRoutine(orgId: string, userId: string, agentId: string, routineId: string, key?: string) {
    const link = await this.ownedSchedule(orgId, userId, agentId, routineId);
    if (!link) throw ApiError.notFound("no such kagent schedule");
    const { token, principal: owner } = await this.admissionFor(orgId, userId);
    const requestId = key ? createHash("sha256").update(JSON.stringify([link.schedule_id, key])).digest("hex") : randomUUID();
    const response = await this.request<{ execution?: Execution }>("TriggerScheduledRun", token, {
      scheduledRunId: link.schedule_id, requestId,
    }).catch((error: unknown) => this.scheduleActionError(error));
    const execution = response?.execution;
    if (!execution) throw ApiError.notFound("no such kagent schedule");
    const created = date(execution.createdAt);
    if (!created || !isUuid(execution.id) || execution.creator !== owner || execution.scheduledRunId !== link.schedule_id) {
      throw new ApiError(502, "schedule_unavailable", "Could not verify the kagent execution");
    }
    return this.deps.agents.runs.projectTriggeredRun(link, execution.id, created);
  }

  async migrateRoutine(orgId: string, userId: string, agentId: string, routineId: string) {
    const existing = await getRoutine(this.pool, agentId, routineId);
    if (existing.schedule_managed_by === "kagent") return existing;
    if (existing.kind !== "cron" || !existing.schedule) {
      throw ApiError.badRequest("Only recurring cron Routines can be migrated to kagent");
    }
    const [row] = await unlinkedRecurringRoutines(this.pool, orgId, userId, routineId);
    if (!row || row.agent_id !== agentId) {
      throw ApiError.forbidden("Only the routine creator can migrate this schedule to kagent");
    }
    const target = this.config.agents.get(row.agent_id) ?? (row.personal ? this.config.personalAgent : undefined);
    if (!target) throw ApiError.conflict("agent_not_configured", "This Agent has no kagent mapping");
    const [namespace, name] = target.split("/");
    const { token, principal: owner } = await this.admissionFor(orgId, userId);
    const requestId = createHash("sha256").update(JSON.stringify(["migrate-routine", row.id])).digest("hex");
    const response = await this.request<ScheduleResponse>("CreateScheduledRun", token, {
      requestId,
      agent: { namespace, name },
      config: {
        name: row.name,
        prompt: row.prompt,
        schedule: row.schedule,
        timeZone: row.timezone,
        paused: !row.enabled,
      },
    }).catch((error: unknown) => this.scheduleActionError(error));
    const upstream = response?.scheduledRun;
    if (!upstream?.config || !isUuid(upstream.id) || upstream.creator !== owner ||
      upstream.deletedAt || upstream.agent?.namespace !== namespace || upstream.agent?.name !== name) {
      throw new ApiError(502, "schedule_unavailable", "Could not confirm schedule migration with kagent");
    }
    const paused = upstream.config.paused;
    const nextRunAt = paused ? null : date(upstream.nextExecutionTime);
    const linked = await linkRoutineSchedule(this.pool, row.id, row.agent_id, upstream.id, paused, nextRunAt);
    return linked ?? getRoutine(this.pool, agentId, routineId);
  }

  async migrateUserRoutines(orgId: string, userId: string): Promise<number> {
    if (!this.deps.oidc) return 0;
    const candidates = await unlinkedRecurringRoutines(this.pool, orgId, userId);
    let migrated = 0;
    for (const row of candidates) {
      const target = this.config.agents.get(row.agent_id) ?? (row.personal ? this.config.personalAgent : undefined);
      if (!target) continue;
      try {
        await this.migrateRoutine(orgId, userId, row.agent_id, row.id);
        migrated++;
      } catch (err: unknown) {
        this.log.warn({ err, routineId: row.id, userId }, "kagent Routine auto-migration skipped");
      }
    }
    return migrated;
  }

  async deleteRoutine(orgId: string, userId: string, agentId: string, routineId: string): Promise<boolean> {
    const link = await this.ownedSchedule(orgId, userId, agentId, routineId);
    if (!link) return false;
    const { token, principal: owner } = await this.admissionFor(orgId, userId);
    const response = await this.request<ScheduleResponse>("DeleteScheduledRun", token, {
      scheduledRunId: link.schedule_id,
    }).catch((error: unknown) => this.scheduleActionError(error));
    const schedule = response?.scheduledRun;
    if (!schedule) throw ApiError.notFound("no such kagent schedule");
    const deleted = date(schedule.deletedAt);
    if (!deleted || schedule.id !== link.schedule_id || schedule.creator !== owner) {
      throw new ApiError(502, "schedule_unavailable", "Could not verify deletion in kagent");
    }
    await projectRoutineSchedule(this.pool, link, true, null, schedule.config, deleted);
    return true;
  }

  private scheduleActionError(error: unknown): never {
    const code = (error as { code?: unknown })?.code;
    if (code === status.UNAUTHENTICATED) throw ApiError.unauthorized("Session authentication expired; please sign in again");
    if (code === status.PERMISSION_DENIED) throw ApiError.forbidden("kagent denied schedule access");
    if (code === status.FAILED_PRECONDITION || code === status.ALREADY_EXISTS) {
      throw ApiError.conflict("schedule_conflict", "kagent rejected the schedule action");
    }
    this.log.warn({ grpcStatus: code }, "kagent schedule action unavailable");
    throw new ApiError(502, "schedule_unavailable", "Could not confirm the schedule action with kagent");
  }

  private async refreshOne(link: LinkedRoutineSchedule): Promise<void> {
    const { token, principal: owner } = await this.admissionFor(link.org_id, link.user_id);
    const response = await this.request<ScheduleResponse>("GetScheduledRun", token, { scheduledRunId: link.schedule_id });
    if (response === null) {
      await projectRoutineSchedule(this.pool, link, true, null);
      return;
    }
    const schedule = response.scheduledRun;
    if (!schedule?.config || schedule.id !== link.schedule_id || schedule.creator !== owner) {
      throw new Error("Unexpected kagent Scheduled Run owner or identifier");
    }
    const paused = schedule.config.paused || Boolean(schedule.deletedAt);
    await projectRoutineSchedule(this.pool, link, paused, paused ? null : date(schedule.nextExecutionTime), schedule.config, date(schedule.deletedAt));
    const expected = this.config.agents.get(link.agent_id) ?? (link.personal ? this.config.personalAgent : undefined);
    if (schedule.agent && `${schedule.agent.namespace}/${schedule.agent.name}` === expected) {
      await this.projectExecutions(link, token, owner, schedule.agent);
    }
  }

  private async projectExecutions(link: LinkedRoutineSchedule, token: string, owner: string, agent: { namespace: string; name: string }): Promise<void> {
    let pageToken = "";
    const seen = new Set<string>();
    do {
      if (seen.has(pageToken)) throw new Error("kagent repeated an execution page");
      seen.add(pageToken);
      const page = await this.request<ExecutionPage>("ListScheduledRunExecutions", token, {
        scheduledRunId: link.schedule_id, page: { limit: 50, pageToken },
      });
      if (!page) return;
      const terminal = page.executions.filter((execution) =>
        [3, 4, 5].includes(execution.state) && isUuid(execution.id)
          && execution.scheduledRunId === link.schedule_id && execution.creator === owner);
      const known = await this.deps.agents.runs.projectedScheduledRunIds(terminal.map(({ id }) => id));
      for (const execution of terminal.reverse()) {
        if (known.has(execution.id)) continue;
        await this.projectExecution(link, token, agent, execution).catch((err: unknown) => {
          this.log.warn({ err, routineId: link.id, executionId: execution.id }, "kagent execution projection interrupted");
        });
      }
      pageToken = page.page?.nextPageToken ?? "";
    } while (pageToken);
  }

  private async projectExecution(
    link: LinkedRoutineSchedule, token: string, agent: { namespace: string; name: string }, execution: Execution,
  ): Promise<void> {
    const created = date(execution.createdAt);
    const completed = date(execution.completedAt);
    if (!created || !completed) return;
    const member = await this.deps.identity.getUser(link.user_id);
    if (member.org_id !== link.org_id) return;
    const access = await this.deps.agents.requireAccess(member, link.agent_id, "use");
    if (access.agent.status !== "active") return;
    const succeeded = execution.state === 3;
    let result = "";
    let usage: ReturnType<typeof taskUsage>;
    if (succeeded) {
      if (!isUuid(execution.taskId) || !isUuid(execution.sessionId)) return;
      const client = new Kagent(this.config.url, agent.namespace, agent.name, () => Promise.resolve(token));
      const task = await client.task(execution.taskId, AbortSignal.timeout(8_000));
      if (task.contextId !== execution.sessionId || task.id !== execution.taskId || task.status.state !== "TASK_STATE_COMPLETED") {
        throw new Error("kagent execution Task did not match");
      }
      result = task.artifacts?.map(({ parts }) => answerText(parts)).join("") ?? "";
      usage = taskUsage(task.metadata);
    }
    const scheduled = date(execution.scheduledTime);
    await this.deps.agents.runs.projectScheduledRun(this.deps.chats, this.deps.threads, link, {
      id: execution.id, created, completed, scheduled: scheduled ?? created,
      trigger: scheduled ? "routine" : "manual", succeeded, prompt: execution.prompt, result,
      error: succeeded ? "" : execution.failureReason.slice(0, 1_000) || "Scheduled run failed",
      usage,
    });
  }
}
