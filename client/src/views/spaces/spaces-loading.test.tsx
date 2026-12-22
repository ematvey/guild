// @vitest-environment happy-dom

import { act, cleanup, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type {
  DocumentDetail,
  SpaceDetail,
  SpaceDocument,
  SpaceDocumentVersion,
  SpaceSummary,
} from "../../lib/api/spaces";
import { resetSessionState } from "../../lib/session-reset";

const apiMocks = vi.hoisted(() => ({
  getSpace: vi.fn(),
  getSpaceDocument: vi.fn(),
  getSpaceDocumentMarkdown: vi.fn(),
}));

vi.mock("../../lib/api/spaces", () => ({
  createSpace: vi.fn(),
  createSpaceFolder: vi.fn(),
  createSpaceMarkdown: vi.fn(),
  deleteSpace: vi.fn(),
  deleteSpaceDocument: vi.fn(),
  deleteSpaceFolder: vi.fn(),
  discardSpaceDocumentDraft: vi.fn(),
  downloadSpaceOriginal: vi.fn(),
  fetchSpaceOriginalBlob: vi.fn(),
  getSpace: apiMocks.getSpace,
  getSpaceDocument: apiMocks.getSpaceDocument,
  getSpaceDocumentMarkdown: apiMocks.getSpaceDocumentMarkdown,
  getSpacePolicy: vi.fn(),
  listSpaceDocumentChunks: vi.fn(),
  listSpaces: vi.fn(),
  reindexSpaceDocument: vi.fn(),
  reorderSpaceTreeItem: vi.fn(),
  replaceSpaceDocument: vi.fn(),
  restoreSpace: vi.fn(),
  restoreSpaceDocument: vi.fn(),
  restoreSpaceDocumentVersion: vi.fn(),
  saveSpaceDocumentDraft: vi.fn(),
  saveSpaceMarkdown: vi.fn(),
  searchSpaces: vi.fn(),
  updateSpace: vi.fn(),
  updateSpaceDocument: vi.fn(),
  updateSpaceFolder: vi.fn(),
  uploadSpaceDocument: vi.fn(),
}));

vi.mock("./editor/RichMarkdownEditor", () => ({
  default: ({ initialMarkdown }: { initialMarkdown: string }) => (
    <div data-testid="mock-markdown-body">{initialMarkdown}</div>
  ),
}));

vi.mock("sonner", () => ({
  toast: {
    success: vi.fn(),
    error: vi.fn(),
  },
}));

import { SpaceWorkspace } from "./SpacesPage";

function makeSpace(id: string, name: string): SpaceSummary {
  return {
    id,
    org_id: "org-1",
    owner_user_id: "user-alice",
    owner_label: "Alice",
    name,
    description: "",
    visibility: "org",
    access_level: "owner",
    can_edit: true,
    can_delete: true,
    can_manage: true,
    document_count: 1,
    indexing_count: 0,
    failed_count: 0,
    total_size_bytes: 512,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-02T00:00:00Z",
  };
}

function makeDoc(spaceId: string, id: string, title: string): SpaceDocument {
  return {
    id,
    org_id: "org-1",
    space_id: spaceId,
    folder_id: null,
    title,
    filename: `${id}.md`,
    content_type: "text/markdown",
    file_ext: ".md",
    is_markdown: true,
    current_version_id: `ver-${id}`,
    current_version_num: 1,
    size_bytes: 256,
    sha256: "abc123",
    status: "ready",
    status_message: "",
    chunk_count: 1,
    page_count: 1,
    embedding_model: "text-embedding-3-small",
    embedding_dims: 1536,
    sort_order: 10,
    created_by: "user-alice",
    updated_by: "user-alice",
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-02T00:00:00Z",
  };
}

function makeVersion(spaceId: string, docId: string): SpaceDocumentVersion {
  return {
    id: `ver-${docId}`,
    org_id: "org-1",
    space_id: spaceId,
    document_id: docId,
    version_num: 1,
    filename: `${docId}.md`,
    content_type: "text/markdown",
    size_bytes: 256,
    sha256: "abc123",
    original_s3_key: `spaces/org-1/${spaceId}/${docId}/v1.md`,
    markdown_s3_key: `spaces/org-1/${spaceId}/${docId}/v1.md`,
    note: "Initial",
    created_by: "user-alice",
    created_by_name: "Alice",
    created_at: "2026-01-01T00:00:00Z",
  };
}

function makeWorkspace(spaceId: string, name: string, doc: SpaceDocument): SpaceDetail {
  return {
    space: makeSpace(spaceId, name),
    folders: [],
    documents: [doc],
  };
}

function makeDocDetail(spaceName: string, doc: SpaceDocument, body: string): DocumentDetail {
  return {
    document: doc,
    space_name: spaceName,
    can_edit: true,
    can_delete: true,
    versions: [makeVersion(doc.space_id, doc.id)],
    markdown_content: body,
    chunks_preview: [],
    backlinks: [],
    draft: null,
  };
}

describe("SpaceWorkspace loading UX (thread-consistent transitions)", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    act(() => {
      resetSessionState();
    });
  });

  afterEach(() => {
    cleanup();
  });

  it("switches spaces with a single progress band, zero duplicate document spinners, and instant cached revisits", async () => {
    const docA = makeDoc("space-a", "doc-a", "Alpha Spec");
    const docB = makeDoc("space-b", "doc-b", "Beta Runbook");
    const wsA = makeWorkspace("space-a", "Alpha Space", docA);
    const wsB = makeWorkspace("space-b", "Beta Space", docB);
    const detailA = makeDocDetail("Alpha Space", docA, "Alpha body");
    const detailB = makeDocDetail("Beta Space", docB, "Beta body");

    let resolveWsA!: (ws: SpaceDetail) => void;
    let resolveDocA!: (doc: DocumentDetail) => void;
    let resolveWsB!: (ws: SpaceDetail) => void;
    let resolveDocB!: (doc: DocumentDetail) => void;

    apiMocks.getSpace.mockImplementation((spaceId: string) => {
      if (spaceId === "space-a") {
        return new Promise<SpaceDetail>((resolve) => {
          resolveWsA = resolve;
        });
      }
      if (spaceId === "space-b") {
        return new Promise<SpaceDetail>((resolve) => {
          resolveWsB = resolve;
        });
      }
      return Promise.reject(new Error(`Unexpected space ${spaceId}`));
    });

    apiMocks.getSpaceDocument.mockImplementation((_spaceId: string, docId: string) => {
      if (docId === "doc-a") {
        return new Promise<DocumentDetail>((resolve) => {
          resolveDocA = resolve;
        });
      }
      if (docId === "doc-b") {
        return new Promise<DocumentDetail>((resolve) => {
          resolveDocB = resolve;
        });
      }
      return Promise.reject(new Error(`Unexpected doc ${docId}`));
    });

    const onNavigate = vi.fn();
    const { rerender, unmount } = render(<SpaceWorkspace spaceId="space-a" docId="doc-a" onNavigate={onNavigate} />);

    // 1. Cold deep link into Space A + Doc A: ONE progress bar + skeleton, no "Loading space…"/"Loading document…" spinners.
    expect(screen.getAllByRole("progressbar")).toHaveLength(1);
    expect(screen.getByRole("progressbar", { name: "Loading space" })).toBeTruthy();
    expect(screen.queryByText(/Loading space/i)).toBeNull();
    expect(screen.queryByText(/Loading document/i)).toBeNull();

    // Both Space A and Doc A are fetched in parallel; resolving both swaps atomically straight to Alpha Spec.
    await act(async () => {
      resolveWsA(wsA);
      resolveDocA(detailA);
    });

    expect(await screen.findByRole("heading", { name: "Alpha Spec" })).toBeTruthy();
    expect(screen.getByTestId("mock-markdown-body").textContent).toBe("Alpha body");
    expect(screen.queryByRole("progressbar")).toBeNull();

    // 2. Warm switch from Space A + Doc A -> uncached Space B + Doc B:
    //    Keeps Alpha Space + Alpha Spec visible, shows EXACTLY ONE progress bar (no competing DocumentViewer indicator).
    rerender(<SpaceWorkspace spaceId="space-b" docId="doc-b" onNavigate={onNavigate} />);

    expect(screen.getByRole("heading", { name: "Alpha Spec" })).toBeTruthy();
    expect(screen.getAllByRole("progressbar")).toHaveLength(1);
    expect(screen.getByRole("progressbar", { name: "Loading space" })).toBeTruthy();
    expect(screen.queryByRole("progressbar", { name: "Loading document" })).toBeNull();
    expect(screen.queryByText(/Loading space/i)).toBeNull();
    expect(screen.queryByText(/Loading document/i)).toBeNull();

    // Even when Space B lands first while Doc B is still in flight, Alpha stays steady with one progress bar until Doc B lands.
    await act(async () => {
      resolveWsB(wsB);
    });
    expect(screen.getByRole("heading", { name: "Alpha Spec" })).toBeTruthy();
    expect(screen.getAllByRole("progressbar")).toHaveLength(1);

    // Once Doc B resolves too, ONE atomic swap displays Beta Space + Beta Runbook with zero second loading state.
    await act(async () => {
      resolveDocB(detailB);
    });
    expect(await screen.findByRole("heading", { name: "Beta Runbook" })).toBeTruthy();
    expect(screen.getByTestId("mock-markdown-body").textContent).toBe("Beta body");
    expect(screen.queryByRole("progressbar")).toBeNull();

    // 3. Cached switch back to Space A + Doc A: swaps immediately with zero progress bar and zero skeleton.
    rerender(<SpaceWorkspace spaceId="space-a" docId="doc-a" onNavigate={onNavigate} />);
    expect(screen.getByRole("heading", { name: "Alpha Spec" })).toBeTruthy();
    expect(screen.getByTestId("mock-markdown-body").textContent).toBe("Alpha body");
    expect(screen.queryByRole("progressbar")).toBeNull();

    // 4. Unmounting (e.g., visiting /spaces index) and remounting Space A renders synchronously from cache.
    unmount();
    render(<SpaceWorkspace spaceId="space-a" docId="doc-a" onNavigate={onNavigate} />);
    expect(screen.getByRole("heading", { name: "Alpha Spec" })).toBeTruthy();
    expect(screen.queryByRole("progressbar")).toBeNull();
  });
});
