import { useState } from "react";
import { ExternalLink, KeyRound, Plug } from "lucide-react";
import { toast } from "sonner";
import type { MemberConnection } from "@guild/wire/rest";
import { Badge } from "@guild/ui/components/badge";
import { Button } from "@guild/ui/components/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@guild/ui/components/dialog";
import { startConnectionOAuth } from "./connections-api";
import { useMemberConnections } from "./connections-store";

const DISMISS_KEY = "guild.onboarding.connections.dismissed";

type MemberConnectionWithPolicy = MemberConnection & { allow_member_auth?: boolean };

function isPersonalCapable(conn: MemberConnectionWithPolicy): boolean {
  if (conn.allow_member_auth === false) return false;
  return (
    conn.mode === "per_user_oauth" ||
    (conn.mode as string) === "both" ||
    (conn.auth_method !== undefined && conn.auth_method !== "shared")
  );
}

export function OnboardingConnectionsDialog({
  onOpenConnections,
  suppress,
}: {
  onOpenConnections: () => void;
  suppress?: boolean;
}) {
  const { requiredMissingCount, connections, loaded } = useMemberConnections();
  const [dismissed, setDismissed] = useState<boolean>(() => {
    try {
      return window.sessionStorage.getItem(DISMISS_KEY) === "1";
    } catch {
      return false;
    }
  });
  const [busySlug, setBusySlug] = useState<string | null>(null);

  const missing = connections.filter((c) => isPersonalCapable(c) && c.required && c.status !== "connected");
  const open = !suppress && loaded && !dismissed && requiredMissingCount > 0 && missing.length > 0;

  const dismiss = () => {
    setDismissed(true);
    try {
      window.sessionStorage.setItem(DISMISS_KEY, "1");
    } catch {
      // ignore storage failures
    }
  };

  const connect = async (slug: string) => {
    setBusySlug(slug);
    try {
      const { authorize_url } = await startConnectionOAuth(slug, "/connections");
      window.location.assign(authorize_url);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
      setBusySlug(null);
    }
  };

  return (
    <Dialog open={open} onOpenChange={(next) => !next && dismiss()}>
      <DialogContent className="flex max-h-[min(85dvh,42rem)] max-w-lg flex-col overflow-hidden">
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            <Plug className="size-4 text-primary" /> Connect your team integrations
          </DialogTitle>
          <DialogDescription>
            Connect {missing.length} required {missing.length === 1 ? "account" : "accounts"} for your team so
            assistants and apps can act on your behalf.
          </DialogDescription>
        </DialogHeader>

        <div className="min-h-0 flex-1 space-y-2.5 overflow-y-auto py-1 pr-1">
          {missing.map((conn) => (
            <div
              key={conn.integration}
              className="flex items-center justify-between gap-3 rounded-lg border border-border bg-card px-3 py-2.5"
            >
              <div className="min-w-0">
                <div className="flex items-center gap-2">
                  <span className="font-medium text-sm text-foreground">{conn.label}</span>
                  <Badge variant="destructive">{conn.status === "expired" ? "Expired" : "Required"}</Badge>
                </div>
                {conn.required_teams && conn.required_teams.length > 0 && (
                  <p className="text-xs text-muted-foreground">For teams: {conn.required_teams.join(", ")}</p>
                )}
              </div>
              {conn.auth_method === "personal_token" ? (
                <Button
                  size="sm"
                  onClick={() => {
                    dismiss();
                    onOpenConnections();
                  }}
                >
                  <KeyRound className="size-3.5" /> Add token
                </Button>
              ) : conn.oauth_configured ? (
                <Button
                  size="sm"
                  disabled={busySlug === conn.integration}
                  onClick={() => void connect(conn.integration)}
                >
                  <ExternalLink className="size-3.5" /> Connect
                </Button>
              ) : (
                <Button
                  size="sm"
                  variant="outline"
                  onClick={() => {
                    dismiss();
                    onOpenConnections();
                  }}
                >
                  Open setup
                </Button>
              )}
            </div>
          ))}
        </div>

        <DialogFooter>
          <Button variant="ghost" onClick={dismiss}>
            Remind me later
          </Button>
          <Button
            variant="outline"
            onClick={() => {
              dismiss();
              onOpenConnections();
            }}
          >
            Manage all connections
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
