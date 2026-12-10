# 004 Capabilities

Capabilities include the configured model, tool bindings, Skills, Generated UI and Apps. This document builds on [001 Domain model](001-domain.md) through [003 Execution](003-execution.md).

## Concepts

| Concept | Definition | Rules it keeps | Why it exists |
| --- | --- | --- | --- |
| Provider | An upstream model service | Configured in Guild Gateway with encrypted provider credentials and Org model aliases | A model endpoint and its credential |
| ModelConfig | A kagent model resource | Links the AgentTemplate to Guild Gateway's LLM endpoint | The model used by a hosted Turn |
| Usage event | Tokens and cost attributed to work | Recorded authoritatively in PostgreSQL by Guild Gateway per Org, Member, Team, and model; projected for Guild Usage reporting | Spend enforcement, activity, and usage reporting |
| Tool | One capability the model can call | Is a built-in tool, an Integration tool, a Member's personal OAuth MCP tool, or a Skill tool. Reaches a Turn only through the access rules of 002 | Everything an Agent does outside the model |
| Integration | A third-party service the Org configures in Guild Gateway: org-shared or per-user OAuth MCP | Off until an admin enables it. Has an IdP-Team audience (and optional per-Team required-connection policy) enforced by Guild Gateway (see 002). Its secrets and Member OAuth tokens are encrypted inside Guild Gateway and resolved at call time. Every Tool it declares has a class | Org and personal data sources, under Org control |
| Trait | A capability Guild names and an Integration implements: `web_search`, `web_fetch` | The provider prefixes the callable Tool name. Guild Gateway supplies the connector description and schema. MCP tools use the server’s description and schema | Agents keep the same allowlist entry when the Org swaps vendors |
| Skill | A versioned instruction bundle in the Org registry: `SKILL.md` and its files | Published through one path. Each version is content-addressed by its sha256. A Member installs it, following the latest or a pinned version | Knowledge an Agent loads when it needs it, with provenance |
| Generated UI | Interactive components in an `openui` block in an Agent reply | AgentTemplate instructions describe the component library. The client renders the components and sends interactions as Member messages or opens links | Replies can show structured data or request input |
| App | An HTML page an Agent publishes, with named read-only data functions, that a Member opens from the Apps page | Owned by the Member the publishing Thread acts for. Who may open and edit it is its Access list (see 002): everyone in the Org, Teams, or named Members. Each publish is a new version and the newest runs. The page has no network: it reads Integrations only through safe (`read`-class, no-confirmation) data functions, and every call acts for the viewer. The Apps UI shows each Member whether they can run each App and shows owners a simulated access breakdown per IdP Team | Live views of Org data (dashboards, trackers) that outlast the Thread that made them |
| Data function | One named call an App's page may make: one safe (`read`-class, non-`always_ask`) Integration tool, fixed arguments, and typed, bounded parameters the page fills in | Declared at publish and validated as safe (`read`-class, no confirmation) against the publisher's reach. Runs with the viewer's own IdP Team reach, the Org's curation, and the viewer's personal OAuth connection, with no confirmation dialogs | The page never chooses a tool or mutates external state, so the manifest says everything an App can read |
| Registry item | A catalog entry: a `skill`, an `mcp` server or an `integration` | Unique per (Org, kind, slug). Its review approves one version and hash, and any change returns it to draft | One reviewed catalog for everything installable |

## Models and the gateway

Guild Gateway (`guild-gateway`) runs as a semi-independent Go process and separate pod set within the Guild deployment. It owns the **Hosted LLM Gateway** (OpenAI-compatible `/v1/models`, `/v1/chat/completions`, `/v1/responses` and Anthropic-compatible `/v1/messages`), upstream provider API keys, Org model aliases, streaming, spend limits, and authoritative PostgreSQL usage and cost accounting. kagent Agents (via `ModelConfig`), Guild title/judge helpers, and external OIDC/API-key clients route model traffic through Guild Gateway.

agentgateway stays focused on kagent A2A/gRPC admission and Hindsight MCP lifecycle gating; Guild Gateway owns model routing, spend accounting, and Integration tool provisioning.

## Tools

