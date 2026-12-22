// REST client for Guild Spaces: CRUD, folders, uploads, inline Markdown,
// versioning, hybrid RAG search, access grants, and organization admin settings.

import type {
  AccessEntry,
  AccessList,
  AccessPerson,
  AccessTeam,
  SpaceRef,
  SpaceSummary as WireSpaceSummary,
} from "@guild/wire/rest";
import { request, requestResponse } from "./request";

export type { SpaceRef };

export interface SpaceSummary extends WireSpaceSummary {
  deleted_at?: string | null;
  deleted_by?: string | null;
  deleted_by_name?: string;
  can_permanently_delete?: boolean;
  deleted_document_count?: number;
}

export type SpaceKind = "standalone" | "project";
export type SpaceVisibility = "private" | "org";
export type SpaceCreationPolicy = "admins" | "members";
export type DocumentStatus = "pending" | "converting" | "embedding" | "ready" | "failed";
export type ReindexStatus = "idle" | "running" | "failed";
export type OCRMode = "auto" | "always" | "off";

export interface ChunkBBox {
  page: number;
  l: number;
  t: number;
  r: number;
  b: number;
}

export interface SpaceFolder {
  id: string;
  org_id: string;
  space_id: string;
  parent_id: string | null;
  name: string;
  sort_order?: number;
  created_by: string;
  created_at: string;
  updated_at: string;
  deleted_at?: string | null;
  deleted_by?: string | null;
  deleted_by_name?: string;
}

export interface SpaceDocument {
  id: string;
  org_id: string;
  space_id: string;
  folder_id: string | null;
  title: string;
  filename: string;
  content_type: string;
  file_ext: string;
  is_markdown: boolean;
  current_version_id: string | null;
  current_version_num: number;
  size_bytes: number;
  sha256: string;
  status: DocumentStatus;
  status_message: string;
  chunk_count: number;
  page_count: number;
  embedding_model: string;
  embedding_dims: number;
  sort_order?: number;
  created_by: string;
  created_by_name?: string;
  updated_by: string;
  updated_by_name?: string;
  created_at: string;
  updated_at: string;
  deleted_at?: string | null;
  deleted_by?: string | null;
  deleted_by_name?: string;
}

export interface SpaceDocumentVersion {
  id: string;
  org_id: string;
  space_id: string;
  document_id: string;
  version_num: number;
  filename: string;
  content_type: string;
  size_bytes: number;
  sha256: string;
  original_s3_key: string;
  markdown_s3_key: string;
  note: string;
  created_by: string;
  created_by_name?: string;
  created_at: string;
}

export interface SpaceChunk {
  id: string;
  org_id: string;
  space_id: string;
  document_id: string;
  version_id: string;
  chunk_index: number;
  parent_index: number;
  parent_content?: string;
  context_prefix?: string;
  bboxes?: ChunkBBox[];
  heading_path: string;
  page_number: number | null;
  char_start: number;
  char_end: number;
  token_count: number;
  content: string;
  embedding_model: string;
  embedding_dims: number;
  created_at: string;
}

export interface ChunksPageResponse {
  chunks: SpaceChunk[];
  total: number;
  offset: number;
  limit: number;
}

export interface SpaceDetail {
  space: SpaceSummary & { kind?: SpaceKind };
  folders: SpaceFolder[];
  documents: SpaceDocument[];
}

export interface DocumentBacklink {
  id: string;
  title: string;
  filename: string;
  folder_id?: string | null;
  updated_at: string;
}

export interface SpaceDocumentDraft {
  document_id: string;
  user_id: string;
  title: string;
  content: string;
  base_version_num: number;
  base_updated_at?: string;
  updated_at: string;
}

export type DocumentDraft = SpaceDocumentDraft;

export interface DocumentDetail {
  document: SpaceDocument;
  space_name: string;
  can_edit: boolean;
  can_delete: boolean;
  can_permanently_delete?: boolean;
  versions: SpaceDocumentVersion[];
  markdown_content: string;
  chunks_preview: SpaceChunk[];
  backlinks?: DocumentBacklink[];
  draft?: SpaceDocumentDraft | null;
}

