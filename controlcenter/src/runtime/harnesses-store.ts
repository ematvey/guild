// Registered Substrate Harnesses pushed live to Control Center admins via the
// `harnesses` WebSocket frame on connect, reconnect, role change, and whenever
// harnesses or their discovered capabilities change.

import type { HarnessRow } from "@guild/wire/rest";
import { registerSessionReset } from "../../../client/src/lib/session-reset";
import { createStore } from "../../../client/src/lib/store";

export interface HarnessesState {
  harnesses: HarnessRow[];
  loaded: boolean;
}

const INITIAL: HarnessesState = {
  harnesses: [],
  loaded: false,
};

const store = createStore<HarnessesState>(INITIAL);

export const applyHarnesses = (harnesses: HarnessRow[]): void => {
  store.set({ harnesses: Array.isArray(harnesses) ? harnesses : [], loaded: true });
};

export const resetHarnesses = (): void => {
  store.set(INITIAL);
};

registerSessionReset(resetHarnesses);

export const useHarnesses = () => store.use();
