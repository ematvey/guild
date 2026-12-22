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
  saveSpaceDocumentDraft: vi.fn(),
  discardSpaceDocumentDraft: vi.fn(),
  saveSpaceMarkdown: vi.fn(),
  updateSpaceDocument: vi.fn(),
}));

vi.mock("../../lib/api/spaces", () => ({
  deleteSpaceDocument: vi.fn(),
  discardSpaceDocumentDraft: apiMocks.discardSpaceDocumentDraft,
  downloadSpaceOriginal: vi.fn(),
  fetchSpaceOriginalBlob: vi.fn(),
  getSpaceDocument: apiMocks.getSpaceDocument,
  getSpaceDocumentMarkdown: vi.fn(),
  listSpaceDocumentChunks: vi.fn(),
  reindexSpaceDocument: vi.fn(),
  replaceSpaceDocument: vi.fn(),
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
});
