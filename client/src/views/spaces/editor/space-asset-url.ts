// Shared authenticated image asset helpers for Space documents.
// Space images are stored as canonical `guild-asset://<spaceId>/<assetId>`
// URIs in Markdown so documents stay portable across deployments while
// rendering through authenticated REST requests in the browser and Tauri shell.

import { requestResponse } from "../../../lib/api/request";
import { registerSessionReset } from "../../../lib/session-reset";

export const GUILD_ASSET_PREFIX = "guild-asset://";

const UUID_PATTERN = "[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}";
const GUILD_ASSET_URI_RE = new RegExp(`^guild-asset://(${UUID_PATTERN})/(${UUID_PATTERN})/?$`, "i");
const API_ASSET_PATH_RE = new RegExp(
  `^(?:https?://[^/]+)?/api/v1/spaces/(${UUID_PATTERN})/assets/(${UUID_PATTERN})(?:/|\\?.*)?$`,
  "i",
);

export interface ParsedGuildAssetUrl {
  spaceId: string;
  assetId: string;
}

export interface UploadedSpaceImageAsset {
  id: string;
  url: string;
  assetUrl: string;
  filename: string;
}

/** Parses `guild-asset://<spaceId>/<assetId>` or `/api/v1/spaces/<spaceId>/assets/<assetId>`. */
export function parseGuildAssetUrl(src: string): ParsedGuildAssetUrl | null {
  const trimmed = src.trim();
  if (!trimmed) return null;
  const guildMatch = GUILD_ASSET_URI_RE.exec(trimmed);
  if (guildMatch) {
    return { spaceId: guildMatch[1], assetId: guildMatch[2] };
  }
  const apiMatch = API_ASSET_PATH_RE.exec(trimmed);
  if (apiMatch) {
    return { spaceId: apiMatch[1], assetId: apiMatch[2] };
  }
  return null;
}

/** Formats the canonical Markdown URI for a space image asset. */
export function formatGuildAssetUrl(spaceId: string, assetId: string): string {
  return `${GUILD_ASSET_PREFIX}${spaceId}/${assetId}`;
}

const blobUrlCache = new Map<string, string>();
const inFlightRequests = new Map<string, Promise<string>>();

/** Revokes and clears all cached asset object URLs. Registered with sign-out reset. */
export function clearSpaceAssetCache(): void {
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

registerSessionReset(clearSpaceAssetCache);

/** Fetches a space image asset with Guild auth and returns a cached blob object URL. */
export function fetchSpaceAssetBlobUrl(
  spaceId: string,
  assetId: string,
  opts?: { includeDeleted?: boolean },
): Promise<string> {
  const includeDeleted = Boolean(opts?.includeDeleted);
  const activeKey = `${spaceId}/${assetId}`;
  const requestKey = includeDeleted ? `${activeKey}?include_deleted=true` : activeKey;

  const cached = blobUrlCache.get(activeKey) ?? (includeDeleted ? blobUrlCache.get(requestKey) : undefined);
  if (cached) return Promise.resolve(cached);

  const pending = inFlightRequests.get(requestKey);
  if (pending) return pending;

  const path = includeDeleted
    ? `/api/v1/spaces/${spaceId}/assets/${assetId}?include_deleted=true`
    : `/api/v1/spaces/${spaceId}/assets/${assetId}`;

  const promise = (async () => {
    const res = await requestResponse("GET", path);
    const blob = await res.blob();
    const objectUrl = URL.createObjectURL(blob);
    blobUrlCache.set(requestKey, objectUrl);
    return objectUrl;
  })().finally(() => {
    inFlightRequests.delete(requestKey);
  });

  inFlightRequests.set(requestKey, promise);
  return promise;
}

/** Uploads an image file as a space asset and returns its canonical `guild-asset://` URI. */
export async function uploadSpaceImageAsset(
  spaceId: string,
  file: File,
  documentId?: string,
): Promise<UploadedSpaceImageAsset> {
  const form = new FormData();
  form.append("file", file);
  if (documentId) {
    form.append("document_id", documentId);
  }
  const res = await requestResponse("POST", `/api/v1/spaces/${spaceId}/assets`, { body: form });
  const data = (await res.json()) as { id: string; url?: string; filename?: string };
  const assetUrl = formatGuildAssetUrl(spaceId, data.id);
  const url = data.url ?? `/api/v1/spaces/${spaceId}/assets/${data.id}`;
  const filename = data.filename ?? file.name;
  return { id: data.id, url, assetUrl, filename };
}
