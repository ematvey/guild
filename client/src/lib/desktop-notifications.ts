// Desktop notifications for the Tauri shell: native OS banners, audio chime,
// and taskbar/Dock attention pulse driven by live member-socket events.
//
// Unlike Web Push (which wakes a closed browser/PWA via a push service), the
// desktop app stays alive in the background (including when closed to tray)
// and observes Turn completion, routine deliveries, and blocked-for-input
// states directly over the member WebSocket.

import { useSyncExternalStore } from "react";
import { invoke } from "@tauri-apps/api/core";
import { listen } from "@tauri-apps/api/event";
import { HAS_SHELL } from "./session";

export interface DesktopNotificationPrefs {
  osNotification: boolean;
  sound: boolean;
  taskbarPulse: boolean;
}

export type DesktopNotificationPermission = "granted" | "denied" | "default";

export type DesktopNotificationKind = "run_finished" | "run_blocked" | "channel_mention" | "test";

export interface DesktopNotificationEvent {
  kind: DesktopNotificationKind;
  chatId?: string | null;
  scope?: string | null;
  title?: string | null;
  body?: string | null;
}

export interface TrackedChatRow {
  id: string;
  title?: string | null;
  generating?: boolean;
  unread?: boolean;
  blocked?: boolean;
  last_activity_at?: string | null;
}

export const DESKTOP_NOTIFICATIONS_KEY = "guild.desktop.notifications";
export const NOTIFICATION_CLICK_EVENT = "desktop-notification-click";

/** Per-(chat, kind) deduplication window so back-to-back chat_status, chat_row,
 *  and thread_state frames for one turn emit a single alert. */
export const DESKTOP_NOTIFY_COALESCE_MS = 10_000;

export const DEFAULT_DESKTOP_NOTIFICATION_PREFS: DesktopNotificationPrefs = {
  osNotification: false,
  sound: true,
  taskbarPulse: true,
};

function loadPrefs(): DesktopNotificationPrefs {
  try {
    const raw = localStorage.getItem(DESKTOP_NOTIFICATIONS_KEY);
    if (!raw) return { ...DEFAULT_DESKTOP_NOTIFICATION_PREFS };
    const parsed = JSON.parse(raw) as Partial<DesktopNotificationPrefs>;
    return {
      osNotification:
        typeof parsed.osNotification === "boolean"
          ? parsed.osNotification
          : DEFAULT_DESKTOP_NOTIFICATION_PREFS.osNotification,
      sound: typeof parsed.sound === "boolean" ? parsed.sound : DEFAULT_DESKTOP_NOTIFICATION_PREFS.sound,
      taskbarPulse:
        typeof parsed.taskbarPulse === "boolean"
          ? parsed.taskbarPulse
          : DEFAULT_DESKTOP_NOTIFICATION_PREFS.taskbarPulse,
    };
  } catch {
    return { ...DEFAULT_DESKTOP_NOTIFICATION_PREFS };
  }
}

let cachedPrefs: DesktopNotificationPrefs = loadPrefs();
const prefListeners = new Set<() => void>();

function subscribePrefs(listener: () => void): () => void {
  prefListeners.add(listener);
  return () => {
    prefListeners.delete(listener);
  };
}

export function getDesktopNotificationPrefs(): DesktopNotificationPrefs {
  return cachedPrefs;
}

export function setDesktopNotificationPrefs(patch: Partial<DesktopNotificationPrefs>): DesktopNotificationPrefs {
  const next: DesktopNotificationPrefs = {
    osNotification: patch.osNotification ?? cachedPrefs.osNotification,
    sound: patch.sound ?? cachedPrefs.sound,
    taskbarPulse: patch.taskbarPulse ?? cachedPrefs.taskbarPulse,
  };
  if (
    next.osNotification === cachedPrefs.osNotification &&
    next.sound === cachedPrefs.sound &&
    next.taskbarPulse === cachedPrefs.taskbarPulse
  ) {
    return cachedPrefs;
  }
  cachedPrefs = next;
  try {
    localStorage.setItem(DESKTOP_NOTIFICATIONS_KEY, JSON.stringify(next));
  } catch {
    /* private/restricted storage: keep in memory for this run */
  }
  for (const listener of prefListeners) listener();
  return next;
}

