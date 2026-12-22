// @vitest-environment happy-dom

import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type {
  DocumentDetail,
  SpaceDetail,
  SpaceDocument,
  SpaceDocumentVersion,
  SpaceSummary,
} from "../../lib/api/spaces";
import { ApiError } from "../../lib/api/request";
import { resetSessionState } from "../../lib/session-reset";
import {
  getCachedDocumentDetail,
  getCachedDocumentDetailById,
  getCachedSpaceWorkspace,
  setCachedDocumentDetail,
} from "./spaces-store";

const apiMocks = vi.hoisted(() => ({
  getSpace: vi.fn(),
  getSpaceDocument: vi.fn(),
  getSpaceDocumentByID: vi.fn(),
  getSpaceDocumentMarkdown: vi.fn(),
  createSpaceMarkdown: vi.fn(),
  uploadSpaceDocument: vi.fn(),
}));

vi.mock("../../lib/api/spaces", () => ({
  createSpace: vi.fn(),
  createSpaceFolder: vi.fn(),
  createSpaceMarkdown: apiMocks.createSpaceMarkdown,
  deleteSpace: vi.fn(),
  deleteSpaceDocument: vi.fn(),
  deleteSpaceFolder: vi.fn(),
  discardSpaceDocumentDraft: vi.fn(),
  downloadSpaceOriginal: vi.fn(),
  fetchSpaceOriginalBlob: vi.fn(),
  getSpace: apiMocks.getSpace,
  getSpaceDocument: apiMocks.getSpaceDocument,
  getSpaceDocumentByID: apiMocks.getSpaceDocumentByID,
  getSpaceDocumentMarkdown: apiMocks.getSpaceDocumentMarkdown,
  getSpacePolicy: vi.fn(),
  listSpaceDocumentChunks: vi.fn(),
  listSpaceDocumentChunksByID: vi.fn(),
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
  uploadSpaceDocument: apiMocks.uploadSpaceDocument,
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

import { SpaceDocumentPreview } from "./SpaceDocumentPreview";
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

  it("drops late space and document prefetch cache writes after session reset", async () => {
    const docA = makeDoc("space-secret", "doc-secret", "Account A Secret");
    const wsA = makeWorkspace("space-secret", "Account A Space", docA);
    const detailA = makeDocDetail("Account A Space", docA, "Private body");

    let resolveWs!: (ws: SpaceDetail) => void;
    let resolveDoc!: (doc: DocumentDetail) => void;
    apiMocks.getSpace.mockImplementation(
      () =>
        new Promise<SpaceDetail>((resolve) => {
          resolveWs = resolve;
        }),
    );
    apiMocks.getSpaceDocument.mockImplementation(
      () =>
        new Promise<DocumentDetail>((resolve) => {
          resolveDoc = resolve;
        }),
    );

    const { unmount } = render(<SpaceWorkspace spaceId="space-secret" docId="doc-secret" onNavigate={vi.fn()} />);

    // User signs out while both getSpace and the parallel doc prefetch are still in flight.
    unmount();
    act(() => {
      resetSessionState();
    });

    await act(async () => {
      resolveDoc(detailA);
      resolveWs(wsA);
    });

    // Neither workspace nor prefetched document may populate caches for the next session.
    expect(getCachedSpaceWorkspace("space-secret", false)).toBeNull();
    expect(getCachedDocumentDetail("space-secret", "doc-secret", false)).toBeNull();
  });

  it("freezes workspace mutations while navigating during a warm space switch", async () => {
    const docA = makeDoc("space-a", "doc-a", "Alpha Spec");
    const docB = makeDoc("space-b", "doc-b", "Beta Spec");
    const wsA = makeWorkspace("space-a", "Alpha Space", docA);
    const wsB = makeWorkspace("space-b", "Beta Space", docB);

    let resolveWsB!: (ws: SpaceDetail) => void;
    apiMocks.getSpace.mockImplementation((id: string) => {
      if (id === "space-a") return Promise.resolve(wsA);
      if (id === "space-b") {
        return new Promise<SpaceDetail>((resolve) => {
          resolveWsB = resolve;
        });
      }
      return Promise.reject(new Error(`Unexpected space ${id}`));
    });

    const onNavigate = vi.fn();
    const { rerender, container } = render(<SpaceWorkspace spaceId="space-a" onNavigate={onNavigate} />);

    // Space A overview is editable when settled.
    expect(await screen.findByRole("heading", { name: "Alpha Space" })).toBeTruthy();
    expect(screen.getAllByRole("button", { name: "New page" }).length).toBeGreaterThan(0);

    // Begin warm switch to uncached Space B: Alpha stays visible, but all edit/create/drop mutations are frozen.
    rerender(<SpaceWorkspace spaceId="space-b" onNavigate={onNavigate} />);
    expect(screen.getByRole("heading", { name: "Alpha Space" })).toBeTruthy();
    expect(screen.getByRole("progressbar", { name: "Loading space" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "New page" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Upload" })).toBeNull();
    expect(screen.queryByRole("button", { name: "New folder" })).toBeNull();

    // External file drop during warm switch must not upload into Space B.
    const file = new File(["hello"], "note.md", { type: "text/markdown" });
    fireEvent.drop(container.firstElementChild!, {
      dataTransfer: {
        types: ["Files"],
        files: [file],
        items: [],
      },
    });
    expect(apiMocks.uploadSpaceDocument).not.toHaveBeenCalled();
    expect(apiMocks.createSpaceMarkdown).not.toHaveBeenCalled();

    // Clicking a retained Space A doc navigates with Alpha's spaceId (displayedSpaceId), never Space B's.
    fireEvent.click(screen.getAllByRole("button", { name: /Alpha Spec/i })[0]!);
    expect(onNavigate).toHaveBeenCalledWith({ spaceId: "space-a", docId: "doc-a", folderId: null });

    // Once Space B lands, mutations unlock for Space B.
    await act(async () => {
      resolveWsB(wsB);
    });
    expect(await screen.findByRole("heading", { name: "Beta Space" })).toBeTruthy();
    expect(screen.getAllByRole("button", { name: "New page" }).length).toBeGreaterThan(0);
  });

  it("clears cached SpaceDocumentPreview and evicts cache on authoritative 403/404, while keeping cache on 5xx", async () => {
    const doc = makeDoc("space-1", "doc-cited", "Cited Architecture");
    const detail = makeDocDetail("Engineering", doc, "Cached cited body.");
    setCachedDocumentDetail("space-1", "doc-cited", false, detail);

    // Transient 500 error retains the cached preview.
    apiMocks.getSpaceDocumentByID.mockRejectedValueOnce(new ApiError("internal", "Temporary error", 500));
    const { unmount } = render(<SpaceDocumentPreview docId="doc-cited" />);
    expect(screen.getByRole("heading", { name: "Cited Architecture" })).toBeTruthy();
    await waitFor(() => {
      expect(apiMocks.getSpaceDocumentByID).toHaveBeenCalledTimes(1);
    });
    expect(screen.getByRole("heading", { name: "Cited Architecture" })).toBeTruthy();
    expect(getCachedDocumentDetailById("doc-cited")).not.toBeNull();
    unmount();

    // Authoritative 403 clears the cached preview and evicts the cached entry.
    apiMocks.getSpaceDocumentByID.mockRejectedValueOnce(new ApiError("forbidden", "Access revoked", 403));
    render(<SpaceDocumentPreview docId="doc-cited" />);
    expect(await screen.findByText("Unable to preview document")).toBeTruthy();
    expect(screen.getByText("Access revoked")).toBeTruthy();
    expect(screen.queryByRole("heading", { name: "Cited Architecture" })).toBeNull();
    expect(getCachedDocumentDetailById("doc-cited")).toBeNull();
  });
});