The hosted `project_status` tool checks the existing Project folder on the
Thread owner's paired Machine. Guild resolves the Actor credential through
kagent, matches its Session and Agent to an active Thread, verifies current
Agent access and Project ownership, and uses the recorded Project root as
the machine request's workdir. The `project_read_text` tool reads UTF-8 files
up to 64 KiB. The paired Machine scopes this operation to the Project root
and rejects symlinks that resolve outside it. The `project_write_text` tool
claims a Member's approval for the exact arguments and the Project binding
captured at Turn admission. Each approval permits one dispatch. The paired
Machine confines the write to that Project and caps the content at 64 KiB.
A deployment with `GUILD_ALLOW_SHELL_TOOLS=1` exposes `project_execute`. Guild
checks the static execution policy and claims approval for the exact command
and Project binding before dispatch. The command starts in the Project
folder under the paired Machine's account with a ten-second limit.

### The tools of a Turn

Every kagent Agent can carry a Guild display name in an annotation and an availability override in a label. Guild-managed and external Agents appear in separate sections of the same registry page. A display name makes an external Agent available by default, subject to readiness and any explicit availability override. The composer uses the display name and keeps selection bound to the Agent UID. The mapped kagent AgentTemplate declares the hosted tool set. Org and personal MCP tools expose curated connection names and schemas through Guild Gateway, which verifies Substrate Actor identity directly via kagent (`ResolveAgentIdentity` + `kagent_identity.session_owner`) and checks current Agent and Member access and any applicable approval receipt before dispatch.

For hosted file transfer, Guild verifies a kagent Actor credential with the
`guild-hosted-files` audience, resolves its current Task and checks the
Member's Agent access. The route lists the Thread's files, marks current
Turn inputs, and streams original bytes. Outputs uploaded under the current
command are attached to that Task's successful assistant reply. Repeating
the filename, content type and bytes within the same command reuses the
attachment.


### Integration reach

Guild's Integration list records the connectors available to an Agent and their class ceilings. An `all` Agent follows enabled Integrations within the derived audience. A `selected` Agent uses explicit grants. The hosted MCP connector enforces current grants at dispatch. kagent configuration controls which connector tools the Agent can call.

### Integrations and Tool Gateway

Guild Gateway (`guild-gateway`) is the single Tool Gateway and Integrations runtime for both hosted kagent Agents (via its Substrate Actor MCP listener) and external MCP clients such as IDEs and CLIs (via its direct OIDC MCP listener, authenticated against the Org's OIDC identity provider). Guild Gateway uses its own encryption key and database role so Guild Server never holds connector secrets, provider API keys, or Member OAuth refresh tokens.

An Integration uses a built-in manifest, an imported MCP catalog definition (including vendor remote and self-hosted containerized entries from the public Obot MCP catalog format, excluding third-party vendor-hosted cloud proxies), or an approved registry bundle naming an MCP server. Guild Gateway discovers its Tools live. A Tool's class (`read`, `write`, or `admin`) comes from the row's curation, the manifest, or the server's annotations and tool name.

An Integration row is one instance of a kind. The row's `kind` names the catalog item it instantiates and its `name` is the instance's own slug; its `label` is the name an admin gives it, shown in the panel. One kind runs any number of instances: five regional analytics clusters are five instances of one kind, each with its own URL, credentials, Tool curation, IdP-Team audience, and grants. The instance slug is the secret key and the Tool namespace, so two instances never collide; a rename moves stored secrets and Trait bindings, and the Tools take the new prefix. Identity changes, settings, and submitted credentials in one save commit together.

Control Center hosts the **Admin Integrations UI** backed by Guild Gateway:

- Admins browse the catalog, configure Integration instances (shared org credentials, OAuth 2.1 Dynamic Client Registration, or Static OAuth client credentials), test connections, and inspect `integration.tool_called` audit logs.
- Admins curate every discovered Tool (enabled/disabled, `read`/`write`/`admin` class, and approval rule) and bind Integrations to **IdP Teams** (audience + ceiling) and **Team-required personal connection lists** (which per-user OAuth Integrations each IdP Team is expected to connect).
- Control Center displays an **Effective Tool Access view** showing which Members have access to which Tools based on their projected IdP Teams and Roles, Integration audiences, tool curation, and personal OAuth connection state.

The slugs `catalog`, `connect` and `sources` are reserved addresses of the Control Center Integrations page.

Work hosts the **Member Connections & Onboarding UI** focused on every Member connecting their own accounts for the per-user OAuth Integrations dictated for their IdP Team(s):

- A first-run **Onboarding screen** presents the Integrations required for the Member's Team(s) with one-click OAuth 2.1 (PKCE, DCR or Static OAuth) connection controls.
- A dedicated **Connections** section in the Work UI shows all Integrations available to the Member's Teams, clearly separates required vs optional connections, and carries a live **notification counter badge** (pushed over the member WebSocket) reminding the Member how many required Team Integrations are unconnected or need re-authorization.
- Browser OAuth callbacks land directly on Guild Gateway (`/oauth/mcp/callback`), which validates state/PKCE, stores encrypted refresh/access tokens in its isolated vault, probes live tool discovery, and notifies Guild Server to push updated connection status and badge counts to the Member's sockets.
- Connected personal Integrations are available automatically to that Member's hosted Turns (through Guild Gateway's Actor MCP endpoint) and to that Member's direct OIDC MCP clients (through Guild Gateway's direct OIDC MCP endpoint), strictly scoped to that Member. Non-human (`bot`) Actors never receive personal OAuth Integrations.

