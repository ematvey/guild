// Lightweight, non-binding Working Folder recents + user-controlled Chat Folders.
// Replaces heavy Projects with:
// 1. A simple Working Folder picker (machine + folder path) that merely grants
//    the agent access to a folder on a machine without permanently binding the thread.
// 2. User-controlled collapsible Folders/Sections inside the Chats sidebar, where
//    starting a new thread in a folder defaults to that folder's last used working folder.

import { registerSessionReset } from "./session-reset";
import { createStore } from "./store";

export interface WorkingFolderRef {
  machineId: string;
  machineName: string;
  folder: string;
  usedAt: number;
}

export interface ChatFolder {
  id: string;
  name: string;
  chatIds: string[];
  collapsed?: boolean;
  lastFolder?: WorkingFolderRef | null;
}

interface WorkingFoldersState {
  scopeKey: string | null;
  recents: WorkingFolderRef[];
  active: WorkingFolderRef | null;
  folders: ChatFolder[];
  /** Folder selected for the next new thread (e.g. clicking '+' on a chat folder). */
  pendingFolderId: string | null;
}

const RECENTS_KEY = "guild:recent-working-folders:v1";
const FOLDERS_KEY = "guild:chat-folders:v1";
const PROJECTS_MIGRATED_KEY = "guild:working-folders:projects-migrated:v1";
const MAX_RECENTS = 8;

const INITIAL_STATE: WorkingFoldersState = {
  scopeKey: null,
  recents: [],
  active: null,
  folders: [],
  pendingFolderId: null,
};

/** Active session/workspace scope (`${orgId}:${userId}`), or null before hydration. */
let activeScopeKey: string | null = null;

function scopedKey(base: string): string {
  return activeScopeKey ? `${base}:${activeScopeKey}` : base;
}

function loadRecents(): WorkingFolderRef[] {
  try {
    const raw = localStorage.getItem(scopedKey(RECENTS_KEY));
    if (!raw) return [];
    const parsed = JSON.parse(raw);
    return Array.isArray(parsed) ? parsed.slice(0, MAX_RECENTS) : [];
  } catch {
    return [];
  }
}

function saveRecents(recents: WorkingFolderRef[]): void {
  if (activeScopeKey === null) return;
  try {
    localStorage.setItem(scopedKey(RECENTS_KEY), JSON.stringify(recents.slice(0, MAX_RECENTS)));
  } catch {
    /* ignore storage errors */
  }
}

function loadFolders(): ChatFolder[] {
  try {
    const raw = localStorage.getItem(scopedKey(FOLDERS_KEY));
    if (!raw) return [];
    const parsed = JSON.parse(raw);
    return Array.isArray(parsed) ? parsed : [];
  } catch {
    return [];
  }
}

function saveFolders(folders: ChatFolder[]): void {
  if (activeScopeKey === null) return;
  try {
    localStorage.setItem(scopedKey(FOLDERS_KEY), JSON.stringify(folders));
  } catch {
    /* ignore storage errors */
  }
}

const store = createStore<WorkingFoldersState>(INITIAL_STATE);

/** Rehydrates working folders and chat folders for the active session/workspace scope. */
export function hydrateWorkingFolders(scopeKey: string): void {
  const normalized = scopeKey.trim() || null;
  if (normalized === activeScopeKey) return;
  activeScopeKey = normalized;
  store.set({
    scopeKey: normalized,
    recents: normalized ? loadRecents() : [],
    active: null,
    folders: normalized ? loadFolders() : [],
    pendingFolderId: null,
  });
}

/** Clears in-memory working-folder state and resets the active session scope. */
export function resetWorkingFolders(): void {
  activeScopeKey = null;
  try {
    localStorage.removeItem(RECENTS_KEY);
    localStorage.removeItem(FOLDERS_KEY);
    localStorage.removeItem(PROJECTS_MIGRATED_KEY);
  } catch {
    /* ignore storage errors */
  }
  store.reset();
}

registerSessionReset(resetWorkingFolders);

export function useWorkingFolders() {
  return store.use();
}

export function getWorkingFoldersState(): WorkingFoldersState {
  return store.get();
}

export function setActiveWorkingFolder(ref: WorkingFolderRef | null): void {
  store.update((s) => ({ ...s, active: ref }));
}

export function recordWorkingFolderUse(ref: Omit<WorkingFolderRef, "usedAt">): WorkingFolderRef {
  const stamped: WorkingFolderRef = { ...ref, usedAt: Date.now() };
  store.update((s) => {
    const filtered = s.recents.filter(
      (r) => !(r.machineId === stamped.machineId && r.folder === stamped.folder),
    );
    const recents = [stamped, ...filtered].slice(0, MAX_RECENTS);
    saveRecents(recents);
    const folders = s.pendingFolderId
      ? s.folders.map((f) => (f.id === s.pendingFolderId ? { ...f, lastFolder: stamped } : f))
      : s.folders;
    if (s.pendingFolderId) saveFolders(folders);
    return { ...s, recents, active: stamped, folders };
  });
  return stamped;
}

