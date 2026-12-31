// URL-driven navigation state for the thread view: the pathname is the
// single source of truth, and every navigation pushes history and route state
// together.
import { useCallback, useEffect, useRef, useState } from "react";
import { HAS_ENGINE } from "../../../lib/session";
import {
  applyRoutePatch,
  canonicalRoute,
  ORG_PREFIX,
  isOrgRoute,
  withoutOrgPrefix,
  chatRoutePath,
  parseChatRoute,
  previewQuery,
  type ChatRoute,
  type RoutePatch,
  writeAddress,
} from "../route";

export interface RouteNavOptions {
  /** Rewrite the current history entry instead of adding one: a normalising
   *  redirect is not a step the reader can go back to. */
  replace?: boolean;
}

export type PushRoute = (next: RoutePatch, options?: RouteNavOptions) => void;

/** The address a resolved route lives at. */
export function routePath(resolved: ChatRoute): string {
  const path = resolved.projectsPage
    ? resolved.projectsTab === "shared"
      ? "/projects/shared"
      : resolved.projectsTab === "archived"
        ? "/projects/archived"
        : "/projects"
    : resolved.attentionPage
      ? resolved.attentionItemKey
        ? `/attention/${encodeURIComponent(resolved.attentionItemKey)}`
        : "/attention"
      : resolved.tasksPage
        ? resolved.tasksBoardNew
          ? "/boards/new"
          : resolved.tasksBoardId
            ? resolved.tasksBoardSettings
              ? resolved.tasksBoardSettingsColumn
                ? `/boards/${encodeURIComponent(resolved.tasksBoardId)}/settings/${encodeURIComponent(resolved.tasksBoardSettingsColumn)}`
                : `/boards/${encodeURIComponent(resolved.tasksBoardId)}/settings`
              : resolved.tasksTaskId
                ? `/boards/${encodeURIComponent(resolved.tasksBoardId)}/tasks/${encodeURIComponent(resolved.tasksTaskId)}`
                : `/boards/${encodeURIComponent(resolved.tasksBoardId)}`
            : resolved.tasksTaskId
              ? `/tasks/${encodeURIComponent(resolved.tasksTaskId)}`
              : "/tasks"
        : resolved.agentsPage
          ? resolved.agentsProfileId
            ? (() => {
                const base = `/agents/${encodeURIComponent(resolved.agentsProfileId)}`;
                const qs = new URLSearchParams();
                if (resolved.agentsMemoryFile) qs.set("memory", resolved.agentsMemoryFile);
                if (resolved.agentsMemoryMode === "edit" || resolved.agentsMemoryMode === "split") {
                  qs.set("mode", resolved.agentsMemoryMode);
                }
                const s = qs.toString();
                return s ? `${base}?${s}` : base;
              })()
            : "/agents"
          : resolved.connectionsPage
            ? resolved.connectionDetail?.kind === "custom"
              ? `/connections/custom/${encodeURIComponent(resolved.connectionDetail.id)}`
              : resolved.connectionDetail?.kind === "integration"
                ? resolved.connectionDetail.scope === "shared"
                  ? `/connections/shared/${encodeURIComponent(resolved.connectionDetail.id)}`
                  : resolved.connectionDetail.scope?.startsWith("shared:")
                    ? `/connections/shared/${encodeURIComponent(resolved.connectionDetail.id)}/${encodeURIComponent(resolved.connectionDetail.scope.slice("shared:".length))}`
                    : `/connections/${encodeURIComponent(resolved.connectionDetail.id)}`
                : "/connections"
            : chatRoutePath(
                resolved.chatId,
                resolved.projectId,
                resolved.overlay,
                resolved.skills,
                resolved.tab,
                resolved.settingsSection,
                resolved.settingsDetail,
                resolved.newChat,
                resolved.agents,
                resolved.usage,
                resolved.apps ?? null,
                resolved.spaces ?? null,
                resolved.channels ?? null,
                resolved.projectView,
                resolved.projectTaskId ?? null,
              );
  const [pathname, existingQuery] = path.split("?");
  const query = new URLSearchParams(existingQuery);
  for (const [key, value] of new URLSearchParams(previewQuery(resolved))) {
    query.set(key, value);
  }
  const hash =
    resolved.chatId !== null &&
    typeof resolved.messageSeq === "number" &&
    Number.isSafeInteger(resolved.messageSeq) &&
    resolved.messageSeq >= 1
      ? `#msg-${resolved.messageSeq}`
      : resolved.chatId === null && resolved.hashTarget && resolved.hashTarget.value
        ? `#${resolved.hashTarget.kind}-${encodeURIComponent(resolved.hashTarget.value)}`
        : "";
  if (resolved.attentionPage && resolved.attentionFilter) {
    query.set("filter", resolved.attentionFilter);
  }
  const onTaskBoardSurface =
    (resolved.tasksPage && !resolved.tasksBoardSettings && !resolved.tasksBoardNew) ||
    resolved.projectView === "tasks" ||
    (resolved.channels?.view === "board" && !resolved.channels.settingsOpen);
  if (onTaskBoardSurface) {
    if (resolved.tasksView) query.set("view", resolved.tasksView);
    if (resolved.tasksFilter) query.set("filter", resolved.tasksFilter);
  }
  if (resolved.searchOpen) query.set("search", "1");
  if (resolved.historyFilter && !isOrgRoute(resolved)) query.set("history", resolved.historyFilter);
  const surfacePath = isOrgRoute(resolved) ? ORG_PREFIX + pathname : pathname;
  const base = query.size === 0 ? surfacePath : `${surfacePath}?${query}`;
  return `${base}${hash}`;
}

