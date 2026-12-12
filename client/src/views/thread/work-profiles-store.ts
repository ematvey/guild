// Member's authorized Execution Profiles available in Work pickers, driven live
// by the `profiles` WebSocket frame pushed on connect, reconnect, role change,
// and profile create/update/delete.

import type { WorkProfile } from "@guild/wire/rest";
import { createStore } from "../../lib/store";
import { registerSessionReset } from "../../lib/session-reset";

export interface WorkProfilesState {
  profiles: WorkProfile[];
  loaded: boolean;
}

const INITIAL: WorkProfilesState = {
  profiles: [],
  loaded: false,
};

const store = createStore<WorkProfilesState>(INITIAL);

export const applyWorkProfiles = (profiles: WorkProfile[]): void => {
  store.set({ profiles: Array.isArray(profiles) ? profiles : [], loaded: true });
};

export const resetWorkProfiles = (): void => {
  store.set(INITIAL);
};

registerSessionReset(resetWorkProfiles);

export const useWorkProfiles = () => store.use();
