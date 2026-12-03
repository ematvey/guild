import { useState } from "react";
import { toast } from "sonner";
import { Button } from "@guild/ui/components/button";
import { PageHeader } from "../../../desktop/src/components/page-header";
import { putOrgTelemetry } from "../../../desktop/src/lib/api/settings";
import { useWorkspaceIdentity } from "../../../desktop/src/lib/workspace-store";

export default function TelemetrySection() {
  const identity = useWorkspaceIdentity();
  const [telemetryBusy, setTelemetryBusy] = useState(false);

  const toggleTelemetry = async () => {
    if (identity === null) return;
    const next = !identity.telemetry;
    setTelemetryBusy(true);
    try {
      await putOrgTelemetry(next);
      toast.success(next ? "Telemetry on for this workspace" : "Telemetry off for this workspace");
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setTelemetryBusy(false);
    }
  };

  return (
    <div className="space-y-6">
      <PageHeader title="Telemetry" />
      <div className="max-w-md space-y-2">
        <h2 className="text-sm font-medium">GenAI traces</h2>
        <p className="text-sm text-muted-foreground">
          The server can send Run, model call, and tool timings and outcomes to an OpenTelemetry trace endpoint.
          Model spans include token counts. Export is configured by the deployment.
          By default, export includes message content, tool arguments and results, and the originating member’s email.
          Deployment settings control content and email capture.
        </p>
      </div>
      <div className="max-w-md space-y-2">
        <span className="text-sm font-medium">Client diagnostics</span>
        <div className="flex items-center justify-between gap-3">
          <span className="text-sm text-muted-foreground">
            {identity === null
              ? "Loading…"
              : identity.telemetry
                ? "On — clients send app diagnostics (errors, socket trace, performance) to this workspace's collector."
                : "Off — clients collect and send nothing."}
          </span>
          <Button
            size="sm"
            variant="outline"
            disabled={telemetryBusy || identity === null}
            onClick={() => void toggleTelemetry()}
          >
            {identity?.telemetry ? "Turn off" : "Turn on"}
          </Button>
        </div>
        <p className="text-xs text-muted-foreground">
          Applies to every member of this workspace, live. There is no per-device switch.
        </p>
      </div>
    </div>
  );
}
