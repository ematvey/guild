// Pure logic behind the project surfaces: sidebar grouping, composer chip
// label, and
// the WSL path specifier's state machine. No DOM, no I/O — the components
// drive the effects and feed events into pickerReducer.

import type { ChatSummary } from "../../lib/api/chats";
import type { DirEntry } from "../../lib/api/folders";

// ---- sidebar grouping ----

export interface SidebarGrouping {
  /** Projectless chats, most recently active first. */
  visible: ChatSummary[];
  /** Each project's chats, most recently active first — the fold-out under
   *  the project row (Recents does not repeat them). */
  chatsByProject: Record<string, ChatSummary[]>;
}

/** The sidebar's sort key in epoch ms: the chat's latest thread activity
 *  (the server computes it — the latest thread event, falling back to the
 *  chat's creation), falling back to created_at for rows without it, and
 *  to 0 when neither parses (tests' placeholder stamps) — a NaN would make
 *  the comparator garbage, 0 keeps the stable server order instead. */
export function chatActivityMs(row: Pick<ChatSummary, "last_activity_at" | "created_at">): number {
  const t = Date.parse(row.last_activity_at ?? row.created_at);
  return Number.isNaN(t) ? 0 : t;
}

/** Most recently active first; the sort is stable, so equal keys keep the
 *  server's order (it tiebreaks by id). The server list arrives in this
 *  order already — the client-side re-sort matters when a live thread-event
 *  push moves a background chat's activity forward between list refreshes. */
export function byRecentActivity(a: ChatSummary, b: ChatSummary): number {
  return chatActivityMs(b) - chatActivityMs(a);
}

export function sidebarGrouping(chats: ChatSummary[] | null): SidebarGrouping {
  const list = chats ?? [];
  const chatsByProject: Record<string, ChatSummary[]> = {};
  const stateless: ChatSummary[] = [];
  for (const chat of list) {
    if (!chat.project_id) {
      stateless.push(chat);
      continue;
    }
    chatsByProject[chat.project_id] ??= [];
    chatsByProject[chat.project_id]!.push(chat);
  }
  stateless.sort(byRecentActivity);
  for (const chats of Object.values(chatsByProject)) chats.sort(byRecentActivity);
  return { visible: stateless, chatsByProject };
}

/** The project fold-out opens showing this many chats, most recently active
 *  first. */
export const PROJECT_PAGE_INITIAL = 5;
/** Each "Show more" click reveals this many additional chats. */
export const PROJECT_PAGE_STEP = 20;

/** The history section opens showing this many chats. A large account keeps
 *  thousands of chats; rendering all rows on every sidebar update stalls the
 *  composer and the rest of the thread view. */
export const RECENT_PAGE_INITIAL = 30;
/** Each "Show more" click in history reveals this many additional chats. */
export const RECENT_PAGE_STEP = 50;

// ---- composer chip ----

export interface PickedProject {
  id: string;
  name: string;
}

/** Fallback chip state for an open chat, derived from the sidebar row. */
export function chatProjectOf(row: ChatSummary | undefined): PickedProject | null {
  if (!row?.project_id) return null;
  return {
    id: row.project_id,
    name: row.project_name ?? row.project_id,
  };
}

/** The project_id a gateway send carries: only a pick made in this session
 * rides on the request (request-wins). Otherwise the field is omitted and
 * the server falls back to the chat's persisted binding — a stale sidebar
 * row must never win over it (another device may have re-bound the chat). */
export function outgoingProjectId(picked: PickedProject | null | undefined): string | null {
  return picked?.id ?? null;
}

/** True when the reported OS string names Windows (never matching "darwin"). */
export function isWindowsOs(os?: string | null): boolean {
  const v = os?.trim().toLowerCase() ?? "";
  return (
    v === "windows" ||
    v === "win32" ||
    v === "win64" ||
    v.startsWith("windows ") ||
    v.startsWith("windows-") ||
    v.startsWith("windows_")
  );
}

/** True when a path uses a Windows drive letter (`C:\…`, `C:/…`, `C:`) or UNC prefix (`\\server\share`). */
export function isWindowsPath(path: string): boolean {
  return /^[a-zA-Z]:([\\/]|$)/.test(path) || path.startsWith("\\\\");
}

/** Canonical Windows directory path: backslashes, collapsed separators,
 *  drive root keeps trailing `\`, non-root paths omit trailing `\`. */
