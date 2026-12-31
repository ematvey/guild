# Guild UI Design Philosophy & System (`DESIGN.md`)

This document captures the visual language, layout craft, and interaction principles behind Guild's modern Work surfaces — specifically **Boards**, **Task Cards & Drawers**, **Channels**, the **Workspace Rail**, and **Agents** — so every human and agent contributing to the client builds to the same bar.

---

## 1. Core Philosophy: Quiet Chrome, High-Density Document Feel

Guild should feel like a **calm, tactile instrument** (in the lineage of Linear, Notion, and native macOS apps), never like a legacy SaaS admin form.

- **Canvas over boxes**: Treat detail pages as borderless documents, not stacked card grids. Titles, `@handles`, summaries, and instructions live directly on the background surface (`bg-transparent`, zero borders, zero resize handles, zero focus rings). Structure comes from **typography, spacing, and hairline dividers (`border-border/40` or `border-border/50`)** — not rectangular boxes.
- **Hierarchy through weight and tone, not decoration**: Use `text-foreground`, `text-muted-foreground`, and `text-muted-foreground/65` with font weight (`font-semibold` vs `font-medium` vs normal) instead of colored containers or uppercase shouty headers.
- **Zero pill badges or bordered tags**: Never render `Badge` pills, rounded-full status chips, or bordered metadata tags. Communicate state with a **6px semantic dot** (`size-1.5 rounded-full`), a **clean Hugeicon** (`1.85` stroke), or **middle-dot (`·`) separated muted text** (`Unified brain · ventura · @fm-trainer`).
- **Inline prose widgets are links, never pills**: Inline widgets inside message prose — task references (`[data-task-ref]`), Space/project document citations (`[data-space-citation]`), `@mentions`, `#channel` links, and internal entity links — must render in `inline` flow as non-blue underlined links (`font-medium text-foreground underline decoration-foreground/25 decoration-1 underline-offset-[3px] hover:decoration-foreground/70`) with inline icons (`inline size-[0.95em] align-[-0.15em] mr-1 text-muted-foreground`). Never apply `inline-flex`, `bg-*`, `border*`, `rounded-*`, `px-*`, or `py-*` to inline message widgets so long labels wrap naturally with surrounding prose and never offset line-height. Likewise, inline `<code>` inside prose renders cleanly as plain monospace (`font-mono text-[0.9em]`) with no background fill, border, rounding, or padding (only fenced `<pre>` blocks carry a block surface).
- **Explicit Save / Revert**: Edits to agents, tasks, and configuration require explicit **Save** (or `⌘S` / `Ctrl+S`) or **Revert** — never silently autosave on blur or accidental click.

---

## 2. Structural Patterns Across Surfaces

### A. The Shared 44px Top Toolbar (`TOP_ROW`)
Every top-level surface and detail view starts with the exact same **44px (`TOP_ROW`)** borderless header with a subtle bottom hairline (`border-b border-border/50`) and native window-chrome insets (`CAPTION_BUTTONS_INSET`, `titleBarDragDeep`):
- **Directory pages** (`Agents`, `Channels`, `Tasks`): Bold section title + immediate ghost `+` icon button right next to it, with secondary navigation on the right.
- **Detail pages** (`Agents / Research Lead`, `Channels / #research`, `#research / Board Settings`): Clickable parent breadcrumb `/` bold item title + a single **down-chevron (`ArrowDown01Icon`) dropdown menu** holding destructive and secondary actions (Delete, Open thread, Settings). Never clutter the top bar with row after row of buttons, and **never show a redundant `←` back arrow beside clickable breadcrumbs** — the parent breadcrumb segment is the back action.

### B. Two-Column Document + Resizable Properties Inspector
For rich entities (**Tasks**, **Agents**, **Projects**):
- **Left primary canvas (`flex-1`)**: Generous breathing room (`px-6 lg:px-10 py-7`, `max-w-2xl`), containing the borderless inline title, subtitle/handle, auto-growing document body (description or instructions), and structured hairline-divided lists (delegation graph, activity timeline).
- **Right Properties rail (`border-l border-border/50`, drag-resizable)**:
  - Always **drag-resizable** via `trackDrag` (clamped e.g. `240px–440px`, persisted in `localStorage`) with a 4px hit target and 1px hover hairline on its left edge.
  - Uses a uniform **2-column key-value grid** (`grid-cols-[100px_1fr] items-center gap-2 py-1`): muted `text-xs` label on the left, borderless ghost dropdown trigger (`hover:bg-accent/50 rounded-md px-1.5 py-1`) on the right.
  - On narrow screens (`< lg`), gracefully stacks without trapping the composer or overflowing horizontally.

