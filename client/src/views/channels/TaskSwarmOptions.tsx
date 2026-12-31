import { useState } from "react";
import { Button } from "@guild/ui/components/button";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@guild/ui/components/dialog";
import type { AgentSwarm } from "../../lib/api/swarms";
import { collaborationModes, strategies, type Coordination, type Collaboration } from "../../lib/api/coordination";

export interface SwarmChoice {
  swarm: AgentSwarm;
  coordination: Coordination;
  collaboration: Collaboration;
}

export function swarmAssignment(choice: SwarmChoice | null) {
  return choice
    ? {
        assignee_type: "swarm" as const,
        assignee_id: choice.swarm.id,
        coordination: choice.coordination,
        collaboration: choice.collaboration,
      }
    : {};
}

export function TaskSwarmOptionsDialog({
  initial,
  swarms,
  onConfirm,
  onCancel,
  onRemove,
}: {
  initial?: SwarmChoice;
  swarms: AgentSwarm[];
  onConfirm: (choice: SwarmChoice) => void;
  onCancel: () => void;
  onRemove?: () => void;
}) {
  const [id, setId] = useState(initial?.swarm.id ?? swarms[0]?.id);
  const [coordination, setCoordination] = useState<Coordination>(
    initial?.coordination ?? swarms[0]?.coordination ?? "adaptive",
  );
  const [collaboration, setCollaboration] = useState<Collaboration>(initial?.collaboration ?? "adaptive");
  const swarm = swarms.find((s) => s.id === id);
  const incompatible = coordination === "parallel" && collaboration === "independent_check";
  const select = "mt-1 block w-full rounded-md border-0 bg-muted px-2 py-2 text-sm text-foreground";
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open) onCancel();
      }}
    >
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>Assign a swarm</DialogTitle>
          <DialogDescription>
            Choose how the swarm handles this task. The swarm template stays unchanged.
          </DialogDescription>
        </DialogHeader>
        <label className="text-xs font-medium">
          Swarm
          <select
            className={select}
            value={id}
            onChange={(e) => {
              setId(e.target.value);
              setCoordination(swarms.find((s) => s.id === e.target.value)?.coordination ?? "adaptive");
              setCollaboration("adaptive");
            }}
          >
            {swarms.map((s) => (
              <option key={s.id} value={s.id}>
                {s.label}
              </option>
            ))}
          </select>
        </label>
        <div>
          <label className="text-xs font-medium">
            Coordination
            <select
              className={select}
              value={coordination}
              onChange={(e) => setCoordination(e.target.value as Coordination)}
            >
              {Object.entries(strategies).map(([k, [label]]) => (
                <option key={k} value={k}>
                  {label}
                </option>
              ))}
            </select>
          </label>
          <p className="mt-1 text-xs text-muted-foreground">{strategies[coordination][1]}</p>
        </div>
        {coordination !== "solo" && (
          <div>
            <label className="text-xs font-medium">
              Collaboration
              <select
                className={select}
                value={collaboration}
                onChange={(e) => setCollaboration(e.target.value as Collaboration)}
              >
                {Object.entries(collaborationModes).map(([k, [label]]) => (
                  <option key={k} value={k}>
                    {label}
                  </option>
                ))}
              </select>
            </label>
            <p className="mt-1 text-xs text-muted-foreground">{collaborationModes[collaboration][1]}</p>
          </div>
        )}
        {incompatible && (
          <p className="text-xs text-destructive" role="alert">
            Choose Independent check or Lead decides under Coordination for an independent review.
          </p>
        )}
        {coordination === "adaptive" && collaboration === "independent_check" && (
          <p className="text-xs text-muted-foreground">
            This selection requires an independent check before completion.
          </p>
        )}
        <div className="flex flex-wrap items-center justify-end gap-2">
          {onRemove && (
            <Button size="sm" variant="ghost" className="mr-auto" onClick={onRemove}>
              Clear swarm
            </Button>
          )}
          <Button size="sm" variant="ghost" onClick={onCancel}>
            Cancel
          </Button>
          <Button
            size="sm"
            disabled={!swarm || incompatible}
            onClick={() => {
              if (swarm)
                onConfirm({ swarm, coordination, collaboration: coordination === "solo" ? "adaptive" : collaboration });
            }}
          >
            Use swarm
          </Button>
        </div>
      </DialogContent>
    </Dialog>
  );
}
