import { beforeEach, describe, expect, it, vi } from "vitest";
import {
  createChatFolder,
  deleteChatFolder,
  getWorkingFoldersState,
  hydrateWorkingFolders,
  migrateProjectsToFolders,
  recordWorkingFolderUse,
  resetWorkingFolders,
} from "./working-folders";

const SCOPE_KEY = "org-1:user-1";
const RECENTS_KEY = "guild:recent-working-folders:v1";
const FOLDERS_KEY = "guild:chat-folders:v1";
const PROJECTS_MIGRATED_KEY = "guild:working-folders:projects-migrated:v1";

function createMemoryStorage(): Storage {
  const store = new Map<string, string>();
  return {
    get length() {
      return store.size;
    },
    clear() {
      store.clear();
    },
    getItem(key: string) {
      return store.has(key) ? (store.get(key) as string) : null;
    },
    key(index: number) {
      return Array.from(store.keys())[index] ?? null;
    },
    removeItem(key: string) {
      store.delete(key);
    },
    setItem(key: string, value: string) {
      store.set(key, String(value));
    },
  };
}

function resetFolders(hydrate = true) {
  vi.stubGlobal("localStorage", createMemoryStorage());
  resetWorkingFolders();
  localStorage.clear();
  if (hydrate) {
    hydrateWorkingFolders(SCOPE_KEY);
  }
}

describe("working-folders scope hydration guard", () => {
  beforeEach(() => {
    resetFolders(false);
  });

  it("refuses to write unscoped localStorage keys or migrate projects before hydration", () => {
    expect(getWorkingFoldersState().scopeKey).toBeNull();

    const migrated = migrateProjectsToFolders([{ id: "p1", name: "Backend" }], [{ id: "c1", project_id: "p1" }]);
    expect(migrated).toBe(false);
    expect(getWorkingFoldersState().folders).toEqual([]);
    expect(localStorage.getItem(PROJECTS_MIGRATED_KEY)).toBeNull();
    expect(localStorage.getItem(FOLDERS_KEY)).toBeNull();

    createChatFolder("Unsaved before hydrate");
    recordWorkingFolderUse({ machineId: "m1", machineName: "Mac", folder: "/work" });
    expect(localStorage.getItem(FOLDERS_KEY)).toBeNull();
    expect(localStorage.getItem(RECENTS_KEY)).toBeNull();

    hydrateWorkingFolders(SCOPE_KEY);
    expect(getWorkingFoldersState().scopeKey).toBe(SCOPE_KEY);

    resetWorkingFolders();
    expect(getWorkingFoldersState().scopeKey).toBeNull();
  });
});

describe("migrateProjectsToFolders", () => {
  beforeEach(() => {
    resetFolders(true);
  });

  it("converts projects and their chats into folders on first run and persists to scoped localStorage", () => {
    const projects = [
      { id: "p1", name: "Backend" },
      { id: "p2", name: "Empty Project" },
    ];
    const chats = [
      { id: "c1", project_id: "p1" },
      { id: "c2", project_id: null },
      { id: "c3", project_id: "p1" },
      { id: "c4" },
    ];

    const migrated = migrateProjectsToFolders(projects, chats);

    expect(migrated).toBe(true);
    expect(localStorage.getItem(`${PROJECTS_MIGRATED_KEY}:${SCOPE_KEY}`)).toBe("1");
    expect(localStorage.getItem(PROJECTS_MIGRATED_KEY)).toBeNull();

    const expected = [
      { id: "proj-p1", name: "Backend", chatIds: ["c1", "c3"], collapsed: false },
      { id: "proj-p2", name: "Empty Project", chatIds: [], collapsed: false },
    ];
    expect(getWorkingFoldersState().folders).toEqual(expected);
    expect(JSON.parse(localStorage.getItem(`${FOLDERS_KEY}:${SCOPE_KEY}`) ?? "[]")).toEqual(expected);
    expect(localStorage.getItem(FOLDERS_KEY)).toBeNull();
  });

  it("is a no-op on subsequent runs even if the user deletes a migrated folder", () => {
    const projects = [
      { id: "p1", name: "Backend" },
      { id: "p2", name: "Frontend" },
    ];
    const chats = [{ id: "c1", project_id: "p1" }];

    expect(migrateProjectsToFolders(projects, chats)).toBe(true);
    deleteChatFolder("proj-p1");
    expect(getWorkingFoldersState().folders.map((f) => f.id)).toEqual(["proj-p2"]);

    // Second run must not resurrect the deleted folder or add new ones
    expect(migrateProjectsToFolders([...projects, { id: "p3", name: "New" }], chats)).toBe(false);
    expect(getWorkingFoldersState().folders.map((f) => f.id)).toEqual(["proj-p2"]);
  });

  it("does not duplicate existing folders with the same case-insensitive name", () => {
    const existing = createChatFolder("backend");
    const projects = [
      { id: "p1", name: "Backend" },
      { id: "p2", name: "Frontend" },
    ];
    const chats = [
      { id: "c1", project_id: "p1" },
      { id: "c2", project_id: "p2" },
    ];

    expect(migrateProjectsToFolders(projects, chats)).toBe(true);
    expect(getWorkingFoldersState().folders).toEqual([
      existing,
      { id: "proj-p2", name: "Frontend", chatIds: ["c2"], collapsed: false },
    ]);
  });
});