/** Applies one navigation to the history stack: a new entry, or a rewrite of
 *  the current one. An unchanged address writes nothing. */
export function commitRoute(
  history: Pick<History, "pushState" | "replaceState">,
  current: string,
  resolved: ChatRoute,
  options?: RouteNavOptions,
): void {
  const path = routePath(resolved);
  if (current === path) return;
  writeAddress(path, options, history);
}

/** The route state and its one navigation function. `role` decides which
 *  addresses are canonical (`canonicalRoute`): every route that is not is
 *  rewritten in place as soon as it is entered. */
export function useThreadRoute({ role }: { role: string }) {
  const [route, setRoute] = useState<ChatRoute>(() =>
    parseChatRoute(window.location.pathname, window.location.search, window.location.hash),
  );
  // The route every navigation patches. A push writes it before React
  // re-renders, so two navigations in one handler compose.
  const routeRef = useRef(route);
  routeRef.current = route;
  // Browser back/forward and hash navigation: re-derive the whole route from
  // the URL. The chatId effect takes care of (re)loading or clearing the
  // thread, and the settings/device surfaces follow the parsed route.
  useEffect(() => {
    const onLocationChange = () =>
      setRoute(parseChatRoute(window.location.pathname, window.location.search, window.location.hash));
    window.addEventListener("popstate", onLocationChange);
    window.addEventListener("hashchange", onLocationChange);
    return () => {
      window.removeEventListener("popstate", onLocationChange);
      window.removeEventListener("hashchange", onLocationChange);
    };
  }, []);

  // Every navigation goes through here: history and route state move
  // together, so the URL always reflects what is on screen. The function is
  // stable, so callbacks built on it keep their identity across renders.
  const pushRoute = useCallback<PushRoute>((next, options) => {
    const resolved = applyRoutePatch(routeRef.current, next);
    commitRoute(
      window.history,
      `${window.location.pathname}${window.location.search}${window.location.hash}`,
      resolved,
      options,
    );
    routeRef.current = resolved;
    setRoute(resolved);
  }, []);

  // Every address normalisation in one place: the route moves to the page it
  // shows and the entry is rewritten, so reload and back/forward never land
  // on the non-canonical address again (including legacy aliases such as
  // /tasks?board=<id>, /work, /boards, /inbox, /task/<id>,
  // /agents/<id>/routines, and /thread/<id>?seq=<n>).
  useEffect(() => {
    const pathname = window.location.pathname;
    const patch = canonicalRoute(route, { role, hasEngine: HAS_ENGINE, pathname: withoutOrgPrefix(pathname) });
    if (patch !== null) {
      pushRoute(patch, { replace: true });
      return;
    }
    const currentUrl = `${pathname}${window.location.search}${window.location.hash}`;
    const canonicalUrl = routePath(route);
    if (currentUrl !== canonicalUrl) {
      writeAddress(canonicalUrl, { replace: true });
    }
  }, [route, role, pushRoute]);

  return { route, setRoute, pushRoute };
}
