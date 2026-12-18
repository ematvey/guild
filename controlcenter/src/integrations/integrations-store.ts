// Organization integrations (including shared connections, priority order, Member Auth,
// tool curation, and probe status) pushed live to Control Center admins via the
// `admin_integrations` WebSocket frame on connect, reconnect, role change, and whenever
// integration or shared-connection state changes.

import type { AdminIntegrationRow } from "@guild/wire/rest";
import { registerSessionReset } from "../../../client/src/lib/session-reset";
import { createStore } from "../../../client/src/lib/store";
import type { IntegrationRow } from "./gateway-api";

export interface AdminIntegrationsState {
  integrations: IntegrationRow[];
  loaded: boolean;
}

const INITIAL: AdminIntegrationsState = {
  integrations: [],
  loaded: false,
};

const store = createStore<AdminIntegrationsState>(INITIAL);

export const applyAdminIntegrations = (integrations: AdminIntegrationRow[]): void => {
  store.set({
    integrations: Array.isArray(integrations) ? (integrations as unknown as IntegrationRow[]) : [],
    loaded: true,
  });
};

export const resetAdminIntegrations = (): void => {
  store.set(INITIAL);
};

registerSessionReset(resetAdminIntegrations);

export const useAdminIntegrations = () => store.use();
