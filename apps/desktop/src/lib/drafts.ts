/// Per-chat composer drafts (localStorage-backed, best-effort). Pure
/// helpers over a Storage-like object so the persistence rules — the
/// switch gate, GC, sign-out clearing — stay unit-testable without a DOM.

export const draftKey = (chatId: string | null) => `guild:draft:${chatId ?? "new"}`;

export type DraftStorage = Pick<Storage, "getItem" | "setItem" | "removeItem" | "key" | "length">;

/** Whether the persist effect may write: the chatId switch effect must
 * already have restored THIS chat's draft. `undefined` = no restore ran
 * yet (first mount). Any other mismatch = a switch is mid-flight and the
 * effect sees the new chatId while the prompt still holds the previous
 * chat's text — writing then clobbers the destination draft before its
 * restore reads it. */
export function canPersistDraft(restoredFor: string | null | undefined, chatId: string | null): boolean {
  return restoredFor !== undefined && restoredFor === chatId;
}

/** The chat's saved composer text ("" when absent or storage is down). */
export function readDraft(storage: Pick<DraftStorage, "getItem">, chatId: string | null): string {
  try {
    return storage.getItem(draftKey(chatId)) ?? "";
  } catch {
    /* storage unavailable — drafts are best-effort */
    return "";
  }
}

/** Saves the composer text under the chat's key; failures are swallowed —
 * drafts are best-effort. */
export function writeDraft(
  storage: Pick<DraftStorage, "setItem" | "removeItem">,
  chatId: string | null,
  text: string,
): void {
  try {
    storage.setItem(draftKey(chatId), text);
  } catch {
    /* storage unavailable — drafts are best-effort */
  }
}

/** Removes every `guild:draft:*` key whose chat is absent from `keep`.
 * The scratch draft (`draftKey(null)` → "new") never belongs to a chat
 * list and always survives. */
export function gcDrafts(
  storage: DraftStorage | ReturnType<typeof scopedDraftStorage>,
  keepChatIds: ReadonlySet<string>,
): void {
  try {
    for (const key of draftKeys(storage)) {
      if (!key.startsWith("guild:draft:")) continue;
      const id = key.slice("guild:draft:".length);
      if (id !== "new" && !keepChatIds.has(id)) storage.removeItem(key);
    }
  } catch {
    /* storage unavailable — drafts are best-effort */
  }
}

/** Removes every `guild:draft:*` key. Sign-out hygiene: the next account
 * on a shared browser must not inherit composer text. */
export function clearDrafts(storage: DraftStorage | ReturnType<typeof scopedDraftStorage>): void {
  try {
    for (const key of draftKeys(storage)) {
      if (key.startsWith("guild:draft:") || key.startsWith("guild:outgoing:")) storage.removeItem(key);
    }
  } catch {
    /* storage unavailable — drafts are best-effort */
  }
}

/** Only a complete active+archived inventory authorizes deletion. */
export function completeDraftInventory(
  active: readonly { id: string }[] | null,
  archived: readonly { id: string }[] | null,
  openChatId: string | null,
): Set<string> | null {
  if (active === null || archived === null) return null;
  return new Set([...active.map((c) => c.id), ...archived.map((c) => c.id), ...(openChatId ? [openChatId] : [])]);
}

/** Snapshot keys before deletion changes their indexes. */
function draftKeys(storage: DraftStorage | ReturnType<typeof scopedDraftStorage>): string[] {
  if (!("key" in storage)) return storage.snapshotKeys();
  const keys: string[] = [];
  for (let i = 0, n = storage.length; i < n; i++) {
    const key = storage.key(i);
    if (key !== null) keys.push(key);
  }
  return keys;
}

/** Namespace every composer key to the authenticated API/account. Unowned
 * legacy keys are deliberately not imported into an arbitrary account. */
export function scopedDraftStorage(storage: DraftStorage, scope: string) {
  const prefix = `guild:composer:${encodeURIComponent(scope)}:`;
  return {
    getItem: (key: string) => storage.getItem(prefix + key),
    setItem: (key: string, value: string) => storage.setItem(prefix + key, value),
    removeItem: (key: string) => storage.removeItem(prefix + key),
    snapshotKeys: (): string[] =>
      draftKeys(storage)
        .filter((key) => key.startsWith(prefix))
        .map((key) => key.slice(prefix.length)),
  };
}