/** Re-reads prefs from storage (primarily for tests). */
export function reloadDesktopNotificationPrefs(): DesktopNotificationPrefs {
  cachedPrefs = loadPrefs();
  for (const listener of prefListeners) listener();
  return cachedPrefs;
}

export function useDesktopNotificationPrefs(): DesktopNotificationPrefs {
  return useSyncExternalStore(subscribePrefs, getDesktopNotificationPrefs, getDesktopNotificationPrefs);
}

export function anyDesktopNotificationEnabled(prefs: DesktopNotificationPrefs): boolean {
  return prefs.osNotification || prefs.sound || prefs.taskbarPulse;
}

/** Formats the OS notification title and body. Matches Web Push privacy:
 *  names the Thread and outcome, never message content. */
export function buildDesktopNotificationPayload(event: DesktopNotificationEvent): { title: string; body: string } {
  if (event.kind === "test") {
    return {
      title: "Guild notifications are on",
      body: "This is a test notification.",
    };
  }
  if (event.kind === "channel_mention") {
    const title = event.title?.trim() ? event.title.trim() : "Mentioned in a channel";
    const body = event.body?.trim() ? event.body.trim().slice(0, 200) : "Open channel to view message.";
    return { title, body };
  }
  const title = event.title?.trim() ? event.title.trim() : "Guild";
  const body = event.kind === "run_blocked" ? "Waiting for your approval or answer." : "The answer is ready.";
  return { title, body };
}

// ---- Web Audio notification chime -------------------------------------------

type AudioContextCtor = typeof AudioContext;

function audioContextCtor(): AudioContextCtor | null {
  if (typeof window === "undefined") return null;
  const w = window as Window & { webkitAudioContext?: AudioContextCtor };
  return window.AudioContext ?? w.webkitAudioContext ?? null;
}

let sharedAudioCtx: AudioContext | null = null;
let audioUnlockInstalled = false;

function getAudioContext(): AudioContext | null {
  if (sharedAudioCtx !== null) return sharedAudioCtx;
  const Ctor = audioContextCtor();
  if (!Ctor) return null;
  try {
    sharedAudioCtx = new Ctor();
    return sharedAudioCtx;
  } catch {
    return null;
  }
}

/** Unlocks Web Audio on the first user gesture so background alerts can play
 *  a chime reliably after the user switches away from Guild. */
export function installDesktopAudioUnlock(): () => void {
  if (typeof window === "undefined" || audioUnlockInstalled) return () => {};
  audioUnlockInstalled = true;
  const unlock = () => {
    const ctx = getAudioContext();
    if (ctx && ctx.state === "suspended") {
      void ctx.resume().catch(() => {});
    }
    window.removeEventListener("pointerdown", unlock);
    window.removeEventListener("keydown", unlock);
  };
  window.addEventListener("pointerdown", unlock, { passive: true });
  window.addEventListener("keydown", unlock, { passive: true });
  return () => {
    audioUnlockInstalled = false;
    window.removeEventListener("pointerdown", unlock);
    window.removeEventListener("keydown", unlock);
  };
}

/** Plays a short, subtle two-tone bell chime via Web Audio. Returns true if
 *  audio was scheduled on a running context; false when unavailable/blocked so
 *  the caller may fall back to the OS toast's default sound. */
export async function playNotificationSound(kind: DesktopNotificationKind): Promise<boolean> {
  const ctx = getAudioContext();
  if (!ctx) return false;
  try {
    if (ctx.state === "suspended") {
      await ctx.resume();
    }
    if (ctx.state !== "running") return false;
    const now = ctx.currentTime;
    const notes: ReadonlyArray<{ freq: number; start: number; duration: number; peak: number }> =
      kind === "run_blocked"
        ? [
            { freq: 739.99, start: 0, duration: 0.18, peak: 0.15 }, // F#5
            { freq: 987.77, start: 0.1, duration: 0.26, peak: 0.16 }, // B5
          ]
        : [
            { freq: 659.25, start: 0, duration: 0.2, peak: 0.14 }, // E5
            { freq: 880.0, start: 0.085, duration: 0.28, peak: 0.14 }, // A5
          ];

    for (const note of notes) {
      const osc = ctx.createOscillator();
      const gain = ctx.createGain();
      osc.type = "sine";
      osc.frequency.setValueAtTime(note.freq, now + note.start);
      gain.gain.setValueAtTime(0.0001, now + note.start);
      gain.gain.exponentialRampToValueAtTime(note.peak, now + note.start + 0.01);
      gain.gain.exponentialRampToValueAtTime(0.0001, now + note.start + note.duration);
      osc.connect(gain);
      gain.connect(ctx.destination);
      osc.start(now + note.start);
      osc.stop(now + note.start + note.duration + 0.02);
    }
    return true;
  } catch {
    return false;
  }
}

