// The thread view's URL model: the pathname is the single source of truth for
// where the user is. Every page, tab, panel and sub-page the user can reach
// has its own fixed address (the AGENTS.md convention). Routes:
//   /chats[/new]               — the Chats tab (default; "/" aliases);
//                                /new is the addressed scratch composer
//   /thread/<id>?preview=<kind>:<id>[&full=1]
//                              — the thread with its preview pane open on
//                                one file (`attachment` or `artifact`); full
//                                screen when full=1. The pane is thread
//                                state, so leaving the thread drops it.
//   /thread/<id>               — open thread (the only thread address; an
//                                agent thread's /agents/<id>/threads/<tid>
//                                form redirects here)
//   /project/<id>              — Chats with the project expanded
//   /project/<id>/new          — scratch composer pre-picked to the project
//   /project/<id>/thread/<cid> — open thread within its project view
//   /project/<id>/workspace[/folder/<fid>|/doc/<did>]
//                              — the project's shared workspace (backed by its linked Space)
//   /install                   — the "Add to Home Screen" guide (the
//                                steps differ per browser; chat-independent
//                                top-level route)
//   /device                    — device-setup dialog, optionally over a
//                                thread: /thread/<id>/device
//   /onboard                   — the onboarding guide dialog (the rail's
//                                Help/Learn button opens it too); chat-
//                                independent top-level route any user can
//                                open. /help deep links alias here.
//   /settings[/<section>[/<detail>]]
//                              — the Settings tab; the section (and sub-
//                                page) always ride in the URL — every
//                                section pick navigates. <detail> addresses
//                                a sub-page inside a section: a user/team
//                                id or "new", an MCP server id, or an agent
//                                uid. A bare /settings normalizes to
//                                /settings/account (replaceState).
//   /skills[/activity|/machine|/<slug>[/edit][/files/<path>] | /new[/files/<path>]][?q=&filter=&sort=]
//                              — the skills page (top-level; replaces the
//                                main pane): tab views, a detail page, the
//                                editor in edit or create mode. See
//                                skills-route.ts for the state contract.
//   /apps[/<id>]               — the Apps page (top-level like skills): the
//                                member's Apps and the open one. See
//                                apps-route.ts.
//   /spaces[/<id>[/folder/<fid>|/doc/<did>]]
//                              — the Spaces surface (top-level like skills
//                                and apps). See spaces-route.ts.
// Back/forward, reloads and deep links all resolve through parseChatRoute.
import { AGENTS_ACTIVITY, agentsRoutePath, parseAgentsRoute, type AgentsRoute } from "../agents/agents-route";
import { clampSkillsRoute, parseSkillsRoute, skillsRoutePath, type SkillsRoute } from "../skills/skills-route";
import { DEFAULT_ORG_SECTION, canonicalSettings, isOrgSection, isSettingsSection } from "../settings/section-nav";
import { appsRoutePath, parseAppsRoute, type AppsRoute } from "../apps/apps-route";
import {
  SPACES_HOME,
  clampSpacesRoute,
  spacesRoutePath,
  parseSpacesRoute,
  type SpacesRoute,
} from "../spaces/spaces-route";
import {
  channelsRoutePath,
  parseChannelsRoute,
  type ChannelsRoute,
} from "../channels/channels-route";
import { DEFAULT_USAGE, parseUsageQuery, usageQueryString, type UsageQuery } from "../settings/usage-route";
import type { GuildOAuthAuthorizeRequest } from "../../lib/api/settings";

export { type AuthFragment, consumeAuthFragment, parseAuthFragment } from "./auth-fragment";

/** The one place the app writes the address bar: a new history entry, or a
 *  rewrite of the current one (a normalising redirect, a consumed callback
 *  fragment — nothing the reader can go back to). */
export function writeAddress(
  url: string,
  options?: { replace?: boolean },
  history: Pick<History, "pushState" | "replaceState"> = window.history,
): void {
  if (options?.replace) history.replaceState(null, "", url);
  else history.pushState(null, "", url);
}

export type ChatOverlay = { kind: "device" } | { kind: "onboard" } | { kind: "install" } | null;
/** Selected connection detail panel addressed under `/connections/<slug>`, `/connections/shared/<slug>[/<name>]`, or `/connections/custom/<id>`. */
export interface ConnectionDetailRef {
  kind: "integration" | "custom";
  id: string;
  /** Optional connection scope for integrations: "personal", "shared", or "shared:<name>". */
  scope?: string;
}
export type ProjectsDirectoryTab = "all" | "shared" | "archived";

export interface ChatRoute {
  chatId: string | null;
  /** Project context (deep-linked /project/<id>). */
  projectId: string | null;
  /** Active view on a Project surface (`/project/<id>` vs `/project/<id>/tasks`). */
  projectView?: "overview" | "tasks";
  /** Open task detail drawer on a Project's tasks view (`/project/<id>/tasks/<task_id>`). */
  projectTaskId?: string | null;
  overlay: ChatOverlay;
  projectsPage?: boolean;
  /** Active tab on the Projects directory (`/projects`, `/projects/shared`, `/projects/archived`). */
  projectsTab?: ProjectsDirectoryTab;
  connectionsPage?: boolean;
  connectionDetail?: ConnectionDetailRef | null;
  attentionPage?: boolean;
  /** Global Tasks surface (`/tasks` and `/tasks/<task_id>`). */
  tasksPage?: boolean;
  tasksTaskId?: string | null;
  agentsPage?: boolean;
  agentsProfileId?: string | null;
  searchOpen?: boolean;
  historyFilter?: "chats" | "tasks";
  /** The skills page route, or null when the URL is not a skills one. */
  skills: SkillsRoute | null;
  /** The agents surface route, or null when the URL is not an agents one. */
  agents: AgentsRoute | null;
  /** The Apps page route; absent or null when the URL is not one. */
  apps?: AppsRoute | null;
  /** The Spaces page route; absent or null when the URL is not one. */
  spaces?: SpacesRoute | null;
  /** The Channels surface route (`/channels`, `/channels/<id>`); absent or null when the URL is not one. */
  channels?: ChannelsRoute | null;
  /** Which rail panel tab the URL names: /chats or /settings. */
  tab: "chats" | "settings";
  /** The addressed scratch composer: /chats/new or
   *  /project/<id>/new. False on tab roots, open threads and other tabs. */
  newChat: boolean;
  /** Settings-tab section/detail named by the URL (/settings/<section>/
   * [<detail>] deep links); null elsewhere and for bare /settings, whose
   * section lives in pane state. */
  settingsSection: string | null;
  settingsDetail: string | null;
  /** The usage section's query state (?period=&group=&metric=); defaults on
   *  every other route. */
  usage: UsageQuery;
  /** Set when the pathname held a malformed escape: the route is the default
   *  one and the caller rewrites the address (a reload must not re-enter it). */
  invalid?: true;
  /** The thread's preview pane: the file it shows, named in the address
   *  (`?preview=<kind>:<id>`). Absent or null when the pane is closed. */
  preview?: PreviewRef | null;
  /** The preview pane fills the window (`?preview=…&full=1`). */
  previewFull?: boolean;
  /** Optional target message sequence (`?seq=<n>`) to scroll into view and
   *  highlight when opening a thread from search. */
  messageSeq?: number | null;
}