export function createChatFolder(name: string): ChatFolder {
  const trimmed = name.trim();
  const folder: ChatFolder = {
    id: `cf_${Date.now().toString(36)}_${Math.random().toString(36).slice(2, 6)}`,
    name: trimmed || "New folder",
    chatIds: [],
    collapsed: false,
    lastFolder: null,
  };
  store.update((s) => {
    const folders = [...s.folders, folder];
    saveFolders(folders);
    return { ...s, folders };
  });
  return folder;
}

export function renameChatFolder(id: string, name: string): void {
  const trimmed = name.trim();
  if (!trimmed) return;
  store.update((s) => {
    const folders = s.folders.map((f) => (f.id === id ? { ...f, name: trimmed } : f));
    saveFolders(folders);
    return { ...s, folders };
  });
}

export function deleteChatFolder(id: string): void {
  store.update((s) => {
    const folders = s.folders.filter((f) => f.id !== id);
    saveFolders(folders);
    return {
      ...s,
      folders,
      pendingFolderId: s.pendingFolderId === id ? null : s.pendingFolderId,
    };
  });
}

export function toggleChatFolderCollapsed(id: string): void {
  store.update((s) => {
    const folders = s.folders.map((f) => (f.id === id ? { ...f, collapsed: !f.collapsed } : f));
    saveFolders(folders);
    return { ...s, folders };
  });
}

export function assignChatToFolder(chatId: string, folderId: string | null): void {
  store.update((s) => {
    const folders = s.folders.map((f) => {
      const without = f.chatIds.filter((cid) => cid !== chatId);
      if (folderId && f.id === folderId) {
        return { ...f, chatIds: [chatId, ...without] };
      }
      return { ...f, chatIds: without };
    });
    saveFolders(folders);
    return { ...s, folders };
  });
}

export function startNewChatInFolder(folderId: string | null): void {
  store.update((s) => {
    const target = folderId ? s.folders.find((f) => f.id === folderId) : null;
    return {
      ...s,
      pendingFolderId: folderId,
      // Default to the folder's most recently used working folder when starting a new chat in it.
      ...(target?.lastFolder ? { active: target.lastFolder } : {}),
    };
  });
}

export function attachCreatedChatToPendingFolder(chatId: string): void {
  const state = store.get();
  if (!state.pendingFolderId) return;
  const folderId = state.pendingFolderId;
  store.update((s) => {
    const folders = s.folders.map((f) => {
      if (f.id !== folderId) return f;
      const chatIds = f.chatIds.includes(chatId) ? f.chatIds : [chatId, ...f.chatIds];
      return {
        ...f,
        chatIds,
        ...(s.active ? { lastFolder: s.active } : {}),
      };
    });
    saveFolders(folders);
    return { ...s, folders, pendingFolderId: null };
  });
}

export function updateFolderLastWorkingFolder(chatId: string, ref: WorkingFolderRef): void {
  store.update((s) => {
    let changed = false;
    const folders = s.folders.map((f) => {
      if (!f.chatIds.includes(chatId)) return f;
      changed = true;
      return { ...f, lastFolder: ref };
    });
    if (!changed) return s;
    saveFolders(folders);
    return { ...s, folders };
  });
}

/**
 * One-time, idempotent migration converting legacy Projects (and their chats)
 * into user-controlled Chat Folders. Guarded by a localStorage flag so it runs
 * at most once per browser and never resurrects deleted or renamed folders.
 */
export function migrateProjectsToFolders(
  projects: ReadonlyArray<{ id: string; name: string }>,
  chats: ReadonlyArray<{ id: string; project_id?: string | null }>,
): boolean {
  if (activeScopeKey === null) return false;
  const migratedKey = scopedKey(PROJECTS_MIGRATED_KEY);
  try {
    if (localStorage.getItem(migratedKey) === "1") return false;
  } catch {
    return false;
  }

  let migrated = false;
  store.update((s) => {
    const existingNames = new Set(s.folders.map((f) => f.name.trim().toLowerCase()));
    const existingIds = new Set(s.folders.map((f) => f.id));
    const added: ChatFolder[] = [];

    for (const project of projects) {
      const nameKey = project.name.trim().toLowerCase();
      const folderId = `proj-${project.id}`;
      if (existingNames.has(nameKey) || existingIds.has(folderId)) continue;
      existingNames.add(nameKey);
      existingIds.add(folderId);

      const chatIds = chats.filter((c) => c.project_id === project.id).map((c) => c.id);
      added.push({
        id: folderId,
        name: project.name,
        chatIds,
        collapsed: false,
      });
    }

    try {
      localStorage.setItem(migratedKey, "1");
    } catch {
      /* ignore storage errors */
    }

    if (added.length === 0) return s;
    migrated = true;
    const folders = [...s.folders, ...added];
    saveFolders(folders);
    return { ...s, folders };
  });

  return migrated;
}

/** Compact display label for a folder path (basename or short trailing segments). */
export function shortFolderName(folder: string): string {
  const clean = folder.replace(/\/+$/, "");
  if (!clean || clean === "/") return "/";
  const parts = clean.split("/").filter(Boolean);
  return parts[parts.length - 1] ?? clean;
}