### C. Boards & Kanban Columns (`ChannelBoardView`)
- **Borderless columns**: Columns sit directly on the canvas (`w-[272px]`) with no heavy column box.
- **Single-line column header**: Status icon + `FadeText` status name + muted `tabular-nums` count on the left; inline **stacked listener avatars** (overlapping `-space-x-1.5`) + hover-revealed `+` quick-add on the right — everything aligned on one crisp horizontal line.
- **Opaque backing on overlapping avatars**: Any overlapping circular avatar stack **must** wrap each tinted circle in an opaque `bg-background ring-2 ring-background` shell so translucent tints never bleed through the avatar underneath.
- **Quiet cards**: Minimal border (`border-border/50`), subtle hover elevation, compact single-line metadata footer (assignee icon, comment count, thread icon), and inline quick-add without modal friction.

### D. Activity Timelines & Comments (`ChannelTaskDrawer`)
- **Uniform activity rhythm**: System events (`Research Lead moved to Needs Review · 5m`) and comment headers (`Research Lead left a comment · 5m`) share the exact same `text-xs` baseline, icon size, and alignment so the timeline scans cleanly.
- **Indented content cards for comment bodies only**: The author/action line stays part of the activity stream; only the comment Markdown body sits inside a left-indented (`ml-6`) subtle bordered card (`rounded-lg border border-border/50 bg-muted/15`) at normalized compact typography (`text-xs`), separating prose from activity events without turning the whole feed into bulky chat bubbles.
- **Semantic status icons inline**: Status transition events render the actual `TaskStatusIcon` inline beside the target status name.

### E. Workspace Rail & Liquid-Glass Popups (`WorkspaceRail`)
- **52px icon rail**: Ultra-compact primary navigation with tiny 6px semantic indicator dots (blue = unread channels, violet = needs review, amber = inbox/attention).
- **Fast liquid-glass hover popups**: Shared `TooltipProvider` with `delayDuration={60}` and `skipDelayDuration={0}` so hovering feels immediate and sliding down the rail switches with zero lag. Styled as frosted glass (`rounded-xl border border-foreground/[0.12] bg-popover/78 backdrop-blur-xl backdrop-saturate-150 shadow-[0_12px_36px_rgba(0,0,0,0.22)]`) showing section name, one-line description, live count/hint, and translucent keycap shortcuts (`⌘ 1`..`⌘ 6`, `⌘ K`, `⌘ B`).

---

## 3. Non-Negotiable Technical & Typography Rules

1. **Icons**: Exclusively **Hugeicons** (`@hugeicons/core-free-icons` via `@guild/ui/components/icon`) at uniform `1.85` stroke weight.
2. **Overflow**: Always use `FadeText` instead of CSS `truncate` / `...` on fixed-width labels and titles.
3. **Focus & Inputs**: Never draw focus rings, outlines, or heavy boxes on text inputs or textareas (`shadow-none outline-none border-0 bg-transparent` for inline editors). Prose, title, and description fields must wrap across lines via auto-growing `<textarea rows={1}>` rather than clipping horizontally inside single-line `<input>` boxes.
4. **Type Scale**: Strictly use theme tokens (`text-3xs`, `text-2xs`, `text-xs`, `text-sm`, `text-base`, `text-lg`) so the user's Appearance font-size slider scales every surface proportionally.
5. **Scroll Physics**: Always apply `overscroll-none` (`overscroll-behavior: none`) on every scrollable container and `useLayoutEffect` for pre-paint scroll pinning so there is zero 1-frame layout jitter.
6. **URL as Single Source of Truth**: Every view, rail tab, selected entity, filter tab, layout toggle, settings section, and drawer state MUST live in the URL route model (`client/src/views/thread/route.ts` + `use-thread-route.ts`), never hidden in ephemeral local `useState` or hacked via raw `window.history.pushState` / custom events. Deep link, reload, and browser Back/Forward must land on the exact rail tab and UI state the user was viewing.
7. **Concrete Controls Over Vague Abstractions**: Every setting must map to a real, understandable capability (e.g. specific MCP integrations, concrete tool allow/deny patterns, clear `Persistent (Unified brain)` vs `Per-task` behavior) and hide controls that don't apply to the current mode (e.g. never show `Open persistent thread` on a `Per-task` agent).

