import { useEffect, useRef, useState } from "react";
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

function dismissStorageKey(accountKey?: string | null): string {
  const trimmed = accountKey?.trim().toLowerCase();
  return trimmed ? `${DISMISS_KEY}:${trimmed}` : DISMISS_KEY;
}

function readDismissed(storageKey: string): boolean {
  try {
    return globalThis.localStorage.getItem(storageKey) === "1";
  } catch {
    return false;
  }
}

function persistDismissed(storageKey: string): void {
  try {
    globalThis.localStorage.setItem(storageKey, "1");
  } catch {
    // ignore storage failures
  }
}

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
  accountKey,
  onOpenConnections,
  suppress,
}: {
  accountKey?: string | null;
  onOpenConnections: () => void;
  suppress?: boolean;
}) {
  const storageKey = dismissStorageKey(accountKey);
  const prevStorageKeyRef = useRef(storageKey);
  const { requiredMissingCount, connections, loaded } = useMemberConnections();
  const [dismissed, setDismissed] = useState<boolean>(() => readDismissed(storageKey));

  useEffect(() => {
    if (prevStorageKeyRef.current !== storageKey) {
      prevStorageKeyRef.current = storageKey;
      setDismissed(readDismissed(storageKey));
    }
  }, [storageKey]);

  const missing = connections.filter((c) => isPersonalCapable(c) && c.required && c.status !== "connected");
  const open = !suppress && loaded && !dismissed && requiredMissingCount > 0 && missing.length > 0;
  const visible = missing.slice(0, MAX_VISIBLE_BADGES);
  const overflowCount = missing.length - visible.length;

  // Record the one-time prompt once it actually renders on screen so even a hard refresh never re-prompts.
  useEffect(() => {
    if (open) {
      persistDismissed(storageKey);
    }
  }, [open, storageKey]);

  const dismiss = () => {
    setDismissed(true);
    persistDismissed(storageKey);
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
