import { Client, credentials, Metadata, status } from "@grpc/grpc-js";
import type { Logger } from "pino";
import protobuf from "protobufjs";
import {
  linkedRoutineSchedules, projectRoutineSchedule, type LinkedRoutineSchedule,
} from "../agents/store/routines.js";
import type { PlatformPool } from "../platform/db.js";

const method = "/kagent.api.v1.ScheduledRunService/GetScheduledRun";
const schema = protobuf.parse(`
  syntax = "proto3";
  message GetScheduledRunRequest { string scheduled_run_id = 1; }
  message Timestamp { int64 seconds = 1; int32 nanos = 2; }
  message ScheduledRunConfig { bool paused = 5; }
  message ScheduledRun {
    string id = 1;
    string creator = 2;
    ScheduledRunConfig config = 5;
    Timestamp next_execution_time = 7;
    Timestamp deleted_at = 10;
  }
  message GetScheduledRunResponse { ScheduledRun scheduled_run = 1; }
`).root;
const requestType = schema.lookupType("GetScheduledRunRequest");
const responseType = schema.lookupType("GetScheduledRunResponse");

interface ScheduleResponse {
  scheduledRun?: {
    id: string;
    creator: string;
    config?: { paused: boolean };
    nextExecutionTime?: { seconds: number; nanos: number };
    deletedAt?: object;
  };
}

/** Samples the upstream status for Guild's Routine feed. It never creates,
 * starts or retries an execution. */
export class KagentSchedules {
  private readonly client: Client;
  private timer?: NodeJS.Timeout;
  private pending?: Promise<void>;

  constructor(
    controllerUrl: string,
    private readonly pool: PlatformPool,
    private readonly log: Logger,
  ) {
    const url = new URL(controllerUrl);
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

  private async refreshOne(link: LinkedRoutineSchedule): Promise<void> {
    const owner = `${link.org_id}:${link.user_id}`;
    const md = new Metadata();
    md.set("x-user-id", owner);
    const response = await new Promise<ScheduleResponse | null>((resolve, reject) => {
      this.client.makeUnaryRequest<{ scheduledRunId: string }, ScheduleResponse>(
        method, (payload) => Buffer.from(requestType.encode(payload).finish()),
        (bytes) => responseType.toObject(responseType.decode(bytes), { longs: Number, defaults: true }) as ScheduleResponse,
        { scheduledRunId: link.schedule_id }, md, { deadline: Date.now() + 4_000 },
        (err, value) => err ? (err.code === status.NOT_FOUND ? resolve(null) : reject(err)) : resolve(value ?? null),
      );
    });
    if (response === null) {
      await projectRoutineSchedule(this.pool, link, true, null);
      return;
    }
    const schedule = response.scheduledRun;
    if (!schedule?.config || schedule.id !== link.schedule_id || schedule.creator !== owner) {
      throw new Error("Unexpected kagent Scheduled Run owner or identifier");
    }
    const paused = schedule.config.paused || Boolean(schedule.deletedAt);
    const timestamp = schedule.nextExecutionTime;
    const next = !paused && timestamp ? new Date(timestamp.seconds * 1_000 + timestamp.nanos / 1_000_000) : null;
    await projectRoutineSchedule(this.pool, link, paused, next);
  }
}
