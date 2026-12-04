import type { PlatformPool } from "../platform/db.js";
import type { GuildRuntime } from "../harness/runtime.js";
import type { Agent, AgentRoutine, AgentRun } from "./types.js";
import type { AgentStore } from "./store.js";
import type { ThreadStore } from "../platform/store/thread.js";
import { ApiError } from "../platform/errors.js";
import { IdentityStore, type UserRow } from "../platform/store/identity.js";
import { startThreadRun, ThreadRunRefused, ThreadRunSubmitFailed } from "./thread-run.js";
import { createOccurrence } from "./routines.js";
import { claimOccurrence, deleteOtherPending, failClaim, linkOccurrenceRun } from "./store/occurrences.js";

/** Runs a routine immediately, outside the tick loop. Manual runs are real
 *  occurrences, so they share the hidden thread and run-history shape. */
export async function runRoutineNow(
  deps: { pool: PlatformPool; store: AgentStore; threads: ThreadStore; runtime: Pick<GuildRuntime, "submitTurn"> },
  agent: Agent,
  routine: AgentRoutine,
): Promise<{ run: AgentRun; chat_id: string }> {
  if (agent.status !== "active") throw new Error("agent is not active");
  const userId = routine.created_by_user_id ?? agent.owner_user_id;
  const requester = await routineRequester(deps.pool, routine.created_by_user_id).catch((error: unknown) => {
    if (error instanceof ThreadRunRefused) throw refusalError(error);
    throw error;
  });
  const now = new Date();
  const occurrence = await createOccurrence(deps.pool, routine.id, now);
  if (!await claimOccurrence(deps.pool, occurrence.id)) {
    throw ApiError.conflict("routine_occurrence_claimed", "This Routine occurrence has already started");
  }
  const title = `${routine.name} — ${now.toISOString()}`;
  try {
    if (routine.kind === "once") await deleteOtherPending(deps.pool, routine.id, occurrence.id);
    const thread = await deps.store.threads.createThread(agent.id, userId, title, "routine");
    const { run } = await startThreadRun(deps, {
      agentId: agent.id,
      thread,
      requester,
      content: routine.prompt,
      failureCode: "routine_submit_failed",
      run: {
        user_id: userId,
        routine_id: routine.id,
        trigger: "manual",
        summary: routine.name,
      },
      onRunCreated: async (run) => {
        await linkOccurrenceRun(deps.pool, occurrence.id, run.id);
      },
    });
    return { run, chat_id: thread.chat_id };
  } catch (error) {
    await failClaim(deps.pool, occurrence.id, error instanceof Error ? error.message : String(error)).catch(() => {});
    if (error instanceof ThreadRunRefused) throw refusalError(error);
    throw error instanceof ThreadRunSubmitFailed ? (error.cause ?? error) : error;
  }
}

/** The user a routine runs for: its creator, who must still be able to use
 *  the agent. A routine with no recorded creator runs as the agent's owner,
 *  whose access the agent itself implies. A creator who no longer exists
 *  is refused like one who lost access. */
async function routineRequester(pool: PlatformPool, creatorId: string | null): Promise<UserRow | undefined> {
  if (creatorId === null) return undefined;
  try {
    return await new IdentityStore(pool).getUser(creatorId);
  } catch (error) {
    if (error instanceof ApiError && error.status === 404) {
      throw new ThreadRunRefused("forbidden", "the routine's creator no longer exists");
    }
    throw error;
  }
}

function refusalError(error: ThreadRunRefused): ApiError {
  return error.code === "forbidden" ? ApiError.forbidden(error.message) : ApiError.conflict(error.code, error.message);
}
