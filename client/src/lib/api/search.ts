// Federated global search across Guild domains (`GET /api/v1/search`).

import type { GlobalSearchHit, GlobalSearchKind, GlobalSearchResponse } from "@guild/wire/rest";
import { request } from "./request";

export type { GlobalSearchHit, GlobalSearchKind, GlobalSearchResponse };

export interface GlobalSearchOptions {
  types?: readonly GlobalSearchKind[];
  limit?: number;
  signal?: AbortSignal;
}

/** Searches all accessible Guild items via federated `GET /api/v1/search`. */
export async function searchGlobal(query: string, opts: GlobalSearchOptions = {}): Promise<GlobalSearchResponse> {
  const trimmed = query.trim();
  if (trimmed === "") {
    return { query: "", hits: [], counts: {}, truncated: false };
  }
  const params = new URLSearchParams({ q: trimmed });
  if (opts.types && opts.types.length > 0) {
    params.set("types", opts.types.join(","));
  }
  if (opts.limit !== undefined) {
    params.set("limit", String(opts.limit));
  }
  const res = await request<GlobalSearchResponse>(
    "GET",
    `/api/v1/search?${params.toString()}`,
    undefined,
    opts.signal ? { signal: opts.signal } : {},
  );
  return {
    query: res?.query ?? trimmed,
    hits: res?.hits ?? [],
    counts: res?.counts ?? {},
    truncated: Boolean(res?.truncated),
  };
}