Each Integration adds its Tools as `<slug>_<tool>`. This includes the selected providers' Trait Tools. Each Integration exposes a `<slug>_list_tools` tool that returns the exact names and JSON schemas of its Tools the Turn may call. Curation and the Agent's Integration list decide which of its Tools a Turn sees (see 002). For an authenticated hosted tool call, Guild Gateway propagates runtime trace context so connector spans join the Task trace.

Hosted agent instructions come from the kagent AgentTemplate and durable
recall comes from Hindsight. File access for a paired Project uses its paired
Machine and scope.

## Skills

A Skill's slug, description and body are English. Members read the catalog
across teams, so one language is the rule. Nothing checks it: the publish
path validates structure, not language, and the rule holds through review.

### Publishing

A publish uploads a bundle, which is a `tar.gz` with a manifest. The publish path checks it for traversal and size, stores it under its sha256, and records the version with its `SKILL.md` text and file list. The HTTP route, the skills editor and the `push_skill` tool all publish through this one path.

A publish is refused when:

- the item is tombstoned;
- the item is maintainer-gated and the publisher is not its owner, a member of its owning team, or an admin;
- the version is older than the latest.

### Reading

An Agent reads a Skill with `read_skill`. The lookup goes in this order:

1. A `skills/<slug>` folder in the Thread's own files wins. It installs nothing and records no read.
2. Otherwise the Org's item, at the Member's pinned version or the latest. The first read installs it for the Member, unpinned.
3. The answer carries a provenance line: version, publisher, date, owner, fork origin and sha256.

Every read is recorded with Org, Member, Team and Thread. The prompt's Skills index lists the Member's installs with their pin, then the Org's other Skills marked as such.

### Machine sync

A Member's installs are also kept on each of their Machines, in `~/.agents/skills`. The server pushes the install list to online Machines when it changes. A Machine pulls the list when it connects.

The Machine converges its folder to the list: it verifies each bundle's sha256, extracts it with a provenance file, and removes folders that have a provenance file but are no longer listed. A folder without a provenance file is the Member's own and is never touched.

### Specialists

Specialist instructions and tool bindings live in the deployment’s kagent AgentTemplate. The kagent Agent carries its identity and Guild availability. Control Center lists provisioned Agents and manages their Guild access. Deployment operators provision and configure hosted Agent definitions.

## Generated UI

A hosted Agent can emit OpenUI Lang when its kagent AgentTemplate includes the OpenUI component instructions.

The reply stays Markdown. A fenced block tagged `openui` renders in place as components, streaming as it arrives; every other fence stays code. The library is layout (Stack, Card, Grid, Tabs, Accordion, Modal, Carousel), content (Text, Metric, Callout, List, Facts, Tags, Progress, Steps, EntityList, CodeBlock, Image, ImageGallery), data (Table, BarChart, LineChart, PieChart, ScatterChart, RadarChart, RadialChart, StackedBar) and interaction (Buttons, FollowUps, Form and its fields: Input, TextArea, Select, Checkbox, RadioGroup, CheckBoxGroup, Switch, Slider, DatePicker, OptionCards, Chips, EditableTable). Programs may use `$variables` with `@Set`/`@Reset` and the built-in data functions; those act inside the block and send nothing. A program can only instantiate those components:

