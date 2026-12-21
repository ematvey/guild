// Shared authenticated image asset helpers for Library documents.
// Library images are stored as canonical `guild-asset://<libraryId>/<assetId>`
// URIs in Markdown so documents stay portable across deployments while
// rendering through authenticated REST requests in the browser and Tauri shell.

import { requestResponse } from "../../../lib/api/request";
import { registerSessionReset } from "../../../lib/session-reset";

export const GUILD_ASSET_PREFIX = "guild-asset://";

const UUID_PATTERN = "[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}";
const GUILD_ASSET_URI_RE = new RegExp(`^guild-asset://(${UUID_PATTERN})/(${UUID_PATTERN})/?$`, "i");
const API_ASSET_PATH_RE = new RegExp(
  `^(?:https?://[^/]+)?/api/v1/libraries/(${UUID_PATTERN})/assets/(${UUID_PATTERN})(?:/|\\?.*)?$`,
  "i",
);

export interface ParsedGuildAssetUrl {
  libraryId: string;
  assetId: string;
}

export interface UploadedLibraryImageAsset {
  id: string;
  url: string;
  assetUrl: string;
  filename: string;
}

/** Parses `guild-asset://<libraryId>/<assetId>` or `/api/v1/libraries/<libraryId>/assets/<assetId>`. */
export function parseGuildAssetUrl(src: string): ParsedGuildAssetUrl | null {
  const trimmed = src.trim();
  if (!trimmed) return null;
  const guildMatch = GUILD_ASSET_URI_RE.exec(trimmed);
  if (guildMatch) {
    return { libraryId: guildMatch[1], assetId: guildMatch[2] };
  }
  const apiMatch = API_ASSET_PATH_RE.exec(trimmed);
  if (apiMatch) {
    return { libraryId: apiMatch[1], assetId: apiMatch[2] };
  }
  return null;
}

/** Formats the canonical Markdown URI for a library image asset. */
export function formatGuildAssetUrl(libraryId: string, assetId: string): string {
  return `${GUILD_ASSET_PREFIX}${libraryId}/${assetId}`;
}

const blobUrlCache = new Map<string, string>();
const inFlightRequests = new Map<string, Promise<string>>();

/** Revokes and clears all cached asset object URLs. Registered with sign-out reset. */
export function clearLibraryAssetCache(): void {
  for (const blobUrl of blobUrlCache.values()) {
    try {
      URL.revokeObjectURL(blobUrl);
    } catch {
      // Ignore environments without revokeObjectURL support.
    }
  }
  blobUrlCache.clear();
  inFlightRequests.clear();
}

registerSessionReset(clearLibraryAssetCache);

/** Fetches a library image asset with Guild auth and returns a cached blob object URL. */
export function fetchLibraryAssetBlobUrl(libraryId: string, assetId: string): Promise<string> {
  const key = `${libraryId}/${assetId}`;
  const cached = blobUrlCache.get(key);
  if (cached) return Promise.resolve(cached);

  const pending = inFlightRequests.get(key);
  if (pending) return pending;

  const promise = (async () => {
    const res = await requestResponse("GET", `/api/v1/libraries/${libraryId}/assets/${assetId}`);
    const blob = await res.blob();
    const objectUrl = URL.createObjectURL(blob);
    blobUrlCache.set(key, objectUrl);
    return objectUrl;
  })().finally(() => {
    inFlightRequests.delete(key);
  });

  inFlightRequests.set(key, promise);
  return promise;
}

/** Uploads an image file as a library asset and returns its canonical `guild-asset://` URI. */
export async function uploadLibraryImageAsset(
  libraryId: string,
  file: File,
  documentId?: string,
): Promise<UploadedLibraryImageAsset> {
  const form = new FormData();
  form.append("file", file);
  if (documentId) {
    form.append("document_id", documentId);
  }
  const res = await requestResponse("POST", `/api/v1/libraries/${libraryId}/assets`, { body: form });
  const data = (await res.json()) as { id: string; url?: string; filename?: string };
  const assetUrl = formatGuildAssetUrl(libraryId, data.id);
  const url = data.url ?? `/api/v1/libraries/${libraryId}/assets/${data.id}`;
  const filename = data.filename ?? file.name;
  return { id: data.id, url, assetUrl, filename };
}
