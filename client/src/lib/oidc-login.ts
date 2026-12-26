import { clientApiPath } from "./session";

const NONCE_KEY = "guild.oidc.nonce";
const SIGNED_OUT_KEY = "guild.sso.signed_out";
type LoginStorage = Pick<Storage, "getItem" | "setItem" | "removeItem">;

export type OidcLoginPrompt = "select_account" | "login";

export interface BeginLoginOptions {
  prompt?: OidcLoginPrompt;
}

export interface PublicAuthProvider {
  id: string;
  slug: string;
  name: string;
  protocol: "oidc" | "saml" | string;
  is_default?: boolean;
  auto_redirect?: boolean;
  login_url?: string;
  metadata_url?: string;
}

/** Records an explicit sign-out so the login screen does not immediately bounce back into SSO. */
export function markSignedOut(storage: LoginStorage = sessionStorage): void {
  try {
    storage.setItem(SIGNED_OUT_KEY, "1");
  } catch {
    /* private mode or restricted storage */
  }
}

/** Reads whether the user explicitly signed out in this tab. */
export function consumeSignedOut(storage: LoginStorage = sessionStorage): boolean {
  try {
    return storage.getItem(SIGNED_OUT_KEY) === "1";
  } catch {
    return false;
  }
}

/** Reads whether the IdP redirected back with `?signed_out=1`. */
export function readSignedOutParam(search: string): boolean {
  return new URLSearchParams(search).get("signed_out") === "1";
}

/** Clears the explicit sign-out marker once the user initiates a new sign-in. */
export function clearSignedOut(storage: LoginStorage = sessionStorage): void {
  try {
    storage.removeItem(SIGNED_OUT_KEY);
  } catch {
    /* private mode or restricted storage */
  }
}

function createNonce(storage: LoginStorage): string {
  const nonce = Array.from(crypto.getRandomValues(new Uint8Array(32)), (b) => b.toString(16).padStart(2, "0")).join("");
  storage.setItem(NONCE_KEY, nonce);
  return nonce;
}

function returnToParam(): string {
  if (typeof window === "undefined") return "";
  const pathname = window.location.pathname;
  if (!/^\/(?:org|settings|control|oauth\/authorize)(?:\/|$)/.test(pathname)) return "";
  return `&return_to=${encodeURIComponent(pathname + window.location.search)}`;
}

export function beginOidcLogin(
  org: string,
  storage: LoginStorage = sessionStorage,
  options?: BeginLoginOptions,
): string {
  clearSignedOut(storage);
  const nonce = createNonce(storage);
  const path = clientApiPath("/api/v1/auth/oidc/login");
  const promptParam = options?.prompt ? `&prompt=${encodeURIComponent(options.prompt)}` : "";
  return `${path}?org_id=${encodeURIComponent(org)}&nonce=${nonce}${promptParam}${returnToParam()}`;
}

export function beginProviderLogin(
  provider: Pick<PublicAuthProvider, "slug" | "protocol">,
  orgId?: string | null,
  storage: LoginStorage = sessionStorage,
  options?: BeginLoginOptions,
): string {
  clearSignedOut(storage);
  const nonce = createNonce(storage);
  const isSaml = provider.protocol === "saml";
  const endpoint = isSaml ? "/api/v1/auth/saml/login" : "/api/v1/auth/oidc/login";
  const path = clientApiPath(endpoint);
  const params: string[] = [];
  if (orgId) params.push(`org_id=${encodeURIComponent(orgId)}`);
  if (provider.slug) params.push(`provider=${encodeURIComponent(provider.slug)}`);
  params.push(`nonce=${nonce}`);
  if (!isSaml && options?.prompt) params.push(`prompt=${encodeURIComponent(options.prompt)}`);
  return `${path}?${params.join("&")}${returnToParam()}`;
}

/** Only a callback for this tab's pending login may replace its session. */
export function consumeOidcLogin(fragment: string, storage: LoginStorage = sessionStorage): string | null {
  const params = new URLSearchParams(fragment.replace(/^#/, ""));
  const expected = storage.getItem(NONCE_KEY);
  storage.removeItem(NONCE_KEY);
  const nonce = params.get("nonce");
  if (!expected || !/^[0-9a-f]{64}$/.test(expected) || nonce !== expected) return null;
  return params.get("oidc_token") || null;
}
