import { useEffect, useState } from "react";
import { AlertCircle } from "lucide-react";
import { Button } from "@guild/ui/components/button";
import { Card, CardContent, CardHeader, CardTitle } from "@guild/ui/components/card";
import { beginOidcLogin } from "../lib/oidc-login";
import { request } from "../lib/api/request";

/// Web-mode login (served by the Guild server): Keycloak OIDC SSO only.

export type Profile = {
  email: string;
  role: string;
  display_name?: string;
  avatar_url?: string;
  onboarded?: boolean;
};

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
      return "Identity provider did not issue a refresh token. Ensure offline_access and refresh tokens are enabled in Keycloak.";
    case "invalid_id_token":
    case "missing_id_token":
      return "Identity provider did not return a usable ID token. Verify the Keycloak client configuration and try signing in again.";
    case "access_denied":
      return "Sign-in was cancelled or denied by the identity provider.";
    default:
      return `Sign-in failed (${code}). Try again or contact your workspace administrator.`;
  }
}

export function WebLogin({
  onLoggedIn: _onLoggedIn,
  title = "Guild",
}: {
  onLoggedIn?: (profile: Profile) => void;
  title?: string;
}) {
  const [error, setError] = useState<string | null>(() => readSsoError(window.location.search, window.location.hash));
  const [sso, setSso] = useState<{ org_id: string } | null>(null);
  const [loading, setLoading] = useState(true);

  useEffect(() => {
    // Scrub one-shot callback error parameters from the address bar so a reload
    // starts cleanly.
    if (readSsoError(window.location.search, window.location.hash) !== null) {
      const cleanPath = window.location.pathname || "/";
      window.history.replaceState(null, "", cleanPath);
    }
  }, []);

  useEffect(() => {
    let live = true;
    request<{ configured?: boolean; org_id?: string }>("GET", "/api/v1/auth/oidc/status")
      .then((v) => {
        if (!live) return;
        if (v?.configured && v.org_id) {
          setSso({ org_id: v.org_id });
        } else {
          setError(
            (prev) =>
              prev ?? "Keycloak SSO is not configured for this workspace. Contact your workspace administrator.",
          );
        }
      })
      .catch((cause: unknown) => {
        if (!live) return;
        setError(
          (prev) =>
            prev ??
            (cause instanceof Error && cause.message
              ? cause.message
              : "Could not check SSO configuration. Try refreshing the page."),
        );
      })
      .finally(() => {
        if (live) setLoading(false);
      });
    return () => {
      live = false;
    };
  }, []);

  return (
    <div className="flex min-h-screen items-center justify-center bg-background p-4 text-foreground">
      <Card className="w-full max-w-sm">
        <CardHeader>
          {title === "Guild" && (
            <span className="mb-2 grid size-10 place-items-center rounded-lg border border-border bg-muted">
              <img src="/brand/guild-icon-light.svg" className="size-6 dark:hidden" alt="" />
              <img src="/brand/guild-icon-dark.svg" className="hidden size-6 dark:block" alt="" />
            </span>
          )}
          <CardTitle className="text-xl">{title}</CardTitle>
        </CardHeader>
        <CardContent className="flex flex-col gap-3">
          {error && (
            <div
              role="alert"
              className="flex items-start gap-2 rounded-lg border border-destructive/30 bg-destructive/5 px-3 py-2.5 text-sm text-destructive"
            >
              <AlertCircle className="mt-0.5 size-4 shrink-0" />
              <span>{error}</span>
            </div>
          )}
          <Button
            disabled={loading || !sso}
            onClick={() => {
              if (!sso) return;
              setError(null);
              window.location.href = beginOidcLogin(sso.org_id);
            }}
          >
            {loading ? "Checking sign-in…" : "Continue with SSO"}
          </Button>
          <p className="text-center text-xs text-muted-foreground">
            Sign in with your organization&apos;s Keycloak account.
          </p>
        </CardContent>
      </Card>
    </div>
  );
}
