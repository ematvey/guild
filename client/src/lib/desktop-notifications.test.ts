import { beforeEach, describe, expect, it, vi } from "vitest";
import {
  DEFAULT_DESKTOP_NOTIFICATION_PREFS,
  DESKTOP_NOTIFICATIONS_KEY,
  DesktopNotificationTracker,
  buildDesktopNotificationPayload,
  dispatchDesktopNotification,
  getDesktopNotificationPrefs,
  reloadDesktopNotificationPrefs,
  setDesktopNotificationPrefs,
  type DesktopNotificationTransport,
} from "./desktop-notifications";

describe("DesktopNotificationTracker", () => {
  it("never notifies on the initial thread_list seed", () => {
    const tracker = new DesktopNotificationTracker(10_000);
    const events = tracker.onThreadList(
      [
        { id: "c1", title: "Old unread", generating: false, unread: true, blocked: false },
        { id: "c2", title: "Already blocked", generating: true, unread: false, blocked: true },
      ],
      1_000,
    );
    expect(events).toEqual([]);
  });

  it("notifies once when a generating turn finishes across chat_status, chat_row, and thread_state", () => {
    const tracker = new DesktopNotificationTracker(10_000);
    tracker.onThreadList([{ id: "c1", title: "Deploy plan", generating: true, unread: false, blocked: false }], 1_000);

    expect(tracker.onChatStatus("c1", false, 2_000)).toEqual([
      { kind: "run_finished", chatId: "c1", title: "Deploy plan" },
    ]);
    // Coalesced follow-ups for the same turn end do not double-notify.
    expect(
      tracker.onChatRow({ id: "c1", title: "Deploy plan", generating: false, unread: true, blocked: false }, 2_050),
    ).toEqual([]);
    expect(tracker.onThreadState("c1", false, false, 2_080)).toEqual([]);
  });

  it("notifies when a routine delivers a brand-new unread thread or updates an unread thread", () => {
    const tracker = new DesktopNotificationTracker(10_000);
    tracker.onThreadList(
      [{ id: "r1", title: "Daily digest", generating: false, unread: true, last_activity_at: "2026-12-18T08:00:00Z" }],
      1_000,
    );

    // A brand-new unread thread appears (routine created a delivery thread).
    expect(
      tracker.onChatRow(
        { id: "r2", title: "Morning brief", generating: false, unread: true, last_activity_at: "2026-12-18T09:00:00Z" },
        2_000,
      ),
    ).toEqual([{ kind: "run_finished", chatId: "r2", title: "Morning brief" }]);

    // An existing unread thread gets renamed with the same activity stamp -> no duplicate alert.
    expect(
      tracker.onChatRow(
        {
          id: "r1",
          title: "Daily digest renamed",
          generating: false,
          unread: true,
          last_activity_at: "2026-12-18T08:00:00Z",
        },
        15_000,
      ),
    ).toEqual([]);

    // Same unread thread receives a new routine delivery (newer timestamp) -> alerts.
    expect(
      tracker.onChatRow(
        {
          id: "r1",
          title: "Daily digest renamed",
          generating: false,
          unread: true,
          last_activity_at: "2026-12-18T10:00:00Z",
        },
        25_000,
      ),
    ).toEqual([{ kind: "run_finished", chatId: "r1", title: "Daily digest renamed" }]);
  });

  it("notifies when a run becomes blocked and coalesces approval_requested with chat_row", () => {
    const tracker = new DesktopNotificationTracker(10_000);
    tracker.onThreadList([{ id: "c1", title: "Refactor", generating: true, unread: false, blocked: false }], 1_000);

    expect(tracker.onApprovalRequested("c1", 2_000)).toEqual([
      { kind: "run_blocked", chatId: "c1", title: "Refactor" },
    ]);
    expect(
      tracker.onChatRow({ id: "c1", title: "Refactor", generating: true, unread: false, blocked: true }, 2_100),
    ).toEqual([]);
  });

  it("resets blocked deduplication when an approval resolves so a follow-up request within 10s still alerts", () => {
    const tracker = new DesktopNotificationTracker(10_000);
    tracker.onThreadList([{ id: "c1", title: "Deploy", generating: true, unread: false, blocked: false }], 1_000);

    expect(tracker.onApprovalRequested("c1", 2_000)).toEqual([{ kind: "run_blocked", chatId: "c1", title: "Deploy" }]);
    // User answers the first approval; blocked clears via live frame or chat_row.
    tracker.onApprovalResolved("c1");
    expect(
      tracker.onChatRow({ id: "c1", title: "Deploy", generating: true, unread: false, blocked: false }, 3_000),
    ).toEqual([]);
    // Second distinct approval arrives 4 seconds after the first -> must still alert.
    expect(tracker.onApprovalRequested("c1", 6_000)).toEqual([{ kind: "run_blocked", chatId: "c1", title: "Deploy" }]);
  });

  it("resets run_finished deduplication when a new turn starts within 10s", () => {
    const tracker = new DesktopNotificationTracker(10_000);
    tracker.onThreadList([{ id: "c1", title: "Quick", generating: true, unread: false, blocked: false }], 1_000);

    expect(tracker.onChatStatus("c1", false, 2_000)).toEqual([{ kind: "run_finished", chatId: "c1", title: "Quick" }]);
    // A second turn starts and finishes 4 seconds later -> must still alert.
    expect(tracker.onChatStatus("c1", true, 3_000)).toEqual([]);
    expect(tracker.onChatStatus("c1", false, 6_000)).toEqual([{ kind: "run_finished", chatId: "c1", title: "Quick" }]);
  });

  it("does not notify during a thread sync replay", () => {
    const tracker = new DesktopNotificationTracker(10_000);
    tracker.onThreadList([{ id: "c1", title: "Sync test", generating: true, unread: false, blocked: false }], 1_000);
    expect(tracker.onThreadState("c1", false, true, 2_000)).toEqual([]);
  });

  it("catches a turn that finished while disconnected on the reconnect thread_list without re-notifying old unreads", () => {
    const tracker = new DesktopNotificationTracker(10_000);
    tracker.onThreadList(
      [
        { id: "old", title: "Yesterday", generating: false, unread: true, last_activity_at: "2026-12-17T10:00:00Z" },
        { id: "live", title: "Build", generating: true, unread: false, last_activity_at: "2026-12-18T10:00:00Z" },
      ],
      1_000,
    );

    const events = tracker.onThreadList(
      [
        { id: "old", title: "Yesterday", generating: false, unread: true, last_activity_at: "2026-12-17T10:00:00Z" },
        { id: "live", title: "Build", generating: false, unread: true, last_activity_at: "2026-12-18T10:01:00Z" },
      ],
      30_000,
    );
    expect(events).toEqual([{ kind: "run_finished", chatId: "live", title: "Build" }]);
  });
});