/** One file or space document in the thread's preview pane. */
export type PreviewRef =
  | { kind: "attachment" | "artifact"; id: string }
  | { kind: "space_doc"; id: string; chunk?: number | null; page?: number | null };

/** Decodes one path segment; null when the escape is malformed. */
const decodeSegment = (segment: string): string | null => {
  try {
    return decodeURIComponent(segment);
  } catch {
    return null;
  }
};

/** True when a keystroke is an IME committing a candidate rather than a
 *  submit: `isComposing` on the native event, or the legacy 229 keyCode that
 *  Safari reports for the same thing. */
export const isImeEnter = (e: { keyCode?: number; nativeEvent?: { isComposing?: boolean } }): boolean =>
  e.nativeEvent?.isComposing === true || e.keyCode === 229;

export const ORG_PREFIX = "/org";
export const CONTROL_PREFIX = "/control";

export function isOrgRoute(route: ChatRoute): boolean {
  const agent = route.agents;
  return (
    (agent !== null && !(agent.view === "agent" && agent.personalRoutines)) ||
    route.skills?.management === true ||
    route.apps?.management === true ||
    Boolean(route.spaces?.management) ||
    (route.tab === "settings" && isOrgSection(route.settingsSection))
  );
}

export const isControlRoute = isOrgRoute;

export function isPersonalSettingsRoute(route: ChatRoute): boolean {
  return (
    route.tab === "settings" &&
    !isOrgRoute(route) &&
    route.skills === null &&
    route.agents === null &&
    (route.apps ?? null) === null &&
    (route.spaces ?? null) === null &&
    (route.channels ?? null) === null &&
    !route.projectsPage &&
    !route.connectionsPage &&
    !route.attentionPage &&
    !route.tasksPage &&
    !route.agentsPage
  );
}

export function hasOrgPrefix(pathname: string): boolean {
  return (
    pathname === ORG_PREFIX ||
    pathname.startsWith(ORG_PREFIX + "/") ||
    pathname === CONTROL_PREFIX ||
    pathname.startsWith(CONTROL_PREFIX + "/")
  );
}

export function withoutOrgPrefix(pathname: string): string {
  if (pathname === ORG_PREFIX || pathname === ORG_PREFIX + "/") return "/";
  if (pathname.startsWith(ORG_PREFIX + "/")) return pathname.slice(ORG_PREFIX.length);
  if (pathname === CONTROL_PREFIX || pathname === CONTROL_PREFIX + "/") return "/";
  if (pathname.startsWith(CONTROL_PREFIX + "/")) return pathname.slice(CONTROL_PREFIX.length);
  return pathname;
}

export const withoutControlPrefix = withoutOrgPrefix;

