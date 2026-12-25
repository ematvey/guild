//! Standalone OAuth consent page for Guild's external MCP server
//! (`/oauth/authorize?...`). It lives outside the main app shell.

import { useEffect, useState } from "react";
import { AlertCircleIcon, Loading02Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { Card, CardContent, CardHeader, CardTitle } from "@guild/ui/components/card";
import { FadeText } from "@guild/ui/components/fade-text";
import { WebLogin } from "../components/web-login";
import { serverUrl } from "../lib/session";
import {
  decideGuildOAuthAuthorize,
  getGuildOAuthAuthorizeContext,
  type GuildOAuthAuthorizeRequest,
  type GuildOAuthConsentContext,
} from "../lib/api/settings";

function defaultNavigate(url: string): void {
  window.location.assign(url);
}

export function OAuthAuthorizePage({
  request,
  signedIn = true,
  navigate = defaultNavigate,
  loginNavigate,
}: {
  request: GuildOAuthAuthorizeRequest;
  signedIn?: boolean;
  navigate?: (url: string) => void;
  /** Forwarded to WebLogin so tests can observe the login redirect. */
  loginNavigate?: (url: string) => void;
}) {
  const [context, setContext] = useState<GuildOAuthConsentContext | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState<"approve" | "deny" | null>(null);
  const origin = serverUrl();

  useEffect(() => {
    if (!signedIn) return;
    let live = true;
    setContext(null);
    setError(null);
    getGuildOAuthAuthorizeContext(request)
      .then((result) => {
        if (live) setContext(result);
      })
      .catch((cause: unknown) => {
        if (live) setError(cause instanceof Error ? cause.message : String(cause));
      });
    return () => {
      live = false;
    };
    // The request fields are fixed by the URL query; reload only if they change.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [
    signedIn,
    request.response_type,
    request.client_id,
    request.redirect_uri,
    request.code_challenge,
    request.code_challenge_method,
    request.scope,
    request.state,
    request.resource,
  ]);

  if (!signedIn) return <WebLogin navigate={loginNavigate} />;

  const decide = async (approve: boolean) => {
    setBusy(approve ? "approve" : "deny");
    setError(null);
    try {
      const result = await decideGuildOAuthAuthorize(request, approve);
      navigate(result.redirect_url);
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : String(cause));
    } finally {
      setBusy(null);
    }
  };

  return (
    <div className="flex min-h-screen items-center justify-center bg-background p-4 text-foreground">
      <Card className="w-full max-w-md">
        <CardHeader>
          <CardTitle className="text-lg">Authorize MCP access</CardTitle>
        </CardHeader>
        <CardContent className="flex flex-col gap-4">
          {error !== null && (
            <div
              role="alert"
              className="flex items-start gap-2 rounded-lg border border-destructive/30 bg-destructive/5 px-3 py-2.5 text-sm text-destructive"
            >
              <Icon icon={AlertCircleIcon} className="mt-0.5 size-4 shrink-0" aria-hidden="true" />
              <span>{error}</span>
            </div>
          )}
          {context === null ? (
            error === null ? (
              <div role="status" className="flex items-center gap-2.5 text-sm text-muted-foreground">
                <Icon icon={Loading02Icon} className="size-4 animate-spin" aria-hidden="true" />
                <span>Loading authorization request…</span>
              </div>
            ) : null
          ) : (
            <>
              <div className="space-y-1">
                <FadeText as="div" className="text-base font-medium" title={context.client_name}>
                  {context.client_name}
                </FadeText>
                <FadeText as="div" className="font-mono text-sm text-muted-foreground" title={origin}>
                  {origin}
                </FadeText>
              </div>
              <div className="space-y-1">
                <span className="text-sm text-muted-foreground">Redirects to</span>
                <FadeText
                  as="div"
                  className="font-mono text-sm text-muted-foreground"
                  title={request.redirect_uri}
                >
                  {request.redirect_uri}
                </FadeText>
              </div>
              <p className="text-sm text-foreground">
                This grants access to your Guild tools (Threads search, Spaces, Apps, Skills) and connected Integrations
                for your account.
              </p>
              <div className="flex justify-end gap-2">
                <Button variant="outline" disabled={busy !== null} onClick={() => void decide(false)}>
                  {busy === "deny" ? "Denying…" : "Deny"}
                </Button>
                <Button disabled={busy !== null} onClick={() => void decide(true)}>
                  {busy === "approve" ? "Approving…" : "Approve"}
                </Button>
              </div>
            </>
          )}
        </CardContent>
      </Card>
    </div>
  );
}
