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
let sessionEpoch = 0;

/** Revokes and clears all cached asset object URLs. Registered with sign-out reset. */
export function clearSpaceAssetCache(): void {
  sessionEpoch += 1;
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

  const epoch = sessionEpoch;
  const promise = (async () => {
    const res = await requestResponse("GET", path);
    if (epoch !== sessionEpoch) {
      throw new Error("Space asset fetch discarded after session reset");
    }
    const blob = await res.blob();
    if (epoch !== sessionEpoch) {
      throw new Error("Space asset fetch discarded after session reset");
    }
    const objectUrl = URL.createObjectURL(blob);
    if (epoch !== sessionEpoch) {
      try {
        URL.revokeObjectURL(objectUrl);
      } catch {
        // Ignore environments without revokeObjectURL support.
      }
      throw new Error("Space asset fetch discarded after session reset");
    }
    blobUrlCache.set(requestKey, objectUrl);
    return objectUrl;
  })().finally(() => {
    if (inFlightRequests.get(requestKey) === promise) {
      inFlightRequests.delete(requestKey);
    }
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

const SUPPORTED_INLINE_IMAGE_MIMES = new Set(["image/png", "image/jpeg", "image/webp", "image/gif", "image/svg+xml"]);
const IMAGE_FILE_EXT_RE = /\.(?:png|jpe?g|gif|webp|svg)$/i;

/** Returns true when a File is an inline-embeddable image supported by `/api/v1/spaces/{id}/assets`. */
export function isImageFile(file: File | null | undefined): file is File {
  if (!file) return false;
  const mime = file.type.toLowerCase().trim();
  if (mime) return SUPPORTED_INLINE_IMAGE_MIMES.has(mime);
  return IMAGE_FILE_EXT_RE.test(file.name);
}

/** Extracts all image File objects from a FileList and/or DataTransferItemList. */
export function extractImageFiles(list: FileList | null | undefined, items?: DataTransferItemList | null): File[] {
  const files: File[] = [];
  if (list && list.length > 0) {
    for (let i = 0; i < list.length; i += 1) {
      const f = list.item(i);
      if (isImageFile(f)) {
        files.push(f);
      }
    }
  }
  if (files.length === 0 && items) {
    for (let i = 0; i < items.length; i += 1) {
      const item = items[i];
      if (item.kind === "file") {
        const f = item.getAsFile();
        if (isImageFile(f)) files.push(f);
      }
    }
  }
  return files;
}

/** Returns true during dragenter/dragover when the dragged payload consists exclusively of image files. */
export function isImageOnlyDrag(dt: DataTransfer | null | undefined): boolean {
  if (!dt) return false;
  if (dt.files && dt.files.length > 0) {
    for (let i = 0; i < dt.files.length; i += 1) {
      if (!isImageFile(dt.files.item(i))) return false;
    }
    return true;
  }
  if (dt.items && dt.items.length > 0) {
    let fileItemCount = 0;
    for (let i = 0; i < dt.items.length; i += 1) {
      const item = dt.items[i];
      if (item.kind !== "file") continue;
      fileItemCount += 1;
      if (!SUPPORTED_INLINE_IMAGE_MIMES.has(item.type.toLowerCase().trim())) return false;
    }
    return fileItemCount > 0;
  }
  return false;
}

/** On drop, returns image files only when every dropped file is an image (so mixed/non-image drops still upload to the Space). */
export function extractImageOnlyDropFiles(dt: DataTransfer | null | undefined): File[] {
  if (!dt) return [];
  const allFiles: File[] = [];
  if (dt.files && dt.files.length > 0) {
    for (let i = 0; i < dt.files.length; i += 1) {
      const f = dt.files.item(i);
      if (f) allFiles.push(f);
    }
  } else if (dt.items && dt.items.length > 0) {
    for (let i = 0; i < dt.items.length; i += 1) {
      const item = dt.items[i];
      if (item.kind === "file") {
        const f = item.getAsFile();
        if (f) allFiles.push(f);
      }
    }
  }
  if (allFiles.length === 0) return [];
  return allFiles.every((f) => isImageFile(f)) ? allFiles : [];
}