const parseBaseChatRoute = (pathname: string, search = ""): ChatRoute => {
  const orgPrefixed = hasOrgPrefix(pathname);
  pathname = withoutOrgPrefix(pathname);
  const usage = parseUsageQuery(search);
  const raw = pathname
    .replace(/^\/+|\/+$/g, "")
    .split("/")
    .filter(Boolean);
  const decoded = raw.map(decodeSegment);
  // A malformed escape cannot name anything: fall back to the default route
  // instead of throwing from a render-time initializer (an error boundary
  // that only offers Reload would loop on the same URL forever).
  if (decoded.some((segment) => segment === null)) {
    return {
      chatId: null,
      projectId: null,
      overlay: null,
      skills: null,
      agents: null,
      tab: "chats",
      newChat: false,
      settingsSection: null,
      settingsDetail: null,
      usage,
      invalid: true,
    };
  }
  const parts = decoded as string[];
  // Bare /org or /control lands on the default Organization settings section.
  if (orgPrefixed && parts.length === 0) {
    return {
      chatId: null,
      projectId: null,
      overlay: null,
      skills: null,
      agents: null,
      tab: "settings",
      newChat: false,
      settingsSection: DEFAULT_ORG_SECTION,
      settingsDetail: null,
      usage,
    };
  }
  // /org/<section>[/<detail>] (e.g. /org/profiles, /org/integrations/gitlab/overview)
  if (orgPrefixed && parts[0] !== undefined && isSettingsSection(parts[0]) && isOrgSection(parts[0])) {
    const section = parts[0];
    const detail = parts.length > 1 ? parts.slice(1).join("/") : null;
    return {
      chatId: null,
      projectId: null,
      tab: "settings",
      overlay: null,
      skills: null,
      agents: null,
      settingsSection: section,
      settingsDetail: detail,
      usage,
      newChat: false,
    };
  }
  // Settings → Observability folded into Activity: old deep links (and the
  // period/filter query they carried) land on the Activity page.
  if (parts[0] === "settings" && parts[1] === "observability") {
    return {
      chatId: null,
      projectId: null,
      overlay: null,
      skills: null,
      agents: AGENTS_ACTIVITY,
      tab: "chats",
      newChat: false,
      settingsSection: null,
      settingsDetail: null,
      usage,
    };
  }
  // The inbox surface is gone: agent-initiated threads live in the chat
  // list. Old /inbox links land on Chats.
  if (parts[0] === "inbox") {
    return {
      chatId: null,
      projectId: null,
      overlay: null,
      skills: null,
      agents: null,
      tab: "chats",
      newChat: false,
      settingsSection: null,
      settingsDetail: null,
      usage,
    };
  }
  // The agents surface owns its whole address space (/agents, /activity,
  // /runs/<id>): parse it before the chat prefixes.
  const query = search.replace(/^\?/, "");
  const agents = parseAgentsRoute(query === "" ? pathname : `${pathname}?${query}`);
  if (agents !== null) {
    // Legacy /org/agents or /control/agents directory redirects to Profiles.
    if (orgPrefixed && (agents.view === "directory" || (agents.view === "agent" && !agents.personalRoutines))) {
      return {
        chatId: null,
        projectId: null,
        overlay: null,
        skills: null,
        agents: null,
        tab: "settings",
        newChat: false,
        settingsSection: DEFAULT_ORG_SECTION,
        settingsDetail: null,
        usage,
      };
    }
    return {
      chatId: null,
      projectId: null,
      overlay: null,
      skills: null,
      agents,
      tab: "chats",
      newChat: false,
      settingsSection: null,
      settingsDetail: null,
      usage,
    };
  }
  // Both chat entry paths resolve to the Chats panel.
  const tab = "chats" as const;
  if (parts[0] === "chats" || parts[0] === "work") parts.shift();
  let chatId: string | null = null;
  let projectId: string | null = null;
  if (parts[0] === "project" && parts[1]) {
    projectId = parts[1];
    parts.splice(0, 2);
  }
  if (projectId !== null && parts[0] === "workspace") {
    return {
      chatId: null,
      projectId,
      tab,
      overlay: null,
      skills: null,
      agents: null,
      settingsSection: null,
      settingsDetail: null,
      usage,
      newChat: false,
    };
  }
  if (projectId !== null && parts[0] === "tasks") {
    const projectTaskId = parts[1] ?? null;
    return {
      chatId: null,
      projectId,
      projectView: "tasks",
      ...(projectTaskId ? { projectTaskId } : {}),
      tab,
      overlay: null,
      skills: null,
      agents: null,
      settingsSection: null,
      settingsDetail: null,
      usage,
      newChat: false,
    };
  }
  if (parts[0] === "thread" && parts[1]) {
    chatId = parts[1];
    parts.splice(0, 2);
  }
  // The reserved "new" segment addresses the scratch composer — only on a
  // chatless surface (a thread or overlay URL never carries it).
  const newChat = parts[0] === "new" && chatId === null;
  if (newChat) parts.shift();
  if (parts[0] === "device")
    return {
      chatId,
      projectId,
      tab,
      overlay: { kind: "device" },
      skills: null,
      agents: null,
      settingsSection: null,
      settingsDetail: null,
      usage,
      newChat: false,
    };
  if (parts[0] === "onboard" || parts[0] === "help")
    return {
      chatId: null,
      projectId: null,
      tab: "chats",
      overlay: { kind: "onboard" },
      skills: null,
      agents: null,
      settingsSection: null,
      settingsDetail: null,
      usage,
      newChat: false,
    };
  if (parts[0] === "install")
    return {
      chatId: null,
      projectId: null,
      tab: "chats",
      overlay: { kind: "install" },
      skills: null,
      agents: null,
      settingsSection: null,
      settingsDetail: null,
      usage,
      newChat: false,
    };
  if (parts[0] === "apps") {
    const apps = parseAppsRoute(parts.slice(1));
    return {
      chatId: null,
      projectId: null,
      overlay: null,
      skills: null,
      agents: null,
      apps: orgPrefixed ? { ...apps, management: true } : apps,
      tab: "chats",
      newChat: false,
      settingsSection: null,
      settingsDetail: null,
      usage,
    };
  }
  if (parts[0] === "spaces") {
    const spaces = parseSpacesRoute(parts.slice(1), search, orgPrefixed);
    return {
      chatId: null,
      projectId: null,
      overlay: null,
      skills: null,
      agents: null,
      spaces: spaces ?? (orgPrefixed ? { ...SPACES_HOME, management: true } : SPACES_HOME),
      tab: "chats",
      newChat: false,
      settingsSection: null,
      settingsDetail: null,
      usage,
    };
  }
  if (parts[0] === "channels" && !orgPrefixed) {
    const channels = parseChannelsRoute(parts.slice(1));
    return {
      chatId: null,
      projectId: null,
      overlay: null,
      skills: null,
      agents: null,
      channels,
      tab: "chats",
      newChat: false,
      settingsSection: null,
      settingsDetail: null,
      usage,
    };
  }
  if (parts[0] === "settings") {
    // Bare /settings normalizes to the default section (/settings/account,
    // via the pane effect); a section (and optional sub-page detail)
    // preselects it. Everything after the section is the sub-page id; each
    // segment was encoded separately, so a model id like "a/b" round-trips
    // as one part.
    const section = parts.length > 1 ? parts[1] : orgPrefixed ? DEFAULT_ORG_SECTION : null;
    // Segments arrive decoded once (each was encoded separately), so a model
    // id containing a literal "%" round-trips; a second decode would throw.
    const setup = section === "machine" && parts.length === 3 && parts[2] === "device";
    const detail = !setup && parts.length > 2 ? parts.slice(2).join("/") : null;
    return {
      chatId: null,
      projectId: null,
      tab: "settings",
      overlay: setup ? { kind: "device" } : null,
      skills: null,
      agents: null,
      settingsSection: section,
      settingsDetail: detail,
      usage,
      newChat: false,
    };
  }
  // Skills is chat-independent and top-level like settings: the URL drops
  // any thread/project prefix, so the skills page replaces the chat.
  if (parts[0] === "skills") {
    const skills = parseSkillsRoute(parts.slice(1), search);
    const management =
      skills.view !== "machine" && (orgPrefixed || skills.editor !== null || skills.view === "activity");
    return {
      chatId: null,
      projectId: null,
      overlay: null,
      skills: management ? { ...skills, management: true } : skills,
      agents: null,
      tab: "chats",
      settingsSection: null,
      settingsDetail: null,
      usage,
      newChat: false,
    };
  }
  // Unknown path under /org/* or /control/* lands on default Organization settings.
  if (orgPrefixed) {
    return {
      chatId: null,
      projectId: null,
      overlay: null,
      skills: null,
      agents: null,
      tab: "settings",
      newChat: false,
      settingsSection: DEFAULT_ORG_SECTION,
      settingsDetail: null,
      usage,
    };
  }
  const preview = parsePreview(search);
  return {
    chatId,
    projectId,
    tab,
    overlay: null,
    skills: null,
    agents: null,
    settingsSection: null,
    settingsDetail: null,
    usage,
    newChat,
    // The pane shows a thread's file, so it exists only with an open thread.
    ...(chatId === null || preview === null ? {} : { preview, previewFull: previewFullOf(search) }),
  };
};

