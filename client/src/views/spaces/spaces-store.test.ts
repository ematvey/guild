// @vitest-environment happy-dom

import { act, renderHook } from "@testing-library/react";
import { beforeEach, describe, expect, it } from "vitest";
import type {
  DocumentDetail,
  SpaceDetail,
  SpaceDocument,
  SpaceDocumentVersion,
  SpaceFolder,
  SpaceSummary,
} from "../../lib/api/spaces";
import { resetSessionState } from "../../lib/session-reset";
import {
  applySpaceEvent,
  applySpaceList,
  getCachedDocumentDetail,
  getCachedDocumentMarkdown,
  getCachedOriginalBytes,
  getCachedOriginalText,
  getCachedSpaceWorkspace,
  getSpacesCacheEpoch,
  mergeSpaceEventDeletedSpaces,
  mergeSpaceEventDocumentDetail,
  mergeSpaceEventOrgSpaces,
  mergeSpaceEventWorkspace,
  resolveHydratedDraftBaseline,
  resolveSpaceEventNavigation,
  setCachedDocumentDetail,
  setCachedDocumentMarkdown,
  setCachedOriginalBytes,
  setCachedOriginalText,
  setCachedSpaceWorkspace,
  setCanCreateSpaces,
  shouldAdvanceCleanBaselineOnSpaceEvent,
  shouldPreserveLocalDraftBuffer,
  subscribeSpaceEvents,
  upsertSpaceDocumentVersion,
  useSpaceEventVersion,
  useSpaces,
  type SpaceEventPayload,
} from "./spaces-store";

function makeSpace(overrides: Partial<SpaceSummary> = {}): SpaceSummary {
  return {
    id: "space-1",
    org_id: "org-1",
    owner_user_id: "user-alice",
    owner_label: "Alice",
    name: "Engineering Docs",
    description: "Architecture and runbooks",
    visibility: "org",
    access_level: "owner",
    can_edit: true,
    can_delete: true,
    document_count: 3,
    indexing_count: 0,
    failed_count: 0,
    total_size_bytes: 2048,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-02T00:00:00Z",
    ...overrides,
  };
}

function makeFolder(overrides: Partial<SpaceFolder> = {}): SpaceFolder {
  return {
    id: "folder-1",
    org_id: "org-1",
    space_id: "space-1",
    parent_id: null,
    name: "Runbooks",
    sort_order: 10,
    created_by: "user-alice",
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
    ...overrides,
  };
}

function makeDocument(overrides: Partial<SpaceDocument> = {}): SpaceDocument {
  return {
    id: "doc-1",
    org_id: "org-1",
    space_id: "space-1",
    folder_id: null,
    title: "Architecture",
    filename: "architecture.md",
    content_type: "text/markdown",
    file_ext: ".md",
    is_markdown: true,
    current_version_id: "ver-1",
    current_version_num: 1,
    size_bytes: 512,
    sha256: "abc123",
    status: "ready",
    status_message: "",
    chunk_count: 4,
    page_count: 1,
    embedding_model: "text-embedding-3-small",
    embedding_dims: 1536,
    sort_order: 10,
    created_by: "user-alice",
    updated_by: "user-alice",
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-02T00:00:00Z",
    ...overrides,
  };
}

function makeVersion(overrides: Partial<SpaceDocumentVersion> = {}): SpaceDocumentVersion {
  return {
    id: "ver-1",
    org_id: "org-1",
    space_id: "space-1",
    document_id: "doc-1",
    version_num: 1,
    filename: "architecture.md",
    content_type: "text/markdown",
    size_bytes: 512,
    sha256: "abc123",
    original_s3_key: "spaces/org-1/space-1/doc-1/v1.md",
    markdown_s3_key: "spaces/org-1/space-1/doc-1/v1.md",
    note: "Initial version",
    created_by: "user-alice",
    created_by_name: "Alice",
    created_at: "2026-01-01T00:00:00Z",
    ...overrides,
  };
}

function makeDocumentDetail(overrides: Partial<DocumentDetail> = {}): DocumentDetail {
  const doc = overrides.document ?? makeDocument();
  return {
    document: doc,
    space_name: "Engineering Docs",
    can_edit: true,
    can_delete: true,
    versions: [
      makeVersion({ id: doc.current_version_id ?? "ver-1", document_id: doc.id, version_num: doc.current_version_num }),
    ],
    markdown_content: "# Architecture\n\nPublished body.",
    chunks_preview: [],
    backlinks: [],
    draft: null,
    ...overrides,
  };
}

