# Guild cutover decision questionnaire

Reply inline by ID. Short answers are enough. For any gap, choose **restore in Guild**, **delegate with a verified replacement**, **defer with clear user impact**, **retire**, or **unknown**. Use the G-numbers from the [regression review](guild-regression-review.md) for exceptions. Please avoid including credentials or personal data in examples.

## Release scope

1. **Q01 · Cutover model.** Is this an in-place replacement for existing Guild installations, a fresh installation, or both? Which installations and client versions are in scope?
2. **Q02 · Release threshold.** Which workflows block cutover? Is there a date or rollout order that changes what must ship together?
3. **Q03 · Migration inventory.** Which existing data must work immediately after upgrade: active users, mapped Agents, long Threads, pending turns, Apps, Routines, connector configurations, Agent workspace files, or historical usage? Can you point to a representative sanitized dataset or dev environment for rehearsal?

## Member-facing workflows

4. **Q04 · OpenUI (G03).** Should Generated UI work by default for Guild-managed Agents? Should it remain configurable per Agent, depend on the harness, or be supported only for selected templates? Which components and action flows are essential?
5. **Q05 · Apps (G01–G02).** Must existing dynamic Apps keep working? Must members still create, publish, update and share Apps from chat? Are data writes needed, and should the previous confirmation and grant behavior carry forward? If static Apps alone are acceptable temporarily, what should happen to data-backed Apps and the Create App control?
6. **Q06 · Identity and privacy (G04, G06).** Which identities must support hosted chat and Routines: password, service users, OIDC with refresh, or OIDC without refresh? Should remote images retain the old org policy, move to deployment policy with migration, or use a specific default across installations?
7. **Q07 · Existing Agents and Threads (G05).** The [G05 decision](guild-regression-review.md#g05-decision) covers default Agent selection, Session restoration and history access. What should happen to unmapped legacy Agents and to queued or in-flight commands at cutover? Is a maintenance window with a drained queue acceptable?
8. **Q08 · Chat controls (G11–G12, G16).** Which are essential: steer the active turn, reorder or withdraw pending sends, manual compaction, or context occupancy? Where a harness lacks one, should Guild hide it, disable it with an explanation, or delegate it?
9. **Q09 · Skills, Projects and files (G13–G15).** Which must survive: Project instructions, automatic Skill discovery, install-on-use, Agent workspace browsing, native audio, prior-turn attachment access, output uploads on a file-less turn, or broader paired-machine operations? What is the oldest paired client that must keep working?

## Unattended work and administration

10. **Q10 · Routine parity (G07–G09).** Must existing cron and one-time reminders continue automatically without creator login? Which controls are required inside Guild? Where should members see in-progress runs, approvals, failure notices, retries and auto-pause?
11. **Q11 · Schedule ownership (G08).** When an Agent is paused, archived, deleted or unmapped, what should happen to its schedules and any run already in progress? Who can transfer ownership when a creator leaves? Can migration run under an operator identity, or must the creator authorize it?
12. **Q12 · Coordinator and delegation (G10).** Are Assistant inbox delivery, worker Threads, delegation, reflection and shared memory launch requirements, later work, or deliberate retirements? Which component should own any retained workflow?
13. **Q13 · Cost and quotas (G17).** Must Guild show hosted spend and tokens? Is a Gateway view enough? Which limits must be enforced per org, Team, Member or model, and what should the user see when a limit is reached?
14. **Q14 · Connectors and client compatibility (G18).** Which legacy consumers still exist for personal MCP/OAuth, integration scripts, compatible model endpoints or CLI model selection? For each, do you prefer a Guild compatibility layer, a supported migration or an announced cutoff?
15. **Q15 · Operator configuration (G19).** Where should operators manage Agent models and tools, workspace identity and branding, telemetry and settings still exposed by legacy APIs? Which settings must be editable by org admins without deployment access?
16. **Q16 · Acceptance and rollback.** Who signs off and what evidence is required? After scheduled or external actions have executed under kagent, what is the expected rollback behavior for schedules, pending work, history and any side effects?

## Reply template

```text
Q01 Upgrade model and installations:
Q02 Must ship / can follow / retirement:
Q03 State to preserve and rehearsal data:
Q04 OpenUI defaults and scope:
Q05 Apps authoring and live data:
Q06 Supported identities and image policy:
Q07 Legacy Agents and pending work:
Q08 Chat controls and context:
Q09 Skills, files, Projects and client floor:
Q10 Routines and operations:
Q11 Schedule lifecycle and ownership:
Q12 Coordinator and delegation:
Q13 Usage and quotas:
Q14 Connectors and client compatibility:
Q15 Configuration ownership:
Q16 Acceptance and rollback:
Other gap decisions by G-ID:
```