// ---- Tauri shell bridge -----------------------------------------------------

function normalizePermission(raw: unknown): DesktopNotificationPermission {
  if (raw === "granted" || raw === "denied" || raw === "default") return raw;
  return "default";
}

export async function desktopNotificationPermission(): Promise<DesktopNotificationPermission> {
  if (!HAS_SHELL) return "default";
  try {
    return normalizePermission(await invoke<string>("desktop_notification_permission"));
  } catch {
    return "default";
  }
}

export async function requestDesktopNotificationPermission(): Promise<DesktopNotificationPermission> {
  if (!HAS_SHELL) return "default";
  try {
    return normalizePermission(await invoke<string>("request_desktop_notification_permission"));
  } catch {
    return "default";
  }
}

function domWindowFocused(): boolean {
  if (typeof document === "undefined") return false;
  return document.visibilityState === "visible" && (typeof document.hasFocus !== "function" || document.hasFocus());
}

/** True only when the desktop window is visible, not minimized, and focused. */
export async function isDesktopWindowFocused(): Promise<boolean> {
  if (!HAS_SHELL) return domWindowFocused();
  try {
    return await invoke<boolean>("desktop_window_focused");
  } catch {
    return domWindowFocused();
  }
}

export function clearDesktopAttention(): void {
  if (!HAS_SHELL) return;
  void invoke("clear_desktop_attention").catch(() => {});
}

export interface DesktopNotificationTransport {
  isShell: () => boolean;
  isWindowFocused: () => Promise<boolean>;
  permission: () => Promise<DesktopNotificationPermission>;
  playSound: (kind: DesktopNotificationKind) => Promise<boolean>;
  sendNative: (args: {
    title: string;
    body: string;
    chatId: string | null;
    scope: string | null;
    osNotification: boolean;
    attention: boolean;
    osSound: boolean;
  }) => Promise<void>;
}

const defaultTransport: DesktopNotificationTransport = {
  isShell: () => HAS_SHELL,
  isWindowFocused: isDesktopWindowFocused,
  permission: desktopNotificationPermission,
  playSound: playNotificationSound,
  sendNative: (args) => invoke("desktop_notify", args),
};

/** Delivers a desktop notification according to current preferences and window
 *  focus state. Returns true if at least one channel (OS banner, sound, or
 *  taskbar pulse) fired. */
export async function dispatchDesktopNotification(
  event: DesktopNotificationEvent,
  options?: { ignoreFocus?: boolean; prefs?: DesktopNotificationPrefs; transport?: DesktopNotificationTransport },
): Promise<boolean> {
  const transport = options?.transport ?? defaultTransport;
  if (!transport.isShell()) return false;
  const prefs = options?.prefs ?? getDesktopNotificationPrefs();
  if (!anyDesktopNotificationEnabled(prefs)) return false;

  if (!options?.ignoreFocus && (await transport.isWindowFocused())) {
    return false;
  }

  let sendOs = prefs.osNotification;
  if (sendOs) {
    const perm = await transport.permission();
    if (perm !== "granted") sendOs = false;
  }

  let soundPlayed = false;
  let fallbackOsSound = false;
  if (prefs.sound) {
    soundPlayed = await transport.playSound(event.kind);
    if (!soundPlayed && sendOs) {
      fallbackOsSound = true;
    }
  }

  const sendAttention = prefs.taskbarPulse;
  if (sendOs || sendAttention) {
    const { title, body } = buildDesktopNotificationPayload(event);
    await transport.sendNative({
      title,
      body,
      chatId: event.chatId ?? null,
      scope: event.scope ?? null,
      osNotification: sendOs,
      attention: sendAttention,
      osSound: fallbackOsSound,
    });
  }

  return sendOs || soundPlayed || fallbackOsSound || sendAttention;
}

