// The Channels surface URL contract:
//   /channels                                    — empty state (no channel selected)
//   /channels/<id>                               — one open channel (messages view)
//   /channels/<id>/t/<msg_id>                    — one open channel with reply thread drawer open
//   /channels/<id>/board                         — one open channel task board
//   /channels/<id>/board/<task_id>               — task board with task detail drawer open
//   /channels/<id>/board/settings                — channel task board settings
//   /channels/<id>/board/settings/<column_slug>  — channel task board settings focused on one column

export type ChannelSurfaceView = "messages" | "board";

export interface ChannelsRoute {
  channelId: string | null;
  view?: ChannelSurfaceView;
  threadRootId?: string | null;
  taskId?: string | null;
  settingsOpen?: boolean;
  settingsColumn?: string | null;
}

export const CHANNELS_HOME: ChannelsRoute = {
  channelId: null,
  view: "messages",
  threadRootId: null,
  taskId: null,
};

/** Parses URL segments after `/channels`. */
export function parseChannelsRoute(segments: string[]): ChannelsRoute {
  const id = segments[0];
  if (id === undefined || id === "") {
    return { channelId: null, view: "messages", threadRootId: null, taskId: null };
  }
  if (segments[1] === "board") {
    if (segments[2] === "settings") {
      const settingsColumn = segments[3] !== undefined && segments[3] !== "" ? segments[3] : null;
      return {
        channelId: id,
        view: "board",
        threadRootId: null,
        taskId: null,
        settingsOpen: true,
        ...(settingsColumn ? { settingsColumn } : {}),
      };
    }
    const taskId = segments[2] !== undefined && segments[2] !== "" ? segments[2] : null;
    return { channelId: id, view: "board", threadRootId: null, taskId };
  }
  const threadRootId =
    segments[1] === "t" && segments[2] !== undefined && segments[2] !== "" ? segments[2] : null;
  return { channelId: id, view: "messages", threadRootId, taskId: null };
}

/** Formats a ChannelsRoute into its canonical pathname. */
export function channelsRoutePath(route: ChannelsRoute): string {
  if (route.channelId === null) return "/channels";
  const base = `/channels/${encodeURIComponent(route.channelId)}`;
  if (route.settingsOpen) {
    if (route.settingsColumn) {
      return `${base}/board/settings/${encodeURIComponent(route.settingsColumn)}`;
    }
    return `${base}/board/settings`;
  }
  if (route.view === "board" || route.taskId) {
    if (route.taskId) {
      return `${base}/board/${encodeURIComponent(route.taskId)}`;
    }
    return `${base}/board`;
  }
  if (route.threadRootId) {
    return `${base}/t/${encodeURIComponent(route.threadRootId)}`;
  }
  return base;
}