function parseConnectionsRoute(
  pathname: string,
): { matched: false } | { matched: true; detail: ConnectionDetailRef | null; invalid?: true } {
  if (/^\/connections\/?$/.test(pathname)) {
    return { matched: true, detail: null };
  }
  if (!pathname.startsWith("/connections/")) {
    return { matched: false };
  }
  const rest = pathname.slice("/connections/".length).replace(/\/+$/, "");
  const parts = rest.split("/").filter(Boolean);
  if (parts.length === 1) {
    const slug = decodeSegment(parts[0]!);
    if (!slug) return { matched: true, detail: null, invalid: true };
    return { matched: true, detail: { kind: "integration", id: slug } };
  }
  if (parts.length === 2 && parts[0] === "custom") {
    const id = decodeSegment(parts[1]!);
    if (!id) return { matched: true, detail: null, invalid: true };
    return { matched: true, detail: { kind: "custom", id } };
  }
  if (parts.length === 2 && parts[0] === "shared") {
    const slug = decodeSegment(parts[1]!);
    if (!slug) return { matched: true, detail: null, invalid: true };
    return { matched: true, detail: { kind: "integration", id: slug, scope: "shared" } };
  }
  if (parts.length === 3 && parts[0] === "shared") {
    const slug = decodeSegment(parts[1]!);
    const conn = decodeSegment(parts[2]!);
    if (!slug || !conn) return { matched: true, detail: null, invalid: true };
    return { matched: true, detail: { kind: "integration", id: slug, scope: `shared:${conn}` } };
  }
  return { matched: true, detail: null, invalid: true };
}

function parseProjectsRoute(pathname: string): { matched: boolean; tab: ProjectsDirectoryTab } {
  const trimmed = pathname.replace(/\/+$/, "");
  if (trimmed === "/projects") return { matched: true, tab: "all" };
  if (trimmed === "/projects/shared") return { matched: true, tab: "shared" };
  if (trimmed === "/projects/archived") return { matched: true, tab: "archived" };
  return { matched: false, tab: "all" };
}

function parseAttentionRoute(pathname: string): boolean {
  return pathname.replace(/\/+$/, "") === "/attention";
}

function parseTasksRoute(
  pathname: string,
): { matched: false } | { matched: true; taskId: string | null; invalid?: true } {
  if (/^\/tasks\/?$/.test(pathname)) {
    return { matched: true, taskId: null };
  }
  if (!pathname.startsWith("/tasks/")) {
    return { matched: false };
  }
  const rest = pathname.slice("/tasks/".length).replace(/\/+$/, "");
  const parts = rest.split("/").filter(Boolean);
  if (parts.length === 1) {
    const taskId = decodeSegment(parts[0]!);
    if (!taskId) return { matched: true, taskId: null, invalid: true };
    return { matched: true, taskId };
  }
  return { matched: true, taskId: null, invalid: true };
}

function parseWorkspaceAgentsRoute(
  pathname: string,
): { matched: false } | { matched: true; profileId: string | null; invalid?: true } {
  if (hasOrgPrefix(pathname)) return { matched: false };
  if (/^\/agents\/?$/.test(pathname)) {
    return { matched: true, profileId: null };
  }
  if (!pathname.startsWith("/agents/")) {
    return { matched: false };
  }
  const rest = pathname.slice("/agents/".length).replace(/\/+$/, "");
  const parts = rest.split("/").filter(Boolean);
  if (parts.length === 1) {
    const profileId = decodeSegment(parts[0]!);
    if (!profileId) return { matched: true, profileId: null, invalid: true };
    return { matched: true, profileId };
  }
  return { matched: false };
}

export const parseChatRoute = (pathname: string, search = ""): ChatRoute => {
  const projRoute = parseProjectsRoute(pathname);
  const projectsPage = projRoute.matched;
  const connRoute = parseConnectionsRoute(pathname);
  const connectionsPage = connRoute.matched;
  const attentionPage = parseAttentionRoute(pathname);
  const tasksRoute = parseTasksRoute(pathname);
  const tasksPage = tasksRoute.matched;
  const agentsRoute = parseWorkspaceAgentsRoute(pathname);
  const agentsPage = agentsRoute.matched;
  const route = parseBaseChatRoute(
    projectsPage || connectionsPage || attentionPage || tasksPage || agentsPage ? "/chats" : pathname,
    search,
  );
  const query = new URLSearchParams(search);
  const filter = query.get("history");
  const rawSeq = parsePreviewInt(query.get("seq"));
  const messageSeq = route.chatId !== null && rawSeq !== undefined && rawSeq >= 1 ? rawSeq : undefined;
  return {
    ...route,
    ...(projectsPage ? { projectsPage: true, ...(projRoute.tab !== "all" ? { projectsTab: projRoute.tab } : {}) } : {}),
    ...(connectionsPage ? { connectionsPage: true } : {}),
    ...(connRoute.matched && connRoute.detail ? { connectionDetail: connRoute.detail } : {}),
    ...(connRoute.matched && connRoute.invalid ? { invalid: true as const } : {}),
    ...(attentionPage ? { attentionPage: true } : {}),
    ...(tasksPage ? { tasksPage: true } : {}),
    ...(tasksRoute.matched && tasksRoute.taskId ? { tasksTaskId: tasksRoute.taskId } : {}),
    ...(tasksRoute.matched && tasksRoute.invalid ? { invalid: true as const } : {}),
    ...(agentsPage ? { agentsPage: true } : {}),
    ...(agentsRoute.matched && agentsRoute.profileId ? { agentsProfileId: agentsRoute.profileId } : {}),
    ...(agentsRoute.matched && agentsRoute.invalid ? { invalid: true as const } : {}),
    ...(query.get("search") === "1" ? { searchOpen: true } : {}),
    ...(filter === "chats" || filter === "tasks" ? { historyFilter: filter } : {}),
    ...(messageSeq !== undefined ? { messageSeq } : {}),
  };
};

