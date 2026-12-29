# Guild UI Design Philosophy & System (`DESIGN.md`)

This document captures the visual language, layout craft, and interaction principles behind Guild's modern Work surfaces — specifically **Boards**, **Task Cards & Drawers**, **Channels**, the **Workspace Rail**, and **Agents** — so every human and agent contributing to the client builds to the same bar.

---

## 1. Core Philosophy: Quiet Chrome, High-Density Document Feel

Guild should feel like a **calm, tactile instrument** (in the lineage of Linear, Notion, and native macOS apps), never like a legacy SaaS admin form.

- **Canvas over boxes**: Treat detail pages as borderless documents, not stacked card grids. Titles, `@handles`, summaries, and instructions live directly on the background surface (`bg-transparent`, zero borders, zero resize handles, zero focus rings). Structure comes from **typography, spacing, and hairline dividers (`border-border/40` or `border-border/50`)** — not rectangular boxes.
- **Hierarchy through weight and tone, not decoration**: Use `text-foreground`, `text-muted-foreground`, and `text-muted-foreground/65` with font weight (`font-semibold` vs `font-medium` vs normal) instead of colored containers or uppercase shouty headers.
- **Zero pill badges or bordered tags**: Never render `Badge` pills, rounded-full status chips, or bordered metadata tags. Communicate state with a **6px semantic dot** (`size-1.5 rounded-full`), a **clean Hugeicon** (`1.85` stroke), or **middle-dot (`·`) separated muted text** (`Unified brain · ventura · @fm-trainer`).
- **Instant, low-friction interaction**: Discrete property changes (status, assignee, session mode, runtime, model, machine, tools) save immediately on selection without a ceremonial "Save changes" button. Text fields auto-save on blur (with `⌘S` / `Ctrl+S` and a quiet ghost `Save` button only while unsaved edits exist).

---

## 2. Structural Patterns Across Surfaces

### A. The Shared 44px Top Toolbar (`TOP_ROW`)
Every top-level surface and detail view starts with the exact same **44px (`TOP_ROW`)** borderless header with a subtle bottom hairline (`border-b border-border/50`) and native window-chrome insets (`CAPTION_BUTTONS_INSET`, `titleBarDragDeep`):
- **Directory pages** (`Agents`, `Channels`, `Tasks`): Bold section title + immediate ghost `+` icon button right next to it, with secondary navigation on the right.
- **Detail pages** (`Agents / Research Lead`, `Channels / #research`): Clickable parent breadcrumb `/` bold item title + a single **down-chevron (`ArrowDown01Icon`) dropdown menu** holding destructive and secondary actions (Delete, Open thread, Settings). Never clutter the top bar with row after row of buttons.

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
3. **Focus & Inputs**: Never draw focus rings, outlines, or heavy boxes on text inputs or textareas (`shadow-none outline-none border-0 bg-transparent` for inline editors).
4. **Type Scale**: Strictly use theme tokens (`text-3xs`, `text-2xs`, `text-xs`, `text-sm`, `text-base`, `text-lg`) so the user's Appearance font-size slider scales every surface proportionally.
5. **Scroll Physics**: Always apply `overscroll-none` (`overscroll-behavior: none`) on every scrollable container and `useLayoutEffect` for pre-paint scroll pinning so there is zero 1-frame layout jitter.
6. **URL as Single Source of Truth**: Every view, selected entity, tab, and drawer state must live in the URL route model (`route.ts`), never hidden in ephemeral local state.
7. **Concrete Controls Over Vague Abstractions**: Every setting must map to a real, understandable capability (e.g. specific MCP integrations, concrete tool allow/deny patterns, clear `Persistent (Unified brain)` vs `Per-task` behavior) and hide controls that don't apply to the current mode (e.g. never show `Open persistent thread` on a `Per-task` agent).
