// @vitest-environment happy-dom

import { act, renderHook } from "@testing-library/react";
import { beforeEach, describe, expect, it } from "vitest";
import type { SpaceSummary } from "@guild/wire/rest";
import { resetSessionState } from "../../lib/session-reset";
import {
  applySpaceEvent,
  applySpaceList,
  setCanCreateSpaces,
  subscribeSpaceEvents,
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
});
