// @vitest-environment happy-dom

import { act, renderHook } from "@testing-library/react";
import { beforeEach, describe, expect, it } from "vitest";
import type { LibrarySummary } from "@guild/wire/rest";
import { resetSessionState } from "../../lib/session-reset";
import {
  applyLibraryEvent,
  applyLibraryList,
  setCanCreateLibraries,
  useLibraries,
  useLibraryEventVersion,
} from "./libraries-store";

function makeLibrary(overrides: Partial<LibrarySummary> = {}): LibrarySummary {
  return {
    id: "lib-1",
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

describe("libraries-store", () => {
  beforeEach(() => {
    act(() => {
      resetSessionState();
    });
  });

  it("starts unready with canCreate false and updates when applyLibraryList is called", () => {
    const { result } = renderHook(() => useLibraries());
    expect(result.current).toEqual({ libraries: [], ready: false, canCreate: false });

    const libA = makeLibrary({ id: "lib-a", name: "Alpha" });
    const libB = makeLibrary({ id: "lib-b", name: "Beta" });

    act(() => {
      applyLibraryList([libA, libB], true);
    });

    expect(result.current.ready).toBe(true);
    expect(result.current.canCreate).toBe(true);
    expect(result.current.libraries).toEqual([libA, libB]);

    // Omitting canCreate preserves previous permission.
    act(() => {
      applyLibraryList([libA]);
    });
    expect(result.current.canCreate).toBe(true);

    // Explicit false updates permission.
    act(() => {
      applyLibraryList([libA], false);
    });
    expect(result.current.canCreate).toBe(false);

    // HTTP fallback setter updates permission independently.
    act(() => {
      setCanCreateLibraries(true);
    });
    expect(result.current.canCreate).toBe(true);
  });

  it("bumps scoped and global event versions on applyLibraryEvent", () => {
    const { result: globalHook } = renderHook(() => useLibraryEventVersion());
    const { result: libAHook } = renderHook(() => useLibraryEventVersion("lib-a"));
    const { result: libBHook } = renderHook(() => useLibraryEventVersion("lib-b"));

    expect(globalHook.current).toBe(0);
    expect(libAHook.current).toBe(0);
    expect(libBHook.current).toBe(0);

    act(() => {
      applyLibraryEvent({
        library_id: "lib-a",
        kind: "document_updated",
        document_id: "doc-1",
        status: "ready",
      });
    });

    expect(globalHook.current).toBe(1);
    expect(libAHook.current).toBe(1);
    expect(libBHook.current).toBe(0);

    act(() => {
      applyLibraryEvent({
        library_id: "",
        kind: "settings_updated",
      });
    });

    expect(globalHook.current).toBe(2);
    expect(libAHook.current).toBe(1);
    expect(libBHook.current).toBe(0);
  });

  it("removes a library from the list immediately on library_deleted event", () => {
    const { result } = renderHook(() => useLibraries());
    act(() => {
      applyLibraryList([makeLibrary({ id: "lib-a" }), makeLibrary({ id: "lib-b" })]);
    });
    expect(result.current.libraries.map((l) => l.id)).toEqual(["lib-a", "lib-b"]);

    act(() => {
      applyLibraryEvent({ library_id: "lib-a", kind: "library_deleted" });
    });

    expect(result.current.libraries.map((l) => l.id)).toEqual(["lib-b"]);
  });

  it("resets list and event versions on session sign-out", () => {
    const { result: listHook } = renderHook(() => useLibraries());
    const { result: verHook } = renderHook(() => useLibraryEventVersion("lib-a"));

    act(() => {
      applyLibraryList([makeLibrary({ id: "lib-a" })], true);
      applyLibraryEvent({ library_id: "lib-a", kind: "folder_updated" });
    });

    expect(listHook.current.ready).toBe(true);
    expect(listHook.current.canCreate).toBe(true);
    expect(verHook.current).toBe(1);

    act(() => {
      resetSessionState();
    });

    expect(listHook.current).toEqual({ libraries: [], ready: false, canCreate: false });
    expect(verHook.current).toBe(0);
  });
});