---

## 4. Canonical URL Route Map

Every Workspace Rail section, sub-view, filter, and drawer maps to a fixed URL parsed by `parseChatRoute` and serialized by `routePath`:

| Surface / Rail Tab | Canonical URL(s) | Notes |
| --- | --- | --- |
| **Chats** (`⌘1`) | `/chats`, `/chats/new`, `/thread/<id>[?preview=<kind>:<id>&full=1][#msg-<seq>]` | Default surface (`/` aliases to `/chats`); personal routines at `/agents/<id>/routines`. |
| **Channels** (`⌘2`) | `/channels`, `/channels/<id>`, `/channels/<id>/t/<msg_id>`, `/channels/<id>/board[/<task_id>]` | Reply thread drawer and channel board ride in the path. |
| **Work** (`⌘3`) | `/tasks`, `/tasks/<task_id>`, `/boards/<id>`, `/boards/<id>/tasks/<task_id>`, `/boards/<id>/settings[/<column_slug>]` | `/work` aliases to `/tasks`; legacy `/tasks?board=<id>` canonicalizes to `/boards/<id>`. Layout and quick filter ride in `?view=board\|list` and `?filter=active\|needs_review\|agents\|unassigned`. |
| **Projects** | `/projects[/shared\|/archived]`, `/project/<id>`, `/project/<id>/new`, `/project/<id>/thread/<cid>`, `/project/<id>/tasks[/<task_id>][?view=&filter=]` | Project overview, threads, and tasks view. |
| **Agents** (`⌘4`) | `/agents`, `/agents/new`, `/agents/<id\|slug>`, `/agents/swarm:new`, `/agents/swarm:<id\|slug>` | Agent profiles, swarms, and runtime config. |
| **Knowledge** (`⌘5`) | `/spaces[/<id>[/folder/<fid>\|/doc/<did>]]`, `/apps[/<id>]`, `/skills[...]` | Spaces, Apps, and Skills catalog/editor. |
| **Inbox / Attention** (`⌘6`) | `/attention[/<item_key>][?filter=tasks\|mentions\|chats]` | Triage queue + active filter tab. |
| **Connections** | `/connections`, `/connections/<slug>`, `/connections/shared/<slug>[/<name>]`, `/connections/custom/<id>` | Personal and shared integrations. |
| **Global Search** (`⌘K`) | `?search=1` on any active route | Preserves underlying page on close. |
| **Settings / Org** | `/settings/<section>[/<detail>]`, `/org/<section>[/<detail>]` | Bare `/settings` normalizes to `/settings/account`. |

---

## 5. UI Architecture Principles

1. **One shared resizable `ThreadSidebar` across every top-level tab**: Chats, Channels, Work/Boards, Agents, Knowledge, and Inbox all share the single resizable `ThreadSidebar`. Never build ad-hoc non-resizable sidebars or double left sidebars inside page content.
2. **Tasks always live inside their Board hierarchy**: Opening a task from any surface always anchors it inside its Board hierarchy (`<BOARD_KEY> <Board Name> / <TASK_KEY> / <Status>`) with the active Board highlighted in the Work sidebar.
3. **Swarm instance vs nested agent threads**: A Swarm instance (e.g. `research-swarm-1`) is a collective container; the Lead (`research-lead-1`) and Workers (`research-operator-1`, `research-verifier-1`) are nested agent threads inside it (`RES / RES-1 / research-swarm-1 / research-lead-1`).
4. **Consistent counts across sidebar & views**: `All tasks` and per-Board counts always compute from the exact same counting rule across the sidebar and main views.
5. **Zero inline `<code>` pill boxes, badges/pills, or `line-clamp-1` ellipses**: Inline `<code>` renders as plain monospace everywhere (including TipTap, Spaces, and `CompactMarkdownEditor`), status/counts/permissions render as plain muted text or semantic dots (never bordered/filled pills), and single-line overflow always fades via `<FadeText>` rather than `line-clamp-1` or `truncate`.
6. **Draft safety**: Background WebSocket updates must never clobber dirty form drafts, and composer drafts (`draft`, `cursorPos`) must always be isolated per channel or thread so unsent text never leaks across switches.
