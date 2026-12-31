//! About — versions of the pieces the user is actually running: the desktop
//! app (its own embedded build), the paired server (serves the web UI), the
//! newest published desktop release, and the paired server URL.

import { useEffect, useState } from "react";
import { getVersion } from "@tauri-apps/api/app";
import { invoke } from "@tauri-apps/api/core";
import { Skeleton } from "@guild/ui/components/skeleton";
import { Button } from "@guild/ui/components/button";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { setUpdateChannel, useUpdateStatus, type UpdateChannel } from "../../../lib/api/releases";
import { PageHeader } from "../../../components/page-header";
import { FactCard } from "../components/fact-card";
import { HAS_SHELL, serverBase } from "../../../lib/session";
import { useWorkspaceIdentity } from "../../../lib/workspace-store";

export function AboutSection() {
  const identity = useWorkspaceIdentity();
  const updates = useUpdateStatus();
  const [savingChannel, setSavingChannel] = useState(false);
  const [channelError, setChannelError] = useState<string | null>(null);
  const [appVersion, setAppVersion] = useState<string | null | undefined>(undefined);
  const serverVersion = identity?.server_version;
  useEffect(() => {
    if (HAS_SHELL) {
      getVersion()
        .then(setAppVersion)
        .catch(() => setAppVersion(null));
    }
  }, []);

  const base = serverBase();

  return (
    <div className="space-y-4">
      <PageHeader inlineActions title="About" description="Versions and connection details for this installation." />
      <dl className="divide-y divide-border border-y border-border">
        {[
          { label: "App version", value: HAS_SHELL ? appVersion : serverVersion },
          { label: "Server version", value: serverVersion },
          { label: "Paired server", value: base || "Same origin (web)" },
        ].map(({ label, value }) => (
          <div key={label} className="flex flex-wrap justify-between gap-x-4 gap-y-1 py-2.5">
            <dt className="text-muted-foreground">{label}</dt>
            <dd className="min-w-0 break-all">
              {value === undefined ? <Skeleton className="my-1 h-4 w-20" /> : (value ?? "Unavailable")}
            </dd>
          </div>
        ))}
      </dl>
      {HAS_SHELL && (
        <FactCard label="Updates">
          <label htmlFor="update-channel" className="text-sm font-medium">
            Update channel
          </label>
          <Select
            value={updates?.channel ?? ""}
            disabled={!updates || savingChannel || updates.phase === "installing"}
            onValueChange={(value) => {
              setSavingChannel(true);
              setChannelError(null);
              void setUpdateChannel(value as UpdateChannel)
                .catch(() => setChannelError("Could not save the update channel. Try again."))
                .finally(() => setSavingChannel(false));
            }}
          >
            <SelectTrigger id="update-channel" className="mt-2 w-full">
              <SelectValue placeholder="Loading channel…" />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="stable">Stable</SelectItem>
              <SelectItem value="develop">Develop</SelectItem>
            </SelectContent>
          </Select>
          <p className="mt-2 text-sm text-muted-foreground">
            Saved for this installation. Updates stop at your server’s version.
          </p>
          <p role="status" className="mt-3 text-sm text-muted-foreground">
            {!updates
              ? "Loading update settings…"
              : updates.phase === "checking"
                ? "Checking for updates…"
                : updates?.pending_version
                  ? `Version ${updates.pending_version} is ready to install.`
                  : updates?.phase === "disabled"
                    ? "Automatic updates are off in local development."
                    : "No eligible update is ready."}
          </p>
          {(channelError || updates?.message) && (
            <p role="alert" className="mt-2 text-sm text-destructive">
              {channelError ?? updates?.message}
            </p>
          )}
          <Button
            className="mt-3"
            size="sm"
            variant="outline"
            disabled={
              !updates || updates.phase === "checking" || updates.phase === "installing" || updates.phase === "disabled"
            }
            onClick={() => {
              void invoke("check_update_now", { force: true }).catch(() => {});
            }}
          >
            Check for updates
          </Button>
        </FactCard>
      )}
    </div>
  );
}
