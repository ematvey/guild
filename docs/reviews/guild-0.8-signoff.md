# Guild 0.8.0 sign-off matrix

Verification record for the Guild `0.8.0` Go server implementation, repository restructure (`server/`, `client/`, `controlcenter/`, `packages/{ui,wire,genui}`), harness extensions, and live experimental k3s deployment.

## G01–G19 status matrix

| ID | Scope | Status | Verification evidence |
| --- | --- | --- | --- |
| **G01** | Live App data functions, viewer reach, confirmations, remembered grants, revocation | **Verified** | `server/pkg/apps/apps_test.go` (`TestAppsLifecycleGrantsReachAndNotifications`), `tests/integration/e2e_wiring_test.go` (`409 confirmation_required` → confirmed Gateway call → remembered grant), `client/src/views/apps/bridge.ts` |
| **G02** | Chat-driven App authoring (discover, publish, update, share) + live App list | **Verified** | `server/pkg/mcptools/mcptools_test.go` (`TestGuildToolsMCPEndpointEndToEnd`), `e2e_wiring_test.go` (`app_publish` → `app_list` WS push) |
| **G03** | OpenUI auto-instructions when Generated UI is enabled | **Verified** | `server/pkg/apps/openui.go` (`TestOpenUIPromptDirectives`), `e2e_wiring_test.go` (`turn-instructions/v1` carries OpenUI grammar), `client` OpenUI renderer tests (760/760 client tests pass) |
| **G04** | Keycloak SSO-only sign-in, strict refresh+ID token verification, role (`guild-admin`) & group (`groups` → Teams) sync, zero-bootstrap | **Verified** | `server/pkg/auth/claims_test.go`, `tests/integration/integration_test.go` (`TestKeycloakOIDCRBACGroupSyncRefreshAndRevocation`), `client/src/components/web-login.test.tsx`, live cluster `POST /api/v1/auth/login` & `/bootstrap` → `404` |
| **G05** | Control Center Thread kagent Agent setting, no default-mode Member Agent picker, Session restoration event, `thread_history`/`thread_search` | **Verified** | `server/pkg/threads/threads_test.go` (`TestSessionRestoredAndHistoryAccess`), `e2e_wiring_test.go`, `controlcenter/src/settings/WorkspaceSection.tsx`, `client/src/views/thread/blocks.tsx` |
| **G06** | Remote images default `auto` while preserving saved org `org_kv['remote_images']` | **Verified** | `tests/integration/integration_test.go` (`TestUpgradeFrom0715FixturePreservesAllDataAndSettings` preserves `click` policy from 0.7.15) |
| **G07** | Member-owned recurring Routines in Guild, durable cron scheduler, one-time reminders retired, native-schedule cutover guard | **Verified** | `server/pkg/routines/routines_test.go` (`TestRoutinesCRUDAndOneTimeRejection`, `TestSchedulerConcurrentDoubleClaimAndRestartIdempotency`, `TestNativeScheduleCutoverDisablesUpstreamFirst`), `client/src/views/agents/AgentRoutines.tsx` |
| **G08** | Member-owned Routines delivering to Threads, separate Control Center `routine_kagent_agent`, actionable missing-target error | **Verified** | `server/pkg/routines/routines_test.go` (`TestMissingAgentConfigPreservesRoutineAndHistory`), `e2e_wiring_test.go`, `controlcenter/src/settings/WorkspaceSection.tsx` |
| **G09** | Unattended Routine auto-deny on HITL pauses, terminal failure notice, 3-failure auto-pause + success/resume reset | **Verified** | `server/pkg/kagent/kagent_test.go` (`TestUnattendedAutoDenyHITL`), `server/pkg/routines/routines_test.go` (`TestSchedulerAutoPauseAfterThreeFailuresAndReset`), `e2e_wiring_test.go` |
| **G10** | Coordinator & background workers retired; historical records preserved read-only | **Verified** | `server/pkg/analytics/analytics_test.go` (`TestActivityConversationsFromPGAndRetiredCoordinator`: `410 Gone` on writes, preserved history reads), `TestUpgradeFrom0715FixturePreservesAllDataAndSettings` |
| **G11** | Stop-and-send replaces Steer; verified Harness-gated manual compaction (`guild.dev/compaction-command` + `manual-compaction/v1`) | **Verified** | `server/pkg/kagent/kagent_test.go` (`TestStopAndSendCancellationAndRestartRecovery`, `TestManualCompactionAndContextOccupancy`), `harnesses/adk` & `harnesses/prime` `-race` tests, `protocol/check.mjs`, `client` composer & reducer tests |
| **G12** | Queue Remove + Stop-and-send, FIFO order, atomic queue-to-transcript snapshot | **Verified** | `server/pkg/threads/threads_test.go` (`TestAtomicQueueToTranscriptProjection`), `e2e_wiring_test.go` |
| **G13** | Per-Turn `{{GUILD_INSTRUCTIONS}}` via `turn-instructions/v1` (Skills + Project `AGENTS.md`), Skills discovery & publishing, legacy workspace browser retired | **Verified** | `harnesses/adk/guildext` & `harnesses/prime/shim` concurrent isolation tests, `server/pkg/skills/skills_test.go`, `e2e_wiring_test.go`, `client/src/views/agents/agents-route.test.ts` |
| **G14** | Automatic current/prior attachments, automatic output delivery on file-less turns, audio attachment support | **Verified** | `server/pkg/threads/threads_test.go` (`TestHostedFilesAudioAndPreviewLinks`), `server/pkg/kagent/kagent_test.go` (`TestTurnInstructionsHostedFilesAudioAndUsage`) |
| **G15** | Paired Project tools parity (`project_read`, `project_write`, `project_edit`, `project_exec`), exact bytes, `execpolicy`, approvals, offline handling | **Verified** | `server/pkg/machines/machines_test.go`, `crates/app-server/src/machine_link.rs` (`cargo test --workspace` 201/201 pass), separate `machine-tools` & `machine-tools-write` Actor MCP routes |
| **G16** | Context occupancy A2A extension (`https://guild.dev/extensions/context-occupancy/v1`), `ContextUsage.context_limit`, cleared on compaction/replacement | **Verified** | `harnesses/adk` & `harnesses/prime` tests, `server/pkg/threads/threads_test.go` (`TestContextOccupancyValidationAndNotify`), `server/pkg/kagent/kagent_test.go`, `client` context ring tests |
| **G17** | PostgreSQL-only Guild (ClickHouse removed across server, config, Helm chart); PG `usage_events`, PG Activity totals, PG `skill_read_events` | **Verified** | `server/pkg/analytics/analytics_test.go`, `server/pkg/skills/skills_test.go`, `helm template` (0 `clickhouse` matches), live experimental cluster `clickhouse-0` terminated |
| **G18** | Guild LLM proxy retired (owned by Agent Gateway); direct integration HTTP API retired; member-filtered Personal MCP endpoint (`/api/v1/internal/personal-mcp`) + Work Settings UI; CLI `--model` dropped | **Verified** | `server/pkg/mcp/mcp_test.go` (multi-upstream collision, SSRF, OAuth, cross-member isolation, revocation), `crates/app-server/src/cli.rs`, live cluster `POST /openai/v1/chat/completions` & `/anthropic/v1/messages` → `404` |
| **G19** | Org Admin workspace name & logo editing; always-on telemetry (toggle removed); Keycloak-owned read-only Users/Teams | **Verified** | `tests/integration/integration_test.go` (`TestOrgBrandingLogoSettingsAndAccessGrants`), `controlcenter/src/settings/{WorkspaceSection,UsersSection,TeamsSection}.tsx` |

