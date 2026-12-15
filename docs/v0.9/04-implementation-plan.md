# Guild v0.9 Implementation Status

This document records the current implementation status of the v0.9 Substrate runtime. The architecture is described in [00-architecture-overview.md](00-architecture-overview.md), [01-substrate-integration.md](01-substrate-integration.md), [02-harness-grpc-protocol.md](02-harness-grpc-protocol.md), and [03-subagents-profiles-hooks.md](03-subagents-profiles-hooks.md).

## 1. Milestone Status

| Milestone | Status | Present state |
| --- | --- | --- |
| M0: Proto and Substrate SDK | Partial | `proto/guild/harness/v1/harness.proto`, `scripts/gen-proto.sh`, `server/pkg/harnesspb`, `server/pkg/substrate`, and `server/pkg/substrate/subtest` exist. There is no `server/pkg/harnesspb/conformance` package and no `harnesses/py-sdk` Python stub package. |
| M1: Gateway ActorJWT and workload identity | Done | `guild-gateway` and `guild-server` verify ES256 Actor JWTs against `ate-idp-server` JWKS and active `actor_bindings`. Actor lookups resolve principal kind, roles, tool allowlist/denylist, and workload `IsBot` policy. Hosted-files authentication uses the same Actor verifier. |
| M2: Runtime, migration, profiles, and hooks | Mostly done | `server/migrations/0164_v09_substrate_runtime.sql` exists, with later runtime migrations `0165` through `0170`. `server/pkg/runtime` implements Turn runtime, Harness/Profile store, Actor provisioning, lifecycle hooks, approvals, titles, and recovery. Legacy `kagent_*` columns remain in routine and telemetry compatibility paths. |
| M3: General and Prime v2 Harnesses | Partial | `server/cmd/guild-harness-general` and `server/cmd/guild-harness-prime` implement `guild.harness.v1.HarnessService`; `harnesses/general/Dockerfile` and `harnesses/prime-v2/Dockerfile` build them. Prime v2 advertises no thinking, steering, approvals, `ask_user`, or subagents. `harnesses/adk` and `harnesses/prime` remain as legacy A2A images. |
| M4: Native subagents and Headless API | Mostly done | `server/pkg/runtime/subagents.go` implements Thread-scoped subagents with ephemeral Substrate Actors, identity inheritance, narrowed tool allowlists, recursive cancellation, and durable async wakeup. Live UI projection uses `subagent_tree` frames. Headless routes live in `server/pkg/runtime/http.go`. The A2A compatibility adapter is not implemented. |
| M5: Live cluster cutover | Operational | The Helm chart has Substrate values and templates. Cluster state is not stored in this repository. Do not treat this document as evidence that a cluster cutover is complete. |
| M6: Claude Code and Codex Harnesses | Not implemented | The repository has no `harnesses/claude-code` or `harnesses/codex` directory. |

## 2. Verification Gates

The repository keeps these checks:

1. **Repository gate**: `./scripts/check.sh` runs Go build and tests, linter, frontend typecheck/build, and `python3 scripts/check-identifiers.py`.
2. **Cluster-free runtime tests**: `server/pkg/substrate/subtest` provides an in-memory Substrate mock. Runtime tests exercise streaming, reconnects, approvals, compaction, hooks, and subagents in `go test -race` without Kubernetes.
3. **Browser E2E**: `./scripts/e2e-browser.sh` runs Chromium checks against the mock Substrate backend.
4. **Cluster smoke checks**: these run on the target Kubernetes deployment stack. They are not part of this repository's automated test gate.

## 3. Environment and Configuration

The current environment names are:

- Substrate API and router: `GUILD_SUBSTRATE_API_ADDR` (fallback `GUILD_SUBSTRATE_API_TARGET`) and `GUILD_SUBSTRATE_ROUTER_ADDR`.
- Actor JWT verification: `GUILD_ACTOR_JWT_ISSUER` and `GUILD_ACTOR_JWT_JWKS_URL`, with legacy fallbacks `GUILD_SUBSTRATE_IDP_ISSUER` and `GUILD_SUBSTRATE_IDP_JWKS_URL`. The server does not read `ATE_IDP_JWKS_URL`.
- Actor JWT audiences: `GUILD_ACTOR_JWT_CONTROL_AUDIENCE` for `guild-server` (default `guild-control`) and `GUILD_ACTOR_JWT_AUDIENCE` for `guild-gateway` (default `guild-gateway`).
- Built-in Harness images: `GUILD_HARNESS_GENERAL_IMAGE` seeds slug `general`; `GUILD_HARNESS_PRIME_IMAGE` seeds slug `prime-v2`.
- Default model route: `GUILD_DEFAULT_MODEL_ROUTE`.

## 4. Remaining Work

- Add the missing Python gRPC stub package and the reusable Harness conformance test suite if they are still required.
- Decide whether to remove the legacy `harnesses/adk` and `harnesses/prime` directories. They are not seeded or deployed by the current chart.
- Add the A2A compatibility adapter only if external interoperability requires it.
- Add Claude Code and Codex Harnesses if those runtimes are required.
- Clean up legacy `kagent_*` compatibility columns and references in routines and telemetry when existing databases no longer need them.
- Verify the live cluster cutover and the smoke matrix on the target deployment stack.

## 5. Risk Register

| Risk | Impact | Mitigation |
| --- | --- | --- |
| `atenet-router` drops idle gRPC streams during long LLM calls | Interrupted UI streaming or duplicate tool execution | Use HTTP/2 keepalive. Harnesses journal every `ServerFrame` by monotonic `seq`. Runtime reconnects with `StartTurn(resume_after_seq)` or `ResumeStream` for exact-once replay. |
| Actor cold-start latency feels slow on first prompt | Sluggish Thread startup | Use a small static Go binary for `general`, return `200` on `/readyz` as soon as the gRPC listener binds, size `WorkerPool/guild-default` warm capacity, and show `starting` and `recalling_memory` phases. |
| Runaway subagent recursion or token spend | Quota exhaustion or Actor pressure | Enforce `max_depth <= 3`, `max_concurrent`, `max_total_per_turn`, and `max_timeout_seconds` in Guild Runtime. Enforce `model_routes.monthly_spend_limit_usd` in `guild-gateway`. Cascade-cancel descendants on parent stop. Run the orphan-Actor reaper. |
| External MCP lifecycle hook is slow or down | Blocked Member Turns | Use bounded `timeout_ms` and `fail_open: true` on memory recall hooks. Run `after_turn` retention asynchronously with deterministic `turn:<turn_id>` document IDs. |
| `guild-server` rolling restart during active Turns | Orphaned `running` `turn_commands` | Active `turn_commands` carry `runtime_run_id` and `last_harness_seq`. Startup `Recover` reattaches or settles in-flight Turns. |
| Stale `ActorJWT` reuse after subagent finishes | Unauthorized post-completion tool calls | `guild-gateway` checks `actor_bindings.revoked_at IS NULL` on every request. Guild Runtime sets `revoked_at = now()` on child settlement before Actor teardown completes. |
