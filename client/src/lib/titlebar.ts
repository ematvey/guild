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
export const TITLE_BAR_INSET = OVERLAY_TITLE_BAR ? "pt-[44px]" : "";

/** Left clearance for the native controls positioned in tauri.conf.json.
 *  Apply only to a first row that starts at the window's left edge. */
export const TRAFFIC_LIGHTS_INSET = OVERLAY_TITLE_BAR ? "pl-[84px]!" : "";

/** Left clearance for a first row starting at the right edge of the 52px
 *  WorkspaceRail (52px + 36px = 88px > 84px traffic lights). Apply to the
 *  expanded contextual sidebar header and to main-pane headers when the
 *  contextual sidebar is collapsed on macOS. */
export const RAIL_TRAFFIC_LIGHTS_INSET = OVERLAY_TITLE_BAR ? "pl-[36px]!" : "";

/** Layout tokens for the first row beside native window controls. Desktop
 *  shells with native window controls (macOS traffic lights, Windows caption
 *  buttons) keep the Medium sizes at every viewport width so window chrome
 *  stays aligned. Web builds scope the lock to `md:` (>= 768px) so mobile
 *  headers inherit the mobile font and icon scale. */
export const TITLE_BAR_FIXED =
  OVERLAY_TITLE_BAR || CUSTOM_TITLE_BAR
    ? "[--ui-scale:1] [--spacing:0.25rem] [--text-sm:14px] [--text-sm--line-height:20px] [--text-base:15px] [--text-base--line-height:22.5px] [--text-lg:17px] [--text-lg--line-height:25.5px] [--radius:0.625rem] [--radius-xl:0.75rem] [--radius-2xl:1rem] [--radius-3xl:1.5rem]"
    : "md:[--ui-scale:1] md:[--spacing:0.25rem] md:[--text-sm:14px] md:[--text-sm--line-height:20px] md:[--text-base:15px] md:[--text-base--line-height:22.5px] md:[--text-lg:17px] md:[--text-lg--line-height:25.5px] md:[--radius:0.625rem] md:[--radius-xl:0.75rem] md:[--radius-2xl:1rem] md:[--radius-3xl:1.5rem]";

/** The first row of every column — the rail's logo, a list header, the thread
 *  header. One height, so the three columns and the caption buttons share a
 *  baseline. */
export const TOP_ROW = `h-11 text-sm ${TITLE_BAR_FIXED}`;

/** Right padding of a first row that reaches the window's right edge: the box
 *  the Windows caption buttons occupy, so no control sits under them. */
export const CAPTION_BUTTONS_INSET = CUSTOM_TITLE_BAR ? "pr-[138px]!" : "";

/** Right padding for a sidebar or pane that only reaches the window's right
 *  edge on narrow viewports (< md). */
export const CAPTION_BUTTONS_INSET_MOBILE = CUSTOM_TITLE_BAR ? "max-md:pr-[138px]!" : "";

/** Top offset for right-edge drawers/sheets so their close button and header
 *  sit cleanly below the Windows caption buttons. */
export const RIGHT_SHEET_TOP_INSET = CUSTOM_TITLE_BAR ? "top-11! h-[calc(100%-44px)]!" : "";

/** Spread onto a column or a full-page surface so its top band moves the
 *  window. Children keep their own clicks. */
export const titleBarDrag: Record<string, string> =
  OVERLAY_TITLE_BAR || CUSTOM_TITLE_BAR ? { "data-tauri-drag-region": "" } : {};

/** Spread onto a first row: the whole row moves the window, not only its own
 *  background. A clickable child — a button, a link, a field, anything with
 *  role=button — still takes the click. */
export const titleBarDragDeep: Record<string, string> =
  OVERLAY_TITLE_BAR || CUSTOM_TITLE_BAR ? { "data-tauri-drag-region": "deep" } : {};