describe("spaces-store", () => {
  beforeEach(() => {
    act(() => {
      resetSessionState();
    });
  });

  it("starts unready with canCreate false and reconciles active and deleted spaces on applySpaceList", () => {
    const { result } = renderHook(() => useSpaces());
    expect(result.current).toEqual({ spaces: [], deletedSpaces: [], ready: false, canCreate: false });

    const spaceA = makeSpace({ id: "space-a", name: "Alpha" });
    const spaceB = makeSpace({ id: "space-b", name: "Beta" });
    const spaceTrash = makeSpace({
      id: "space-trash",
      name: "Old",
      deleted_at: "2026-01-03T09:00:00Z",
      deleted_by: "user-1",
      deleted_by_name: "Alice",
    });

    act(() => {
      applySpaceList([spaceA, spaceB], true, [spaceTrash]);
    });

    expect(result.current.ready).toBe(true);
    expect(result.current.canCreate).toBe(true);
    expect(result.current.spaces).toEqual([
      { ...spaceA, deleted_at: null, deleted_by: null, deleted_by_name: "" },
      { ...spaceB, deleted_at: null, deleted_by: null, deleted_by_name: "" },
    ]);
    expect(result.current.deletedSpaces).toEqual([spaceTrash]);

    // Omitting canCreate and deletedSpaces preserves prior values.
    act(() => {
      applySpaceList([spaceA]);
    });
    expect(result.current.canCreate).toBe(true);
    expect(result.current.deletedSpaces).toEqual([spaceTrash]);

    // Reconnect snapshot reconciles restored/purged deleted spaces cleanly.
    act(() => {
      applySpaceList([spaceA, { ...spaceTrash, deleted_at: null, deleted_by: null, deleted_by_name: "" }], false, []);
    });
    expect(result.current.canCreate).toBe(false);
    expect(result.current.deletedSpaces).toEqual([]);
    expect(result.current.spaces.map((s) => s.id)).toEqual(["space-a", "space-trash"]);

    // HTTP fallback setter updates permission independently.
    act(() => {
      setCanCreateSpaces(true);
    });
    expect(result.current.canCreate).toBe(true);
  });

  it("bumps scoped and global event versions on applySpaceEvent", () => {
    const { result: globalHook } = renderHook(() => useSpaceEventVersion());
    const { result: spaceAHook } = renderHook(() => useSpaceEventVersion("space-a"));
    const { result: spaceBHook } = renderHook(() => useSpaceEventVersion("space-b"));

    expect(globalHook.current).toBe(0);
    expect(spaceAHook.current).toBe(0);
    expect(spaceBHook.current).toBe(0);

    act(() => {
      applySpaceEvent({
        space_id: "space-a",
        kind: "document_updated",
        document_id: "doc-1",
        status: "ready",
      });
    });

    expect(globalHook.current).toBe(1);
    expect(spaceAHook.current).toBe(1);
    expect(spaceBHook.current).toBe(0);

    act(() => {
      applySpaceEvent({
        space_id: "",
        kind: "settings_updated",
      });
    });

    expect(globalHook.current).toBe(2);
    expect(spaceAHook.current).toBe(1);
    expect(spaceBHook.current).toBe(0);
  });

  it("removes a space from the list immediately on space_deleted event", () => {
    const { result } = renderHook(() => useSpaces());
    act(() => {
      applySpaceList([makeSpace({ id: "space-a" }), makeSpace({ id: "space-b" })]);
    });
    expect(result.current.spaces.map((s) => s.id)).toEqual(["space-a", "space-b"]);

    act(() => {
      applySpaceEvent({ space_id: "space-a", kind: "space_deleted" });
    });

    expect(result.current.spaces.map((s) => s.id)).toEqual(["space-b"]);
  });

  it("delivers authoritative payloads to subscribeSpaceEvents and updates spacesStore live", () => {
    const { result } = renderHook(() => useSpaces());
    const received: SpaceEventPayload[] = [];
    const unsubscribe = subscribeSpaceEvents((event) => {
      received.push(event);
    });

    act(() => {
      applySpaceList([makeSpace({ id: "space-a", name: "Old Name", document_count: 1 })]);
    });

    const updatedSpace = makeSpace({ id: "space-a", name: "Renamed Docs", document_count: 4 });
    act(() => {
      applySpaceEvent({
        space_id: "space-a",
        kind: "space_updated",
        space: updatedSpace,
      });
    });

    expect(result.current.spaces).toEqual([
      { ...updatedSpace, deleted_at: null, deleted_by: null, deleted_by_name: "" },
    ]);
    expect(received).toHaveLength(1);
    expect(received[0]).toMatchObject({
      space_id: "space-a",
      kind: "space_updated",
      space: updatedSpace,
    });

    // Upserts a new standalone space, while ignoring project-kind spaces in standalone list.
    const newStandalone = makeSpace({ id: "space-new", name: "New Standalone" });
    const projectSpace = { ...makeSpace({ id: "space-proj", name: "Proj Space" }), kind: "project" } as SpaceSummary;
    act(() => {
      applySpaceEvent({ space_id: "space-new", kind: "space_updated", space: newStandalone });
      applySpaceEvent({ space_id: "space-proj", kind: "document_updated", space: projectSpace, markdown: "# Hello" });
    });

    expect(result.current.spaces.map((s) => s.id)).toEqual(["space-new", "space-a"]);
    expect(received).toHaveLength(3);
    expect(received[2]?.markdown).toBe("# Hello");

    unsubscribe();
    act(() => {
      applySpaceEvent({ space_id: "", kind: "settings_updated", settings: { ocr_mode: "always" } });
    });
    expect(received).toHaveLength(3);
  });

  it("resets list and event versions on session sign-out", () => {
    const { result: listHook } = renderHook(() => useSpaces());
    const { result: verHook } = renderHook(() => useSpaceEventVersion("space-a"));

    act(() => {
      applySpaceList([makeSpace({ id: "space-a" })], true);
      applySpaceEvent({ space_id: "space-a", kind: "folder_updated" });
    });

    expect(listHook.current.ready).toBe(true);
    expect(listHook.current.canCreate).toBe(true);
    expect(verHook.current).toBe(1);

    act(() => {
      resetSessionState();
    });

    expect(listHook.current).toEqual({ spaces: [], deletedSpaces: [], ready: false, canCreate: false });
    expect(verHook.current).toBe(0);
  });

  it("forwards version and documents payloads through applySpaceEvent to subscribeSpaceEvents", () => {
    const received: SpaceEventPayload[] = [];
    const unsubscribe = subscribeSpaceEvents((event) => {
      received.push(event);
    });

    const v2 = makeVersion({ id: "ver-2", version_num: 2, note: "Published v2" });
    const docA = makeDocument({ id: "doc-a", folder_id: "folder-2", sort_order: 10 });
    const docB = makeDocument({ id: "doc-b", folder_id: null, sort_order: 20 });

    act(() => {
      applySpaceEvent({
        space_id: "space-1",
        kind: "document_updated",
        document_id: "doc-1",
        document: makeDocument({ current_version_id: "ver-2", current_version_num: 2 }),
        version: v2,
        markdown: "# Updated v2",
      });
      applySpaceEvent({
        space_id: "space-1",
        kind: "folder_updated",
        folders: [makeFolder({ id: "folder-2" })],
        documents: [docA, docB],
      });
    });

    expect(received).toHaveLength(2);
    expect(received[0]?.version).toEqual(v2);
    expect(received[1]?.documents).toEqual([docA, docB]);
    unsubscribe();
  });

  it("preserves autosaved unpublished drafts on incoming document_updated events", () => {
    // Autosaved draft in edit mode: dirty is false and buffers match last-saved draft,
    // yet the unpublished draft must NOT be overwritten by a remote document_updated.
    expect(
      shouldPreserveLocalDraftBuffer({
        isEditMode: true,
        saveState: "draft_saved",
        hasUnpublishedDraft: true,
        draftInFlight: false,
        pendingDirty: false,
        contentDiffersFromSaved: false,
        titleDiffersFromSaved: false,
      }),
    ).toBe(true);

    // Even if detail.draft hasn't hydrated yet, saveState === "draft_saved" protects local draft buffers.
    expect(
      shouldPreserveLocalDraftBuffer({
        isEditMode: true,
        saveState: "draft_saved",
        hasUnpublishedDraft: false,
        draftInFlight: false,
        pendingDirty: false,
        contentDiffersFromSaved: false,
        titleDiffersFromSaved: false,
      }),
    ).toBe(true);

    // Existing unpublished draft while in view mode still protects the stored draft buffer.
    expect(
      shouldPreserveLocalDraftBuffer({
        isEditMode: false,
        saveState: "idle",
        hasUnpublishedDraft: true,
        draftInFlight: false,
        pendingDirty: false,
        contentDiffersFromSaved: false,
        titleDiffersFromSaved: false,
      }),
    ).toBe(true);

    // Clean editor with no unpublished draft and no local edits accepts remote updates.
    expect(
      shouldPreserveLocalDraftBuffer({
        isEditMode: true,
        saveState: "idle",
        hasUnpublishedDraft: false,
        draftInFlight: false,
        pendingDirty: false,
        contentDiffersFromSaved: false,
        titleDiffersFromSaved: false,
      }),
    ).toBe(false);

    // Merging document_updated updates published metadata/markdown while keeping detail.draft intact.
    const existingDraft = {
      document_id: "doc-1",
      user_id: "user-alice",
      title: "My Unpublished Title",
      content: "My unpublished draft edits",
      base_version_num: 1,
      updated_at: "2026-01-03T00:00:00Z",
    };
    const prev = makeDocumentDetail({ draft: existingDraft });
    const next = mergeSpaceEventDocumentDetail(prev, {
      space_id: "space-1",
      kind: "document_updated",
      document_id: "doc-1",
      document: makeDocument({ title: "Collaborator Rename", current_version_id: "ver-2", current_version_num: 2 }),
      version: makeVersion({ id: "ver-2", version_num: 2, note: "Collaborator edit" }),
      markdown: "# Collaborator Body",
    });

    expect(next.draft).toEqual(existingDraft);
    expect(next.document.title).toBe("Collaborator Rename");
    expect(next.markdown_content).toBe("# Collaborator Body");
    expect(next.versions.map((v) => v.id)).toEqual(["ver-2", "ver-1"]);
  });

  it("upserts event.version into detail.versions so activeVersion tracks current_version_id", () => {
    const v1 = makeVersion({ id: "ver-1", version_num: 1, note: "Initial" });
    const prev = makeDocumentDetail({
      document: makeDocument({ current_version_id: "ver-1", current_version_num: 1 }),
      versions: [v1],
    });

    const v2 = makeVersion({ id: "ver-2", version_num: 2, filename: "architecture-v2.md", note: "Second" });
    const merged = mergeSpaceEventDocumentDetail(prev, {
      space_id: "space-1",
      kind: "document_updated",
      document_id: "doc-1",
      document: makeDocument({ current_version_id: "ver-2", current_version_num: 2, filename: "architecture-v2.md" }),
      version: v2,
    });

    expect(merged.versions.map((v) => v.id)).toEqual(["ver-2", "ver-1"]);
    const activeVersion =
      merged.versions.find((v) => v.id === merged.document.current_version_id) ?? merged.versions[0] ?? null;
    const isHistoricalVersion = Boolean(
      activeVersion && merged.document.current_version_id && activeVersion.id !== merged.document.current_version_id,
    );
    expect(activeVersion?.id).toBe("ver-2");
    expect(isHistoricalVersion).toBe(false);

    // Updating an existing version id replaces in place without duplicates and keeps descending order.
    const v2Updated = makeVersion({ id: "ver-2", version_num: 2, note: "Coalesced edit" });
    const deduped = upsertSpaceDocumentVersion(merged.versions, v2Updated);
    expect(deduped).toHaveLength(2);
    expect(deduped[0]).toEqual(v2Updated);
    expect(deduped[1]).toEqual(v1);
  });

  it("updates detail.markdown_content live for non-markdown spreadsheets when ingestion finishes", () => {
    const spreadsheetDoc = makeDocument({
      id: "doc-sheet",
      title: "Q1 Budget",
      filename: "budget.xlsx",
      content_type: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
      file_ext: ".xlsx",
      is_markdown: false,
      status: "converting",
      current_version_id: "ver-sheet-1",
      current_version_num: 1,
    });
    const sheetVersion = makeVersion({
      id: "ver-sheet-1",
      document_id: "doc-sheet",
      version_num: 1,
      filename: "budget.xlsx",
      content_type: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
    });
    const prev = makeDocumentDetail({
      document: spreadsheetDoc,
      versions: [sheetVersion],
      markdown_content: "",
    });

    const convertedMarkdown = "## Sheet1\n\n| Item | Amount |\n| --- | --- |\n| Hosting | 1200 |\n";
    const next = mergeSpaceEventDocumentDetail(prev, {
      space_id: "space-1",
      kind: "document_updated",
      document_id: "doc-sheet",
      document: { ...spreadsheetDoc, status: "ready", chunk_count: 2 },
      version: sheetVersion,
      markdown: convertedMarkdown,
    });

    expect(next.document.is_markdown).toBe(false);
    expect(next.document.status).toBe("ready");
    expect(next.markdown_content).toBe(convertedMarkdown);
  });

  it("reconciles folder_updated documents on folder deletion and tree reorder and redirects deleted selection", () => {
    const folderKeep = makeFolder({ id: "folder-keep", name: "Keep", sort_order: 10 });
    const folderDrop = makeFolder({ id: "folder-drop", name: "Drop", sort_order: 20 });
    const docKeep = makeDocument({ id: "doc-keep", folder_id: "folder-keep", title: "Keep Doc", sort_order: 20 });
    const docDrop = makeDocument({ id: "doc-drop", folder_id: "folder-drop", title: "Drop Doc", sort_order: 10 });
    const docRoot = makeDocument({ id: "doc-root", folder_id: null, title: "Root Doc", sort_order: 30 });

    const prev: SpaceDetail = {
      space: makeSpace({ document_count: 3 }),
      folders: [folderKeep, folderDrop],
      documents: [docDrop, docKeep, docRoot],
    };

    const movedRoot: SpaceDocument = { ...docRoot, folder_id: "folder-keep", sort_order: 10 };
    const reorderedKeep: SpaceDocument = { ...docKeep, sort_order: 20 };

    const folderEvent: SpaceEventPayload = {
      space_id: "space-1",
      kind: "folder_updated",
      space: makeSpace({ document_count: 2 }),
      folders: [folderKeep],
      documents: [reorderedKeep, movedRoot],
    };

    const next = mergeSpaceEventWorkspace(prev, folderEvent);

    expect(next.folders.map((f) => f.id)).toEqual(["folder-keep"]);
    // Deleted-folder document is gone; remaining documents reflect new folder_id and sort_order.
    expect(next.documents.map((d) => ({ id: d.id, folder_id: d.folder_id, sort_order: d.sort_order }))).toEqual([
      { id: "doc-root", folder_id: "folder-keep", sort_order: 10 },
      { id: "doc-keep", folder_id: "folder-keep", sort_order: 20 },
    ]);
    expect(next.space.document_count).toBe(2);

    // Selected document that was inside the deleted folder redirects cleanly back to Space root.
    expect(resolveSpaceEventNavigation(folderEvent, { docId: "doc-drop", folderId: null })).toEqual({
      folderId: null,
      docId: null,
    });
    // Selected document that still exists (moved/reordered) does not redirect.
    expect(resolveSpaceEventNavigation(folderEvent, { docId: "doc-root", folderId: null })).toBeNull();
    // Selected folder that was deleted redirects cleanly back to Space root.
    expect(resolveSpaceEventNavigation(folderEvent, { docId: null, folderId: "folder-drop" })).toEqual({
      folderId: null,
      docId: null,
    });
  });

  it("preserves a stale saved draft's concurrency baseline without adopting newer document updated_at", () => {
    const v1CreatedAt = "2026-01-01T10:00:00Z";
    const v2UpdatedAt = "2026-01-02T15:30:00Z";
    const v1 = makeVersion({ id: "ver-1", version_num: 1, created_at: v1CreatedAt });
    const v2 = makeVersion({ id: "ver-2", version_num: 2, created_at: v2UpdatedAt });
    const latestDoc = makeDocument({
      current_version_id: "ver-2",
      current_version_num: 2,
      updated_at: v2UpdatedAt,
    });

    const staleDetail = makeDocumentDetail({
      document: latestDoc,
      versions: [v2, v1],
      draft: {
        document_id: "doc-1",
        user_id: "user-alice",
        title: "Architecture (draft)",
        content: "# Stale edits from v1",
        base_version_num: 1,
        updated_at: "2026-01-01T12:00:00Z",
      },
    });

    const staleBaseline = resolveHydratedDraftBaseline(staleDetail);
    expect(staleBaseline.isStale).toBe(true);
    expect(staleBaseline.expectedVersionNum).toBe(1);
    expect(staleBaseline.expectedUpdatedAt).toBe(v1CreatedAt);
    expect(staleBaseline.expectedUpdatedAt).not.toBe(v2UpdatedAt);
    expect(staleBaseline.conflictMessage).toContain("v2");
    expect(staleBaseline.conflictMessage).toContain("v1");

    // When the base version is absent from the versions list, still never adopt v2's updated_at.
    const missingBaseDetail = makeDocumentDetail({
      document: latestDoc,
      versions: [v2],
      draft: staleDetail.draft,
    });
    const missingBaseResult = resolveHydratedDraftBaseline(missingBaseDetail);
    expect(missingBaseResult.isStale).toBe(true);
    expect(missingBaseResult.expectedVersionNum).toBe(1);
    expect(missingBaseResult.expectedUpdatedAt).toBeUndefined();

    // When draft matches current version or no draft exists, adopt current version & updated_at cleanly.
    const currentDraftBaseline = resolveHydratedDraftBaseline(
      makeDocumentDetail({
        document: latestDoc,
        versions: [v2, v1],
        draft: {
          document_id: "doc-1",
          user_id: "user-alice",
          title: "Architecture",
          content: "# Fresh edits on v2",
          base_version_num: 2,
          updated_at: "2026-01-02T16:00:00Z",
        },
      }),
    );
    expect(currentDraftBaseline).toEqual({
      expectedVersionNum: 2,
      expectedUpdatedAt: v2UpdatedAt,
      isStale: false,
      conflictMessage: null,
    });

    const noDraftBaseline = resolveHydratedDraftBaseline(
      makeDocumentDetail({
        document: latestDoc,
        versions: [v2, v1],
        draft: null,
      }),
    );
    expect(noDraftBaseline).toEqual({
      expectedVersionNum: 2,
      expectedUpdatedAt: v2UpdatedAt,
      isStale: false,
      conflictMessage: null,
    });

    // Coalesced publication: same version_num (v2), but document.updated_at advanced past draft.base_updated_at.
    const coalescedDoc = makeDocument({
      id: "doc-1",
      current_version_num: 2,
      updated_at: "2026-01-02T16:05:00Z",
    });
    const coalescedStale = resolveHydratedDraftBaseline(
      makeDocumentDetail({
        document: coalescedDoc,
        versions: [v2, v1],
        draft: {
          document_id: "doc-1",
          user_id: "user-bob",
          title: "Architecture",
          content: "# Bob edits on earlier coalesced v2",
          base_version_num: 2,
          base_updated_at: v2UpdatedAt,
          updated_at: "2026-01-02T16:01:00Z",
        },
      }),
    );
    expect(coalescedStale.isStale).toBe(true);
    expect(coalescedStale.expectedVersionNum).toBe(2);
    expect(coalescedStale.expectedUpdatedAt).toBe(v2UpdatedAt);
    expect(coalescedStale.conflictMessage).toContain("v2");
  });

  it("applies space_updated permissions live to an open DocumentDetail", () => {
    const initial = makeDocumentDetail({
      space_name: "Handbook",
      can_edit: false,
      can_delete: false,
    });

    const promoted = mergeSpaceEventDocumentDetail(initial, {
      space_id: "space-1",
      kind: "space_updated",
      space: makeSpace({ id: "space-1", name: "Engineering Handbook", can_edit: true, can_delete: false }),
    });
    expect(promoted.space_name).toBe("Engineering Handbook");
    expect(promoted.can_edit).toBe(true);
    expect(promoted.can_delete).toBe(false);

    const downgraded = mergeSpaceEventDocumentDetail(promoted, {
      space_id: "space-1",
      kind: "space_updated",
      space: makeSpace({ id: "space-1", name: "Engineering Handbook", can_edit: false, can_delete: false }),
    });
    expect(downgraded.can_edit).toBe(false);
  });

  it("merges only space metadata when a document_updated event targets a different document", () => {
    const doc1 = makeDocument({
      id: "doc-1",
      title: "Architecture",
      current_version_id: "ver-1",
      current_version_num: 1,
    });
    const doc1v1 = makeVersion({ id: "ver-1", document_id: "doc-1", version_num: 1, note: "Initial doc1" });
    const openDoc1 = makeDocumentDetail({
      document: doc1,
      versions: [doc1v1],
      markdown_content: "# Architecture\n\nDoc 1 body.",
      space_name: "Engineering Docs",
      can_edit: true,
      can_delete: true,
    });

    const doc2 = makeDocument({
      id: "doc-2",
      title: "Runbook",
      filename: "runbook.md",
      current_version_id: "doc2-ver-2",
      current_version_num: 2,
    });
    const doc2v2 = makeVersion({
      id: "doc2-ver-2",
      document_id: "doc-2",
      version_num: 2,
      filename: "runbook.md",
      note: "Updated doc2",
    });

    const merged = mergeSpaceEventDocumentDetail(openDoc1, {
      space_id: "space-1",
      kind: "document_updated",
      document_id: "doc-2",
      space: makeSpace({ id: "space-1", name: "Renamed Space", can_edit: false, can_delete: false }),
      document: doc2,
      version: doc2v2,
      markdown: "doc2 body",
    });

    expect(merged.space_name).toBe("Renamed Space");
    expect(merged.can_edit).toBe(false);
    expect(merged.can_delete).toBe(false);
    expect(merged.document).toBe(openDoc1.document);
    expect(merged.versions).toBe(openDoc1.versions);
    expect(merged.markdown_content).toBe("# Architecture\n\nDoc 1 body.");

    // Without space metadata, another document's event returns prev untouched.
    const unchanged = mergeSpaceEventDocumentDetail(openDoc1, {
      space_id: "space-1",
      kind: "document_updated",
      document_id: "doc-2",
      document: doc2,
      version: doc2v2,
      markdown: "doc2 body",
    });
    expect(unchanged).toBe(openDoc1);
  });

  it("refuses to advance clean baseline when a newer Markdown revision omits inline markdown (>512 KiB)", () => {
    const newerMdDoc = makeDocument({ is_markdown: true, current_version_num: 2 });
    const sameVersionMdDoc = makeDocument({ is_markdown: true, current_version_num: 1 });
    const newerPdfDoc = makeDocument({ is_markdown: false, current_version_num: 2, file_ext: ".pdf" });

    // Small inline Markdown includes the body -> safe to advance baseline.
    expect(shouldAdvanceCleanBaselineOnSpaceEvent(newerMdDoc, "# Updated v2", 1)).toBe(true);

    // Large >512 KiB Markdown omits event.markdown for a newer version -> do NOT advance baseline.
    expect(shouldAdvanceCleanBaselineOnSpaceEvent(newerMdDoc, undefined, 1)).toBe(false);
    expect(shouldAdvanceCleanBaselineOnSpaceEvent(newerMdDoc, undefined, null)).toBe(false);

    // Same-version metadata/indexing updates without inline markdown -> safe to advance.
    expect(shouldAdvanceCleanBaselineOnSpaceEvent(sameVersionMdDoc, undefined, 1)).toBe(true);

    // Non-Markdown files never carry inline editable Markdown -> safe to advance.
    expect(shouldAdvanceCleanBaselineOnSpaceEvent(newerPdfDoc, undefined, 1)).toBe(true);
  });

  it("handles trash-aware soft-delete, permanent-delete, folder-tree, and restore frames without HTTP refetches", () => {
    const activeDoc = makeDocument({ id: "doc-1", title: "Active Doc", folder_id: "folder-1" });
    const trashedDoc = makeDocument({
      id: "doc-2",
      title: "Trashed Doc",
      folder_id: null,
      deleted_at: "2026-01-05T10:00:00Z",
      deleted_by: "user-bob",
      deleted_by_name: "Bob",
    });
    const workspace: SpaceDetail = {
      space: makeSpace({ id: "space-1", document_count: 1, deleted_document_count: 1 }),
      folders: [makeFolder({ id: "folder-1", name: "Runbooks" })],
      documents: [activeDoc, trashedDoc],
    };

    // 1. Soft-delete document_deleted: keeps trashed doc when showDeleted=true, removes when showDeleted=false.
    const softDeletedDoc1 = makeDocument({
      ...activeDoc,
      deleted_at: "2026-01-06T12:00:00Z",
      deleted_by: "user-alice",
      deleted_by_name: "Alice",
    });
    const softDeleteEvent: SpaceEventPayload = {
      space_id: "space-1",
      kind: "document_deleted",
      document_id: "doc-1",
      document: softDeletedDoc1,
      space: makeSpace({ id: "space-1", document_count: 0, deleted_document_count: 2 }),
    };

    const wsShowDeleted = mergeSpaceEventWorkspace(workspace, softDeleteEvent, { showDeleted: true });
    expect(wsShowDeleted.documents.map((d) => ({ id: d.id, deleted_at: d.deleted_at }))).toEqual([
      { id: "doc-1", deleted_at: "2026-01-06T12:00:00Z" },
      { id: "doc-2", deleted_at: "2026-01-05T10:00:00Z" },
    ]);
    expect(
      resolveSpaceEventNavigation(softDeleteEvent, { docId: "doc-1", folderId: "folder-1" }, { showDeleted: true }),
    ).toBeNull();

    const wsHideDeleted = mergeSpaceEventWorkspace(workspace, softDeleteEvent, { showDeleted: false });
    expect(wsHideDeleted.documents.map((d) => d.id)).toEqual(["doc-2"]);
    expect(
      resolveSpaceEventNavigation(softDeleteEvent, { docId: "doc-1", folderId: "folder-1" }, { showDeleted: false }),
    ).toEqual({ folderId: "folder-1", docId: null });

    // 2. Permanent delete document_deleted (!event.document): removes even when showDeleted=true and redirects.
    const permDeleteEvent: SpaceEventPayload = {
      space_id: "space-1",
      kind: "document_deleted",
      document_id: "doc-1",
    };
    const wsAfterPerm = mergeSpaceEventWorkspace(wsShowDeleted, permDeleteEvent, { showDeleted: true });
    expect(wsAfterPerm.documents.map((d) => d.id)).toEqual(["doc-2"]);
    expect(
      resolveSpaceEventNavigation(permDeleteEvent, { docId: "doc-1", folderId: null }, { showDeleted: true }),
    ).toEqual({ folderId: null, docId: null });

    // 3. Folder events include both active and trashed documents: preserve trashed when showDeleted=true, filter when false.
    const folderDeletedEvent: SpaceEventPayload = {
      space_id: "space-1",
      kind: "folder_deleted",
      folders: [],
      documents: [softDeletedDoc1, trashedDoc, makeDocument({ id: "doc-3", title: "Root Active" })],
    };
    const wsFolderShow = mergeSpaceEventWorkspace(workspace, folderDeletedEvent, { showDeleted: true });
    expect(wsFolderShow.documents.map((d) => d.id)).toEqual(["doc-1", "doc-3", "doc-2"]);
    expect(
      resolveSpaceEventNavigation(folderDeletedEvent, { docId: "doc-1", folderId: "folder-1" }, { showDeleted: true }),
    ).toBeNull();

    const wsFolderHide = mergeSpaceEventWorkspace(workspace, folderDeletedEvent, { showDeleted: false });
    expect(wsFolderHide.documents.map((d) => d.id)).toEqual(["doc-3"]);
    expect(
      resolveSpaceEventNavigation(folderDeletedEvent, { docId: "doc-1", folderId: "folder-1" }, { showDeleted: false }),
    ).toEqual({ folderId: null, docId: null });

    // 4. Restore explicitly clears stale deleted_at / deleted_by / deleted_by_name even if omitted on payload.
    const restoredDocPayload = makeDocument({ id: "doc-2", title: "Trashed Doc" });
    delete restoredDocPayload.deleted_at;
    delete restoredDocPayload.deleted_by;
    delete restoredDocPayload.deleted_by_name;

    const wsRestoredDoc = mergeSpaceEventWorkspace(
      wsShowDeleted,
      {
        space_id: "space-1",
        kind: "document_updated",
        document_id: "doc-2",
        document: restoredDocPayload,
      },
      { showDeleted: true },
    );
    const restoredDocInWs = wsRestoredDoc.documents.find((d) => d.id === "doc-2");
    expect(restoredDocInWs?.deleted_at).toBeNull();
    expect(restoredDocInWs?.deleted_by).toBeNull();
    expect(restoredDocInWs?.deleted_by_name).toBe("");

    // Same for DocumentDetail restore & soft-delete:
    const openDetail = makeDocumentDetail({ document: trashedDoc });
    const detailAfterRestore = mergeSpaceEventDocumentDetail(openDetail, {
      space_id: "space-1",
      kind: "document_updated",
      document_id: "doc-2",
      document: restoredDocPayload,
    });
    expect(detailAfterRestore.document.deleted_at).toBeNull();
    expect(detailAfterRestore.document.deleted_by).toBeNull();
    expect(detailAfterRestore.document.deleted_by_name).toBe("");

    const detailAfterSoftDelete = mergeSpaceEventDocumentDetail(
      makeDocumentDetail({ document: activeDoc }),
      softDeleteEvent,
    );
    expect(detailAfterSoftDelete.document.deleted_at).toBe("2026-01-06T12:00:00Z");
    expect(detailAfterSoftDelete.document.deleted_by_name).toBe("Alice");

    // 5. Space soft-delete & restore in workspace, Spaces Home deleted list, and Control Center org list.
    const trashedSpace = makeSpace({
      id: "space-1",
      deleted_at: "2026-01-07T09:00:00Z",
      deleted_by: "user-alice",
      deleted_by_name: "Alice",
    });
    const wsTrashedSpace = mergeSpaceEventWorkspace(
      workspace,
      { space_id: "space-1", kind: "space_deleted", space: trashedSpace },
      { showDeleted: true },
    );
    expect(wsTrashedSpace.space.deleted_at).toBe("2026-01-07T09:00:00Z");

    const restoredSpacePayload = makeSpace({ id: "space-1", name: "Engineering Docs" });
    delete restoredSpacePayload.deleted_at;
    delete restoredSpacePayload.deleted_by;
    delete restoredSpacePayload.deleted_by_name;
    const wsRestoredSpace = mergeSpaceEventWorkspace(
      wsTrashedSpace,
      { space_id: "space-1", kind: "space_updated", space: restoredSpacePayload },
      { showDeleted: true },
    );
    expect(wsRestoredSpace.space.deleted_at).toBeNull();
    expect(wsRestoredSpace.space.deleted_by).toBeNull();
    expect(wsRestoredSpace.space.deleted_by_name).toBe("");

    // Spaces Home deletedSpaces list:
    let deletedList = mergeSpaceEventDeletedSpaces([], {
      space_id: "space-1",
      kind: "space_deleted",
      space: trashedSpace,
    });
    expect(deletedList.map((s) => s.id)).toEqual(["space-1"]);
    // Document count update in place while trashed:
    deletedList = mergeSpaceEventDeletedSpaces(deletedList, {
      space_id: "space-1",
      kind: "document_deleted",
      space: { ...trashedSpace, deleted_document_count: 5 },
    });
    expect(deletedList[0]?.deleted_document_count).toBe(5);
    // Restore removes from deletedSpaces:
    deletedList = mergeSpaceEventDeletedSpaces(deletedList, {
      space_id: "space-1",
      kind: "space_updated",
      space: restoredSpacePayload,
    });
    expect(deletedList).toEqual([]);
    // Permanent delete removes from deletedSpaces:
    deletedList = mergeSpaceEventDeletedSpaces([trashedSpace], {
      space_id: "space-1",
      kind: "space_deleted",
    });
    expect(deletedList).toEqual([]);

    // Control Center orgSpaces list:
    let orgList = mergeSpaceEventOrgSpaces(
      [makeSpace({ id: "space-1" })],
      {
        space_id: "space-1",
        kind: "space_deleted",
        space: trashedSpace,
      },
      { showDeleted: true },
    );
    expect(orgList[0]?.deleted_at).toBe("2026-01-07T09:00:00Z");

    orgList = mergeSpaceEventOrgSpaces(
      orgList,
      {
        space_id: "space-1",
        kind: "space_updated",
        space: restoredSpacePayload,
      },
      { showDeleted: true },
    );
    expect(orgList[0]?.deleted_at).toBeNull();
    expect(orgList[0]?.deleted_by).toBeNull();
    expect(orgList[0]?.deleted_by_name).toBe("");

    orgList = mergeSpaceEventOrgSpaces(
      orgList,
      {
        space_id: "space-1",
        kind: "space_deleted",
      },
      { showDeleted: true },
    );
    expect(orgList).toEqual([]);
  });

  it("caches workspaces and documents, reconciles them live on space_event, and clears on session reset", () => {
    const space = makeSpace({ id: "space-1", name: "Handbook" });
    const doc = makeDocument({ id: "doc-1", space_id: "space-1", title: "Overview", current_version_num: 1 });
    const ws: SpaceDetail = { space, folders: [], documents: [doc] };
    const detail = makeDocumentDetail({ document: doc, space_name: "Handbook", markdown_content: "Initial" });

    setCachedSpaceWorkspace("space-1", false, ws);
    setCachedDocumentDetail("space-1", "doc-1", false, detail);

    expect(getCachedSpaceWorkspace("space-1", false)).toEqual(ws);
    expect(getCachedDocumentDetail("space-1", "doc-1", false)).toEqual(detail);

    // Live document_updated reconciles both workspace and document caches in place.
    const v2Doc = makeDocument({
      id: "doc-1",
      space_id: "space-1",
      title: "Overview v2",
      current_version_id: "ver-2",
      current_version_num: 2,
    });
    act(() => {
      applySpaceEvent({
        space_id: "space-1",
        kind: "document_updated",
        document_id: "doc-1",
        space: makeSpace({ id: "space-1", name: "Engineering Handbook" }),
        document: v2Doc,
        version: makeVersion({ id: "ver-2", document_id: "doc-1", version_num: 2 }),
        markdown: "Updated body",
      });
    });

    expect(getCachedSpaceWorkspace("space-1", false)?.space.name).toBe("Engineering Handbook");
    expect(getCachedSpaceWorkspace("space-1", false)?.documents[0]?.title).toBe("Overview v2");
    expect(getCachedDocumentDetail("space-1", "doc-1", false)?.document.title).toBe("Overview v2");
    expect(getCachedDocumentDetail("space-1", "doc-1", false)?.markdown_content).toBe("Updated body");

    // Large (>512 KiB) update omitting markdown evicts the document cache so next open fetches full body.
    act(() => {
      applySpaceEvent({
        space_id: "space-1",
        kind: "document_updated",
        document_id: "doc-1",
        document: makeDocument({
          id: "doc-1",
          space_id: "space-1",
          current_version_id: "ver-3",
          current_version_num: 3,
        }),
      });
    });
    expect(getCachedDocumentDetail("space-1", "doc-1", false)).toBeNull();

    // Session sign-out clears all cached workspaces and documents.
    act(() => {
      resetSessionState();
    });
    expect(getCachedSpaceWorkspace("space-1", false)).toBeNull();
  });

  it("rejects cache writes stamped with a stale session epoch after resetSessionState", () => {
    const priorEpoch = getSpacesCacheEpoch();
    const space = makeSpace({ id: "space-stale", name: "Private Account A" });
    const doc = makeDocument({ id: "doc-stale", space_id: "space-stale", title: "Secret" });
    const ws: SpaceDetail = { space, folders: [], documents: [doc] };
    const detail = makeDocumentDetail({ document: doc, space_name: space.name, markdown_content: "Confidential" });

    act(() => {
      resetSessionState();
    });
    expect(getSpacesCacheEpoch()).toBeGreaterThan(priorEpoch);

    // Late async completions from the ended session must be dropped.
    setCachedSpaceWorkspace("space-stale", false, ws, priorEpoch);
    setCachedDocumentDetail("space-stale", "doc-stale", false, detail, priorEpoch);
    setCachedDocumentMarkdown("space-stale", "doc-stale", "1", false, "Confidential", priorEpoch);
    setCachedOriginalText("doc-stale", "1", false, "a,b\n1,2", priorEpoch);
    setCachedOriginalBytes("doc-stale", "1", false, new ArrayBuffer(8), priorEpoch);

    expect(getCachedSpaceWorkspace("space-stale", false)).toBeNull();
    expect(getCachedDocumentDetail("space-stale", "doc-stale", false)).toBeNull();
    expect(getCachedDocumentMarkdown("space-stale", "doc-stale", "1", false)).toBeNull();
    expect(getCachedOriginalText("doc-stale", "1", false)).toBeNull();
    expect(getCachedOriginalBytes("doc-stale", "1", false)).toBeNull();
  });

  it("invalidates cached standalone space workspaces, documents, and payloads when applySpaceList removes a space", () => {
    const spaceKeep = makeSpace({ id: "space-keep", name: "Keep" });
    const spaceRevoked = makeSpace({ id: "space-revoked", name: "Revoked" });
    const projectSpace = { ...makeSpace({ id: "space-proj", name: "Proj WS" }), kind: "project" } as SpaceSummary;

    const revokedDoc = makeDocument({ id: "doc-revoked", space_id: "space-revoked", title: "Private Doc" });
    const projDoc = makeDocument({ id: "doc-proj", space_id: "space-proj", title: "Project Doc" });

    act(() => {
      applySpaceList([spaceKeep, spaceRevoked], true, []);
    });

    setCachedSpaceWorkspace("space-revoked", false, { space: spaceRevoked, folders: [], documents: [revokedDoc] });
    setCachedDocumentDetail(
      "space-revoked",
      "doc-revoked",
      false,
      makeDocumentDetail({ document: revokedDoc, space_name: "Revoked" }),
    );
    setCachedDocumentMarkdown("space-revoked", "doc-revoked", "1", false, "Secret md");
    setCachedOriginalText("doc-revoked", "1", false, "col1,col2");
    setCachedOriginalBytes("doc-revoked", "1", false, new ArrayBuffer(16));

    setCachedSpaceWorkspace("space-proj", false, { space: projectSpace, folders: [], documents: [projDoc] });
    setCachedDocumentDetail(
      "space-proj",
      "doc-proj",
      false,
      makeDocumentDetail({ document: projDoc, space_name: "Proj WS" }),
    );

    // Authoritative space_list drops space-revoked (e.g. access revoked).
    act(() => {
      applySpaceList([spaceKeep], true, []);
    });

    expect(getCachedSpaceWorkspace("space-revoked", false)).toBeNull();
    expect(getCachedDocumentDetail("space-revoked", "doc-revoked", false)).toBeNull();
    expect(getCachedDocumentMarkdown("space-revoked", "doc-revoked", "1", false)).toBeNull();
    expect(getCachedOriginalText("doc-revoked", "1", false)).toBeNull();
    expect(getCachedOriginalBytes("doc-revoked", "1", false)).toBeNull();

    // Project-kind spaces are not listed in standalone space_list and stay cached.
    expect(getCachedSpaceWorkspace("space-proj", false)?.space.id).toBe("space-proj");
    expect(getCachedDocumentDetail("space-proj", "doc-proj", false)?.document.id).toBe("doc-proj");
  });
});
