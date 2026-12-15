// Sanitized Hosted LLM Gateway upstream providers and model routes pushed live to
// Control Center admins via the `admin_llm_config` WebSocket frame on connect,
// reconnect, role change, and whenever providers or model routes change.

import type { AdminLLMModelRouteRow, AdminLLMProviderRow } from "@guild/wire/rest";
import { registerSessionReset } from "../../../client/src/lib/session-reset";
import { createStore } from "../../../client/src/lib/store";
import type { LLMModelRouteRow, LLMProviderRow } from "./gateway-api";

export interface AdminLLMConfigState {
  providers: LLMProviderRow[];
  routes: LLMModelRouteRow[];
  loaded: boolean;
}

const INITIAL: AdminLLMConfigState = {
  providers: [],
  routes: [],
  loaded: false,
};

const store = createStore<AdminLLMConfigState>(INITIAL);

export const applyAdminLLMConfig = (providers: AdminLLMProviderRow[], routes: AdminLLMModelRouteRow[]): void => {
  store.set({
    providers: Array.isArray(providers) ? (providers as unknown as LLMProviderRow[]) : [],
    routes: Array.isArray(routes) ? (routes as unknown as LLMModelRouteRow[]) : [],
    loaded: true,
  });
};

export const resetAdminLLMConfig = (): void => {
  store.set(INITIAL);
};

registerSessionReset(resetAdminLLMConfig);

export const getAdminLLMConfig = (): AdminLLMConfigState => store.get();

export const useAdminLLMConfig = () => store.use();