const PREVIEW_KINDS = new Set(["attachment", "artifact", "space_doc"]);

const parsePreviewInt = (raw: string | null): number | undefined => {
  if (raw === null || !/^\d+$/.test(raw)) return undefined;
  const n = Number.parseInt(raw, 10);
  return Number.isSafeInteger(n) ? n : undefined;
};

/** Parses the standalone OAuth consent address (`/oauth/authorize?...`). The
 *  request fields stay in the URL query; null when the path is another route. */
export function parseOAuthAuthorizeRoute(pathname: string, search = ""): GuildOAuthAuthorizeRequest | null {
  if (!/^\/oauth\/authorize\/?$/.test(pathname)) return null;
  const params = new URLSearchParams(search);
  const resource = params.get("resource");
  return {
    response_type: params.get("response_type") ?? "",
    client_id: params.get("client_id") ?? "",
    redirect_uri: params.get("redirect_uri") ?? "",
    code_challenge: params.get("code_challenge") ?? "",
    code_challenge_method: params.get("code_challenge_method") ?? "",
    scope: params.get("scope") ?? "",
    state: params.get("state") ?? "",
    ...(resource === null ? {} : { resource }),
  };
}

/** `?preview=<kind>:<id>[&chunk=<n>&page=<p>]`: the file or space document
 *  the preview pane shows. A malformed value is no preview, not an error —
 *  the pane simply stays closed. */
export function parsePreview(search: string): PreviewRef | null {
  const params = new URLSearchParams(search);
  const value = params.get("preview");
  if (value === null) return null;
  const sep = value.indexOf(":");
  if (sep === -1) return null;
  const kind = value.slice(0, sep);
  const id = value.slice(sep + 1);
  if (!PREVIEW_KINDS.has(kind) || !UUID_SHAPE.test(id)) return null;
  if (kind === "space_doc") {
    const chunk = parsePreviewInt(params.get("chunk"));
    const page = parsePreviewInt(params.get("page"));
    return {
      kind: "space_doc",
      id,
      ...(chunk !== undefined ? { chunk } : {}),
      ...(page !== undefined ? { page } : {}),
    };
  }
  return { kind: kind as "attachment" | "artifact", id };
}

const previewFullOf = (search: string): boolean => new URLSearchParams(search).get("full") === "1";

const UUID_SHAPE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

/** The preview query for an address: the pane's file, optional citation anchor
 *  for space documents, and whether it fills the window. */
export function previewQuery(route: ChatRoute): string {
  if (route.chatId === null || route.preview === undefined || route.preview === null) return "";
  const params = new URLSearchParams();
  params.set("preview", `${route.preview.kind}:${route.preview.id}`);
  if (route.preview.kind === "space_doc") {
    if (typeof route.preview.chunk === "number" && Number.isInteger(route.preview.chunk) && route.preview.chunk >= 0) {
      params.set("chunk", String(route.preview.chunk));
    }
    if (typeof route.preview.page === "number" && Number.isInteger(route.preview.page) && route.preview.page >= 0) {
      params.set("page", String(route.preview.page));
    }
  }
  if (route.previewFull === true) params.set("full", "1");
  return params.toString();
}

export interface RoutePatch {
  projectsPage?: boolean;
  projectsTab?: ProjectsDirectoryTab | null;
  connectionsPage?: boolean;
  connectionDetail?: ConnectionDetailRef | null;
  attentionPage?: boolean;
  tasksPage?: boolean;
  tasksTaskId?: string | null;
  agentsPage?: boolean;
  agentsProfileId?: string | null;
  searchOpen?: boolean;
  historyFilter?: ChatRoute["historyFilter"] | null;
  chatId?: string | null;
  projectId?: string | null;
  projectView?: "overview" | "tasks" | null;
  projectTaskId?: string | null;
  overlay?: ChatOverlay;
  skills?: SkillsRoute | null;
  agents?: AgentsRoute | null;
  apps?: AppsRoute | null;
  spaces?: SpacesRoute | null;
  channels?: ChannelsRoute | null;
  tab?: ChatRoute["tab"];
  newChat?: boolean;
  settingsSection?: string | null;
  settingsDetail?: string | null;
  usage?: UsageQuery;
  preview?: PreviewRef | null;
  previewFull?: boolean;
  messageSeq?: number | null;
}

/** Leaves any chat, project and overlay: the base a top-level surface
 *  (skills, agents) patches onto. */
export const SURFACE_BASE = {
  chatId: null,
  projectId: null,
  overlay: null,
} as const satisfies RoutePatch;

/** The chat root: no chat, project, page or overlay open. */
export const CHAT_ROOT = {
  ...SURFACE_BASE,
  skills: null,
  apps: null,
  spaces: null,
  channels: null,
  newChat: false,
} as const satisfies RoutePatch;

/** The route a navigation lands on: history and route state move together,
 *  so the URL always reflects what is on screen. Pure for tests. */
