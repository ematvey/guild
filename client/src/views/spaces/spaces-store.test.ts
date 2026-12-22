// @vitest-environment happy-dom

import { act, renderHook } from "@testing-library/react";
import { beforeEach, describe, expect, it } from "vitest";
import type { SpaceSummary } from "@guild/wire/rest";
import type {
  DocumentDetail,
  SpaceDetail,
  SpaceDocument,
  SpaceDocumentVersion,
  SpaceFolder,
} from "../../lib/api/spaces";
import { resetSessionState } from "../../lib/session-reset";
import {
  applySpaceEvent,
  applySpaceList,
  mergeSpaceEventDocumentDetail,
  mergeSpaceEventWorkspace,
  resolveHydratedDraftBaseline,
  resolveSpaceEventNavigation,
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

  it("starts unready with canCreate false and updates when applySpaceList is called", () => {
    const { result } = renderHook(() => useSpaces());
    expect(result.current).toEqual({ spaces: [], ready: false, canCreate: false });

    const spaceA = makeSpace({ id: "space-a", name: "Alpha" });
    const spaceB = makeSpace({ id: "space-b", name: "Beta" });

    act(() => {
      applySpaceList([spaceA, spaceB], true);
    });

    expect(result.current.ready).toBe(true);
    expect(result.current.canCreate).toBe(true);
    expect(result.current.spaces).toEqual([spaceA, spaceB]);

    // Omitting canCreate preserves previous permission.
    act(() => {
      applySpaceList([spaceA]);
    });
    expect(result.current.canCreate).toBe(true);

    // Explicit false updates permission.
    act(() => {
      applySpaceList([spaceA], false);
    });
    expect(result.current.canCreate).toBe(false);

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

    expect(result.current.spaces).toEqual([updatedSpace]);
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

    expect(listHook.current).toEqual({ spaces: [], ready: false, canCreate: false });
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
});
