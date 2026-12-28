// The Channels surface URL contract:
//   /channels        — empty state (no channel selected)
//   /channels/<id>   — one open channel

export interface ChannelsRoute {
  channelId: string | null;
}

export const CHANNELS_HOME: ChannelsRoute = { channelId: null };

/** Parses URL segments after `/channels`. */
export function parseChannelsRoute(segments: string[]): ChannelsRoute {
  const id = segments[0];
  return { channelId: id !== undefined && id !== "" ? id : null };
}

/** Formats a ChannelsRoute into its canonical pathname. */
export function channelsRoutePath(route: ChannelsRoute): string {
  return route.channelId === null ? "/channels" : `/channels/${encodeURIComponent(route.channelId)}`;
}