## Quality gate & build evidence

- `./scripts/check.sh` — **12/12 PASS, 0 skipped**:
  - `cargo-test` (201/201), `server-test` (all 22 Go packages, `-race` verified), `desktop-test` (760/760), `clippy`, `fmt`, `biome`, `windows`, `protocol` (`170` frames, `854` property types), `coherence`, `identifiers`, `typecheck` (5 TS projects), `release` (11/11).
- `cargo test -p guild-desktop` — **13/13 PASS**.
- Harness suites (against clean kagent `v1.0.1` with `-race`): `harnesses/adk/guildext` (5/5), ADK `pkg/a2a`, `pkg/models`, `pkg/agent`, `pkg/mcp` (PASS), `harnesses/prime/shim` (12/12), both static binaries built.
- `Dockerfile.server` multi-stage build — Go static binary + embedded `client/dist` + `controlcenter/dist` built and pushed to the experimental k3d registry.

## Upgrade, live deployment & rollback rehearsal

- **Synthetic 0.7.15 upgrade fixture:** `server/pkg/testutil/fixture0715.go` applies `0001..0145` + `durable_schema`, seeds legacy Member, password admin, Agent, long Thread + S3 attachment/artifact, queued command, data-backed App with grants, paused & native-linked Routines, `remote_images='click'`, and coordinator history, then boots the Go server (`0146..0158`) and runs full E2E checks (`TestUpgradeFrom0715FixturePreservesAllDataAndSettings`, `TestFullEndToEndWiring/Upgraded0715DB`).
- **Live experimental k3s rollout (`namespace: guild`, Helm revision 3):**
  - Applied additive migration `0158_guild_080_core` cleanly on top of the live experimental PostgreSQL database.
  - Terminated `clickhouse-0` (`guild`, `postgres-0`, `guild-objects-0`, `gexp-tunnel` running `1/1 Ready`).
  - Verified `/api/v1/health` version + commit match, `/api/v1/auth/oidc/status` configured, retired password & LLM proxy endpoints return `404`, protected endpoints return `401`, Work (`/`) and Control Center (`/control`) Vite JS assets return `200`, and `RemoteMCPServer`s (`guild-guild-tools`, `guild-machine-tools`, `guild-machine-tools-write`, `guild-personal-mcp`) are registered.
- **Rollback boundary:** All `0.8.0` schema changes in `0158_guild_080_core.sql` are strictly additive (`CREATE TABLE IF NOT EXISTS` / nullable columns / `DEFAULT` values), and `durable_schema` v1–v7 compatibility is preserved (scheduled for consolidation in `0.9.0`). Returning to Helm revision 2 (`0.7.15` TS deployment) requires no destructive schema reversal; only one live server revision should hold Turn/Routine dispatch authority at a time, and any external actions already executed under kagent remain external side effects.

## Explicit deferrals / follow-up outside this change

- **Production deployment & signed desktop client release (`Release 0.8.0`):** Authorized separately via the repository's master release workflow after PR review and operator sign-off.
- **Consolidating legacy `durable_schema` v1–v7:** Retained compatibly in `0.8.0` and marked for consolidation into platform SQL migrations in the next release once historical Pi tables are archived.
- **Rebuilding & rolling custom harness images (`adk-hooks`, `prime-harness`) in the cluster:** Harness overlay patches and Go shim tests are implemented and verified in `harnesses/`; rolling updated harness container images to the cluster's `kagent` namespace is a separate platform image rollout step.
