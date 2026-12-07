# Guild Harness hooks

The ADK Harness image dispatches two lifecycle hooks to an installation-managed
memory service. The patched kagent controller takes the Agent's
`guild.dev/hooks` annotation and compiles it into the runtime revision for a
Harness marked `guild.dev/hooks: v1`. Control Center writes two booleans,
`firstPrompt` and `successfulTurn`. An installation configures the HTTPS or in-cluster Service
`GUILD_HOOKS_ENDPOINT` on the Harness and points it at the memory service's
`/v1/hooks` route.

The compiler requests an Actor JWT scoped to the hook origin. The hook service
requires audience `guild-harness-hooks`, resolves the credential through
kagent, checks that the request belongs to its Actor Session and Agent, and
reads the Session owner from the authenticated kagent controller response. kagent includes the owner only for the dedicated hook audience. The service
checks the Agent's current hook settings before contacting Hindsight. The
request supplies neither an owner nor a bank. Private banks are keyed by the
Agent UID and kagent Session owner. The published bank uses the same Agent
identity. A completed turn retains bounded member and final-answer text with
the kagent Session and Task IDs as the idempotent document ID.

Build the three images with `./build.sh KAGENT_CHECKOUT IMAGE_PREFIX`. Supply
the active ADK overlay patch as the third argument when the installation
uses a patched ADK baseline. The memory service listens on port 8080 behind
the private gateway route. Configure `KAGENT_CONTROLLER_ADDR`,
`HINDSIGHT_URL`, and, when configured on Hindsight, `HINDSIGHT_API_KEY` on
the service. [Example resources](example.yaml) show the workload and Harness.

Restrict the memory Service to the private gateway route and permit its egress to
the kagent controller and Hindsight.

Before enabling hooks for an existing Guild Agent, verify a direct kagent
Session with credential injection and prove isolation between two different
Session owners. Existing Guild banks use Guild IDs, so preserve their content
through a verified identity mapping before switching those Agents to hook
memory. Claude and Codex need their own adapters for this same service.
