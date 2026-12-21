// The macOS desktop window has no native title bar: tauri.conf.json sets
// titleBarStyle Overlay with a hidden title, so the traffic lights float over
// the first row. The row reserves space at its left edge for the native
// controls and drags the window.
//
// The Windows window is undecorated instead (tauri.windows.conf.json) and
// draws only the three caption buttons. They sit in the first row of the
// columns, at the right edge, over a box that row reserves: no bar, no label,
// no divider, so the columns' own backgrounds reach the window edge.
//
// Linux keeps its native decorations: the inset and the drag regions are off
// there, and the web build never gets them.

import { HAS_SHELL } from "./session";

const PLATFORM = navigator.platform ?? "";

/** macOS: the window draws its own title bar; the traffic lights float over
 *  the sidebar. */
export const OVERLAY_TITLE_BAR = HAS_SHELL && /Mac/.test(PLATFORM);

/** Windows: the window has no frame and the app draws the caption buttons. */
export const CUSTOM_TITLE_BAR = HAS_SHELL && /Win/.test(PLATFORM);

/** Top clearance for surfaces without a header row. */
export const TITLE_BAR_INSET = OVERLAY_TITLE_BAR ? "pt-11" : "";

/** Left clearance for the native controls positioned in tauri.conf.json.
 *  Apply only to a first row that starts at the window's left edge. */
export const TRAFFIC_LIGHTS_INSET = OVERLAY_TITLE_BAR ? "pl-[84px]!" : "";

/** The first row of every column — the rail's logo, a list header, the thread
 *  header. One height, so the three columns and the caption buttons share a
 *  baseline. The height and its controls follow the Appearance size. */
export const TOP_ROW = "h-11 text-sm";

/** Right padding of a first row that reaches the window's right edge: the box
 *  the Windows caption buttons occupy, so no control sits under them. */
export const CAPTION_BUTTONS_INSET = CUSTOM_TITLE_BAR ? "pr-[calc(138px*var(--ui-scale))]!" : "";

/** Spread onto a column or a full-page surface so its top band moves the
 *  window. Children keep their own clicks. */
export const titleBarDrag: Record<string, string> =
  OVERLAY_TITLE_BAR || CUSTOM_TITLE_BAR ? { "data-tauri-drag-region": "" } : {};

/** Spread onto a first row: the whole row moves the window, not only its own
 *  background. A clickable child — a button, a link, a field, anything with
 *  role=button — still takes the click. */
export const titleBarDragDeep: Record<string, string> =
  OVERLAY_TITLE_BAR || CUSTOM_TITLE_BAR ? { "data-tauri-drag-region": "deep" } : {};