export interface SpaceSearchHit {
  chunk_id: string;
  document_id: string;
  space_id: string;
  space_name: string;
  title: string;
  filename: string;
  heading_path: string;
  page_number: number | null;
  chunk_index: number;
  parent_index: number;
  parent_content?: string;
  context_prefix?: string;
  bboxes?: ChunkBBox[];
  content: string;
  snippet: string;
  score: number;
  rerank_score?: number;
  match_mode: string;
}

export interface SpaceSearchResponse {
  query: string;
  mode: string;
  hits: SpaceSearchHit[];
  total: number;
}

export interface OrgSpaceSettings {
  org_id: string;
  embedding_model_route: string;
  embedding_dimensions: number;
  vision_model_route: string;
  rerank_model_route: string;
  context_model_route: string;
  min_relevance_score: number;
  ocr_mode: OCRMode;
  caption_embedded_images: boolean;
  max_file_size_bytes: number;
  storage_quota_bytes: number;
  creation_policy: SpaceCreationPolicy;
  reindex_status: ReindexStatus;
  reindex_total: number;
  reindex_completed: number;
  reindex_error: string;
  updated_at: string;
}

export interface UpdateOrgSettingsInput {
  embedding_model_route?: string;
  embedding_dimensions?: number;
  vision_model_route?: string;
  rerank_model_route?: string;
  context_model_route?: string;
  min_relevance_score?: number;
  ocr_mode?: OCRMode;
  caption_embedded_images?: boolean;
  max_file_size_bytes?: number;
  storage_quota_bytes?: number;
  creation_policy?: SpaceCreationPolicy;
}

export interface SpacePolicy {
  can_create: boolean;
  creation_policy: SpaceCreationPolicy;
}

const enc = encodeURIComponent;

// --- Spaces CRUD ---

export async function listSpaces(opts?: { includeDeleted?: boolean }): Promise<SpaceSummary[]> {
  const qs = opts?.includeDeleted ? "?include_deleted=true" : "";
  const res = await request<{ spaces?: SpaceSummary[] }>("GET", `/api/v1/spaces${qs}`);
  return res.spaces ?? [];
}

export function getSpacePolicy(): Promise<SpacePolicy> {
  return request<SpacePolicy>("GET", "/api/v1/spaces/policy");
}

export function createSpace(body: {
  name: string;
  description?: string;
  visibility?: SpaceVisibility;
  auto_search?: boolean;
  agent_writable?: boolean;
}): Promise<SpaceSummary> {
  return request<SpaceSummary>("POST", "/api/v1/spaces", body);
}

export async function getSpace(id: string, opts?: { includeDeleted?: boolean }): Promise<SpaceDetail> {
  const qs = opts?.includeDeleted ? "?include_deleted=true" : "";
  const res = await request<SpaceDetail>("GET", `/api/v1/spaces/${enc(id)}${qs}`);
  return {
    space: res.space,
    folders: res.folders ?? [],
    documents: res.documents ?? [],
  };
}

export async function getProjectSpace(projectId: string, opts?: { includeDeleted?: boolean }): Promise<SpaceDetail> {
  const qs = opts?.includeDeleted ? "?include_deleted=true" : "";
  const res = await request<SpaceDetail>("GET", `/api/v1/projects/${enc(projectId)}/space${qs}`);
  return {
    space: res.space,
    folders: res.folders ?? [],
    documents: res.documents ?? [],
  };
}

export function updateSpace(
  id: string,
  body: {
    name?: string;
    description?: string;
    visibility?: SpaceVisibility;
    auto_search?: boolean;
    agent_writable?: boolean;
    owner_user_id?: string;
  },
): Promise<SpaceSummary> {
  return request<SpaceSummary>("PATCH", `/api/v1/spaces/${enc(id)}`, body);
}

