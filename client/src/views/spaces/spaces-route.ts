// The Spaces page URL contract:
//   /spaces                                   — index (?q=...&filter=...&deleted=1)
//   /spaces/<spaceId>                         — space root (?q=...&deleted=1)
//   /spaces/<spaceId>/folder/<folderId>       — folder view (?q=...&deleted=1)
//   /spaces/<spaceId>/doc/<docId>             — document view (?v=&mode=edit&chunk=&page=&panel=&deleted=1)
//   /org/spaces                               — Control Center admin view (?deleted=1, management: true)

export type SpacesFilter = "all" | "editable";
export type SpaceDocPanel = "history" | "chunks" | "parsed";

export interface SpacesRoute {
  spaceId: string | null;
  folderId?: string | null;
  docId?: string | null;
  versionId?: string | null;
  mode?: "view" | "edit";
  chunk?: number | null;
  page?: number | null;
  panel?: SpaceDocPanel | null;
  q?: string;
  filter?: SpacesFilter;
  showDeleted?: boolean;
  management?: true;
}

export const SPACES_HOME: SpacesRoute = { spaceId: null };

const VALID_FILTERS: readonly SpacesFilter[] = ["all", "editable"];
const VALID_PANELS: readonly SpaceDocPanel[] = ["history", "chunks", "parsed"];

export function parseSpaceDocPanel(raw: string | null): SpaceDocPanel | undefined {
  return raw && VALID_PANELS.includes(raw as SpaceDocPanel) ? (raw as SpaceDocPanel) : undefined;
}

function parseNonNegInt(raw: string | null): number | null {
  if (raw === null || raw === "") return null;
  if (!/^\d+$/.test(raw)) return null;
  const n = Number.parseInt(raw, 10);
  return Number.isSafeInteger(n) && n >= 0 ? n : null;
}

function parsePosInt(raw: string | null): number | null {
  const n = parseNonNegInt(raw);
  return n !== null && n >= 1 ? n : null;
}

/** Parses URL segments after `/spaces` along with optional query string and management flag. */
export function parseSpacesRoute(segments: string[], search = "", management = false): SpacesRoute | null {
  const params = new URLSearchParams(search);
  const mgmt: Pick<SpacesRoute, "management"> = management ? { management: true } : {};
  const showDeleted = params.get("deleted") === "1" ? true : undefined;
  const deletedField: Pick<SpacesRoute, "showDeleted"> = showDeleted ? { showDeleted: true } : {};

  if (management && segments.length === 0) {
    return { spaceId: null, ...deletedField, ...mgmt };
  }

  const spaceId = segments[0];
  if (spaceId === undefined || spaceId === "") {
    const q = params.get("q") ?? "";
    const rawFilter = params.get("filter");
    const filter =
      rawFilter && VALID_FILTERS.includes(rawFilter as SpacesFilter) && rawFilter !== "all"
        ? (rawFilter as SpacesFilter)
        : undefined;
    return {
      spaceId: null,
      ...(q !== "" ? { q } : {}),
      ...(filter !== undefined ? { filter } : {}),
      ...deletedField,
      ...mgmt,
    };
  }

  if (segments.length === 1) {
    const q = params.get("q") ?? "";
    return {
      spaceId,
      ...(q !== "" ? { q } : {}),
      ...deletedField,
      ...mgmt,
    };
  }

  if (segments[1] === "folder") {
    const folderId = segments[2];
    if (!folderId || segments.length > 3) return null;
    const q = params.get("q") ?? "";
    return {
      spaceId,
      folderId,
      ...(q !== "" ? { q } : {}),
      ...deletedField,
      ...mgmt,
    };
  }

  if (segments[1] === "doc") {
    const docId = segments[2];
    if (!docId || segments.length > 3) return null;
    const versionId = params.get("v");
    const mode = params.get("mode") === "edit" ? "edit" : undefined;
    const chunk = parseNonNegInt(params.get("chunk"));
    const page = parsePosInt(params.get("page"));
    const panel = parseSpaceDocPanel(params.get("panel"));
    return {
      spaceId,
      docId,
      ...(versionId ? { versionId } : {}),
      ...(mode ? { mode } : {}),
      ...(chunk !== null ? { chunk } : {}),
      ...(page !== null ? { page } : {}),
      ...(panel ? { panel } : {}),
      ...deletedField,
      ...mgmt,
    };
  }

  return null;
}

/** Formats a SpacesRoute into its canonical path (excluding the `/org` prefix added by route.ts). */
export function spacesRoutePath(route: SpacesRoute): string {
  if (route.management) {
    return route.showDeleted ? "/spaces?deleted=1" : "/spaces";
  }

  if (route.spaceId === null) {
    const params = new URLSearchParams();
    if (route.q) params.set("q", route.q);
    if (route.filter && route.filter !== "all") params.set("filter", route.filter);
    if (route.showDeleted) params.set("deleted", "1");
    const qs = params.toString();
    return qs ? `/spaces?${qs}` : "/spaces";
  }

  const base = `/spaces/${encodeURIComponent(route.spaceId)}`;

  if (route.docId) {
    const params = new URLSearchParams();
    if (route.versionId) params.set("v", route.versionId);
    if (route.mode === "edit") params.set("mode", "edit");
    if (route.chunk !== undefined && route.chunk !== null && Number.isInteger(route.chunk) && route.chunk >= 0) {
      params.set("chunk", String(route.chunk));
    }
    if (route.page !== undefined && route.page !== null && Number.isInteger(route.page) && route.page >= 1) {
      params.set("page", String(route.page));
    }
    if (route.panel && VALID_PANELS.includes(route.panel)) {
      params.set("panel", route.panel);
    }
    if (route.showDeleted) params.set("deleted", "1");
    const qs = params.toString();
    return `${base}/doc/${encodeURIComponent(route.docId)}${qs ? `?${qs}` : ""}`;
  }

  if (route.folderId) {
    const params = new URLSearchParams();
    if (route.q) params.set("q", route.q);
    if (route.showDeleted) params.set("deleted", "1");
    const qs = params.toString();
    return `${base}/folder/${encodeURIComponent(route.folderId)}${qs ? `?${qs}` : ""}`;
  }

  const params = new URLSearchParams();
  if (route.q) params.set("q", route.q);
  if (route.showDeleted) params.set("deleted", "1");
  const qs = params.toString();
  return qs ? `${base}?${qs}` : base;
}

/** Clamps a SpacesRoute for non-admin viewers by stripping Control Center management mode. */
export function clampSpacesRoute(route: SpacesRoute, isAdmin: boolean): SpacesRoute {
  if (route.management && !isAdmin) {
    const { management: _drop, ...rest } = route;
    return rest;
  }
  return route;
}