- `@ToAssistant(message)` sends the message as the Member's next message in the Thread, with the submitted Form's values as `name: value` lines. It queues while a Turn runs, like any send.
- `@OpenUrl(url)` opens an `http`, `https` or `mailto` link outside the app; any other scheme is dropped.
- `Query`, `Mutation` and custom actions have no provider: a block never calls a Tool, so every Tool still passes the Approval and exec-policy gates of a Turn.

Images in agent content — Generated UI and chat Markdown alike — come from three sources. A Guild attachment (`attachment:<id>`, the id `send_file` returns) and an inline `data:image` URL always show. A remote `http(s)` image follows the deployment's **remote-image policy**, set by `GUILD_REMOTE_IMAGES`: `auto` (the default) loads it at once, `click` shows a placeholder with its description and full URL until the reader clicks, `never` shows only its description and full URL (the path and query are where an exfiltration attempt would sit, so the reader sees all of it). A remote request goes out without a referrer, but its host sees the full URL, so content that steers the model can carry data out in an image URL; the policy is set by the deployment operator. The policy reaches clients on the `workspace_identity` frame.

A block is a dialog: it takes one answer. Once any user message follows it in the Thread (a click on one of its buttons, or anything the Member typed), its buttons and fields settle, and the button whose message answered it stays marked. The state comes from the transcript, so it holds on reload and on every device; Tabs still switch and `@OpenUrl` buttons still open. Controls are also disabled while the block streams and wherever the transcript is read-only (Activity). A block that renders nothing shows as its code.

## Apps

