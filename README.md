# Guild

Guild is a self-hosted alternative to Codex and Cowork for teams. Connect agents to your files, tools, and MCP servers while keeping chat history, credentials, and execution under your organization's control.

![A Guild chat uses a ticket export to identify password resets as the most common support issue.](docs/screenshots/support-brief.png)

## What you can do

- **Work with your files.** Attach documents, images, or audio in chat, or pair the desktop app to let an agent work in a local project folder.
- **Share skills and apps.** Turn repeatable procedures into versioned skills and publish interactive apps backed by live data functions with per-viewer permissions.
- **Schedule recurring work.** Create recurring routines on a cron schedule that deliver updates into a linked thread and pause automatically after repeated failures.
- **Manage access and visibility.** Sign in through Keycloak SSO with role and group sync, require approval for sensitive tool calls, and review token usage and activity by team, member, or model.

| Skill catalog | Scheduled tasks |
| --- | --- |
| ![The skill catalog lists support briefs, release notes, and shift handoffs.](docs/screenshots/skill-catalog.png) | ![A Monday task shows its instructions, delivery chat, and three previous runs.](docs/screenshots/scheduled-task.png) |

## Get started

**Join a workspace.** Sign in through your organization’s SSO at your Guild address and select **New**. To work with local project folders, pair your computer through **Set up a device**.

**Host a workspace.** Follow the [Kubernetes installation guide](deploy/kubernetes/README.md) to configure PostgreSQL, S3-compatible object storage, Core NATS, Keycloak OIDC, Restate hosted execution, and the Substrate and Guild Gateway integrations. Signing in with a Keycloak account carrying the configured admin role (`guild-admin` by default) initializes the organization and grants Control Center access.

<details>
<summary>Developer quick reference</summary>

From the repository root, install workspace dependencies and start the desktop app or run the Go server tests:

```sh
npm ci
npm run tauri --workspace client -- dev
(cd server && go test ./...)
```

Run `scripts/check.sh` for the full quality gate (requires `cargo-nextest` and Go) or `scripts/check.sh --fast` to skip the Rust and Go server test suites. Build the server container image with `Dockerfile.server`.

Repository layout:

- `server/` — Go binaries (`guild-server`, `guild-worker`, `guild-gateway`, `guild-sandboxd`), PostgreSQL migrations, and static exec-policy rules
- `client/` — Work web SPA, Tauri desktop client (`client/src-tauri`), and Rust workspace (`client/Cargo.toml`, `client/crates/`: `guild-core`, `app-server`, `protocol`)
- `controlcenter/` — Control Center web SPA (served at `/control`)
- `packages/` — Shared TypeScript libraries (`ui`, `wire`)
- `harnesses/` — Built-in sandbox container image (`harnesses/sandbox/Dockerfile`)
- `protocol/` — JSON Schema wire contracts and fixtures
- `tests/` — Standalone integration, protocol contract (`tests/integration/`), and Chromium browser E2E (`tests/e2e/`, run via `scripts/e2e-browser.sh`) suites

[API and CLI examples](docs/api.md) · [Domain model](docs/domain/README.md) · [Desktop builds](docs/clients.md) · [Sandbox runtime](docs/harnesses.md)

</details>
