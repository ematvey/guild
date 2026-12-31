// @vitest-environment happy-dom

import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { SpaceSummary } from "@guild/wire/rest";
import type { DocumentDetail, SpaceDocument, SpaceDocumentDraft, SpaceDocumentVersion } from "../../lib/api/spaces";
import { ApiError } from "../../lib/api/request";
import { resetSessionState } from "../../lib/session-reset";
import { applySpaceEvent } from "./spaces-store";

const apiMocks = vi.hoisted(() => ({
  getSpaceDocument: vi.fn(),
  deleteSpaceDocument: vi.fn(),
  restoreSpaceDocument: vi.fn(),
  saveSpaceDocumentDraft: vi.fn(),
  discardSpaceDocumentDraft: vi.fn(),
  saveSpaceMarkdown: vi.fn(),
  updateSpaceDocument: vi.fn(),
}));

vi.mock("../../lib/api/spaces", () => ({
  deleteSpaceDocument: apiMocks.deleteSpaceDocument,
  discardSpaceDocumentDraft: apiMocks.discardSpaceDocumentDraft,
  downloadSpaceOriginal: vi.fn(),
  fetchSpaceOriginalBlob: vi.fn(),
  getSpaceDocument: apiMocks.getSpaceDocument,
  getSpaceDocumentMarkdown: vi.fn(),
  listSpaceDocumentChunks: vi.fn(),
  reindexSpaceDocument: vi.fn(),
  replaceSpaceDocument: vi.fn(),
  restoreSpaceDocument: apiMocks.restoreSpaceDocument,
  restoreSpaceDocumentVersion: vi.fn(),
  saveSpaceDocumentDraft: apiMocks.saveSpaceDocumentDraft,
  saveSpaceMarkdown: apiMocks.saveSpaceMarkdown,
  updateSpaceDocument: apiMocks.updateSpaceDocument,
}));

vi.mock("./editor/RichMarkdownEditor", () => ({
  default: ({
    initialMarkdown,
    editable,
    onChangeMarkdown,
    onSaveImmediate,
  }: {
    initialMarkdown: string;
    editable?: boolean;
    onChangeMarkdown?: (md: string) => void;
    onSaveImmediate?: (md: string) => void;
  }) => (
    <div>
      <div data-testid="editor-initial-markdown">{initialMarkdown}</div>
      {editable && (
        <textarea
          aria-label="Mock markdown editor"
          defaultValue={initialMarkdown}
          onChange={(e) => onChangeMarkdown?.(e.target.value)}
          onKeyDown={(e) => {
            if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "s") {
              e.preventDefault();
              onSaveImmediate?.((e.target as HTMLTextAreaElement).value);
            }
          }}
        />
      )}
    </div>
  ),
}));

vi.mock("sonner", () => ({
  toast: {
    success: vi.fn(),
    error: vi.fn(),
  },
}));

import { DocumentViewer } from "./DocumentViewer";
import { MobileShellContext } from "../thread/surfaces/mobile-shell-context";

function makeSpace(overrides: Partial<SpaceSummary> = {}): SpaceSummary {
  return {
    id: "space-1",
    org_id: "org-1",
    owner_user_id: "user-alice",
    owner_label: "Alice",
    name: "Engineering Docs",
    description: "",
    visibility: "org",
    access_level: "owner",
    can_edit: true,
    can_delete: true,
    document_count: 2,
    indexing_count: 0,
    failed_count: 0,
    total_size_bytes: 1024,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-02T00:00:00Z",
    ...overrides,
  };
}

function makeDoc(overrides: Partial<SpaceDocument> = {}): SpaceDocument {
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
    chunk_count: 2,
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
    note: "Initial",
    created_by: "user-alice",
    created_by_name: "Alice",
    created_at: "2026-01-01T00:00:00Z",
    ...overrides,
  };
}

