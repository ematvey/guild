// The Channels surface URL contract:
//   /channels                     — empty state (no channel selected)
//   /channels/<id>                — one open channel
//   /channels/<id>/t/<msg_id>     — one open channel with reply thread drawer open

export interface ChannelsRoute {
  channelId: string | null;
  threadRootId?: string | null;
}

export const CHANNELS_HOME: ChannelsRoute = { channelId: null, threadRootId: null };

/** Parses URL segments after `/channels`. */
export function parseChannelsRoute(segments: string[]): ChannelsRoute {
  const id = segments[0];
  if (id === undefined || id === "") {
    return { channelId: null, threadRootId: null };
  }
  const threadRootId = segments[1] === "t" && segments[2] !== undefined && segments[2] !== "" ? segments[2] : null;
  return { channelId: id, threadRootId };
}

/** Formats a ChannelsRoute into its canonical pathname. */
export function channelsRoutePath(route: ChannelsRoute): string {
  if (route.channelId === null) return "/channels";
  const base = `/channels/${encodeURIComponent(route.channelId)}`;
  if (route.threadRootId) {
    return `${base}/t/${encodeURIComponent(route.threadRootId)}`;
  }
  return base;
}