export const applyRoutePatch = (route: ChatRoute, next: RoutePatch): ChatRoute => {
  const opensSpaces = next.spaces !== undefined && next.spaces !== null;
  const opensChannels = next.channels !== undefined && next.channels !== null;
  const opensTasks =
    next.tasksPage === true || (next.tasksTaskId !== undefined && next.tasksTaskId !== null);
  const opensAgentsPage =
    next.agentsPage === true || (next.agentsProfileId !== undefined && next.agentsProfileId !== null);
  const chatId =
    "chatId" in next
      ? (next.chatId as string | null)
      : opensSpaces || opensChannels || opensTasks || opensAgentsPage
        ? null
        : route.chatId;
  const projectId =
    "projectId" in next
      ? (next.projectId as string | null)
      : opensSpaces || opensChannels || opensTasks || opensAgentsPage
        ? null
        : route.projectId;
  const ov =
    "overlay" in next
      ? (next.overlay as ChatOverlay)
      : opensSpaces || opensChannels || opensTasks || opensAgentsPage
        ? null
        : route.overlay;
  // The skills page is replaced by anything that names a chat or opens a
  // dialog overlay — those are chat-context surfaces. An overlay close
  // (overlay: null) keeps it: the dialog was rendered over the skills page.
  // A surface the patch opens replaces the others it does not name.
  const opensApps = next.apps !== undefined && next.apps !== null;
  const opensOther =
    (next.skills !== undefined && next.skills !== null) || (next.agents !== undefined && next.agents !== null);
  const sk =
    "skills" in next
      ? (next.skills as SkillsRoute | null)
      : "chatId" in next ||
          (next.overlay !== undefined && next.overlay !== null) ||
          opensApps ||
          opensSpaces ||
          opensChannels ||
          opensTasks ||
          opensAgentsPage
        ? null
        : route.skills;
  // The agents surface is chat-independent too: naming an agents route
  // replaces the chat/skills page; any chat navigation drops it.
  const ag =
    "agents" in next
      ? (next.agents as AgentsRoute | null)
      : "chatId" in next ||
          (next.overlay !== undefined && next.overlay !== null) ||
          opensApps ||
          opensSpaces ||
          opensChannels ||
          opensTasks
        ? null
        : route.agents;
  // The Apps page is chat-independent like the others.
  const ap =
    "apps" in next
      ? (next.apps as AppsRoute | null)
      : "chatId" in next ||
          (next.overlay !== undefined && next.overlay !== null) ||
          opensOther ||
          opensSpaces ||
          opensChannels ||
          opensTasks ||
          "tab" in next
        ? null
        : (route.apps ?? null);
  // The Spaces page is chat-independent like Skills and Apps.
  const sp =
    "spaces" in next
      ? (next.spaces as SpacesRoute | null)
      : "chatId" in next ||
          (next.overlay !== undefined && next.overlay !== null) ||
          opensOther ||
          opensApps ||
          opensChannels ||
          "tab" in next ||
          next.projectsPage === true ||
          next.connectionsPage === true ||
          next.attentionPage === true ||
          opensTasks
        ? null
        : (route.spaces ?? null);
  // The Channels surface is chat-independent like Spaces and Apps.
  const ch =
    "channels" in next
      ? (next.channels as ChannelsRoute | null)
      : "chatId" in next ||
          (next.overlay !== undefined && next.overlay !== null) ||
          opensOther ||
          opensApps ||
          opensSpaces ||
          "tab" in next ||
          next.projectsPage === true ||
          next.connectionsPage === true ||
          next.attentionPage === true ||
          opensTasks
        ? null
        : (route.channels ?? null);
  // A surface owns the whole address, so the tab is the chat root's — the
  // parse of a surface URL agrees. Keeping the tab the surface was opened
  // from would leave route state that the URL does not spell.
  const onSurface = sk !== null || ag !== null || ap !== null || sp !== null || ch !== null;
  const tab = onSurface ? "chats" : (next.tab ?? (projectId ? "chats" : route.tab));
  // The scratch composer is chatless: it drops with any open thread,
  // overlay, skills page, agents page, apps page, spaces page, or channels
  // page, and never rides on Settings.
  const newChat =
    ("newChat" in next ? !!next.newChat : route.newChat) &&
    chatId === null &&
    ov === null &&
    sk === null &&
    ag === null &&
    ap === null &&
    sp === null &&
    ch === null &&
    tab !== "settings";
  // The Settings tab owns its section in the URL: a navigation naming a
  // section/detail carries it, one leaving the tab drops it, and a
  // section pick resets the sub-page unless the pick names one too. The
  // device dialog keeps the section (an overlay close restores it; the
  // dialog's URL detours through /chats regardless).
  const settingsSection =
    "settingsSection" in next
      ? (next.settingsSection as string | null)
      : tab === "settings" && sk === null && ag === null && ap === null && sp === null && ch === null
        ? route.settingsSection
        : null;
  const settingsDetail =
    "settingsDetail" in next
      ? (next.settingsDetail as string | null)
      : "settingsSection" in next
        ? null
        : tab === "settings" && sk === null && ag === null && ap === null && sp === null && ch === null
          ? route.settingsDetail
          : null;
  // The preview pane belongs to a thread: naming another chat closes it, and
  // a patch that does not mention it keeps the one that is open.
  const preview =
    chatId === null
      ? null
      : "preview" in next
        ? (next.preview as PreviewRef | null)
        : "chatId" in next && next.chatId !== route.chatId
          ? null
          : (route.preview ?? null);
  const previewFull = preview !== null && ("previewFull" in next ? !!next.previewFull : route.previewFull === true);
  const projectsPage =
    next.projectsPage ??
    (next.projectsTab !== undefined && next.projectsTab !== null
      ? true
      : route.projectsPage &&
        !(
          "chatId" in next ||
          "tab" in next ||
          opensOther ||
          onSurface ||
          ov !== null ||
          next.connectionsPage === true ||
          next.attentionPage === true ||
          opensTasks
        ));
  const projectsTab: ProjectsDirectoryTab | undefined = !projectsPage
    ? undefined
    : "projectsTab" in next
      ? next.projectsTab && next.projectsTab !== "all"
        ? next.projectsTab
        : undefined
      : next.projectsPage === true && !route.projectsPage
        ? undefined
        : route.projectsTab;
  const connectionsPage =
    next.connectionsPage ??
    (route.connectionsPage &&
      !(
        "chatId" in next ||
        "tab" in next ||
        opensOther ||
        onSurface ||
        ov !== null ||
        next.projectsPage === true ||
        next.attentionPage === true ||
        opensTasks
      ));
  const connectionDetail = !connectionsPage
    ? null
    : "connectionDetail" in next
      ? (next.connectionDetail ?? null)
      : (route.connectionDetail ?? null);
  const attentionPage =
    next.attentionPage ??
    (route.attentionPage &&
      !(
        "chatId" in next ||
        "tab" in next ||
        opensOther ||
        onSurface ||
        ov !== null ||
        next.projectsPage === true ||
        next.connectionsPage === true ||
        opensTasks ||
        opensAgentsPage
      ));
  const tasksPage =
    next.tasksPage ??
    (opensTasks
      ? true
      : route.tasksPage &&
        !(
          "chatId" in next ||
          ("projectId" in next && next.projectId !== null) ||
          "tab" in next ||
          opensOther ||
          onSurface ||
          ov !== null ||
          next.projectsPage === true ||
          next.connectionsPage === true ||
          next.attentionPage === true ||
          opensAgentsPage
        ));
  const tasksTaskId = !tasksPage
    ? null
    : "tasksTaskId" in next
      ? (next.tasksTaskId ?? null)
      : next.tasksPage === true && !route.tasksPage
        ? null
        : (route.tasksTaskId ?? null);
  const agentsPage =
    next.agentsPage ??
    (opensAgentsPage
      ? true
      : route.agentsPage &&
        !(
          "chatId" in next ||
          ("projectId" in next && next.projectId !== null) ||
          "tab" in next ||
          opensOther ||
          onSurface ||
          ov !== null ||
          next.projectsPage === true ||
          next.connectionsPage === true ||
          next.attentionPage === true ||
          opensTasks
        ));
  const agentsProfileId = !agentsPage
    ? null
    : "agentsProfileId" in next
      ? (next.agentsProfileId ?? null)
      : next.agentsPage === true && !route.agentsPage
        ? null
        : (route.agentsProfileId ?? null);
  const onProjectHome =
    projectId !== null &&
    chatId === null &&
    !newChat &&
    !onSurface &&
    ov === null &&
    tab !== "settings" &&
    !projectsPage &&
    !connectionsPage &&
    !attentionPage &&
    !tasksPage &&
    !agentsPage;
  const switchedProject = "projectId" in next && next.projectId !== route.projectId;
  const projectView: "tasks" | undefined = !onProjectHome
    ? undefined
    : "projectView" in next
      ? next.projectView === "tasks"
        ? "tasks"
        : undefined
      : "projectTaskId" in next && next.projectTaskId !== null && next.projectTaskId !== undefined
        ? "tasks"
        : switchedProject
          ? undefined
          : route.projectView === "tasks"
            ? "tasks"
            : undefined;
  const projectTaskId =
    projectView !== "tasks"
      ? null
      : "projectTaskId" in next
        ? (next.projectTaskId ?? null)
        : switchedProject
          ? null
          : (route.projectTaskId ?? null);
  const searchOpen = next.searchOpen ?? (route.searchOpen && Object.keys(next).every((key) => key === "historyFilter"));
  const historyFilter = "historyFilter" in next ? next.historyFilter : route.historyFilter;
  const messageSeq =
    chatId === null ||
    ov !== null ||
    onSurface ||
    tab === "settings" ||
    projectsPage ||
    connectionsPage ||
    attentionPage ||
    tasksPage ||
    agentsPage
      ? null
      : "messageSeq" in next
        ? typeof next.messageSeq === "number" && Number.isSafeInteger(next.messageSeq) && next.messageSeq >= 1
          ? next.messageSeq
          : null
        : "chatId" in next && next.chatId !== route.chatId
          ? null
          : (route.messageSeq ?? null);
  return {
    chatId,
    projectId,
    ...(projectView ? { projectView } : {}),
    ...(projectTaskId ? { projectTaskId } : {}),
    ...(projectsPage ? { projectsPage: true } : {}),
    ...(projectsTab ? { projectsTab } : {}),
    ...(connectionsPage ? { connectionsPage: true } : {}),
    ...(connectionDetail ? { connectionDetail } : {}),
    ...(attentionPage ? { attentionPage: true } : {}),
    ...(tasksPage ? { tasksPage: true } : {}),
    ...(tasksTaskId ? { tasksTaskId } : {}),
    ...(agentsPage ? { agentsPage: true } : {}),
    ...(agentsProfileId ? { agentsProfileId } : {}),
    ...(searchOpen ? { searchOpen: true } : {}),
    ...(historyFilter ? { historyFilter } : {}),
    ...(messageSeq !== null ? { messageSeq } : {}),
    overlay: ov,
    skills: sk,
    agents: ag,
    ...(ap === null ? {} : { apps: ap }),
    ...(sp === null ? {} : { spaces: sp }),
    ...(ch === null ? {} : { channels: ch }),
    tab,
    newChat,
    settingsSection,
    settingsDetail,
    usage: "usage" in next ? (next.usage as UsageQuery) : route.usage,
    preview,
    previewFull,
  };
};