export function deleteSpace(id: string, opts?: { permanent?: boolean }): Promise<{ deleted: boolean }> {
  const qs = opts?.permanent ? "?permanent=true" : "";
  return request<{ deleted: boolean }>("DELETE", `/api/v1/spaces/${enc(id)}${qs}`);
}

export function restoreSpace(spaceId: string): Promise<SpaceSummary> {
  return request<SpaceSummary>("POST", `/api/v1/spaces/${enc(spaceId)}/restore`);
}

// --- Folders CRUD ---

export function createSpaceFolder(
  spaceId: string,
  body: { name: string; parent_id?: string | null },
): Promise<SpaceFolder> {
  return request<SpaceFolder>("POST", `/api/v1/spaces/${enc(spaceId)}/folders`, body);
}

export function updateSpaceFolder(
  spaceId: string,
  folderId: string,
  body: { name?: string; parent_id?: string | null },
): Promise<SpaceFolder> {
  return request<SpaceFolder>("PATCH", `/api/v1/spaces/${enc(spaceId)}/folders/${enc(folderId)}`, body);
}

export function deleteSpaceFolder(spaceId: string, folderId: string): Promise<{ deleted: boolean }> {
  return request<{ deleted: boolean }>("DELETE", `/api/v1/spaces/${enc(spaceId)}/folders/${enc(folderId)}`);
}

// --- Documents CRUD, Uploads, Versioning & Content ---

export async function uploadSpaceDocument(
  spaceId: string,
  file: File,
  opts?: {
    folderId?: string | null;
    relativePath?: string;
    onConflict?: "version" | "rename";
    note?: string;
  },
): Promise<SpaceDocument> {
  const form = new FormData();
  form.append("file", file, file.name);
  if (opts?.folderId) form.append("folder_id", opts.folderId);
  if (opts?.relativePath) form.append("relative_path", opts.relativePath);
  if (opts?.onConflict) form.append("on_conflict", opts.onConflict);
  if (opts?.note) form.append("note", opts.note);
  const res = await requestResponse("POST", `/api/v1/spaces/${enc(spaceId)}/documents`, { body: form });
  return (await res.json()) as SpaceDocument;
}

export function createSpaceMarkdown(
  spaceId: string,
  body: {
    title: string;
    filename?: string;
    folder_id?: string | null;
    content: string;
    note?: string;
  },
): Promise<SpaceDocument> {
  return request<SpaceDocument>("POST", `/api/v1/spaces/${enc(spaceId)}/documents/markdown`, body);
}

export function reorderSpaceTreeItem(
  spaceId: string,
  body: {
    kind: "folder" | "document";
    id: string;
    target_parent_id: string | null;
    ordered_ids: string[];
  },
): Promise<{ reordered: boolean }> {
  return request<{ reordered: boolean }>("POST", `/api/v1/spaces/${enc(spaceId)}/reorder`, body);
}

export async function getSpaceDocument(
  spaceId: string,
  docId: string,
  opts?: { includeDeleted?: boolean },
): Promise<DocumentDetail> {
  const qs = opts?.includeDeleted ? "?include_deleted=true" : "";
  const res = await request<DocumentDetail>("GET", `/api/v1/spaces/${enc(spaceId)}/documents/${enc(docId)}${qs}`);
  return {
    ...res,
    versions: res.versions ?? [],
    chunks_preview: res.chunks_preview ?? [],
    backlinks: res.backlinks ?? [],
  };
}

export async function getSpaceDocumentByID(
  docId: string,
  opts?: { includeDeleted?: boolean },
): Promise<DocumentDetail> {
  const qs = opts?.includeDeleted ? "?include_deleted=true" : "";
  const res = await request<DocumentDetail>("GET", `/api/v1/spaces/documents/${enc(docId)}${qs}`);
  return {
    ...res,
    versions: res.versions ?? [],
    chunks_preview: res.chunks_preview ?? [],
    backlinks: res.backlinks ?? [],
  };
}

