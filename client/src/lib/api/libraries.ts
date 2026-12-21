// REST client for Guild Libraries: CRUD, folders, uploads, inline Markdown,
// versioning, hybrid RAG search, access grants, and organization admin settings.

import type { AccessEntry, AccessList, AccessPerson, AccessTeam, LibrarySummary } from "@guild/wire/rest";
import { request, requestResponse } from "./request";

export type { LibrarySummary };

export type LibraryVisibility = "private" | "org";
export type LibraryCreationPolicy = "admins" | "members";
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

export interface LibraryFolder {
  id: string;
  org_id: string;
  library_id: string;
  parent_id: string | null;
  name: string;
  sort_order?: number;
  created_by: string;
  created_at: string;
  updated_at: string;
}

export interface LibraryDocument {
  id: string;
  org_id: string;
  library_id: string;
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
}

export interface LibraryDocumentVersion {
  id: string;
  org_id: string;
  library_id: string;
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

export interface LibraryChunk {
  id: string;
  org_id: string;
  library_id: string;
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
  chunks: LibraryChunk[];
  total: number;
  offset: number;
  limit: number;
}

export interface LibraryDetail {
  library: LibrarySummary;
  folders: LibraryFolder[];
  documents: LibraryDocument[];
}

export interface DocumentBacklink {
  id: string;
  title: string;
  filename: string;
  folder_id?: string | null;
  updated_at: string;
}

export interface DocumentDraft {
  document_id: string;
  user_id: string;
  title: string;
  content: string;
  base_version_num: number;
  updated_at: string;
}

export interface DocumentDetail {
  document: LibraryDocument;
  library_name: string;
  can_edit: boolean;
  can_delete: boolean;
  versions: LibraryDocumentVersion[];
  markdown_content: string;
  chunks_preview: LibraryChunk[];
  backlinks?: DocumentBacklink[];
  draft?: DocumentDraft | null;
}

export interface SearchHit {
  chunk_id: string;
  document_id: string;
  library_id: string;
  library_name: string;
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

export interface SearchResponse {
  query: string;
  mode: string;
  hits: SearchHit[];
  total: number;
}

export interface OrgLibrarySettings {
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
  creation_policy: LibraryCreationPolicy;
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
  creation_policy?: LibraryCreationPolicy;
}

export interface LibraryPolicyResponse {
  can_create: boolean;
  creation_policy: LibraryCreationPolicy;
}

const enc = encodeURIComponent;

// --- Libraries CRUD ---

export async function listLibraries(): Promise<LibrarySummary[]> {
  const res = await request<{ libraries?: LibrarySummary[] }>("GET", "/api/v1/libraries");
  return res.libraries ?? [];
}

export function getLibraryPolicy(): Promise<LibraryPolicyResponse> {
  return request<LibraryPolicyResponse>("GET", "/api/v1/libraries/policy");
}

export function createLibrary(body: {
  name: string;
  description?: string;
  visibility?: LibraryVisibility;
  auto_search?: boolean;
  agent_writable?: boolean;
}): Promise<LibrarySummary> {
  return request<LibrarySummary>("POST", "/api/v1/libraries", body);
}

export async function getLibrary(id: string): Promise<LibraryDetail> {
  const res = await request<LibraryDetail>("GET", `/api/v1/libraries/${enc(id)}`);
  return {
    library: res.library,
    folders: res.folders ?? [],
    documents: res.documents ?? [],
  };
}

export function updateLibrary(
  id: string,
  body: {
    name?: string;
    description?: string;
    visibility?: LibraryVisibility;
    auto_search?: boolean;
    agent_writable?: boolean;
    owner_user_id?: string;
  },
): Promise<LibrarySummary> {
  return request<LibrarySummary>("PATCH", `/api/v1/libraries/${enc(id)}`, body);
}

export function deleteLibrary(id: string): Promise<{ deleted: boolean }> {
  return request<{ deleted: boolean }>("DELETE", `/api/v1/libraries/${enc(id)}`);
}

// --- Folders CRUD ---

export function createLibraryFolder(
  libraryId: string,
  body: { name: string; parent_id?: string | null },
): Promise<LibraryFolder> {
  return request<LibraryFolder>("POST", `/api/v1/libraries/${enc(libraryId)}/folders`, body);
}

export function updateLibraryFolder(
  libraryId: string,
  folderId: string,
  body: { name?: string; parent_id?: string | null },
): Promise<LibraryFolder> {
  return request<LibraryFolder>("PATCH", `/api/v1/libraries/${enc(libraryId)}/folders/${enc(folderId)}`, body);
}

export function deleteLibraryFolder(libraryId: string, folderId: string): Promise<{ deleted: boolean }> {
  return request<{ deleted: boolean }>("DELETE", `/api/v1/libraries/${enc(libraryId)}/folders/${enc(folderId)}`);
}

// --- Documents CRUD, Uploads, Versioning & Content ---

export async function uploadLibraryDocument(
  libraryId: string,
  file: File,
  opts?: {
    folderId?: string | null;
    relativePath?: string;
    onConflict?: "version" | "rename";
    note?: string;
  },
): Promise<LibraryDocument> {
  const form = new FormData();
  form.append("file", file, file.name);
  if (opts?.folderId) form.append("folder_id", opts.folderId);
  if (opts?.relativePath) form.append("relative_path", opts.relativePath);
  if (opts?.onConflict) form.append("on_conflict", opts.onConflict);
  if (opts?.note) form.append("note", opts.note);
  const res = await requestResponse("POST", `/api/v1/libraries/${enc(libraryId)}/documents`, { body: form });
  return (await res.json()) as LibraryDocument;
}

export function createLibraryMarkdown(
  libraryId: string,
  body: {
    title: string;
    filename?: string;
    folder_id?: string | null;
    content: string;
    note?: string;
  },
): Promise<LibraryDocument> {
  return request<LibraryDocument>("POST", `/api/v1/libraries/${enc(libraryId)}/documents/markdown`, body);
}

export function reorderLibraryTreeItem(
  libraryId: string,
  body: {
    kind: "folder" | "document";
    id: string;
    target_parent_id: string | null;
    ordered_ids: string[];
  },
): Promise<{ reordered: boolean }> {
  return request<{ reordered: boolean }>("POST", `/api/v1/libraries/${enc(libraryId)}/reorder`, body);
}

export async function getLibraryDocument(libraryId: string, docId: string): Promise<DocumentDetail> {
  const res = await request<DocumentDetail>("GET", `/api/v1/libraries/${enc(libraryId)}/documents/${enc(docId)}`);
  return {
    ...res,
    versions: res.versions ?? [],
    chunks_preview: res.chunks_preview ?? [],
    backlinks: res.backlinks ?? [],
  };
}

export async function getLibraryDocumentByID(docId: string): Promise<DocumentDetail> {
  const res = await request<DocumentDetail>("GET", `/api/v1/library_documents/${enc(docId)}`);
  return {
    ...res,
    versions: res.versions ?? [],
    chunks_preview: res.chunks_preview ?? [],
    backlinks: res.backlinks ?? [],
  };
}

export function updateLibraryDocument(
  libraryId: string,
  docId: string,
  body: { title?: string; folder_id?: string | null; move_to_root?: boolean },
): Promise<LibraryDocument> {
  const payload: Record<string, unknown> = {};
  if (body.title !== undefined) payload.title = body.title;
  if (body.move_to_root) {
    payload.folder_id = null;
  } else if (body.folder_id !== undefined) {
    payload.folder_id = body.folder_id;
  }
  return request<LibraryDocument>("PATCH", `/api/v1/libraries/${enc(libraryId)}/documents/${enc(docId)}`, payload);
}

export async function saveLibraryMarkdown(
  libraryId: string,
  docId: string,
  body: {
    content: string;
    title?: string;
    note?: string;
    coalesce?: boolean;
    expected_updated_at?: string;
  },
): Promise<LibraryDocument> {
  const payload: {
    content: string;
    note: string;
    coalesce?: boolean;
    expected_updated_at?: string;
  } = {
    content: body.content,
    note: body.note ?? "",
  };
  if (body.coalesce !== undefined) payload.coalesce = body.coalesce;
  if (body.expected_updated_at !== undefined) payload.expected_updated_at = body.expected_updated_at;

  let doc = await request<LibraryDocument>(
    "PUT",
    `/api/v1/libraries/${enc(libraryId)}/documents/${enc(docId)}/content`,
    payload,
  );
  if (body.title !== undefined && body.title.trim() !== "" && body.title.trim() !== doc.title) {
    doc = await updateLibraryDocument(libraryId, docId, { title: body.title.trim() });
  }
  return doc;
}

export function saveLibraryDocumentDraft(
  libraryId: string,
  docId: string,
  body: {
    title: string;
    content: string;
    base_version_num?: number;
  },
): Promise<DocumentDraft> {
  return request<DocumentDraft>("PUT", `/api/v1/libraries/${enc(libraryId)}/documents/${enc(docId)}/draft`, body);
}

export async function discardLibraryDocumentDraft(libraryId: string, docId: string): Promise<void> {
  await request<{ discarded: boolean }>("DELETE", `/api/v1/libraries/${enc(libraryId)}/documents/${enc(docId)}/draft`);
}

export async function replaceLibraryDocument(
  libraryId: string,
  docId: string,
  file: File,
  note?: string,
): Promise<LibraryDocument> {
  const form = new FormData();
  form.append("file", file, file.name);
  if (note) form.append("note", note);
  const res = await requestResponse("POST", `/api/v1/libraries/${enc(libraryId)}/documents/${enc(docId)}/replace`, {
    body: form,
  });
  return (await res.json()) as LibraryDocument;
}

export function restoreLibraryDocumentVersion(
  libraryId: string,
  docId: string,
  versionId: string,
  note?: string,
): Promise<LibraryDocument> {
  return request<LibraryDocument>(
    "POST",
    `/api/v1/libraries/${enc(libraryId)}/documents/${enc(docId)}/versions/${enc(versionId)}/restore`,
    note ? { note } : undefined,
  );
}

export function reindexLibraryDocument(libraryId: string, docId: string): Promise<{ queued: boolean }> {
  return request<{ queued: boolean }>("POST", `/api/v1/libraries/${enc(libraryId)}/documents/${enc(docId)}/reindex`);
}

export function deleteLibraryDocument(libraryId: string, docId: string): Promise<{ deleted: boolean }> {
  return request<{ deleted: boolean }>("DELETE", `/api/v1/libraries/${enc(libraryId)}/documents/${enc(docId)}`);
}

export async function getLibraryDocumentMarkdown(
  libraryId: string,
  docId: string,
  versionId?: string,
): Promise<string> {
  const qs = versionId ? `?version=${enc(versionId)}` : "";
  const res = await requestResponse("GET", `/api/v1/libraries/${enc(libraryId)}/documents/${enc(docId)}/markdown${qs}`);
  return res.text();
}

export async function getLibraryDocumentMarkdownByID(docId: string, versionId?: string): Promise<string> {
  const qs = versionId ? `?version=${enc(versionId)}` : "";
  const res = await requestResponse("GET", `/api/v1/library_documents/${enc(docId)}/markdown${qs}`);
  return res.text();
}

export async function listLibraryDocumentChunks(
  libraryId: string,
  docId: string,
  opts?: { offset?: number; limit?: number },
): Promise<ChunksPageResponse> {
  const params = new URLSearchParams();
  if (opts?.offset !== undefined) params.set("offset", String(opts.offset));
  if (opts?.limit !== undefined) params.set("limit", String(opts.limit));
  const qs = params.toString();
  const res = await request<ChunksPageResponse>(
    "GET",
    `/api/v1/libraries/${enc(libraryId)}/documents/${enc(docId)}/chunks${qs ? `?${qs}` : ""}`,
  );
  return {
    chunks: res.chunks ?? [],
    total: res.total ?? 0,
    offset: res.offset ?? 0,
    limit: res.limit ?? 0,
  };
}

export async function listLibraryDocumentChunksByID(
  docId: string,
  opts?: { offset?: number; limit?: number },
): Promise<ChunksPageResponse> {
  const params = new URLSearchParams();
  if (opts?.offset !== undefined) params.set("offset", String(opts.offset));
  if (opts?.limit !== undefined) params.set("limit", String(opts.limit));
  const qs = params.toString();
  const res = await request<ChunksPageResponse>(
    "GET",
    `/api/v1/library_documents/${enc(docId)}/chunks${qs ? `?${qs}` : ""}`,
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

export async function fetchLibraryOriginalBlob(
  docId: string,
  versionId?: string,
): Promise<{ blob: Blob; filename: string; contentType: string }> {
  const params = new URLSearchParams();
  params.set("inline", "1");
  if (versionId) params.set("version", versionId);
  const res = await requestResponse("GET", `/api/v1/library_documents/${enc(docId)}/original?${params.toString()}`);
  const blob = await res.blob();
  const filename = parseFilenameFromDisposition(res.headers.get("content-disposition"));
  const contentType = res.headers.get("content-type") ?? blob.type ?? "application/octet-stream";
  return { blob, filename, contentType };
}

export async function downloadLibraryOriginal(docId: string, filename: string, versionId?: string): Promise<void> {
  const { blob, filename: serverFilename } = await fetchLibraryOriginalBlob(docId, versionId);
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

export async function searchLibraries(body: {
  query: string;
  library_ids?: string[];
  folder_ids?: string[];
  document_ids?: string[];
  limit?: number;
}): Promise<SearchResponse> {
  const res = await request<SearchResponse>("POST", "/api/v1/libraries/search", body);
  return {
    ...res,
    hits: res.hits ?? [],
  };
}

// --- Access Sharing ---

export function getLibraryAccess(libraryId: string): Promise<AccessList> {
  return request<AccessList>("GET", `/api/v1/access/library/${enc(libraryId)}`);
}

export function putLibraryAccess(libraryId: string, entries: AccessEntry[]): Promise<AccessList> {
  return request<AccessList>("PUT", `/api/v1/access/library/${enc(libraryId)}`, {
    entries: entries.map((entry) => ({
      subject_kind: entry.subject_kind,
      subject_id: entry.subject_id,
      level: entry.level,
    })),
  });
}

export async function listLibraryAccessPeople(): Promise<AccessPerson[]> {
  const body = await request<{ people?: AccessPerson[] }>("GET", "/api/v1/access/people");
  return body.people ?? [];
}

export async function listLibraryAccessTeams(): Promise<AccessTeam[]> {
  const body = await request<{ teams?: AccessTeam[] }>("GET", "/api/v1/access/teams");
  return body.teams ?? [];
}

// --- Organization Admin ---

export async function listOrgLibraries(): Promise<LibrarySummary[]> {
  const res = await request<{ libraries?: LibrarySummary[] }>("GET", "/api/v1/org/libraries");
  return res.libraries ?? [];
}

export function getOrgLibrarySettings(): Promise<OrgLibrarySettings> {
  return request<OrgLibrarySettings>("GET", "/api/v1/org/libraries/settings");
}

export function updateOrgLibrarySettings(body: UpdateOrgSettingsInput): Promise<OrgLibrarySettings> {
  return request<OrgLibrarySettings>("PUT", "/api/v1/org/libraries/settings", body);
}

export function triggerOrgLibraryReindex(): Promise<{ queued: number }> {
  return request<{ queued: number }>("POST", "/api/v1/org/libraries/reindex");
}
