# Guild

Guild is a self-hosted alternative to Codex and Cowork for teams. Run AI agents on your files, connect them to your tools, and choose which models they use. Chat history and provider keys stay on your server.

![Guild chat analyzing an attached spreadsheet and recommending which support issue to fix first.](docs/screenshots/support-brief.png)

## What you can do

- **Work with your files.** Attach a document in chat or pair the desktop app to work directly in a local project folder.
- **Share agents and skills.** Give teammates an agent with the same instructions and tools. Package a repeatable task as a skill anyone on the team can call with `/name`.
- **Schedule recurring work.** Tell an agent what to do and when. Get the result in chat and review past runs.
- **Control access and spend.** Choose which integrations agents can use, require approval for sensitive actions, and track costs by team, member, or model.

| Skill catalog | Scheduled tasks |
| --- | --- |
| ![Team skills for support, release notes, and shift handoffs.](docs/screenshots/skill-catalog.png) | ![A weekly task with its prompt, delivery chat, and run history.](docs/screenshots/scheduled-task.png) |

## Get started

**Members** can sign in at their organization’s Guild address and select **New** to start a chat. Select **Set up a device** to pair a Mac, Windows, or Linux computer.

**Admins** can [install Guild on Kubernetes](deploy/kubernetes/README.md), then [create the first account and connect a model](deploy/README.md#first-run-bootstrap).

<details>
<summary>Developer quick reference</summary>

Run these commands from the repository root.

```sh
npm ci
npm run tauri --workspace apps/desktop -- dev
scripts/check.sh          # full checks, requires cargo-nextest
scripts/check.sh --fast   # skip Rust and server test suites
```

The clients and server live in `apps/`, the Rust engine in `crates/`, shared TypeScript libraries in `packages/`, and wire contracts in `protocol/`.

[API and CLI examples](docs/api.md) · [Domain model](docs/domain/README.md) · [Desktop builds](docs/clients.md)

</details>
