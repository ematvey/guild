// @vitest-environment happy-dom

import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { SpaceDocument, SpaceSummary } from "../../lib/api/spaces";
import { SpaceSidebar, type SpaceSidebarProps } from "./SpaceSidebar";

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
    can_manage: true,
    document_count: 1,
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
    title: "Active Guide",
    filename: "active-guide.md",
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

describe("SpaceSidebar trash & deleted documents", () => {
  afterEach(() => {
    cleanup();
  });

  const activeDoc = makeDoc({ id: "doc-active", title: "Active Guide", filename: "active-guide.md" });
  const deletedDoc = makeDoc({
    id: "doc-trashed",
    title: "Old Runbook",
    filename: "old-runbook.md",
    deleted_at: "2026-01-05T10:00:00Z",
    deleted_by: "user-bob",
    deleted_by_name: "Bob",
  });

  function renderSidebar(opts: {
    showDeleted?: boolean;
    isAdmin?: boolean;
    canEdit?: boolean;
    canPermanentlyDelete?: boolean;
    onRestoreDocument?: (doc: SpaceDocument) => void;
    onPermanentDeleteDocument?: (doc: SpaceDocument) => void;
    onNavigate?: SpaceSidebarProps["onNavigate"];
  }) {
    const docs = [activeDoc, deletedDoc];
    const space = makeSpace({
      can_edit: opts.canEdit ?? true,
      can_permanently_delete: opts.canPermanentlyDelete ?? false,
    });
    return render(
      <SpaceSidebar
        space={space}
        folders={[]}
        documents={docs}
        selectedFolderId={null}
        selectedDocId={null}
        hasOpenDoc={false}
        collapsed={false}
        onToggleCollapsed={vi.fn()}
        expandedFolders={{}}
        onToggleFolderExpanded={vi.fn()}
        onEnsureFolderExpanded={vi.fn()}
        filterText=""
        onFilterTextChange={vi.fn()}
        debouncedFilter=""
        inSpaceHits={null}
        inSpaceSearching={false}
        childrenFolders={() => []}
        childrenDocs={(fid) => docs.filter((d) => (d.folder_id ?? null) === fid)}
        uploadProgress={null}
        creatingPage={false}
        onNavigate={opts.onNavigate ?? vi.fn()}
        onCreateInstantPage={vi.fn()}
        onTriggerUploadFiles={vi.fn()}
        onTriggerUploadFolder={vi.fn()}
        onOpenNewFolder={vi.fn()}
        onRenameFolder={vi.fn()}
        onDeleteFolder={vi.fn()}
        onMoveDocument={vi.fn()}
        onDeleteDocument={vi.fn()}
        showDeleted={opts.showDeleted ?? false}
        onToggleShowDeleted={vi.fn()}
        isAdmin={opts.isAdmin ?? false}
        onRestoreDocument={opts.onRestoreDocument ?? vi.fn()}
        onPermanentDeleteDocument={opts.onPermanentDeleteDocument ?? vi.fn()}
      />,
    );
  }

  it("hides deleted documents by default and excludes them from the active tree", () => {
    renderSidebar({ showDeleted: false });

    expect(screen.getByRole("button", { name: "Active Guide" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Old Runbook" })).toBeNull();
    expect(screen.queryByRole("region", { name: "Deleted pages" })).toBeNull();
  });

  it("shows deleted documents in the Deleted section when showDeleted is true, with Restore for editors and no permanent delete for non-admins", async () => {
    const onRestoreDocument = vi.fn();
    const onPermanentDeleteDocument = vi.fn();
    const onNavigate = vi.fn();

    renderSidebar({
      showDeleted: true,
      isAdmin: false,
      canEdit: true,
      canPermanentlyDelete: false,
      onRestoreDocument,
      onPermanentDeleteDocument,
      onNavigate,
    });

    const deletedRegion = screen.getByRole("region", { name: "Deleted pages" });
    expect(deletedRegion.textContent).toContain("Old Runbook");
    // Deleted doc appears only once (inside the Deleted section, not duplicated in the active tree).
    expect(screen.getAllByRole("button", { name: "Old Runbook" })).toHaveLength(1);

    // Clicking opens the deleted document read-only with showDeleted preserved.
    fireEvent.click(screen.getByRole("button", { name: "Old Runbook" }));
    expect(onNavigate).toHaveBeenCalledWith({
      spaceId: "space-1",
      docId: "doc-trashed",
      folderId: null,
      showDeleted: true,
    });

    // Right-click context menu on deleted doc shows Restore for editors, but NOT Delete permanently for non-admins.
    const rowButton = screen.getByRole("button", { name: "Old Runbook" });
    fireEvent.contextMenu(rowButton.parentElement!, { clientX: 50, clientY: 50 });

    const restoreItem = await screen.findByRole("menuitem", { name: "Restore" });
    expect(restoreItem).toBeTruthy();
    expect(screen.queryByRole("menuitem", { name: "Delete permanently" })).toBeNull();

    fireEvent.click(restoreItem);
    expect(onRestoreDocument).toHaveBeenCalledWith(deletedDoc);
  });

  it("shows Delete permanently in the deleted doc menu ONLY for admins", async () => {
    const onPermanentDeleteDocument = vi.fn();

    renderSidebar({
      showDeleted: true,
      isAdmin: true,
      canEdit: true,
      onPermanentDeleteDocument,
    });

    const rowButton = screen.getByRole("button", { name: "Old Runbook" });
    fireEvent.contextMenu(rowButton.parentElement!, { clientX: 50, clientY: 50 });

    expect(await screen.findByRole("menuitem", { name: "Restore" })).toBeTruthy();
    const permDeleteItem = await screen.findByRole("menuitem", { name: "Delete permanently" });
    expect(permDeleteItem).toBeTruthy();

    fireEvent.click(permDeleteItem);
    expect(onPermanentDeleteDocument).toHaveBeenCalledWith(deletedDoc);
  });

  it("mounts embedded inside ThreadSidebar without a second aside, resize handle, or back arrow, using a clickable Spaces breadcrumb", () => {
    const onBack = vi.fn();
    const { container } = render(
      <SpaceSidebar
        embedded
        space={makeSpace()}
        folders={[]}
        documents={[activeDoc]}
        selectedFolderId={null}
        selectedDocId={null}
        hasOpenDoc={false}
        collapsed={false}
        onToggleCollapsed={vi.fn()}
        expandedFolders={{}}
        onToggleFolderExpanded={vi.fn()}
        onEnsureFolderExpanded={vi.fn()}
        filterText=""
        onFilterTextChange={vi.fn()}
        debouncedFilter=""
        inSpaceHits={null}
        inSpaceSearching={false}
        childrenFolders={() => []}
        childrenDocs={(fid) => (fid === null ? [activeDoc] : [])}
        uploadProgress={null}
        creatingPage={false}
        onBack={onBack}
        onNavigate={vi.fn()}
        onCreateInstantPage={vi.fn()}
        onTriggerUploadFiles={vi.fn()}
        onTriggerUploadFolder={vi.fn()}
        onOpenNewFolder={vi.fn()}
        onRenameFolder={vi.fn()}
        onDeleteFolder={vi.fn()}
        onMoveDocument={vi.fn()}
        onDeleteDocument={vi.fn()}
      />,
    );

    expect(container.querySelector("aside")).toBeNull();
    expect(screen.queryByRole("separator")).toBeNull();
    expect(screen.queryByRole("button", { name: "Back to all spaces" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Hide space tree" })).toBeNull();

    const spacesBreadcrumb = screen.getByRole("button", { name: "Spaces" });
    fireEvent.click(spacesBreadcrumb);
    expect(onBack).toHaveBeenCalledTimes(1);

    expect(screen.getByRole("button", { name: "Engineering Docs" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Active Guide" })).toBeTruthy();
  });

  it("keeps folder, document, and deleted-document row actions touch-accessible via pointer-coarse classes", () => {
    const folder = {
      id: "folder-1",
      org_id: "org-1",
      space_id: "space-1",
      parent_id: null,
      name: "Runbooks",
      sort_order: 10,
      created_by: "user-alice",
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-02T00:00:00Z",
    };
    const docs = [activeDoc, deletedDoc];
    render(
      <SpaceSidebar
        space={makeSpace({ can_edit: true })}
        folders={[folder]}
        documents={docs}
        selectedFolderId={null}
        selectedDocId={null}
        hasOpenDoc={false}
        collapsed={false}
        onToggleCollapsed={vi.fn()}
        expandedFolders={{}}
        onToggleFolderExpanded={vi.fn()}
        onEnsureFolderExpanded={vi.fn()}
        filterText=""
        onFilterTextChange={vi.fn()}
        debouncedFilter=""
        inSpaceHits={null}
        inSpaceSearching={false}
        childrenFolders={(pid) => (pid === null ? [folder] : [])}
        childrenDocs={(fid) => docs.filter((d) => (d.folder_id ?? null) === fid)}
        uploadProgress={null}
        creatingPage={false}
        onNavigate={vi.fn()}
        onCreateInstantPage={vi.fn()}
        onTriggerUploadFiles={vi.fn()}
        onTriggerUploadFolder={vi.fn()}
        onOpenNewFolder={vi.fn()}
        onRenameFolder={vi.fn()}
        onDeleteFolder={vi.fn()}
        onMoveDocument={vi.fn()}
        onDeleteDocument={vi.fn()}
        showDeleted
        onToggleShowDeleted={vi.fn()}
        isAdmin
        onRestoreDocument={vi.fn()}
        onPermanentDeleteDocument={vi.fn()}
      />,
    );

    const folderActionContainer = screen.getByRole("button", { name: "Add to Runbooks" }).parentElement;
    const docActionContainer = screen.getByRole("button", { name: "Actions for Active Guide" }).parentElement;
    const deletedDocActionContainer = screen.getByRole("button", {
      name: "Deleted actions for Old Runbook",
    }).parentElement;

    for (const el of [folderActionContainer, docActionContainer, deletedDocActionContainer]) {
      expect(el?.className).toContain("pointer-coarse:pointer-events-auto");
      expect(el?.className).toContain("pointer-coarse:opacity-100");
    }
  });
});
