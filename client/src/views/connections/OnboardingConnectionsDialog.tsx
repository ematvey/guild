import { useState } from "react";
import { ArrowRight, Plug } from "lucide-react";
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
import { useMemberConnections } from "./connections-store";

const DISMISS_KEY = "guild.onboarding.connections.dismissed";
const MAX_VISIBLE_BADGES = 6;

function isPersonalCapable(conn: MemberConnection): boolean {
  if ((conn as { allow_member_auth?: boolean }).allow_member_auth === false) {
    return false;
  }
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

  const missing = connections.filter((c) => isPersonalCapable(c) && c.required && c.status !== "connected");
  const open = !suppress && loaded && !dismissed && requiredMissingCount > 0 && missing.length > 0;
  const visible = missing.slice(0, MAX_VISIBLE_BADGES);
  const overflowCount = missing.length - visible.length;

  const dismiss = () => {
    setDismissed(true);
    try {
      window.sessionStorage.setItem(DISMISS_KEY, "1");
    } catch {
      // ignore storage failures
    }
  };

  const goToConnections = () => {
    dismiss();
    onOpenConnections();
  };

  return (
    <Dialog open={open} onOpenChange={(next) => !next && dismiss()}>
      <DialogContent className="max-w-md">
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            <Plug className="size-4 text-primary" /> Connect your team integrations
          </DialogTitle>
          <DialogDescription>
            {missing.length} required {missing.length === 1 ? "account needs" : "accounts need"} to be connected so
            assistants and apps can act on your behalf.
          </DialogDescription>
        </DialogHeader>

        <div className="flex flex-wrap gap-1.5 py-1">
          {visible.map((conn) => (
            <Badge key={conn.integration} variant="secondary" className="font-normal">
              {conn.label}
            </Badge>
          ))}
          {overflowCount > 0 && (
            <Badge variant="outline" className="font-normal text-muted-foreground">
              +{overflowCount} more
            </Badge>
          )}
        </div>

        <DialogFooter>
          <Button variant="ghost" onClick={dismiss}>
            Remind me later
          </Button>
          <Button onClick={goToConnections}>
            Go to Connections <ArrowRight className="size-3.5" />
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
