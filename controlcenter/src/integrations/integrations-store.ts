// Organization integrations (including shared connections, priority order, Member Auth,
// tool curation, and probe status) pushed live to Control Center admins via the
// `admin_integrations` WebSocket frame on connect, reconnect, role change, and whenever
// integration or shared-connection state changes.

import type { AdminIntegrationRow } from "@guild/wire/rest";
import { registerSessionReset } from "../../../client/src/lib/session-reset";
import { createStore } from "../../../client/src/lib/store";
import { normalizeRolePrefix, type IntegrationRow } from "./gateway-api";

export interface AdminIntegrationsState {
  integrations: IntegrationRow[];
  rolePrefix: string;
  loaded: boolean;
}

const INITIAL: AdminIntegrationsState = {
  integrations: [],
  rolePrefix: "mcp:",
  loaded: false,
};

const store = createStore<AdminIntegrationsState>(INITIAL);

export const applyAdminIntegrations = (integrations: AdminIntegrationRow[], rolePrefix?: string): void => {
  store.set({
    integrations: Array.isArray(integrations) ? (integrations as unknown as IntegrationRow[]) : [],
    rolePrefix: normalizeRolePrefix(rolePrefix),
    loaded: true,
  });
};

export const resetAdminIntegrations = (): void => {
  store.set(INITIAL);
};

registerSessionReset(resetAdminIntegrations);

export const useAdminIntegrations = () => store.use();
