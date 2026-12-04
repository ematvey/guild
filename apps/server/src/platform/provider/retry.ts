// One provider answer, and its bounded retry. The retry covers everything
// up to the first frame: a refused connection, a non-2xx status, and a 200
// that closes, times out, or reports an error before it produced a frame
// are all repeated, because the client saw nothing yet. A failure after the
// first frame is never repeated: the answer already reached the client.

import { ProviderError, retryAfterMs } from "./types.js";

/** Attempts per provider call, the first one included. */
export const PROVIDER_ATTEMPTS = 3;
/** First backoff step; each later step doubles it. */
export const PROVIDER_RETRY_BASE_MS = 300;
/** Ceiling on the computed backoff step. */
export const PROVIDER_RETRY_MAX_DELAY_MS = 2_000;
/** Ceiling on a provider-requested wait (Retry-After). A longer request
 *  ends the call instead of starting an attempt under an active cooldown. */
export const PROVIDER_RETRY_MAX_WAIT_MS = 10_000;

export interface ProviderRetryPolicy {
  attempts: number;
  baseDelayMs: number;
  maxDelayMs: number;
  maxWaitMs: number;
  sleep(ms: number): Promise<void>;
}

const defaultPolicy: ProviderRetryPolicy = {
  attempts: PROVIDER_ATTEMPTS,
  baseDelayMs: PROVIDER_RETRY_BASE_MS,
  maxDelayMs: PROVIDER_RETRY_MAX_DELAY_MS,
  maxWaitMs: PROVIDER_RETRY_MAX_WAIT_MS,
  sleep: (ms) => new Promise((resolve) => setTimeout(resolve, ms)),
};

/** Runs `attempt` until it answers or a non-transient failure ends the
 *  call. A transient failure is retried with exponential backoff; a
 *  provider-requested Retry-After wins over the computed step, and a request
 *  longer than `maxWaitMs` ends the call at once. */
export async function withProviderRetry<T>(
  attempt: () => Promise<T>,
  policy: Partial<ProviderRetryPolicy> = {},
): Promise<T> {
  const p = { ...defaultPolicy, ...policy };
  for (let n = 1; ; n += 1) {
    try {
      return await attempt();
    } catch (error) {
      const retryable = error instanceof ProviderError && error.transient;
      if (!retryable || n >= p.attempts) throw error;
      const requested = (error as ProviderError).retryAfterMs;
      if (requested !== null && requested > p.maxWaitMs) throw error;
      const wait = requested ?? Math.min(p.baseDelayMs * 2 ** (n - 1), p.maxDelayMs);
      await p.sleep(wait);
    }
  }
}

/** Opens the provider's answer: the POST with its retry, a non-2xx answer as
 *  a classified ProviderError, and a transport failure as a transient one.
 *  `frames` turns the response into the provider's frame stream; its first
 *  frame is read inside the attempt, so an answer that dies before it is
 *  retried. A caller that retries this call itself asks for one attempt. */
export async function providerAnswer<T>(
  url: string,
  init: RequestInit,
  frames: (res: Response) => AsyncIterable<T>,
  attempts: number = PROVIDER_ATTEMPTS,
): Promise<AsyncIterable<T>> {
  return withProviderRetry(
    async () => {
      const res = await open(url, init);
      const source = frames(res)[Symbol.asyncIterator]();
      let first: IteratorResult<T>;
      try {
        first = await source.next();
      } catch (error) {
        await close(source);
        throw beforeFirstFrame(error, res);
      }
      if (first.done === true) {
        await close(source);
        throw beforeFirstFrame(new Error("the answer ended before its first frame"), res);
      }
      if (first.value instanceof ProviderError) {
        await close(source);
        throw beforeFirstFrame(first.value, res);
      }
      return replay(source, first.value);
    },
    { attempts },
  );
}

/** The POST of one attempt, with a transport failure as a transient class. */
async function open(url: string, init: RequestInit): Promise<Response> {
  let res: Response;
  try {
    res = await fetch(url, init);
  } catch (error) {
    throw new ProviderError("stream", "provider stream failed", errorText(error), true);
  }
  if (res.ok) return res;
  const body = await res.text().catch(() => "");
  throw ProviderError.fromStatus(res.status, body, res.headers);
}

/** A failure before the first frame is always repeatable: no client saw any
 *  output. The class and the operator detail are kept, and so is the
 *  provider's Retry-After: an answer can carry it on its 200 headers and
 *  still fail on the first frame. */
function beforeFirstFrame(error: unknown, res: Response): ProviderError {
  const requested = retryAfterMs(res.headers);
  if (error instanceof ProviderError) {
    return new ProviderError(error.kind, error.message, error.detail, true, error.retryAfterMs ?? requested);
  }
  return new ProviderError("stream", "provider stream failed", errorText(error), true, requested);
}

/** Ends an attempt's frame stream. The generator's own finally releases the
 *  reader and cancels the upstream body, so a retry or an early client stop
 *  never leaves the connection open. */
async function close<T>(source: AsyncIterator<T>): Promise<void> {
  try {
    await source.return?.();
  } catch {
    // the attempt is already over
  }
}

/** The first frame read during the attempt, then the rest of the stream. */
async function* replay<T>(source: AsyncIterator<T>, first: T): AsyncIterable<T> {
  try {
    yield first;
    for (;;) {
      const next = await source.next();
      if (next.done === true) return;
      yield next.value;
    }
  } finally {
    await close(source);
  }
}

function errorText(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}
