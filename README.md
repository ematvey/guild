# Guild

Guild is a self-hosted workspace where your team can put AI agents to work on its own files and tools. You can start with a question in chat, share the method that produced a good answer, and schedule an agent to do the work again. Your organization chooses the models, holds the provider keys, and can see what the work costs.

[Join or set up a workspace](#run-guild-for-your-organization)

## Start with a decision

Suppose you lead a support team and have one engineering slot this week. Attach the latest ticket export and ask, “Which issue should we fix first?” In this example, 18 of 40 tickets concern password resets. The agent shows what customers reported, suggests a change to the reset screen, and names a way to measure whether it helped.

![Guild chat showing the attached ticket export, a breakdown of three support issues, and a recommended fix for repeat password resets.](docs/screenshots/support-brief.png)

You can ask a follow-up in the same chat or have the agent write a brief you can download. Files the agent works on can live in its server workspace. When the source material is in a folder on your computer, pair the desktop app and create a **Project** for that folder.

## Give the team a method it can reuse

A **skill** is a set of instructions you can call by name. The example team keeps its ticket-grouping rules and brief format in a skill called `support-brief`. A teammate can open **Customize**, install the skill, and type `/support-brief` in a new chat with the next export.

![Guild’s skill catalog showing the installed support-brief skill alongside release notes, shift handoff, and other example team skills.](docs/screenshots/skill-catalog.png)

You can also share an **agent** when the job needs its own working files and access to tools. For example, a support agent can keep the team’s triage guide in its workspace and use an approved integration to look up tickets. Teammates use the same agent and each has their own conversation. Files saved in the agent’s workspace are shared across those conversations.

## Put the weekly brief on the calendar

Once the agent has access to the weekly export, give it a standing request in chat.

> Every Monday at 09:00 UTC, review the latest tickets and post one fix we should prioritize.

Open **Scheduled tasks** to see the prompt, the next run, where the brief goes, and the history of past runs.

![A weekly support brief scheduled for Monday at 09:00 UTC, with its instructions, delivery chat, and three previous runs.](docs/screenshots/scheduled-task.png)

## Run Guild for your organization

Your Guild server stores chat history, agent workspaces, skills, and credentials. It sends model requests to the providers you configure. In **Control Center**, admins choose which models and integrations are available, manage access to shared agents, and review usage and cost by team, member, or model. Approval settings let members review actions an agent wants to take on a paired computer or through an integration.

- **Join an existing workspace.** Open your organization’s Guild address, sign in, and select **New** to start a chat. To work with local files, open **Set up a device** to pair the desktop app for macOS, Windows, or Linux.
- **Set up a workspace.** Install Guild on Kubernetes with Helm, create the first admin account, then add a provider key and enable a model. Follow the [installation guide](deploy/kubernetes/README.md) and [first-run setup](deploy/README.md#first-run-bootstrap).

<details>
<summary>Build, test, and explore the source</summary>

From the repository root, install the workspace dependencies and launch the desktop app with these commands.

```sh
npm ci
npm run tauri --workspace apps/desktop -- dev
```

Run the full local check with `scripts/check.sh` (requires `cargo-nextest`). For a shorter pass that skips the Rust and server test suites, use `scripts/check.sh --fast`.

| Directory | Contents |
| --- | --- |
| `apps/desktop`, `apps/control-center` | Browser and desktop workspace, administration UI |
| `apps/server` | Organization server, HTTP API, database migrations |
| `crates/` | Local engine, shared tools, Rust protocol types |
| `packages/` | UI components, generated UI library, TypeScript wire types, integration SDK |
| `protocol/` | Wire schemas, fixtures, compatibility checks |
| `deploy/kubernetes/` | Helm chart and cluster manifests |

See the [API and CLI examples](docs/api.md), [domain model](docs/domain/README.md), and [desktop build and release guide](docs/clients.md).

</details>
