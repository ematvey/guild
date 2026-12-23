// Organization integrations (including shared connections, priority order, Member Auth,
// tool curation, and probe status) pushed live to Control Center admins via the
// `admin_integrations` WebSocket frame on connect, reconnect, role change, and whenever
// integration or shared-connection state changes.

import type { AdminIntegrationRow } from "@guild/wire/rest";
import { registerSessionReset } from "../../../lib/session-reset";
import { createStore } from "../../../lib/store";
import type { IntegrationRow, OrgComplianceResponse } from "./gateway-api";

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

export interface AdminComplianceState {
  compliance: OrgComplianceResponse | null;
  loaded: boolean;
}

const INITIAL_COMPLIANCE: AdminComplianceState = {
  compliance: null,
  loaded: false,
};

const complianceStore = createStore<AdminComplianceState>(INITIAL_COMPLIANCE);

export const applyAdminCompliance = (raw: Record<string, unknown>): void => {
  const isSnapshot = raw && typeof raw === "object" && Array.isArray(raw.integrations);
  complianceStore.set({
    compliance: isSnapshot ? (raw as unknown as OrgComplianceResponse) : null,
    loaded: true,
  });
};

export const resetAdminCompliance = (): void => {
  complianceStore.set(INITIAL_COMPLIANCE);
};

registerSessionReset(resetAdminCompliance);

export const useAdminCompliance = () => complianceStore.use();
