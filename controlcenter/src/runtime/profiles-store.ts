// Organization Execution Profiles pushed live to Control Center admins via the
// `admin_profiles` WebSocket frame on connect, reconnect, role change, and whenever
// organization profiles change.

import type { AdminProfileRow } from "@guild/wire/rest";
import { registerSessionReset } from "../../../client/src/lib/session-reset";
import { createStore } from "../../../client/src/lib/store";
import type { ProfileRow } from "./runtime-api";

export interface AdminProfilesState {
  profiles: ProfileRow[];
  loaded: boolean;
}

const INITIAL: AdminProfilesState = {
  profiles: [],
  loaded: false,
};

const store = createStore<AdminProfilesState>(INITIAL);

export const applyAdminProfiles = (profiles: AdminProfileRow[]): void => {
  store.set({
    profiles: Array.isArray(profiles) ? (profiles as unknown as ProfileRow[]) : [],
    loaded: true,
  });
};

export const resetAdminProfiles = (): void => {
  store.set(INITIAL);
};

registerSessionReset(resetAdminProfiles);

export const useAdminProfiles = () => store.use();
