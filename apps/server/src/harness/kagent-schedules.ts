import { Client, credentials, Metadata, status } from "@grpc/grpc-js";
import type { Logger } from "pino";
import protobuf from "protobufjs";
import {
  linkedRoutineSchedules, projectRoutineSchedule, type LinkedRoutineSchedule,
} from "../agents/store/routines.js";
import type { AgentStore } from "../agents/store.js";
import type { KagentConfig } from "../config.js";
import type { ChatsCtx, IdentityCtx } from "../platform/route-contexts.js";
import { isUuid } from "../platform/time.js";
import { Kagent, taskUsage } from "./kagent.js";
import type { PlatformPool } from "../platform/db.js";

const service = "/kagent.api.v1.ScheduledRunService/";
const schema = protobuf.parse(`
  syntax = "proto3";
  message GetScheduledRunRequest { string scheduled_run_id = 1; }
  message Timestamp { int64 seconds = 1; int32 nanos = 2; }
  message ResourceReference { string namespace = 1; string name = 2; }
  message ScheduledRunConfig { bool paused = 5; }
  message ScheduledRun {
    string id = 1;
    string creator = 2;
    ScheduledRunConfig config = 5;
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
    config?: { paused: boolean };
    nextExecutionTime?: Timestamp;
    agent?: { namespace: string; name: string };
    deletedAt?: object;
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

/** Samples the upstream status for Guild's Routine feed. It never creates,
 * starts or retries an execution. */
export class KagentSchedules {
  private readonly client: Client;
  private timer?: NodeJS.Timeout;
  private pending?: Promise<void>;

  constructor(
    private readonly config: KagentConfig,
    private readonly pool: PlatformPool,
    private readonly log: Logger,
    private readonly deps: Pick<ChatsCtx, "chats" | "threads"> & Pick<IdentityCtx, "identity">
      & { agents: Pick<AgentStore, "requireAccess" | "runs"> },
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

  private read<T>(method: "GetScheduledRun" | "ListScheduledRunExecutions", owner: string, payload: object): Promise<T | null> {
    const md = new Metadata();
    md.set("x-user-id", owner);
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

  private async refreshOne(link: LinkedRoutineSchedule): Promise<void> {
    const owner = `${link.org_id}:${link.user_id}`;
    const response = await this.read<ScheduleResponse>("GetScheduledRun", owner, { scheduledRunId: link.schedule_id });
    if (response === null) {
      await projectRoutineSchedule(this.pool, link, true, null);
      return;
    }
    const schedule = response.scheduledRun;
    if (!schedule?.config || schedule.id !== link.schedule_id || schedule.creator !== owner) {
      throw new Error("Unexpected kagent Scheduled Run owner or identifier");
    }
    const paused = schedule.config.paused || Boolean(schedule.deletedAt);
    await projectRoutineSchedule(this.pool, link, paused, paused ? null : date(schedule.nextExecutionTime));
    const expected = this.config.agents.get(link.agent_id) ?? (link.personal ? this.config.personalAgent : undefined);
    if (schedule.agent && `${schedule.agent.namespace}/${schedule.agent.name}` === expected) {
      await this.projectExecutions(link, owner, schedule.agent);
    }
  }

  private async projectExecutions(link: LinkedRoutineSchedule, owner: string, agent: { namespace: string; name: string }): Promise<void> {
    let pageToken = "";
    const seen = new Set<string>();
    do {
      if (seen.has(pageToken)) throw new Error("kagent repeated an execution page");
      seen.add(pageToken);
      const page = await this.read<ExecutionPage>("ListScheduledRunExecutions", owner, {
        scheduledRunId: link.schedule_id, page: { limit: 50, pageToken },
      });
      if (!page) return;
      const terminal = page.executions.filter((execution) =>
        [3, 4, 5].includes(execution.state) && isUuid(execution.id)
          && execution.scheduledRunId === link.schedule_id && execution.creator === owner);
      const known = await this.deps.agents.runs.projectedScheduledRunIds(terminal.map(({ id }) => id));
      for (const execution of terminal.reverse()) {
        if (known.has(execution.id)) continue;
        await this.projectExecution(link, owner, agent, execution).catch((err: unknown) => {
          this.log.warn({ err, routineId: link.id, executionId: execution.id }, "kagent execution projection interrupted");
        });
      }
      pageToken = page.page?.nextPageToken ?? "";
    } while (pageToken);
  }

  private async projectExecution(
    link: LinkedRoutineSchedule, owner: string, agent: { namespace: string; name: string }, execution: Execution,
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
      const client = new Kagent(this.config.url, agent.namespace, agent.name, owner);
      const task = await client.task(execution.taskId, AbortSignal.timeout(8_000));
      if (task.contextId !== execution.sessionId || task.id !== execution.taskId || task.status.state !== "TASK_STATE_COMPLETED") {
        throw new Error("kagent execution Task did not match");
      }
      result = task.artifacts?.flatMap(({ parts }) => parts.map(({ text }) => text ?? "")).join("") ?? "";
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
