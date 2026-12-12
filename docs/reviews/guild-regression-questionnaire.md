# Guild cutover decision questionnaire

Reply inline by ID. Short answers are enough. For any gap, choose **restore in Guild**, **delegate with a verified replacement**, **defer with clear user impact**, **retire**, or **unknown**. Use the G-numbers from the [regression review](guild-regression-review.md) for exceptions. Please avoid including credentials or personal data in examples.

## Release scope

1. **Q01 · Cutover model.** [Support both fresh installations and in-place upgrades](guild-regression-review.md#release-decision). Choose a low-activity window for an upgrade. Queue draining is not required. Which installations and client versions are in scope?
2. **Q02 · Release threshold.** Ship as a minor release, targeting `0.8.0` from the 0.7 line. Which workflows block cutover? Is there a date or rollout order that changes what must ship together?
3. **Q03 · Migration inventory.** Which existing data must work immediately after upgrade: active users, mapped Agents, long Threads, pending turns, Apps, Routines, connector configurations, Agent workspace files, or historical usage? Can you point to a representative sanitized dataset or dev environment for rehearsal?

## Member-facing workflows

4. **Q04 · OpenUI (G03), decided.** Restore built-in OpenUI instructions for Guild-managed Agents with Generated UI enabled.
5. **Q05 · Apps (G01–G02), decided.** Restore live data and chat-based App publishing through `cmd/guild-gateway` using **safe (`read`-class, non-confirmation) tools only**, with per-Member availability status and owner per-Team access simulation. See the [G01–G03 decision](guild-regression-review.md#g01g03-decision).
6. **Q06 · Identity and privacy (G04, G06), decided.** [Guild sign-in, Roles, and Team memberships are owned by the OIDC IdP](guild-regression-review.md#g04-decision). [Remote images default to Auto](guild-regression-review.md#g06-decision), with existing saved choices preserved where practical without architectural complexity.
7. **Q07 · Existing Agents and Threads (G05).** The [G05 decision](guild-regression-review.md#g05-decision) covers default Agent selection, Session restoration and history access. What should happen to unmapped legacy Agents? Queue draining is not a cutover prerequisite.
8. **Q08 · Chat controls (G11–G12, G16), decided.** [Replace Steer with Stop and send, and retain real compaction](guild-regression-review.md#g11-decision). The UI enables compaction only for a [recognized Harness annotation](../adr/0004-thread-history-and-a2a-projection.md#manual-compaction). [Queued messages offer Remove and Stop and send](guild-regression-review.md#g12-decision). [Show the context meter only when the Agent reports occupancy](guild-regression-review.md#g16-decision).
9. **Q09 · Skills, Projects and files (G13–G15).** [Automatic Skills discovery and Project instructions are decided](guild-regression-review.md#g13-decision). [Automatic attachment delivery, prior-turn file access, and audio support are decided](guild-regression-review.md#g14-decision). [Project tools mirror local Agent tools](guild-regression-review.md#g15-decision). Which must survive: install-on-use, Skill publishing, or Agent workspace browsing? What is the oldest paired client that must keep working?

## Unattended work and administration

10. **Q10 · Routine migration and operations (G07–G09), decided.** [Members manage recurring Routines in Guild](guild-regression-review.md#g07-decision). Guild stores schedules and dispatches due occurrences to kagent as Tasks. Cutover for any already-linked native schedules needs to prevent duplicate execution. One-time reminders may be retired. [Routine runs deny approval requests automatically, remain visible to their owner in the existing UI, post failure notices, and auto-pause after three consecutive failed scheduled runs](guild-regression-review.md#g09-decision).
11. **Q11 · Routine ownership (G08), decided.** [Routines belong to Members and deliver to Threads](guild-regression-review.md#g08-decision). Guild settings select the kagent Agent that executes them. A missing target is a configuration error.
12. **Q12 · Coordinator and delegation (G10), decided.** [Retire Guild-managed background workers and the coordinator, preserve their history during migration, and mark it for future cleanup](guild-regression-review.md#g10-decision).
13. **Q13 · Cost and quotas (G17).** [Guild drops ClickHouse and brings back its Hosted LLM Gateway inside the separate Go `cmd/guild-gateway` pod set, owning provider keys, authoritative PostgreSQL token/spend accounting, and spend limits](guild-regression-review.md#g17-decision). Which limits must be enforced per org, Team, Member or model, and what should the user see when a limit is reached?
14. **Q14 · Connectors and client compatibility (G18), mostly decided.** [`cmd/guild-gateway` owns both the Hosted LLM Gateway and the Integrations / Tool Gateway (with Obot catalog import minus third-party cloud proxies), Control Center restores the Admin Integrations UI + Effective Member-to-Tool Access view, and Work adds the Member Connections & Onboarding UI with a live required-connection counter badge](guild-regression-review.md#g18-decision). What should happen to the legacy CLI model flag?
15. **Q15 · Operator configuration (G19), decided.** [Control Center manages product settings, workspace branding, and Integrations configuration (backed by `cmd/guild-gateway`), while IdP owns Teams/Roles read-only, kagent owns execution templates, slim Agent Gateway owns admission + Hindsight lifecycle, and telemetry is always on](guild-regression-review.md#g19-decision).
16. **Q16 · Acceptance and rollback.** Who signs off and what evidence is required? After scheduled or external actions have executed under kagent, what is the expected rollback behavior for schedules, pending work, history and any side effects?

## Reply template

```text
Q01 Upgrade model and installations:
Q02 Must ship / can follow / retirement:
Q03 State to preserve and rehearsal data:
Q07 Unmapped legacy Agents:
Q09 Skills, files, Projects and client floor:
Q13 Budget dimensions and limit feedback:
Q14 Connectors and client compatibility:
Q16 Acceptance and rollback:
Other gap decisions by G-ID:
```