/** Path segments, decoded, with empty segments dropped; null when an escape
 *  is malformed. */
const pathSegments = (pathname: string): string[] | null => {
  const decoded = pathname.split("/").filter(Boolean).map(decodeSegment);
  return decoded.some((s) => s === null) ? null : (decoded as string[]);
};

/** The canonical pathname of an agents, skills, apps, or spaces route when
 *  the address spells it differently — an unknown tab, a trailing segment the
 *  parser read past, or an old alias. Null when the address already is the
 *  canonical one, or the route is none of those surfaces. */
export const canonicalSurfacePath = (route: ChatRoute, pathname: string): string | null => {
  if (
    route.agents === null &&
    route.skills === null &&
    (route.apps ?? null) === null &&
    (route.spaces ?? null) === null &&
    (route.channels ?? null) === null
  )
    return null;
  const canonical = chatRoutePath(
    null,
    null,
    null,
    route.skills,
    "chats",
    null,
    null,
    false,
    route.agents,
    DEFAULT_USAGE,
    route.apps ?? null,
    route.spaces ?? null,
    route.channels ?? null,
  ).split("?")[0];
  const want = pathSegments(canonical);
  const have = pathSegments(pathname);
  if (want === null || have === null) return null;
  return want.length === have.length && want.every((s, i) => s === have[i]) ? null : canonical;
};