An Agent with the App tools works with the Apps its Member can open. The tools are `list_apps` (the Apps, their ids, owners, versions, functions and whether the Member may edit each), `read_app` (one App's manifest and Access list, and its page HTML written into the workspace so the Agent can edit it), `publish_app` (a new App, or a new version of any App the Member may edit), `set_app_access` (the Access list, which needs `edit`), and `call_app` (one data function, as the Member).

The `apps` Code Mode namespace offers `list_apps` for discovering the Apps the Member can open. The tool accepts a search query and includes each matching App’s functions and edit access.

A publish checks every data function against that Member's reach and validates that every referenced tool is **safe** (`read`-class and not curated `always_ask`) before storing anything. A wrong tool name, an Integration outside the publisher's audience, or any `write`-class, `admin`-class, or confirmation-gated tool is refused at publish so the Agent can fix it.

A data function names an Integration slug, a safe (`read`-class) tool (as `<slug>_list_tools` shows it), fixed arguments, and typed, bounded parameters. `{"$param": "<name>"}` in the arguments marks where a parameter goes. A parameter has a type (`string`, `number`, `integer`, `boolean`) and may have `enum`, `default`, `required`, `max_length` (strings, 1,000 by default), `minimum` and `maximum`. A call that passes an undeclared parameter, misses a required one, or breaks a bound is refused. An omitted optional parameter drops its argument. A value is always data: it never becomes a key or another hole.

Apps never invoke `write`-class, `admin`-class, or `always_ask` tools and never prompt for tool confirmations. If an Integration's tool curation later raises a tool above `read` or marks it `always_ask` or disabled, calls to that App function are refused at runtime until the App is updated to use safe tools.

The Apps page lists the Apps whose Access list reaches the Member, and an admin reads every App of the Org; the `app_list` frame keeps it live. For each App:

- **Member access visibility:** The UI shows the Member whether they can run the App now (`ready`), whether they need to connect one or more personal OAuth Integrations first (with direct links to Connections), or whether their IdP Teams lack access to required Integrations/tools (`unavailable`, naming the missing capability).
- **Owner Team access simulation:** For App owners, `edit` collaborators, and admins, the App view displays a **simulated access check per IdP Team** evaluated against the App's declared data functions, each Team's Integration audience, and current tool curation — showing which IdP Teams can run the App, which Teams are blocked (and by which tool/Integration), and which Teams require Members to connect a personal account first.

Opening an App frames its page from a signed, ten-minute link, under a policy that gives the page an opaque origin and no channel out: no fetch or socket, no remote image, no popup, no form target, no navigation of the app. Scripts, styles and fonts load from three public CDNs and Google Fonts. Guild puts a bridge script first in the page; `guild.call(name, params)` posts to the framing client, which calls the function route through Guild Gateway with the viewer's session and posts the result back. The client answers only its own frame's window.

Every call acts for the viewer: their IdP Team Integration audience ceilings, the Org's tool curation (rechecking that the tool is still safe `read`-class and not `always_ask`), their connected personal OAuth account where required, and the `integration.tool_called` event with `via: "app"`, the App, and the function. Because Apps are restricted strictly to safe tools, permitted calls run directly without confirmation dialogs or standing App grants. One Member may call one App at most 120 times a minute, and a result over 4 MiB is refused.

An Agent's `call_app` runs the same safe read-only function through the same rules for the Member the Thread acts for, with the same audit event.

An App's Access list decides who may open it and who may edit it: an `edit` entry publishes a new version, renames the App and changes its list. The owner, or an admin, deletes it. A new App starts with an empty list, so only its owner opens it.

## Rejected

| Rejected | Reason |
| --- | --- |
| A model choice per Thread | The model belongs to the Agent (see 001) |
| Generated UI that calls Tools from the block (OpenUI `Query`/`Mutation`) | It would run Tools outside a Turn, past Approvals and exec policy; a button asks the Agent instead. Apps call Tools outside a Turn only through published, safe (`read`-class) data functions acting as the viewer |
| Apps calling `write`, `admin`, or confirmation-gated Tools | Apps must not rely on tool confirmation dialogs; restricting Apps strictly to safe read-only tools keeps App execution predictable and non-destructive |
| An App calling any Tool with any arguments | Untrusted page code would choose the call; a data function fixes the tool and the argument shape, and the page fills bounded holes |
| An App acting as its author | A shared App would hand the author's Integration reach to everyone who opens it |
| An Agent editing an App it may only open | The Access list is the rule: `read` opens and calls, `edit` publishes and shares |
| Local Team or Role editing inside Guild | Authentication, Teams, and Roles belong to the OIDC identity provider so offboarding and group changes stay authoritative |
| Third-party cloud-hosted MCP proxies for private Org data (e.g. external email/drive proxy domains) | Org email, drive, and CRM credentials and payloads must stay inside the Org's own deployment boundary |
| The vendor's hosted gateway or chat client for Generated UI | Org traffic stays on Guild Gateway, and the Thread stays on the member socket |
| Showing provider model ids | Members see the Org's aliases, and the id stays a wire identifier |
| An approval that survives a new version | A review covers one version and hash, so a change returns the item to draft |
| Removing unmanaged skill folders on a Machine | Only folders the sync wrote, marked by their provenance file, are its to remove |

## Open questions

- **App review.** Sharing an App needs no review: it never widens anyone's reach and calls only safe read-only tools. An admin approval before `org` visibility, like a Registry item's, is the next gate if Apps start to matter.
- **App channels the policy cannot close.** WebRTC and DNS prefetch can carry data out of a page in some browsers whatever its policy says. The page's data is what the viewer may read anyway.

- **Skill scope.** Installs and pins are per Member, so two Members using one shared Agent may get different Skills from it. The alternative is a per-Agent skill set (`selected` or `all`), like the tool allowlist.
- **Bundle trust.** Registry bundles are content-addressed but not signed. Only desktop releases are signed.

## Desktop releases

A Release names signed desktop artifacts for one product version. GitHub hosts
six artifacts for four platforms. The running server's embedded version and
source commit identify the only release it can offer. The server resolves the
exact tag in its configured repository and checks its commit, artifact names,
sizes, digests and signature metadata before serving any of it. The updater
manifest is absent until a complete matching release is available.
The client persists its stable/develop preference and revalidates each offer
against its paired server, channel and observed server version.

Only a stable release on master changes the committed product version. Branch
and local builds stamp a temporary preview version in their build checkout.
The source commit is release provenance, separate from the version identifier.

Release workflows run on develop and master pushes. Stable version increments
originate on master and synchronize to develop through a version-only PR after
publication. Develop release retention keeps the newest ten, those younger than
fourteen days, and installation pins; stable releases are retained.