function makeDetail(overrides: Partial<DocumentDetail> = {}): DocumentDetail {
  const doc = overrides.document ?? makeDoc();
  return {
    document: doc,
    space_name: "Engineering Docs",
    can_edit: true,
    can_delete: true,
    versions: [
      makeVersion({ id: doc.current_version_id ?? "ver-1", document_id: doc.id, version_num: doc.current_version_num }),
    ],
    markdown_content: "# Architecture\n\nPublished body v1.",
    chunks_preview: [],
    backlinks: [],
    draft: null,
    ...overrides,
  };
}

describe("DocumentViewer", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    act(() => {
      resetSessionState();
    });
  });

  afterEach(() => {
    cleanup();
  });

  it("settles an in-flight draft autosave before discarding and ignores stale autosave completion", async () => {
    const initial = makeDetail();
    apiMocks.getSpaceDocument.mockResolvedValue(initial);

    let resolveDraftSave!: (draft: SpaceDocumentDraft) => void;
    const callOrder: string[] = [];
    apiMocks.saveSpaceDocumentDraft.mockImplementation(
      () =>
        new Promise<SpaceDocumentDraft>((resolve) => {
          callOrder.push("save:start");
          resolveDraftSave = (draft) => {
            callOrder.push("save:resolve");
            resolve(draft);
          };
        }),
    );
    apiMocks.discardSpaceDocumentDraft.mockImplementation(async () => {
      callOrder.push("discard:call");
      throw new ApiError("not_found", "Draft not found", 404);
    });

    const onNavigate = vi.fn();
    render(<DocumentViewer spaceId="space-1" docId="doc-1" mode="edit" onNavigate={onNavigate} />);

    const editor = await screen.findByLabelText<HTMLTextAreaElement>("Mock markdown editor");
    fireEvent.change(editor, { target: { value: "# Architecture\n\nUnsaved draft edit." } });
    fireEvent.keyDown(editor, { key: "s", ctrlKey: true });

    await waitFor(() => {
      expect(apiMocks.saveSpaceDocumentDraft).toHaveBeenCalledTimes(1);
    });

    // Click Discard while the draft upsert is still in flight.
    fireEvent.click(screen.getByRole("button", { name: "Discard" }));

    // DELETE /draft must NOT fire until the in-flight PUT /draft settles.
    expect(apiMocks.discardSpaceDocumentDraft).not.toHaveBeenCalled();

    await act(async () => {
      resolveDraftSave({
        document_id: "doc-1",
        user_id: "user-alice",
        title: "Architecture",
        content: "# Architecture\n\nUnsaved draft edit.",
        base_version_num: 1,
        updated_at: "2026-01-03T00:00:00Z",
      });
    });

    await waitFor(() => {
      expect(apiMocks.discardSpaceDocumentDraft).toHaveBeenCalledWith("space-1", "doc-1");
    });

    expect(callOrder).toEqual(["save:start", "save:resolve", "discard:call"]);
    expect(onNavigate).toHaveBeenCalledWith({ spaceId: "space-1", docId: "doc-1", folderId: null, mode: "view" });
    expect(screen.getByTestId("editor-initial-markdown").textContent).toBe("# Architecture\n\nPublished body v1.");
  });

  it("keeps prior baseline and flags conflict when a newer >512 KiB Markdown revision omits event.markdown", async () => {
    const initial = makeDetail();
    apiMocks.getSpaceDocument.mockResolvedValue(initial);
    const onNavigate = vi.fn();

    const { rerender } = render(<DocumentViewer spaceId="space-1" docId="doc-1" mode="view" onNavigate={onNavigate} />);

    await waitFor(() => {
      expect(screen.getByTestId("editor-initial-markdown").textContent).toBe("# Architecture\n\nPublished body v1.");
    });

    // Another collaborator publishes a large (>512 KiB) v2 revision whose live event omits `markdown`.
    act(() => {
      applySpaceEvent({
        space_id: "space-1",
        kind: "document_updated",
        document_id: "doc-1",
        document: makeDoc({
          current_version_id: "ver-2",
          current_version_num: 2,
          updated_at: "2026-01-04T00:00:00Z",
        }),
        version: makeVersion({ id: "ver-2", version_num: 2, created_at: "2026-01-04T00:00:00Z" }),
      });
    });

    expect(screen.getByRole("alert").textContent).toContain("A newer large revision (v2) was published");

    // Entering edit mode must preserve the conflict state and keep the Done button disabled.
    rerender(<DocumentViewer spaceId="space-1" docId="doc-1" mode="edit" onNavigate={onNavigate} />);

    await waitFor(() => {
      expect(screen.getByRole("alert").textContent).toContain("A newer large revision (v2) was published");
    });
    const doneButton = screen.getByRole("button", { name: "Done" }) as HTMLButtonElement;
    expect(doneButton.disabled).toBe(true);
  });

  it("ignores another document's document_updated payload while still updating space metadata", async () => {
    const initial = makeDetail();
    apiMocks.getSpaceDocument.mockResolvedValue(initial);
    const onNavigate = vi.fn();

    render(<DocumentViewer spaceId="space-1" docId="doc-1" mode="view" onNavigate={onNavigate} />);

    await waitFor(() => {
      expect(screen.getByRole("heading", { name: "Architecture" })).toBeTruthy();
    });

    act(() => {
      applySpaceEvent({
        space_id: "space-1",
        kind: "document_updated",
        document_id: "doc-2",
        space: makeSpace({ id: "space-1", name: "Platform Knowledge", can_edit: true, can_delete: true }),
        document: makeDoc({ id: "doc-2", title: "Other Doc", current_version_id: "doc2-v2", current_version_num: 2 }),
        version: makeVersion({ id: "doc2-v2", document_id: "doc-2", version_num: 2 }),
        markdown: "# Other Doc Body",
      });
    });

    expect(screen.getByRole("heading", { name: "Architecture" })).toBeTruthy();
    expect(screen.getByTestId("editor-initial-markdown").textContent).toBe("# Architecture\n\nPublished body v1.");
    expect(screen.getByRole("button", { name: "Platform Knowledge" })).toBeTruthy();
  });

  it("renders a read-only Trash banner for deleted documents with Restore and admin-only Delete permanently", async () => {
    const trashed = makeDetail({
      document: makeDoc({
        deleted_at: "2026-01-05T12:00:00Z",
        deleted_by: "user-bob",
        deleted_by_name: "Bob",
      }),
      can_edit: true,
      can_delete: true,
    });
    apiMocks.getSpaceDocument.mockResolvedValue(trashed);
    apiMocks.restoreSpaceDocument.mockResolvedValue(makeDoc({ deleted_at: null }));
    apiMocks.deleteSpaceDocument.mockResolvedValue({ deleted: true });

    const onNavigate = vi.fn();
    const onDeleted = vi.fn();
    const onRestored = vi.fn();

    // Non-admin editor sees Trash banner & Restore, NOT Delete permanently, and cannot edit.
    const { rerender } = render(
      <DocumentViewer
        spaceId="space-1"
        docId="doc-1"
        mode="edit"
        showDeleted
        isAdmin={false}
        onNavigate={onNavigate}
        onDeleted={onDeleted}
        onRestored={onRestored}
      />,
    );

    const banner = await screen.findByRole("status");
    expect(banner.textContent).toContain("This page is in trash");
    expect(banner.textContent).toContain("Bob");
    expect(apiMocks.getSpaceDocument).toHaveBeenCalledWith("space-1", "doc-1", { includeDeleted: true });
    expect(screen.queryByLabelText("Mock markdown editor")).toBeNull();
    expect(screen.queryByRole("button", { name: "Edit" })).toBeNull();
    expect(screen.getByRole("button", { name: "Restore" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Delete permanently" })).toBeNull();

    // Restore invokes restoreSpaceDocument.
    fireEvent.click(screen.getByRole("button", { name: "Restore" }));
    await waitFor(() => {
      expect(apiMocks.restoreSpaceDocument).toHaveBeenCalledWith("space-1", "doc-1");
    });
    expect(onRestored).toHaveBeenCalled();

    // Admin sees Delete permanently and confirmation AlertDialog triggers permanent delete.
    rerender(
      <DocumentViewer
        spaceId="space-1"
        docId="doc-1"
        mode="view"
        showDeleted
        isAdmin
        onNavigate={onNavigate}
        onDeleted={onDeleted}
        onRestored={onRestored}
      />,
    );

    const permBtn = await screen.findByRole("button", { name: "Delete permanently" });
    fireEvent.click(permBtn);

    const dialogTitle = await screen.findByText(/Permanently delete/);
    expect(dialogTitle).toBeTruthy();

    const confirmButtons = screen.getAllByRole("button", { name: "Delete permanently" });
    fireEvent.click(confirmButtons[confirmButtons.length - 1]);

    await waitFor(() => {
      expect(apiMocks.deleteSpaceDocument).toHaveBeenCalledWith("space-1", "doc-1", { permanent: true });
    });
    expect(onDeleted).toHaveBeenCalled();
  });

  it("soft-deletes active documents via Move to trash and offers an Undo toast action", async () => {
    const initial = makeDetail({ can_edit: true, can_delete: true });
    apiMocks.getSpaceDocument.mockResolvedValue(initial);
    apiMocks.deleteSpaceDocument.mockResolvedValue({ deleted: true });
    apiMocks.restoreSpaceDocument.mockResolvedValue(makeDoc());

    const { toast } = await import("sonner");
    const onNavigate = vi.fn();
    const onDeleted = vi.fn();
    const onRestored = vi.fn();

    render(
      <DocumentViewer
        spaceId="space-1"
        docId="doc-1"
        mode="view"
        onNavigate={onNavigate}
        onDeleted={onDeleted}
        onRestored={onRestored}
      />,
    );

    const header = await screen.findByRole("banner");
    fireEvent.contextMenu(header, { clientX: 100, clientY: 20 });

    const moveToTrashItem = await screen.findByRole("menuitem", { name: "Move to trash" });
    fireEvent.click(moveToTrashItem);

    await waitFor(() => {
      expect(apiMocks.deleteSpaceDocument).toHaveBeenCalledWith("space-1", "doc-1");
    });
    expect(onDeleted).toHaveBeenCalled();
    expect(toast.success).toHaveBeenCalledWith(
      "Moved to trash",
      expect.objectContaining({
        description: "Architecture",
        action: expect.objectContaining({ label: "Undo" }),
      }),
    );

    // Clicking Undo restores the soft-deleted page.
    const toastOpts = vi.mocked(toast.success).mock.calls[0]?.[1] as { action?: { onClick?: () => void } };
    toastOpts?.action?.onClick?.();
    await waitFor(() => {
      expect(apiMocks.restoreSpaceDocument).toHaveBeenCalledWith("space-1", "doc-1");
    });
    expect(onRestored).toHaveBeenCalled();
  });

  it("applies live soft-delete and restore space_event frames directly without HTTP refetches", async () => {
    const initial = makeDetail({ can_edit: true, can_delete: true });
    apiMocks.getSpaceDocument.mockResolvedValue(initial);
    const onNavigate = vi.fn();

    render(<DocumentViewer spaceId="space-1" docId="doc-1" mode="view" showDeleted onNavigate={onNavigate} />);

    await waitFor(() => {
      expect(screen.getByRole("heading", { name: "Architecture" })).toBeTruthy();
    });
    expect(apiMocks.getSpaceDocument).toHaveBeenCalledTimes(1);

    // Live soft-delete frame immediately displays Trash banner without refetching HTTP.
    act(() => {
      applySpaceEvent({
        space_id: "space-1",
        kind: "document_deleted",
        document_id: "doc-1",
        document: makeDoc({
          deleted_at: "2026-01-06T12:00:00Z",
          deleted_by: "user-bob",
          deleted_by_name: "Bob",
        }),
      });
    });

    expect(screen.getByRole("status").textContent).toContain("This page is in trash");
    expect(apiMocks.getSpaceDocument).toHaveBeenCalledTimes(1);

    // Live restore frame immediately clears Trash banner without refetching HTTP.
    const restoredDoc = makeDoc({ updated_at: "2026-01-06T12:05:00Z" });
    delete restoredDoc.deleted_at;
    delete restoredDoc.deleted_by;
    delete restoredDoc.deleted_by_name;
    act(() => {
      applySpaceEvent({
        space_id: "space-1",
        kind: "document_updated",
        document_id: "doc-1",
        document: restoredDoc,
      });
    });

    expect(screen.queryByText(/This page is in trash/)).toBeNull();
    expect(apiMocks.getSpaceDocument).toHaveBeenCalledTimes(1);
  });

  it("uses thread-style switching: skeleton on cold load, keep-previous + top progress bar on warm switch, instant on cached revisit", async () => {
    let resolveDoc1!: (d: DocumentDetail) => void;
    let resolveDoc2!: (d: DocumentDetail) => void;
    const doc1Detail = makeDetail({
      document: makeDoc({ id: "doc-1", title: "First Doc" }),
      markdown_content: "# First Doc\n\nBody one.",
    });
    const doc2Detail = makeDetail({
      document: makeDoc({ id: "doc-2", title: "Second Doc" }),
      markdown_content: "# Second Doc\n\nBody two.",
    });

    apiMocks.getSpaceDocument.mockImplementation((_spaceId: string, id: string) => {
      if (id === "doc-1") {
        return new Promise<DocumentDetail>((resolve) => {
          resolveDoc1 = resolve;
        });
      }
      if (id === "doc-2") {
        return new Promise<DocumentDetail>((resolve) => {
          resolveDoc2 = resolve;
        });
      }
      return Promise.reject(new Error(`Unexpected doc ${id}`));
    });

    const onNavigate = vi.fn();
    const { rerender } = render(<DocumentViewer spaceId="space-1" docId="doc-1" mode="view" onNavigate={onNavigate} />);

    // Cold load: layout skeleton + single top progress bar, NO "Loading document…" spinner text.
    expect(screen.getAllByRole("progressbar", { name: "Loading document" })).toHaveLength(1);
    expect(screen.queryByText(/Loading document/i)).toBeNull();

    await act(async () => {
      resolveDoc1(doc1Detail);
    });
    expect(await screen.findByRole("heading", { name: "First Doc" })).toBeTruthy();
    expect(screen.queryByRole("progressbar")).toBeNull();

    // Warm switch to uncached doc-2: keeps First Doc visible with ONE top progress bar (no blank flash).
    rerender(<DocumentViewer spaceId="space-1" docId="doc-2" mode="view" onNavigate={onNavigate} />);
    expect(screen.getByRole("heading", { name: "First Doc" })).toBeTruthy();
    expect(screen.getAllByRole("progressbar", { name: "Loading document" })).toHaveLength(1);
    expect(screen.queryByText(/Loading document/i)).toBeNull();

    // Atomic swap once doc-2 resolves.
    await act(async () => {
      resolveDoc2(doc2Detail);
    });
    expect(await screen.findByRole("heading", { name: "Second Doc" })).toBeTruthy();
    expect(screen.queryByRole("progressbar")).toBeNull();

    // Cached revisit back to doc-1: swaps immediately with zero progress bar and zero skeleton.
    rerender(<DocumentViewer spaceId="space-1" docId="doc-1" mode="view" onNavigate={onNavigate} />);
    expect(screen.getByRole("heading", { name: "First Doc" })).toBeTruthy();
    expect(screen.queryByRole("progressbar")).toBeNull();
  });

  it("ignores stale responses when rapidly switching between uncached documents", async () => {
    let resolveDocB!: (d: DocumentDetail) => void;
    let resolveDocC!: (d: DocumentDetail) => void;
    const docA = makeDetail({ document: makeDoc({ id: "doc-a", title: "Doc A" }), markdown_content: "A" });
    const docB = makeDetail({ document: makeDoc({ id: "doc-b", title: "Doc B" }), markdown_content: "B" });
    const docC = makeDetail({ document: makeDoc({ id: "doc-c", title: "Doc C" }), markdown_content: "C" });

    apiMocks.getSpaceDocument.mockImplementation((_spaceId: string, id: string) => {
      if (id === "doc-a") return Promise.resolve(docA);
      if (id === "doc-b") {
        return new Promise<DocumentDetail>((resolve) => {
          resolveDocB = resolve;
        });
      }
      if (id === "doc-c") {
        return new Promise<DocumentDetail>((resolve) => {
          resolveDocC = resolve;
        });
      }
      return Promise.reject(new Error(`Unexpected doc ${id}`));
    });

    const onNavigate = vi.fn();
    const { rerender } = render(<DocumentViewer spaceId="space-1" docId="doc-a" mode="view" onNavigate={onNavigate} />);
    expect(await screen.findByRole("heading", { name: "Doc A" })).toBeTruthy();

    rerender(<DocumentViewer spaceId="space-1" docId="doc-b" mode="view" onNavigate={onNavigate} />);
    rerender(<DocumentViewer spaceId="space-1" docId="doc-c" mode="view" onNavigate={onNavigate} />);

    // Fast doc-c settles first, then slow doc-b arrives late and must be ignored.
    await act(async () => {
      resolveDocC(docC);
    });
    expect(await screen.findByRole("heading", { name: "Doc C" })).toBeTruthy();
    expect(screen.queryByRole("progressbar")).toBeNull();

    await act(async () => {
      resolveDocB(docB);
    });
    expect(screen.getByRole("heading", { name: "Doc C" })).toBeTruthy();
  });

  it("invalidates cache and awaits in-flight flushed draft before re-hydrating on rapid A -> B -> A switch", async () => {
    const docAInitial = makeDetail({
      document: makeDoc({ id: "doc-a", title: "Doc A" }),
      markdown_content: "# Doc A\n\nOriginal published body.",
      draft: null,
    });
    const docAWithFlushedDraft = makeDetail({
      document: makeDoc({ id: "doc-a", title: "Doc A" }),
      markdown_content: "# Doc A\n\nOriginal published body.",
      draft: {
        document_id: "doc-a",
        user_id: "user-alice",
        title: "Doc A",
        content: "# Doc A\n\nFlushed dirty edit.",
        base_version_num: 1,
        updated_at: "2026-01-03T00:00:00Z",
      },
    });
    const docB = makeDetail({
      document: makeDoc({ id: "doc-b", title: "Doc B" }),
      markdown_content: "# Doc B\n\nBody B.",
    });

    let resolveFlush!: (draft: SpaceDocumentDraft) => void;
    let docAFetchCount = 0;
    apiMocks.getSpaceDocument.mockImplementation((_spaceId: string, id: string) => {
      if (id === "doc-a") {
        docAFetchCount += 1;
        return Promise.resolve(docAFetchCount === 1 ? docAInitial : docAWithFlushedDraft);
      }
      if (id === "doc-b") {
        return Promise.resolve(docB);
      }
      return Promise.reject(new Error(`Unexpected doc ${id}`));
    });
    apiMocks.saveSpaceDocumentDraft.mockImplementation(
      () =>
        new Promise<SpaceDocumentDraft>((resolve) => {
          resolveFlush = resolve;
        }),
    );

    const onNavigate = vi.fn();
    const { rerender } = render(<DocumentViewer spaceId="space-1" docId="doc-a" mode="edit" onNavigate={onNavigate} />);

    // 1. Edit Doc A inside the debounce window (dirty, not yet autosaved).
    const editor = await screen.findByLabelText<HTMLTextAreaElement>("Mock markdown editor");
    fireEvent.change(editor, { target: { value: "# Doc A\n\nFlushed dirty edit." } });
    expect(apiMocks.saveSpaceDocumentDraft).not.toHaveBeenCalled();

    // 2. Switch A -> B: cleanup starts flushing Doc A's dirty draft and invalidates Doc A's cache.
    rerender(<DocumentViewer spaceId="space-1" docId="doc-b" mode="view" onNavigate={onNavigate} />);
    await waitFor(() => {
      expect(apiMocks.saveSpaceDocumentDraft).toHaveBeenCalledTimes(1);
    });
    expect(await screen.findByRole("heading", { name: "Doc B" })).toBeTruthy();

    // 3. Switch immediately back B -> A while Doc A's flush is STILL in flight.
    rerender(<DocumentViewer spaceId="space-1" docId="doc-a" mode="edit" onNavigate={onNavigate} />);
    // Must NOT hydrate pre-flush cached content or fetch Doc A before the flush settles!
    expect(docAFetchCount).toBe(1);
    expect(screen.getByRole("heading", { name: "Doc B" })).toBeTruthy();
    expect(screen.getAllByRole("progressbar", { name: "Loading document" })).toHaveLength(1);

    // 4. Once the flush settles, Doc A fetches fresh server state with the persisted draft and hydrates it.
    await act(async () => {
      resolveFlush(docAWithFlushedDraft.draft!);
    });
    await waitFor(() => {
      expect(docAFetchCount).toBe(2);
    });
    await waitFor(() => {
      expect(screen.getByTestId("editor-initial-markdown").textContent).toBe("# Doc A\n\nFlushed dirty edit.");
    });
  });

  it("fades overflowing metadata labels in the document actions menu instead of truncating", async () => {
    apiMocks.getSpaceDocument.mockResolvedValue(
      makeDetail({
        document: makeDoc({
          updated_by_name: "Alice Example",
          status: "failed",
          status_message: "A very long indexing error message that would overflow the menu width",
        }),
      }),
    );

    render(<DocumentViewer spaceId="space-1" docId="doc-1" mode="view" onNavigate={vi.fn()} />);

    const header = await screen.findByRole("banner");
    fireEvent.contextMenu(header, { clientX: 100, clientY: 20 });

    for (const text of [/Edited /, /^v1 /, /very long indexing error/]) {
      const label = await screen.findByText(text);
      expect(label.className).not.toContain("truncate");
      expect(label.className).toContain("overflow-hidden");
      expect(label.className).toContain("whitespace-nowrap");
    }
  });

  it("renders MobileShellHeaderLeading inside its header for mobile drawer access and macOS collapsed inset", async () => {
    apiMocks.getSpaceDocument.mockResolvedValue(makeDetail());
    const openDrawer = vi.fn();

    const { container } = render(
      <MobileShellContext.Provider value={{ openDrawer, collapsedTrafficInset: true }}>
        <DocumentViewer spaceId="space-1" docId="doc-1" mode="view" onNavigate={vi.fn()} />
      </MobileShellContext.Provider>,
    );

    await screen.findByRole("heading", { name: "Architecture" });
    const spacer = container.querySelector("[data-traffic-inset]");
    expect(spacer?.className).toContain("pl-[36px]");
    fireEvent.click(screen.getByRole("button", { name: "Open sidebar" }));
    expect(openDrawer).toHaveBeenCalledTimes(1);
  });
});
