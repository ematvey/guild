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
