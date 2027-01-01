import { useEffect, useRef, useState } from "react";
import { AlertCircleIcon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { Card, CardContent, CardHeader, CardTitle } from "@guild/ui/components/card";
import {
  beginOidcLogin,
  beginProviderLogin,
  consumeSignedOut,
  markSignedOut,
  readSignedOutParam,
  type PublicAuthProvider,
} from "../lib/oidc-login";
import { request } from "../lib/api/request";
import { FadeText } from "@guild/ui/components/fade-text";
import { Spinner } from "@guild/ui/components/spinner";
import { setToken } from "../lib/session";
import { Input } from "@guild/ui/components/input";

export type Profile = {
  email: string;
  role: string;
  display_name?: string;
  avatar_url?: string;
  onboarded?: boolean;
};

interface ProvidersPayload {
  native?: boolean;
  providers?: PublicAuthProvider[];
  org_id?: string;
  configured?: boolean;
}

interface LoginDiscovery {
  native?: boolean;
  providers: PublicAuthProvider[];
  orgId: string | null;
  legacyOrgId: string | null;
}

type AutoRedirectTarget =
  | { kind: "provider"; provider: PublicAuthProvider; orgId: string | null }
  | { kind: "legacy"; orgId: string };

const GENERIC_PROVIDER_NAMES = new Set(["", "sso", "oidc sso", "saml sso"]);

function defaultNavigate(url: string) {
  window.location.replace(url);
}

function providerButtonLabel(provider: PublicAuthProvider): string {
  const trimmed = (provider.name ?? "").trim();
  if (GENERIC_PROVIDER_NAMES.has(trimmed.toLowerCase())) {
    return "Continue with SSO";
  }
  return `Continue with ${trimmed}`;
}

function protocolTag(protocol: string): string {
  const lower = protocol.toLowerCase();
  if (lower === "saml") return "SAML";
  if (lower === "oidc") return "OIDC";
  return protocol.toUpperCase();
}

function orderProviders(providers: PublicAuthProvider[]): PublicAuthProvider[] {
  const idx = providers.findIndex((p) => p.is_default);
  if (idx <= 0) return providers;
  return [providers[idx], ...providers.slice(0, idx), ...providers.slice(idx + 1)];
}

function pickAutoRedirectTarget(discovery: LoginDiscovery): AutoRedirectTarget | null {
  if (discovery.providers.length === 1) {
    return { kind: "provider", provider: discovery.providers[0], orgId: discovery.orgId };
  }
  if (discovery.providers.length > 1) {
    const chosen =
      discovery.providers.find((p) => p.auto_redirect === true && p.is_default) ??
      discovery.providers.find((p) => p.auto_redirect === true);
    return chosen ? { kind: "provider", provider: chosen, orgId: discovery.orgId } : null;
  }
  if (discovery.legacyOrgId !== null) {
    return { kind: "legacy", orgId: discovery.legacyOrgId };
  }
  return null;
}

/** Reads an SSO error message carried back in query or hash callback parameters. */
export function readSsoError(search: string, hash: string): string | null {
  for (const raw of [search.replace(/^\?/, ""), hash.replace(/^#/, "")]) {
    if (!raw) continue;
    const params = new URLSearchParams(raw);
    const description =
      params.get("error_description") ?? params.get("oidc_error") ?? params.get("auth_error") ?? params.get("message");
    const code = params.get("error");
    if (description && description.trim() !== "") return description.trim();
    if (code && code.trim() !== "") return formatSsoErrorCode(code.trim());
  }
  return null;
}

function formatSsoErrorCode(code: string): string {
  switch (code) {
    case "missing_refresh_token":
      return "Identity provider did not issue a refresh token. Ensure offline_access and refresh tokens are enabled in your identity provider.";
    case "invalid_id_token":
    case "missing_id_token":
      return "Identity provider did not return a usable ID token. Verify the OIDC client configuration and try signing in again.";
    case "access_denied":
      return "Sign-in was cancelled or denied by the identity provider.";
    case "account_deactivated":
      return "Your account has been deactivated by your organization.";
    default:
      return `Sign-in failed (${code}). Try again or contact your workspace administrator.`;
  }
}

async function discoverLoginProviders(): Promise<LoginDiscovery> {
  try {
    const res = await request<ProvidersPayload>("GET", "/api/v1/auth/providers");
    if (Array.isArray(res?.providers)) {
      return {
        native: Boolean(res.native),
        providers: orderProviders(res.providers),
        orgId: res.org_id ?? null,
        legacyOrgId: null,
      };
    }
    if (typeof res?.configured === "boolean") {
      return {
        providers: [],
        orgId: res.org_id ?? null,
        legacyOrgId: res.configured && res.org_id ? res.org_id : null,
      };
    }
  } catch {
    // Fall back to legacy /api/v1/auth/oidc/status endpoint.
  }

  const status = await request<ProvidersPayload>("GET", "/api/v1/auth/oidc/status");
  if (Array.isArray(status?.providers) && status.providers.length > 0) {
    return {
      providers: orderProviders(status.providers),
      orgId: status.org_id ?? null,
      legacyOrgId: null,
    };
  }
  return {
    providers: [],
    orgId: status?.org_id ?? null,
    legacyOrgId: status?.configured && status.org_id ? status.org_id : null,
  };
}

export function WebLogin({
  onLoggedIn: _onLoggedIn,
  title = "Guild",
  navigate = defaultNavigate,
}: {
  onLoggedIn?: (profile: Profile) => void;
  title?: string;
  navigate?: (url: string) => void;
}) {
  const [error, setError] = useState<string | null>(() => readSsoError(window.location.search, window.location.hash));
  const [signedOut] = useState<boolean>(() => consumeSignedOut() || readSignedOutParam(window.location.search));
  const [discovery, setDiscovery] = useState<LoginDiscovery | null>(null);
  const [sending, setSending] = useState(false);
  const [loading, setLoading] = useState(true);
  const [discoveryAttempt, setDiscoveryAttempt] = useState(0);
  const [redirecting, setRedirecting] = useState(false);
  const [pendingRedirect, setPendingRedirect] = useState<AutoRedirectTarget | null>(null);

  const allowAutoRedirectRef = useRef(error === null && !signedOut);
  const navigateRef = useRef(navigate);
  navigateRef.current = navigate;
  const redirectedRef = useRef(false);

  useEffect(() => {
    // Scrub one-shot callback error or post-logout query parameters from the
    // address bar so a reload starts cleanly.
    const hasError = readSsoError(window.location.search, window.location.hash) !== null;
    const hasSignedOutParam = readSignedOutParam(window.location.search);
    if (hasSignedOutParam) {
      markSignedOut();
    }
    if (hasError) {
      const cleanPath = window.location.pathname || "/";
      window.history.replaceState(null, "", cleanPath);
    } else if (hasSignedOutParam) {
      const params = new URLSearchParams(window.location.search);
      params.delete("signed_out");
      const nextSearch = params.toString();
      const nextUrl = `${window.location.pathname || "/"}${nextSearch ? `?${nextSearch}` : ""}${window.location.hash}`;
      window.history.replaceState(null, "", nextUrl);
    }
  }, []);

  useEffect(() => {
    let live = true;
    discoverLoginProviders()
      .then((result) => {
        if (!live) return;
        const hasAny = result.native || result.providers.length > 0 || result.legacyOrgId !== null;
        if (hasAny) {
          setDiscovery(result);
          const target = allowAutoRedirectRef.current ? pickAutoRedirectTarget(result) : null;
          if (target !== null) {
            setRedirecting(true);
            setPendingRedirect(target);
          }
        } else {
          setDiscovery(null);
          setError(
            (prev) => prev ?? "Sign-in is not configured for this workspace. Contact your workspace administrator.",
          );
        }
      })
      .catch((cause: unknown) => {
        if (!live) return;
        setError(
          (prev) =>
            prev ?? (cause instanceof Error && cause.message ? cause.message : "Could not check sign-in options."),
        );
      })
      .finally(() => {
        if (live) setLoading(false);
      });
    return () => {
      live = false;
    };
  }, [discoveryAttempt]);

  useEffect(() => {
    if (pendingRedirect === null || redirectedRef.current) return;
    redirectedRef.current = true;
    const loginUrl =
      pendingRedirect.kind === "provider"
        ? beginProviderLogin(pendingRedirect.provider, pendingRedirect.orgId)
        : beginOidcLogin(pendingRedirect.orgId);
    navigateRef.current(loginUrl);
  }, [pendingRedirect]);

  if (redirecting || (loading && !signedOut && error === null)) {
    return (
      <div className="flex min-h-dvh items-center justify-center bg-background p-4 text-foreground">
        <div role="status" className="flex items-center gap-2.5 text-sm text-muted-foreground">
          <Spinner className="size-4" aria-hidden="true" />
          <span>{redirecting ? "Redirecting to sign in…" : "Checking sign-in…"}</span>
        </div>
      </div>
    );
  }

  const providers = discovery?.providers ?? [];
  const multipleProviders = providers.length > 1;

  return (
    <div className="flex min-h-dvh items-center justify-center bg-background p-4 text-foreground">
      <Card className="w-full max-w-sm">
        <CardHeader>
          {title === "Guild" && (
            <span className="mb-2 grid size-10 place-items-center rounded-lg border border-border bg-muted">
              <img src="/brand/guild-icon-light.svg" className="size-6 dark:hidden" alt="" />
              <img src="/brand/guild-icon-dark.svg" className="hidden size-6 dark:block" alt="" />
            </span>
          )}
          <CardTitle className="text-lg">{title}</CardTitle>
        </CardHeader>
        <CardContent className="flex flex-col gap-2.5">
          {error && (
            <div role="alert" className="flex items-start gap-2 text-sm text-destructive">
              <Icon icon={AlertCircleIcon} className="mt-0.5 size-4 shrink-0" />
              <span className="min-w-0 [overflow-wrap:anywhere]">{error}</span>
            </div>
          )}

          {loading ? (
            <Button disabled>Checking sign-in…</Button>
          ) : discovery?.native ? (
            <form
              className="grid min-w-0 gap-3"
              aria-busy={sending}
              onSubmit={async (e) => {
                e.preventDefault();
                if (sending) return;
                const data = new FormData(e.currentTarget);
                setSending(true);
                setError(null);
                try {
                  const { token } = await request<{ token: string }>("POST", "/api/v1/auth/login", {
                    email: data.get("email"),
                    password: data.get("password"),
                  });
                  setToken(token);
                  window.location.reload();
                } catch (cause) {
                  setError(cause instanceof Error ? cause.message : "Sign-in failed.");
                  setSending(false);
                }
              }}
            >
              <label className="grid gap-1 text-sm">
                Email
                <Input type="email" name="email" autoComplete="username" readOnly={sending} required />
              </label>
              <label className="grid gap-1 text-sm">
                Password
                <Input type="password" name="password" autoComplete="current-password" readOnly={sending} required />
              </label>
              <Button type="submit" disabled={sending}>
                {sending ? "Signing in…" : "Sign in"}
              </Button>
            </form>
          ) : providers.length > 0 ? (
            providers.map((provider, index) => {
              const isPrimary = index === 0;
              return (
                <Button
                  key={provider.id || provider.slug}
                  variant={isPrimary ? "default" : "outline"}
                  className={multipleProviders ? "justify-between" : undefined}
                  onClick={() => {
                    setError(null);
                    setRedirecting(true);
                    navigateRef.current(
                      beginProviderLogin(
                        provider,
                        discovery?.orgId,
                        undefined,
                        signedOut ? { prompt: "select_account" } : undefined,
                      ),
                    );
                  }}
                >
                  <FadeText>
                    {signedOut && !multipleProviders ? "Sign in again" : providerButtonLabel(provider)}
                  </FadeText>
                  {multipleProviders && (
                    <span
                      className={`shrink-0 text-sm font-normal ${isPrimary ? "text-primary-foreground/80" : "text-muted-foreground"}`}
                    >
                      {protocolTag(provider.protocol)}
                    </span>
                  )}
                </Button>
              );
            })
          ) : !discovery?.legacyOrgId ? (
            <Button
              onClick={() => {
                setError(null);
                setLoading(true);
                setDiscoveryAttempt((attempt) => attempt + 1);
              }}
            >
              Try again
            </Button>
          ) : (
            <Button
              onClick={() => {
                if (!discovery?.legacyOrgId) return;
                setError(null);
                setRedirecting(true);
                navigateRef.current(
                  beginOidcLogin(
                    discovery.legacyOrgId,
                    undefined,
                    signedOut ? { prompt: "select_account" } : undefined,
                  ),
                );
              }}
            >
              {signedOut ? "Sign in again" : "Continue with SSO"}
            </Button>
          )}
        </CardContent>
      </Card>
    </div>
  );
}