export const chatRoutePath = (
  chatId: string | null,
  projectId: string | null,
  overlay: ChatOverlay,
  skills: SkillsRoute | null = null,
  tab: ChatRoute["tab"] = "chats",
  settingsSection: string | null = null,
  settingsDetail: string | null = null,
  newChat = false,
  agents: AgentsRoute | null = null,
  usage: UsageQuery = DEFAULT_USAGE,
  apps: AppsRoute | null = null,
  spaces: SpacesRoute | null = null,
  channels: ChannelsRoute | null = null,
  projectView?: "overview" | "tasks",
  projectTaskId: string | null = null,
): string => {
  // The agents surface is chat-independent: its route owns the whole URL.
  if (agents !== null) return agentsRoutePath(agents);
  if (apps !== null) return appsRoutePath(apps);
  if (spaces !== null) return spacesRoutePath(spaces);
  if (channels !== null) return channelsRoutePath(channels);
  // Skills is chat-independent — top-level URL that replaces the chat view.
  if (skills !== null) return skillsRoutePath(skills);
  // The scratch composer can carry an explicit project binding.
  if (overlay === null && chatId === null && newChat && tab !== "settings") {
    if (projectId) return `/project/${encodeURIComponent(projectId)}/new`;
    return "/chats/new";
  }
  if (overlay === null && chatId === null && !newChat && projectId && projectView === "tasks" && tab !== "settings") {
    return projectTaskId
      ? `/project/${encodeURIComponent(projectId)}/tasks/${encodeURIComponent(projectTaskId)}`
      : `/project/${encodeURIComponent(projectId)}/tasks`;
  }
  const base = projectId
    ? `/project/${encodeURIComponent(projectId)}${chatId ? `/thread/${encodeURIComponent(chatId)}` : ""}`
    : chatId
      ? `/thread/${encodeURIComponent(chatId)}`
      : tab === "settings"
        ? "/settings"
        : "/chats";
  if (overlay?.kind === "onboard") {
    // Chat-independent top-level route: any thread/project prefix drops.
    // /help deep links share the address (the guide is the help page).
    return "/onboard";
  }
  if (overlay?.kind === "install") {
    // Chat-independent like /onboard: any thread/project prefix drops.
    return "/install";
  }
  if (overlay?.kind === "device") {
    if (tab === "settings" && settingsSection === "machine") return "/settings/machine/device";
    // /settings/<seg> parses as a Settings-tab section, so a device dialog
    // pushed over the Settings tab detours through /chats — the dialog is
    // chat-independent anyway.
    return `${tab === "settings" ? "/chats" : base}/device`;
  }
  // The Settings tab owns /settings (personal) and /org (organization); a
  // deep-linked section/detail rides in the path.
  if (tab === "settings") {
    const encodedDetail =
      settingsDetail !== null ? `/${settingsDetail.split("/").map(encodeURIComponent).join("/")}` : "";
    const query = settingsSection === "usage" ? usageQueryString(usage) : "";
    if (isOrgSection(settingsSection)) {
      return `/${encodeURIComponent(settingsSection!)}${encodedDetail}${query}`;
    }
    return `/settings${settingsSection !== null ? `/${encodeURIComponent(settingsSection)}` : ""}${encodedDetail}${query}`;
  }
  return base || "/";
};

/** What decides an address's canonical form besides the route itself. */
export interface RouteContext {
  /** The signed-in user's workspace role. */
  role: string;
  /** The desktop engine (the fs bridge) is present. */
  hasEngine: boolean;
  /** The address the route was parsed from. */
  pathname: string;
}

/** The patch that moves a route to the address of the page it shows, or
 *  null when it already is there. An empty patch keeps the route and
 *  rewrites only the address. Applied with `replace`: a normalisation is
 *  not a step back.
 *  - A malformed address is the default route's.
 *  - Activity is an admin surface: a member lands on the agents directory
 *    (or the agent's overview for its activity tab).
 *  - A settings address names a section the role may open and a sub-page
 *    that section has; anything else is the default section.
 *  - The skills machine tab needs the engine; without one it is the catalog.
 *  - An agents or skills address the parser read past (an unknown tab, a
 *    trailing segment, an old alias) is the page it shows. */
export function canonicalRoute(route: ChatRoute, ctx: RouteContext): RoutePatch | null {
  if (route.invalid) return {};
  const a = route.agents;
  if (a !== null) {
    const isPersonalRoutines = a.view === "agent" && a.personalRoutines === true;
    if (!isPersonalRoutines) {
      if (ctx.role !== "admin") {
        return { ...CHAT_ROOT, agents: null };
      }
      if (a.view === "directory" || a.view === "agent") {
        return {
          ...CHAT_ROOT,
          agents: null,
          tab: "settings",
          settingsSection: DEFAULT_ORG_SECTION,
          settingsDetail: null,
        };
      }
    }
  }
  if (route.apps?.management && ctx.role !== "admin") return { apps: { appId: route.apps.appId } };
  if (route.skills?.management && ctx.role !== "admin") {
    return {
      skills: {
        view: route.skills.view === "activity" ? "catalog" : route.skills.view,
        slug: route.skills.slug,
        editor: null,
        ...(route.skills.catalog ? { catalog: route.skills.catalog } : {}),
        ...(route.skills.file ? { file: route.skills.file } : {}),
      },
    };
  }
  if (
    route.tab === "settings" &&
    route.overlay === null &&
    route.skills === null &&
    a === null &&
    (route.apps ?? null) === null &&
    (route.spaces ?? null) === null &&
    (route.channels ?? null) === null
  ) {
    const shown = canonicalSettings(route.settingsSection, route.settingsDetail, ctx.role);
    if (shown.section !== route.settingsSection || shown.detail !== route.settingsDetail) {
      return { tab: "settings", settingsSection: shown.section, settingsDetail: shown.detail };
    }
  }
  if (route.skills !== null) {
    const clamped = clampSkillsRoute(route.skills, ctx.hasEngine);
    if (clamped !== route.skills) return { skills: clamped };
  }
  if (route.spaces !== undefined && route.spaces !== null) {
    const clamped = clampSpacesRoute(route.spaces, ctx.role === "admin");
    if (clamped !== route.spaces) return { spaces: clamped };
  }
  return canonicalSurfacePath(route, ctx.pathname) === null ? null : {};
}
