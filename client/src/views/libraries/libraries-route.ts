// The Libraries page URL contract:
//   /libraries                                   — index (?q=...&filter=...)
//   /libraries/<libraryId>                       — library root (?q=...)
//   /libraries/<libraryId>/folder/<folderId>     — folder view (?q=...)
//   /libraries/<libraryId>/doc/<docId>           — document view (?v=&mode=edit&chunk=&page=)
//   /org/libraries                               — Control Center admin view (management: true)

export type LibrariesFilter = "all" | "editable" | "org" | "shared" | "mine";

export interface LibrariesRoute {
  libraryId: string | null;
  folderId?: string | null;
  docId?: string | null;
  versionId?: string | null;
  mode?: "view" | "edit";
  chunk?: number | null;
  page?: number | null;
  q?: string;
  filter?: LibrariesFilter;
  management?: true;
}

export const LIBRARIES_HOME: LibrariesRoute = { libraryId: null };

const VALID_FILTERS: readonly LibrariesFilter[] = ["all", "editable", "org", "shared", "mine"];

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

/** Parses URL segments after `/libraries` along with optional query string and management flag. */
export function parseLibrariesRoute(segments: string[], search = "", management = false): LibrariesRoute | null {
  const params = new URLSearchParams(search);
  const mgmt: Pick<LibrariesRoute, "management"> = management ? { management: true } : {};

  if (management && segments.length === 0) {
    return { libraryId: null, ...mgmt };
  }

  const libId = segments[0];
  if (libId === undefined || libId === "") {
    const q = params.get("q") ?? "";
    const rawFilter = params.get("filter");
    const filter =
      rawFilter && VALID_FILTERS.includes(rawFilter as LibrariesFilter) && rawFilter !== "all"
        ? (rawFilter as LibrariesFilter)
        : undefined;
    return {
      libraryId: null,
      ...(q !== "" ? { q } : {}),
      ...(filter !== undefined ? { filter } : {}),
      ...mgmt,
    };
  }

  if (segments.length === 1) {
    const q = params.get("q") ?? "";
    return {
      libraryId: libId,
      ...(q !== "" ? { q } : {}),
      ...mgmt,
    };
  }

  if (segments[1] === "folder") {
    const folderId = segments[2];
    if (!folderId || segments.length > 3) return null;
    const q = params.get("q") ?? "";
    return {
      libraryId: libId,
      folderId,
      ...(q !== "" ? { q } : {}),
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
    return {
      libraryId: libId,
      docId,
      ...(versionId ? { versionId } : {}),
      ...(mode ? { mode } : {}),
      ...(chunk !== null ? { chunk } : {}),
      ...(page !== null ? { page } : {}),
      ...mgmt,
    };
  }

  return null;
}

/** Formats a LibrariesRoute into its canonical path (excluding the `/org` prefix added by route.ts). */
export function librariesRoutePath(route: LibrariesRoute): string {
  if (route.management) return "/libraries";

  if (route.libraryId === null) {
    const params = new URLSearchParams();
    if (route.q) params.set("q", route.q);
    if (route.filter && route.filter !== "all") params.set("filter", route.filter);
    const qs = params.toString();
    return qs ? `/libraries?${qs}` : "/libraries";
  }

  const base = `/libraries/${encodeURIComponent(route.libraryId)}`;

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
    const qs = params.toString();
    return `${base}/doc/${encodeURIComponent(route.docId)}${qs ? `?${qs}` : ""}`;
  }

  if (route.folderId) {
    const params = new URLSearchParams();
    if (route.q) params.set("q", route.q);
    const qs = params.toString();
    return `${base}/folder/${encodeURIComponent(route.folderId)}${qs ? `?${qs}` : ""}`;
  }

  const params = new URLSearchParams();
  if (route.q) params.set("q", route.q);
  const qs = params.toString();
  return qs ? `${base}?${qs}` : base;
}

/** Clamps a LibrariesRoute for non-admin viewers by stripping Control Center management mode. */
export function clampLibrariesRoute(route: LibrariesRoute, isAdmin: boolean): LibrariesRoute {
  if (route.management && !isAdmin) {
    const { management: _drop, ...rest } = route;
    return rest;
  }
  return route;
}
