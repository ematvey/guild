// Upstream OIDC/SAML identity providers and SCIM 2.0 bearer token metadata
// pushed live to Control Center admins via the `admin_identity` WebSocket frame
// on connect, reconnect, role change, and whenever identity providers or SCIM
// tokens change.

import type { NativeDirectory } from "@guild/wire/types";
import type { AdminAuthProviderRow, AdminSCIMTokenRow } from "@guild/wire/rest";
import { registerSessionReset } from "../../../lib/session-reset";
import { createStore } from "../../../lib/store";
import type { AuthProvider, SCIMToken } from "./identity-api";

export interface AdminIdentityState {
  directory?: NativeDirectory | undefined;
  providers: AuthProvider[];
  scimTokens: SCIMToken[];
  scimBaseUrl: string;
  loaded: boolean;
  fromSocket: boolean;
}

const INITIAL: AdminIdentityState = {
  providers: [],
  scimTokens: [],
  scimBaseUrl: "",
  loaded: false,
  fromSocket: false,
};

const store = createStore<AdminIdentityState>(INITIAL);

export const applyAdminIdentity = (
  providers: AdminAuthProviderRow[],
  scimTokens: AdminSCIMTokenRow[],
  scimBaseUrl = "",
  directory?: NativeDirectory,
): void => {
  store.set({
    directory,
    providers: Array.isArray(providers) ? (providers as unknown as AuthProvider[]) : [],
    scimTokens: Array.isArray(scimTokens) ? (scimTokens as unknown as SCIMToken[]) : [],
    scimBaseUrl: typeof scimBaseUrl === "string" ? scimBaseUrl : "",
    loaded: true,
    fromSocket: true,
  });
};

export const resetAdminIdentity = (): void => {
  store.set(INITIAL);
};

registerSessionReset(resetAdminIdentity);

export const getAdminIdentity = (): AdminIdentityState => store.get();

export const useAdminIdentity = () => store.use();