describe("buildDesktopNotificationPayload", () => {
  it("formats finished, blocked, fallback, and test payloads without message content", () => {
    expect(buildDesktopNotificationPayload({ kind: "run_finished", title: "API audit" })).toEqual({
      title: "API audit",
      body: "The answer is ready.",
    });
    expect(buildDesktopNotificationPayload({ kind: "run_blocked", title: "" })).toEqual({
      title: "Guild",
      body: "Waiting for your approval or answer.",
    });
    expect(buildDesktopNotificationPayload({ kind: "test" })).toEqual({
      title: "Guild notifications are on",
      body: "This is a test notification.",
    });
  });
});

describe("dispatchDesktopNotification", () => {
  function makeTransport(overrides: Partial<DesktopNotificationTransport> = {}): DesktopNotificationTransport {
    return {
      isShell: () => true,
      isWindowFocused: async () => false,
      permission: async () => "granted",
      playSound: vi.fn(async () => true),
      sendNative: vi.fn(async () => {}),
      ...overrides,
    };
  }

  it("suppresses alerts when the window is focused unless ignoreFocus is set", async () => {
    const transport = makeTransport({ isWindowFocused: async () => true });
    expect(await dispatchDesktopNotification({ kind: "run_finished", chatId: "c1", title: "T" }, { transport })).toBe(
      false,
    );
    expect(transport.playSound).not.toHaveBeenCalled();
    expect(transport.sendNative).not.toHaveBeenCalled();

    expect(await dispatchDesktopNotification({ kind: "test" }, { ignoreFocus: true, transport })).toBe(true);
    expect(transport.playSound).toHaveBeenCalledWith("test");
    expect(transport.sendNative).toHaveBeenCalledWith({
      title: "Guild notifications are on",
      body: "This is a test notification.",
      chatId: null,
      scope: null,
      osNotification: false,
      attention: true,
      osSound: false,
    });
  });

  it("respects independent channel toggles and falls back to OS sound only when web audio could not play", async () => {
    const transport = makeTransport({ playSound: vi.fn(async () => false) });
    await dispatchDesktopNotification(
      { kind: "run_blocked", chatId: "c2", scope: "https://a.example\nalice@example.com", title: "Approval" },
      { prefs: { osNotification: true, sound: true, taskbarPulse: false }, transport },
    );
    expect(transport.sendNative).toHaveBeenCalledWith({
      title: "Approval",
      body: "Waiting for your approval or answer.",
      chatId: "c2",
      scope: "https://a.example\nalice@example.com",
      osNotification: true,
      attention: false,
      osSound: true,
    });

    const soundOnlyTransport = makeTransport();
    await dispatchDesktopNotification(
      { kind: "run_finished", chatId: "c3", title: "Sound only" },
      { prefs: { osNotification: false, sound: true, taskbarPulse: false }, transport: soundOnlyTransport },
    );
    expect(soundOnlyTransport.playSound).toHaveBeenCalledWith("run_finished");
    expect(soundOnlyTransport.sendNative).not.toHaveBeenCalled();
  });

  it("does nothing outside the desktop shell or when all channels are disabled", async () => {
    const webTransport = makeTransport({ isShell: () => false });
    expect(await dispatchDesktopNotification({ kind: "run_finished" }, { transport: webTransport })).toBe(false);

    const desktopTransport = makeTransport();
    expect(
      await dispatchDesktopNotification(
        { kind: "run_finished" },
        { prefs: { osNotification: false, sound: false, taskbarPulse: false }, transport: desktopTransport },
      ),
    ).toBe(false);
    expect(desktopTransport.sendNative).not.toHaveBeenCalled();
  });
});