/** Sends an immediate test alert using the user's current desktop preferences. */
export async function sendTestDesktopNotification(options?: {
  prefs?: DesktopNotificationPrefs;
  transport?: DesktopNotificationTransport;
}): Promise<{ ok: true } | { ok: false; error: string }> {
  const transport = options?.transport ?? defaultTransport;
  if (!transport.isShell()) return { ok: false, error: "Desktop notifications are only available in the desktop app." };
  const prefs = options?.prefs ?? getDesktopNotificationPrefs();
  if (!anyDesktopNotificationEnabled(prefs)) {
    return { ok: false, error: "Enable at least one desktop notification channel first." };
  }
  if (prefs.osNotification) {
    const perm = await requestDesktopNotificationPermission();
    if (perm === "denied") {
      return { ok: false, error: "Notifications are blocked in your system settings." };
    }
  }
  try {
    await dispatchDesktopNotification({ kind: "test" }, { ignoreFocus: true, prefs, transport });
    return { ok: true };
  } catch (error) {
    return { ok: false, error: error instanceof Error ? error.message : String(error) };
  }
}

/** Subscribes to clicks on native OS notifications so the UI can jump straight
 *  to the notification's thread when its originating workspace/account matches. */
export function listenDesktopNotificationClick(
  onClick: (chatId: string | null, scope: string | null) => void,
): () => void {
  if (!HAS_SHELL) return () => {};
  let unlisten: (() => void) | null = null;
  let cancelled = false;
  void listen<{ chat_id?: string | null; scope?: string | null }>(NOTIFICATION_CLICK_EVENT, (event) => {
    const rawChat = event.payload?.chat_id;
    const rawScope = event.payload?.scope;
    onClick(
      typeof rawChat === "string" && rawChat.trim() !== "" ? rawChat : null,
      typeof rawScope === "string" && rawScope.trim() !== "" ? rawScope : null,
    );
  })
    .then((fn) => {
      if (cancelled) fn();
      else unlisten = fn;
    })
    .catch(() => {});
  return () => {
    cancelled = true;
    unlisten?.();
  };
}

// ---- WebSocket state-transition tracker (pure) ------------------------------

interface ChatSnapshot {
  title: string;
  generating: boolean;
  unread: boolean;
  blocked: boolean;
  lastActivityMs: number;
}

function parseTimestampMs(raw: string | null | undefined): number {
  if (!raw) return 0;
  const parsed = Date.parse(raw);
  return Number.isFinite(parsed) ? parsed : 0;
}

/** Tracks live thread state across member-socket frames and emits deduplicated
 *  desktop notification events when a run finishes (including routine
 *  deliveries) or blocks waiting for user input. Never fires on the initial
 *  connect snapshot. */
export class DesktopNotificationTracker {
  private initialized = false;
  private chats = new Map<string, ChatSnapshot>();
  private lastNotifiedAt = new Map<string, number>();
  private readonly coalesceMs: number;

  constructor(coalesceMs = DESKTOP_NOTIFY_COALESCE_MS) {
    this.coalesceMs = coalesceMs;
  }

  reset(): void {
    this.initialized = false;
    this.chats.clear();
    this.lastNotifiedAt.clear();
  }

  private emit(
    chatId: string,
    kind: "run_finished" | "run_blocked",
    title: string | undefined,
    now: number,
  ): DesktopNotificationEvent | null {
    const key = `${chatId}:${kind}`;
    const last = this.lastNotifiedAt.get(key);
    if (last !== undefined && now - last < this.coalesceMs) {
      return null;
    }
    this.lastNotifiedAt.set(key, now);
    // Prune stale coalesce keys opportunistically.
    if (this.lastNotifiedAt.size > 128) {
      for (const [k, at] of this.lastNotifiedAt) {
        if (now - at >= this.coalesceMs) this.lastNotifiedAt.delete(k);
      }
    }
    return { kind, chatId, title: title || undefined };
  }

  private snapshotFromRow(row: TrackedChatRow, prev?: ChatSnapshot): ChatSnapshot {
    const title = row.title?.trim() || prev?.title || "";
    return {
      title,
      generating: !!row.generating,
      unread: !!row.unread,
      blocked: !!row.blocked,
      lastActivityMs: parseTimestampMs(row.last_activity_at) || prev?.lastActivityMs || 0,
    };
  }

  private clearCoalesce(chatId: string, kind: "run_finished" | "run_blocked"): void {
    this.lastNotifiedAt.delete(`${chatId}:${kind}`);
  }

