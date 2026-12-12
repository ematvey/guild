import { request } from "../../../client/src/lib/api/request";

export type AuthProtocol = "oidc" | "saml";
export type AuthProviderSource = "db" | "env";

export interface OIDCProviderConfig {
  issuer?: string;
  client_id?: string;
  scopes?: string;
  groups_claim?: string;
  roles_claim?: string;
  admin_role?: string;
  email_claim?: string;
  name_claim?: string;
  picture_claim?: string;
  jwks_url?: string;
  auto_redirect?: boolean;
}

export interface SAMLProviderConfig {
  idp_entity_id?: string;
  idp_sso_url?: string;
  idp_certificate_pem?: string;
  sp_entity_id?: string;
  name_id_format?: string;
  want_assertions_signed?: boolean;
  email_attr?: string;
  name_attr?: string;
  given_name_attr?: string;
  family_name_attr?: string;
  picture_attr?: string;
  groups_attr?: string;
  roles_attr?: string;
  admin_role?: string;
  title_attr?: string;
  department_attr?: string;
}

export type RawAuthProviderConfig =
  | OIDCProviderConfig
  | SAMLProviderConfig
  | {
      oidc?: OIDCProviderConfig;
      saml?: SAMLProviderConfig;
    };

export interface AuthProvider {
  id: string;
  org_id: string;
  slug: string;
  name: string;
  protocol: AuthProtocol;
  enabled: boolean;
  is_default: boolean;
  source: AuthProviderSource;
  config: RawAuthProviderConfig;
  has_secret: boolean;
  created_at: string;
  updated_at: string;
}

export interface AuthProviderInput {
  slug: string;
  name: string;
  protocol: AuthProtocol;
  enabled?: boolean;
  is_default?: boolean;
  config: OIDCProviderConfig | SAMLProviderConfig;
  client_secret?: string;
}

export interface AuthProviderTestResult {
  ok: boolean;
  protocol: string;
  message: string;
  details?: Record<string, unknown>;
}

export interface SCIMToken {
  id: string;
  org_id: string;
  name: string;
  token_prefix: string;
  created_by?: string | null;
  last_used_at?: string | null;
  expires_at?: string | null;
  revoked_at?: string | null;
  created_at: string;
}

export interface CreatedSCIMToken extends SCIMToken {
  token: string;
}

export interface SCIMTokensResponse {
  tokens: SCIMToken[];
  scim_base_url: string;
}

export interface CreateSCIMTokenInput {
  name: string;
  expires_in_days?: number;
}

export interface CreateSCIMTokenResponse {
  token: CreatedSCIMToken;
  scim_base_url: string;
}

export function extractOidcConfig(config: RawAuthProviderConfig | undefined | null): OIDCProviderConfig {
  if (!config || typeof config !== "object") return {};
  if ("oidc" in config && config.oidc && typeof config.oidc === "object") {
    return config.oidc;
  }
  return config as OIDCProviderConfig;
}

export function extractSamlConfig(config: RawAuthProviderConfig | undefined | null): SAMLProviderConfig {
  if (!config || typeof config !== "object") return {};
  if ("saml" in config && config.saml && typeof config.saml === "object") {
    return config.saml;
  }
  return config as SAMLProviderConfig;
}

export function listAuthProviders(): Promise<{ providers: AuthProvider[] }> {
  return request<{ providers: AuthProvider[] }>("GET", "/api/v1/admin/auth/providers");
}

export function createAuthProvider(input: AuthProviderInput): Promise<{ provider: AuthProvider }> {
  return request<{ provider: AuthProvider }>("POST", "/api/v1/admin/auth/providers", input);
}

export function updateAuthProvider(id: string, input: AuthProviderInput): Promise<{ provider: AuthProvider }> {
  return request<{ provider: AuthProvider }>("PUT", `/api/v1/admin/auth/providers/${encodeURIComponent(id)}`, input);
}

export function deleteAuthProvider(id: string): Promise<void> {
  return request<void>("DELETE", `/api/v1/admin/auth/providers/${encodeURIComponent(id)}`);
}

export function testAuthProvider(id: string): Promise<AuthProviderTestResult> {
  return request<AuthProviderTestResult>("POST", `/api/v1/admin/auth/providers/${encodeURIComponent(id)}/test`);
}

export function listSCIMTokens(): Promise<SCIMTokensResponse> {
  return request<SCIMTokensResponse>("GET", "/api/v1/admin/scim/tokens");
}

export function createSCIMToken(input: CreateSCIMTokenInput): Promise<CreateSCIMTokenResponse> {
  return request<CreateSCIMTokenResponse>("POST", "/api/v1/admin/scim/tokens", input);
}

export function revokeSCIMToken(id: string): Promise<{ ok: boolean }> {
  return request<{ ok: boolean }>("DELETE", `/api/v1/admin/scim/tokens/${encodeURIComponent(id)}`);
}