function memoryStorage() {
  const data = new Map<string, string>();
  return {
    getItem: (k: string) => data.get(k) ?? null,
    setItem: (k: string, v: string) => {
      data.set(k, v);
    },
    removeItem: (k: string) => {
      data.delete(k);
    },
    clear: () => data.clear(),
  };
}

describe("desktop notification preferences", () => {
  beforeEach(() => {
    vi.stubGlobal("localStorage", memoryStorage());
    localStorage.removeItem(DESKTOP_NOTIFICATIONS_KEY);
    reloadDesktopNotificationPrefs();
  });

  it("defaults OS notifications off with sound and taskbar pulse on, and persists partial updates", () => {
    expect(getDesktopNotificationPrefs()).toEqual(DEFAULT_DESKTOP_NOTIFICATION_PREFS);
    expect(getDesktopNotificationPrefs()).toEqual({ osNotification: false, sound: true, taskbarPulse: true });
    setDesktopNotificationPrefs({ sound: false, osNotification: true });
    expect(getDesktopNotificationPrefs()).toEqual({ osNotification: true, sound: false, taskbarPulse: true });
    reloadDesktopNotificationPrefs();
    expect(getDesktopNotificationPrefs()).toEqual({ osNotification: true, sound: false, taskbarPulse: true });
  });
});