export function windowsCanonical(path: string): string {
  const trimmed = path.trim();
  if (!trimmed) return "C:\\";
  const isUnc = trimmed.startsWith("\\\\") || trimmed.startsWith("//");
  let normalized = trimmed.replace(/\//g, "\\");
  if (isUnc) {
    normalized = `\\\\${normalized
      .replace(/^\\+/, "")
      .replace(/\\{2,}/g, "\\")
      .replace(/\\+$/, "")}`;
    return normalized;
  }
  normalized = normalized.replace(/\\{2,}/g, "\\");
  if (/^[a-zA-Z]:$/.test(normalized)) return `${normalized}\\`;
  if (/^[a-zA-Z]:\\$/.test(normalized)) return normalized;
  return normalized.replace(/\\+$/, "");
}

/** Joins a segment onto a Windows path. */
export function windowsJoin(cwd: string, name: string): string {
  const base = windowsCanonical(cwd);
  const seg = name.replace(/^\\+|\\+$/g, "").replace(/\//g, "\\");
  if (!seg) return base;
  return base.endsWith("\\") ? `${base}${seg}` : `${base}\\${seg}`;
}

/** One level up on Windows; the drive root (`C:\`) or UNC share root is the floor. */
export function windowsUp(cwd: string): string {
  const canonical = windowsCanonical(cwd);
  if (/^[a-zA-Z]:\\$/.test(canonical)) return canonical;
  if (canonical.startsWith("\\\\")) {
    const parts = canonical.slice(2).split("\\").filter(Boolean);
    if (parts.length <= 2) return canonical;
    return `\\\\${parts.slice(0, -1).join("\\")}`;
  }
  const cut = canonical.lastIndexOf("\\");
  if (cut <= 2) return `${canonical.slice(0, 2)}\\`;
  return canonical.slice(0, cut);
}

/** Breadcrumbs for a Windows path: starts at `~` when inside home, otherwise at drive root (`C:\`). */
export function windowsPathBreadcrumbs(cwd: string, home: string | null): { label: string; path: string }[] {
  const c = windowsCanonical(cwd);
  const h = home && isWindowsPath(home) ? windowsCanonical(home) : null;
  if (h && (c.toLowerCase() === h.toLowerCase() || c.toLowerCase().startsWith(`${h.toLowerCase()}\\`))) {
    const out = [{ label: "~", path: h }];
    let acc = h;
    for (const seg of c.slice(h.length).split("\\").filter(Boolean)) {
      acc = windowsJoin(acc, seg);
      out.push({ label: seg, path: acc });
    }
    return out;
  }
  if (/^[a-zA-Z]:/.test(c)) {
    const root = `${c.slice(0, 2)}\\`;
    const out = [{ label: root, path: root }];
    let acc = root;
    for (const seg of c.slice(3).split("\\").filter(Boolean)) {
      acc = windowsJoin(acc, seg);
      out.push({ label: seg, path: acc });
    }
    return out;
  }
  return [{ label: c, path: c }];
}

/** Breadcrumbs for either a Windows or Linux path. */
export function pathBreadcrumbs(cwd: string, home: string | null): { label: string; path: string }[] {
  return isWindowsPath(cwd) ? windowsPathBreadcrumbs(cwd, home) : linuxPathBreadcrumbs(cwd, home);
}

/** Joins a segment onto a canonical Linux path (trailing slash). */
export function linuxJoin(cwd: string, name: string): string {
  return cwd.endsWith("/") ? `${cwd}${name}/` : `${cwd}/${name}/`;
}

/** One level up; the filesystem root `/` is the floor. */
export function linuxUp(cwd: string): string {
  const body = cwd.replace(/\/+$/, "");
  const cut = body.lastIndexOf("/");
  return `${body.slice(0, Math.max(cut, 0))}/` || "/";
}

/** Canonical Linux directory path: exactly one leading and trailing slash,
 * collapsed separators. The filesystem root is `/`. */
export function linuxCanonical(path: string): string {
  const body = `/${path.replace(/^\/+/, "")}`.replace(/\/{2,}/g, "/").replace(/\/+$/, "");
  return `${body}/`;
}

/** Breadcrumbs for a Linux path: when the path is inside the source's
 * home, the trail starts at `~`; otherwise it starts at `/`. */
export function linuxPathBreadcrumbs(cwd: string, home: string | null): { label: string; path: string }[] {
  const h = home ? linuxCanonical(home) : null;
  if (h && (cwd === h || cwd.startsWith(h))) {
    const out = [{ label: "~", path: h }];
    let acc = h;
    for (const seg of cwd.slice(h.length).split("/").filter(Boolean)) {
      acc = linuxJoin(acc, seg);
      out.push({ label: seg, path: acc });
    }
    return out;
  }
  const out = [{ label: "/", path: "/" }];
  let acc = "/";
  for (const seg of cwd.replace(/^\/+/, "").replace(/\/+$/, "").split("/").filter(Boolean)) {
    acc = linuxJoin(acc, seg);
    out.push({ label: seg, path: acc });
  }
  return out;
}

/** Shortens a path under the home to `~…` form (display only). */
export function displayPath(cwd: string, home: string | null): string {
  if (!home) return cwd;
  if (isWindowsPath(cwd) || isWindowsPath(home)) {
    const c = windowsCanonical(cwd);
    const h = windowsCanonical(home);
    if (c.toLowerCase() === h.toLowerCase()) return "~";
    if (c.toLowerCase().startsWith(`${h.toLowerCase()}\\`)) return `~${c.slice(h.length)}`;
    return c;
  }
  const h = home.replace(/\/+$/, "");
  if (cwd === `${h}/`) return "~";
  if (cwd.startsWith(`${h}/`)) return `~${cwd.slice(h.length)}`;
  return cwd;
}

/** Expands a typed path: a leading `~` maps onto the home directory; the
 * empty string means no navigation. */
export function expandPath(input: string, home: string | null): string | null {
  const t = input.trim();
  if (!t) return null;
  if (!home) return t === "~" ? null : t;
  if (isWindowsPath(home)) {
    const h = windowsCanonical(home);
    if (t === "~") return h;
    if (t.startsWith("~\\") || t.startsWith("~/")) return windowsJoin(h, t.slice(2));
    return t;
  }
  if (t === "~") return `${home.replace(/\/+$/, "")}/`;
  if (t.startsWith("~/")) return linuxJoin(`${home.replace(/\/+$/, "")}/`, t.slice(2));
  return t;
}

/** The commit-time error for a typed path: a bare `~` needs the home
 * directory. When the home lookup failed, the specifier shows this inline
 * error instead of silently descending into the current folder. */
export function expandError(input: string, homeUnc: string | null): string | null {
  const t = input.trim();
  if (t === "~" && !homeUnc) return "home directory unknown for this host";
  return null;
}

// ---- specifier state machine: sources → browse → confirm ----

export interface PickerState {
  /** The chosen folder source: the distro name for a WSL row, null while
   * the source list shows. */
  source: string | null;
  /** The absolute inner path being listed (canonical Linux: trailing slash). */
  cwd: string | null;
  /** The listing of `cwd`; null while loading or after a failed listing. */
  entries: DirEntry[] | null;
  /** Highlighted row index within `entries`. */
  highlight: number;
  error: string | null;
  /** Set by `confirm`: the folder the dialog returns. */
  confirmed: string | null;
}

export type PickerEvent =
  | { type: "choose_source"; source: string; root: string }
  | { type: "loading"; path: string }
  | { type: "loaded"; path: string; entries: DirEntry[] }
  | { type: "failed"; path: string; error: string }
  | { type: "error"; message: string }
  | { type: "descend" }
  | { type: "up" }
  | { type: "go"; path: string }
  | { type: "highlight"; index: number }
  | { type: "confirm" };

/** A fresh state machine, pointed at one source's root (loading starts on
 * the first `loading` event). */
export function pickerFor(source: string, root: string): PickerState {
  return {
    source,
    cwd: root,
    entries: null,
    highlight: 0,
    error: null,
    confirmed: null,
  };
}

/** Pure browse state machine: path moves reset the listing; events for a
 * stale path are dropped so a slow listing never lands on the wrong cwd. */
export function pickerReducer(state: PickerState, event: PickerEvent): PickerState {
  switch (event.type) {
    case "choose_source":
      return pickerFor(event.source, event.root);
    case "loading":
      return state.cwd === event.path ? { ...state, entries: null, error: null } : state;
    case "loaded":
      return state.cwd === event.path ? { ...state, entries: event.entries, highlight: 0, error: null } : state;
    case "failed":
      return state.cwd === event.path ? { ...state, entries: null, error: event.error } : state;
    case "error":
      return { ...state, error: event.message };
    case "descend": {
      const entry = state.entries?.[state.highlight];
      if (!state.cwd || !entry?.is_dir) return state;
      return {
        ...state,
        cwd: isWindowsPath(state.cwd) ? windowsJoin(state.cwd, entry.name) : linuxJoin(state.cwd, entry.name),
        entries: null,
        highlight: 0,
        error: null,
      };
    }
    case "up": {
      if (!state.cwd) return state;
      return {
        ...state,
        cwd: isWindowsPath(state.cwd) ? windowsUp(state.cwd) : linuxUp(state.cwd),
        entries: null,
        highlight: 0,
        error: null,
      };
    }
    case "go": {
      if (!event.path) return state;
      return {
        ...state,
        cwd: isWindowsPath(event.path) ? windowsCanonical(event.path) : linuxCanonical(event.path),
        entries: null,
        highlight: 0,
        error: null,
      };
    }
    case "highlight":
      return { ...state, highlight: Math.max(0, event.index) };
    case "confirm":
      return state.entries === null ? state : { ...state, confirmed: state.cwd };
  }
}