export function updateSpaceDocument(
  spaceId: string,
  docId: string,
  body: { title?: string; folder_id?: string | null; move_to_root?: boolean },
): Promise<SpaceDocument> {
  const payload: Record<string, unknown> = {};
  if (body.title !== undefined) payload.title = body.title;
  if (body.move_to_root) {
    payload.folder_id = null;
  } else if (body.folder_id !== undefined) {
    payload.folder_id = body.folder_id;
  }
  return request<SpaceDocument>("PATCH", `/api/v1/spaces/${enc(spaceId)}/documents/${enc(docId)}`, payload);
}

export async function saveSpaceMarkdown(
  spaceId: string,
  docId: string,
  body: {
    content: string;
    title?: string;
    note?: string;
    coalesce?: boolean;
    expected_updated_at?: string;
    expected_version_num?: number;
  },
): Promise<SpaceDocument> {
  const payload: {
    content: string;
    note: string;
    coalesce?: boolean;
    expected_updated_at?: string;
    expected_version_num?: number;
  } = {
    content: body.content,
    note: body.note ?? "",
  };
  if (body.coalesce !== undefined) payload.coalesce = body.coalesce;
  if (body.expected_updated_at !== undefined) payload.expected_updated_at = body.expected_updated_at;
  if (body.expected_version_num !== undefined) payload.expected_version_num = body.expected_version_num;

  let doc = await request<SpaceDocument>(
    "PUT",
    `/api/v1/spaces/${enc(spaceId)}/documents/${enc(docId)}/content`,
    payload,
  );
  if (body.title !== undefined && body.title.trim() !== "" && body.title.trim() !== doc.title) {
    doc = await updateSpaceDocument(spaceId, docId, { title: body.title.trim() });
  }
  return doc;
}

export function saveSpaceDocumentDraft(
  spaceId: string,
  docId: string,
  body: {
    title: string;
    content: string;
    base_version_num?: number;
    base_updated_at?: string;
  },
  init?: { keepalive?: boolean },
): Promise<SpaceDocumentDraft> {
  return request<SpaceDocumentDraft>("PUT", `/api/v1/spaces/${enc(spaceId)}/documents/${enc(docId)}/draft`, body, init);
}

export async function discardSpaceDocumentDraft(spaceId: string, docId: string): Promise<void> {
  await request<{ discarded: boolean }>("DELETE", `/api/v1/spaces/${enc(spaceId)}/documents/${enc(docId)}/draft`);
}

export async function replaceSpaceDocument(
  spaceId: string,
  docId: string,
  file: File,
  note?: string,
): Promise<SpaceDocument> {
  const form = new FormData();
  form.append("file", file, file.name);
  if (note) form.append("note", note);
  const res = await requestResponse("POST", `/api/v1/spaces/${enc(spaceId)}/documents/${enc(docId)}/replace`, {
    body: form,
  });
  return (await res.json()) as SpaceDocument;
}

export function restoreSpaceDocumentVersion(
  spaceId: string,
  docId: string,
  versionId: string,
  note?: string,
): Promise<SpaceDocument> {
  return request<SpaceDocument>(
    "POST",
    `/api/v1/spaces/${enc(spaceId)}/documents/${enc(docId)}/versions/${enc(versionId)}/restore`,
    note ? { note } : undefined,
  );
}

export function reindexSpaceDocument(spaceId: string, docId: string): Promise<{ queued: boolean }> {
  return request<{ queued: boolean }>("POST", `/api/v1/spaces/${enc(spaceId)}/documents/${enc(docId)}/reindex`);
}

export function deleteSpaceDocument(
  spaceId: string,
  docId: string,
  opts?: { permanent?: boolean },
): Promise<{ deleted: boolean }> {
  const qs = opts?.permanent ? "?permanent=true" : "";
  return request<{ deleted: boolean }>("DELETE", `/api/v1/spaces/${enc(spaceId)}/documents/${enc(docId)}${qs}`);
}

export function restoreSpaceDocument(spaceId: string, docId: string): Promise<SpaceDocument> {
  return request<SpaceDocument>("POST", `/api/v1/spaces/${enc(spaceId)}/documents/${enc(docId)}/restore`);
}