  private diffRow(
    prev: ChatSnapshot | undefined,
    next: ChatSnapshot,
    chatId: string,
    now: number,
  ): DesktopNotificationEvent[] {
    const events: DesktopNotificationEvent[] = [];
    if (prev?.blocked && !next.blocked) {
      this.clearCoalesce(chatId, "run_blocked");
    }
    if (!prev?.generating && next.generating) {
      this.clearCoalesce(chatId, "run_finished");
    }
    if (next.blocked && !prev?.blocked) {
      const ev = this.emit(chatId, "run_blocked", next.title, now);
      if (ev) events.push(ev);
    }
    const finishedFromGenerating = prev?.generating === true && !next.generating;
    const newlyUnreadIdle =
      !next.generating &&
      next.unread &&
      (!prev || !prev.unread || (next.lastActivityMs > 0 && next.lastActivityMs > prev.lastActivityMs));
    if (finishedFromGenerating || newlyUnreadIdle) {
      const ev = this.emit(chatId, "run_finished", next.title, now);
      if (ev) events.push(ev);
    }
    return events;
  }

  onThreadList(rows: readonly TrackedChatRow[], now = Date.now()): DesktopNotificationEvent[] {
    if (!this.initialized) {
      this.chats.clear();
      for (const row of rows) {
        this.chats.set(row.id, this.snapshotFromRow(row));
      }
      this.initialized = true;
      return [];
    }
    const events: DesktopNotificationEvent[] = [];
    const seen = new Set<string>();
    for (const row of rows) {
      seen.add(row.id);
      const prev = this.chats.get(row.id);
      const next = this.snapshotFromRow(row, prev);
      this.chats.set(row.id, next);
      events.push(...this.diffRow(prev, next, row.id, now));
    }
    for (const id of this.chats.keys()) {
      if (!seen.has(id)) this.chats.delete(id);
    }
    return events;
  }

  onChatRow(row: TrackedChatRow, now = Date.now()): DesktopNotificationEvent[] {
    const prev = this.chats.get(row.id);
    const next = this.snapshotFromRow(row, prev);
    this.chats.set(row.id, next);
    if (!this.initialized) return [];
    return this.diffRow(prev, next, row.id, now);
  }

  onChatStatus(chatId: string, generating: boolean, now = Date.now()): DesktopNotificationEvent[] {
    const prev = this.chats.get(chatId);
    const wasGenerating = prev?.generating === true;
    this.chats.set(chatId, {
      title: prev?.title ?? "",
      generating,
      unread: prev?.unread ?? false,
      blocked: prev?.blocked ?? false,
      lastActivityMs: prev?.lastActivityMs ?? 0,
    });
    if (!wasGenerating && generating) {
      this.clearCoalesce(chatId, "run_finished");
    }
    if (!this.initialized || !wasGenerating || generating) return [];
    const ev = this.emit(chatId, "run_finished", prev?.title, now);
    return ev ? [ev] : [];
  }

  onThreadState(chatId: string, generating: boolean, isSyncing: boolean, now = Date.now()): DesktopNotificationEvent[] {
    const prev = this.chats.get(chatId);
    const wasGenerating = prev?.generating === true;
    this.chats.set(chatId, {
      title: prev?.title ?? "",
      generating,
      unread: prev?.unread ?? false,
      blocked: prev?.blocked ?? false,
      lastActivityMs: prev?.lastActivityMs ?? 0,
    });
    if (!wasGenerating && generating) {
      this.clearCoalesce(chatId, "run_finished");
    }
    if (!this.initialized || isSyncing || !wasGenerating || generating) return [];
    const ev = this.emit(chatId, "run_finished", prev?.title, now);
    return ev ? [ev] : [];
  }

  onApprovalRequested(chatId: string, now = Date.now()): DesktopNotificationEvent[] {
    const prev = this.chats.get(chatId);
    if (prev) {
      this.chats.set(chatId, { ...prev, blocked: true });
    } else {
      this.chats.set(chatId, {
        title: "",
        generating: true,
        unread: false,
        blocked: true,
        lastActivityMs: 0,
      });
    }
    if (!this.initialized) return [];
    const ev = this.emit(chatId, "run_blocked", prev?.title, now);
    return ev ? [ev] : [];
  }

  onApprovalResolved(chatId: string): void {
    const prev = this.chats.get(chatId);
    if (prev) {
      this.chats.set(chatId, { ...prev, blocked: false });
    }
    this.clearCoalesce(chatId, "run_blocked");
  }
}
