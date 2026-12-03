// One provider attempt, and its bounded retry. Only a failure raised before
// the first frame is repeatable: the caller starts the stream after this
// call returns, so a retry never replays output a client already saw. A
// failure inside the stream (an error frame, a dropped connection mid
// answer) reaches the caller as it is.

import { ProviderError } from "./types.js";

/** Attempts per provider call, the first one included. */
export const PROVIDER_ATTEMPTS = 3;
/** First backoff step; each later step doubles it. */
export const PROVIDER_RETRY_BASE_MS = 300;
/** Ceiling on a provider-requested wait (Retry-After). */
export const PROVIDER_RETRY_MAX_DELAY_MS = 2_000;

export interface ProviderRetryPolicy {
  attempts: number;
  baseDelayMs: number;
  maxDelayMs: number;
  sleep(ms: number): Promise<void>;
}

const defaultPolicy: ProviderRetryPolicy = {
  attempts: PROVIDER_ATTEMPTS,
  baseDelayMs: PROVIDER_RETRY_BASE_MS,
  maxDelayMs: PROVIDER_RETRY_MAX_DELAY_MS,
  sleep: (ms) => new Promise((resolve) => setTimeout(resolve, ms)),
};

/** Runs `attempt` until it answers or a non-transient failure ends the
 *  call. A transient failure is retried with exponential backoff; a
 *  provider-requested Retry-After wins over the computed step. */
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
      const backoff = p.baseDelayMs * 2 ** (n - 1);
      const requested = (error as ProviderError).retryAfterMs;
      await p.sleep(Math.min(requested ?? backoff, p.maxDelayMs));
    }
  }
}

/** Opens the provider's answer stream: the POST with its retry, a non-2xx
 *  answer as a classified ProviderError, and a transport failure as a
 *  transient one. */
export function providerFetch(url: string, init: RequestInit): Promise<Response> {
  return withProviderRetry(async () => {
    let res: Response;
    try {
      res = await fetch(url, init);
    } catch (error) {
      throw new ProviderError("stream", "provider stream failed", errorText(error), true);
    }
    if (!res.ok) {
      const body = await res.text().catch(() => "");
      throw ProviderError.fromStatus(res.status, body, res.headers);
    }
    return res;
  });
}

function errorText(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}