function normalizeDocReadOpts(versionIdOrOpts?: string | { versionId?: string; includeDeleted?: boolean }): {
  versionId?: string;
  includeDeleted?: boolean;
} {
  if (typeof versionIdOrOpts === "string") {
    return { versionId: versionIdOrOpts };
  }
  return versionIdOrOpts ?? {};
}

export async function getSpaceDocumentMarkdown(
  spaceId: string,
  docId: string,
  versionIdOrOpts?: string | { versionId?: string; includeDeleted?: boolean },
): Promise<string> {
  const opts = normalizeDocReadOpts(versionIdOrOpts);
  const params = new URLSearchParams();
  if (opts.versionId) params.set("version", opts.versionId);
  if (opts.includeDeleted) params.set("include_deleted", "true");
  const qs = params.toString();
  const res = await requestResponse(
    "GET",
    `/api/v1/spaces/${enc(spaceId)}/documents/${enc(docId)}/markdown${qs ? `?${qs}` : ""}`,
  );
  return res.text();
}

export async function getSpaceDocumentMarkdownByID(
  docId: string,
  versionIdOrOpts?: string | { versionId?: string; includeDeleted?: boolean },
): Promise<string> {
  const opts = normalizeDocReadOpts(versionIdOrOpts);
  const params = new URLSearchParams();
  if (opts.versionId) params.set("version", opts.versionId);
  if (opts.includeDeleted) params.set("include_deleted", "true");
  const qs = params.toString();
  const res = await requestResponse("GET", `/api/v1/spaces/documents/${enc(docId)}/markdown${qs ? `?${qs}` : ""}`);
  return res.text();
}

export async function listSpaceDocumentChunks(
  spaceId: string,
  docId: string,
  opts?: { offset?: number; limit?: number; versionId?: string; includeDeleted?: boolean },
): Promise<ChunksPageResponse> {
  const params = new URLSearchParams();
  if (opts?.offset !== undefined) params.set("offset", String(opts.offset));
  if (opts?.limit !== undefined) params.set("limit", String(opts.limit));
  if (opts?.versionId) params.set("version", opts.versionId);
  if (opts?.includeDeleted) params.set("include_deleted", "true");
  const qs = params.toString();
  const res = await request<ChunksPageResponse>(
    "GET",
    `/api/v1/spaces/${enc(spaceId)}/documents/${enc(docId)}/chunks${qs ? `?${qs}` : ""}`,
  );
  return {
    chunks: res.chunks ?? [],
    total: res.total ?? 0,
    offset: res.offset ?? 0,
    limit: res.limit ?? 0,
  };
}

export async function listSpaceDocumentChunksByID(
  docId: string,
  opts?: { offset?: number; limit?: number; versionId?: string; includeDeleted?: boolean },
): Promise<ChunksPageResponse> {
  const params = new URLSearchParams();
  if (opts?.offset !== undefined) params.set("offset", String(opts.offset));
  if (opts?.limit !== undefined) params.set("limit", String(opts.limit));
  if (opts?.versionId) params.set("version", opts.versionId);
  if (opts?.includeDeleted) params.set("include_deleted", "true");
  const qs = params.toString();
  const res = await request<ChunksPageResponse>(
    "GET",
    `/api/v1/spaces/documents/${enc(docId)}/chunks${qs ? `?${qs}` : ""}`,
  );
  return {
    chunks: res.chunks ?? [],
    total: res.total ?? 0,
    offset: res.offset ?? 0,
    limit: res.limit ?? 0,
  };
}

function parseFilenameFromDisposition(header: string | null): string {
  if (!header) return "";
  const star = /filename\*=UTF-8''([^;\r\n]+)/i.exec(header);
  if (star?.[1]) {
    try {
      return decodeURIComponent(star[1].trim());
    } catch {
      return star[1].trim();
    }
  }
  const plain = /filename="([^"]+)"/i.exec(header) ?? /filename=([^;\r\n]+)/i.exec(header);
  return plain?.[1]?.trim() ?? "";
}

