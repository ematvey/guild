export const strategies = {
  adaptive: ["Lead decides", "The Lead chooses a strategy for each Task and records why."],
  solo: ["Lead alone", "Keep dependent steps with one agent. The Lead cannot add Task workers."],
  parallel: [
    "Delegate work",
    "Split independent work across specialists. The Lead collects and acknowledges their results.",
  ],
  verified: [
    "Independent check",
    "A fresh worker checks each delegated output before review. The Lead reconciles the findings.",
  ],
} as const;
export type Coordination = keyof typeof strategies;

export const collaborationModes = {
  adaptive: ["Lead decides", "The Lead chooses how specialists work together."],
  independent: ["Separate investigations", "Workers gather findings separately and report to the Lead."],
  collaborative: ["Team discussion", "Workers exchange findings while solving the task."],
  adversarial: [
    "Challenge assumptions",
    "Ask workers to challenge conclusions and resolve disagreements with evidence.",
  ],
  pipeline: ["Sequential handoff", "Pass results to the next worker in a sequence of dependent steps."],
  shared_workspace: ["Shared workspace", "Coordinate through shared work items, facts and artifacts."],
  independent_check: ["Independent review", "Have a separate worker check the proposed result against the evidence."],
} as const;
export type Collaboration = keyof typeof collaborationModes;
