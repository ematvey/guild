# Guild

Guild is a self-hosted alternative to Codex and Cowork for teams. Choose your models and connect agents to your files and tools. Guild stores chat history and provider keys on your server. Model calls send the request context and the configured provider credential to the selected model endpoint.

![A Guild chat uses a ticket export to identify password resets as the most common support issue.](docs/screenshots/support-brief.png)

## What you can do

- **Work with your files.** Attach a document in chat or pair the desktop app to let an agent work in a local project folder.
- **Share agents and skills.** Give teammates access to an agent with its own instructions and tools. Turn a procedure into a skill they can use in chat with `/name`.
- **Schedule recurring work.** Have an agent deliver a brief every Monday. Open **Scheduled tasks** to review its instructions and past runs.
- **Manage access and costs.** Choose which integrations agents can use, require approval for sensitive actions, and track costs by team, member, or model.

| Skill catalog | Scheduled tasks |
| --- | --- |
| ![The skill catalog lists support briefs, release notes, and shift handoffs.](docs/screenshots/skill-catalog.png) | ![A Monday task shows its instructions, delivery chat, and three previous runs.](docs/screenshots/scheduled-task.png) |

## Get started

**Join a workspace.** Sign in at your organization’s Guild address and select **New**. To use local files, pair your computer through **Set up a device**.

**Host a workspace.** Follow the [Kubernetes installation guide](deploy/kubernetes/README.md), then [create the first admin account and connect a model](deploy/README.md#first-run-bootstrap).

<details>
<summary>Developer quick reference</summary>

From the repository root, install dependencies and start the desktop app.

```sh
npm ci
npm run tauri --workspace apps/desktop -- dev
```

Run `scripts/check.sh` for the full checks (requires `cargo-nextest` and Helm) or `scripts/check.sh --fast` to skip the Rust and server test suites.

The clients and server live in `apps/`, the Rust engine in `crates/`, shared TypeScript libraries in `packages/`, and wire contracts in `protocol/`.

[API and CLI examples](docs/api.md) · [Domain model](docs/domain/README.md) · [Desktop builds](docs/clients.md)

</details>