export async function fetchSpaceOriginalBlob(
  docId: string,
  versionIdOrOpts?: string | { versionId?: string; includeDeleted?: boolean },
): Promise<{ blob: Blob; filename: string; contentType: string }> {
  const opts = normalizeDocReadOpts(versionIdOrOpts);
  const params = new URLSearchParams();
  params.set("inline", "1");
  if (opts.versionId) params.set("version", opts.versionId);
  if (opts.includeDeleted) params.set("include_deleted", "true");
  const res = await requestResponse("GET", `/api/v1/spaces/documents/${enc(docId)}/original?${params.toString()}`);
  const blob = await res.blob();
  const filename = parseFilenameFromDisposition(res.headers.get("content-disposition"));
  const contentType = res.headers.get("content-type") ?? blob.type ?? "application/octet-stream";
  return { blob, filename, contentType };
}

export async function downloadSpaceOriginal(
  docId: string,
  filename: string,
  versionIdOrOpts?: string | { versionId?: string; includeDeleted?: boolean },
): Promise<void> {
  const { blob, filename: serverFilename } = await fetchSpaceOriginalBlob(docId, versionIdOrOpts);
  const url = URL.createObjectURL(blob);
  try {
    const a = document.createElement("a");
    a.href = url;
    a.download = filename || serverFilename || "document";
    document.body.appendChild(a);
    a.click();
    a.remove();
  } finally {
    setTimeout(() => URL.revokeObjectURL(url), 1000);
  }
}

// --- Hybrid Search ---

export async function searchSpaces(body: {
  query: string;
  space_ids?: string[];
  include_space_ids?: string[];
  project_space_id?: string;
  folder_ids?: string[];
  document_ids?: string[];
  limit?: number;
  mode?: string;
  auto_search_only?: boolean;
}): Promise<SpaceSearchResponse> {
  const res = await request<SpaceSearchResponse>("POST", "/api/v1/spaces/search", body);
  return {
    ...res,
    hits: res.hits ?? [],
  };
}

// --- Access Sharing ---

export function getSpaceAccess(spaceId: string): Promise<AccessList> {
  return request<AccessList>("GET", `/api/v1/access/space/${enc(spaceId)}`);
}

export function putSpaceAccess(spaceId: string, entries: AccessEntry[]): Promise<AccessList> {
  return request<AccessList>("PUT", `/api/v1/access/space/${enc(spaceId)}`, {
    entries: entries.map((entry) => ({
      subject_kind: entry.subject_kind,
      subject_id: entry.subject_id,
      level: entry.level,
    })),
  });
}

export async function listSpaceAccessPeople(): Promise<AccessPerson[]> {
  const body = await request<{ people?: AccessPerson[] }>("GET", "/api/v1/access/people");
  return body.people ?? [];
}

export async function listSpaceAccessTeams(): Promise<AccessTeam[]> {
  const body = await request<{ teams?: AccessTeam[] }>("GET", "/api/v1/access/teams");
  return body.teams ?? [];
}

// --- Organization Admin ---

export async function listOrgSpaces(opts?: { includeDeleted?: boolean }): Promise<SpaceSummary[]> {
  const qs = opts?.includeDeleted ? "?include_deleted=true" : "";
  const res = await request<{ spaces?: SpaceSummary[] }>("GET", `/api/v1/org/spaces${qs}`);
  return res.spaces ?? [];
}

export function getOrgSpaceSettings(): Promise<OrgSpaceSettings> {
  return request<OrgSpaceSettings>("GET", "/api/v1/org/spaces/settings");
}

export function updateOrgSpaceSettings(body: UpdateOrgSettingsInput): Promise<OrgSpaceSettings> {
  return request<OrgSpaceSettings>("PUT", "/api/v1/org/spaces/settings", body);
}

export function triggerOrgSpaceReindex(): Promise<{ queued: number }> {
  return request<{ queued: number }>("POST", "/api/v1/org/spaces/reindex");
}
