// @vitest-environment happy-dom

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";

const native = vi.hoisted(() => ({
  invoke: vi.fn(),
}));

vi.mock("@tauri-apps/api/core", () => ({ invoke: native.invoke }));
vi.mock("@tauri-apps/api/event", () => ({ listen: vi.fn(() => Promise.resolve(() => {})) }));
vi.mock("../../../lib/session", () => ({
  HAS_SHELL: true,
  HAS_ENGINE: true,
}));
vi.mock("../../../lib/api/settings", () => ({
  getPushSubscriptions: vi.fn(() => Promise.resolve({ subscriptions: [] })),
  getPushConfig: vi.fn(),
  postPushSubscribe: vi.fn(),
  postPushUnsubscribe: vi.fn(),
  postPushTest: vi.fn(),
}));
vi.mock("sonner", () => ({
  toast: {
    success: vi.fn(),
    error: vi.fn(),
  },
}));

import {
  DESKTOP_NOTIFICATIONS_KEY,
  getDesktopNotificationPrefs,
  reloadDesktopNotificationPrefs,
} from "../../../lib/desktop-notifications";
import { NotificationsSection } from "./NotificationsSection";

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

describe("NotificationsSection (desktop)", () => {
  beforeEach(() => {
    vi.stubGlobal("localStorage", memoryStorage());
    localStorage.removeItem(DESKTOP_NOTIFICATIONS_KEY);
    reloadDesktopNotificationPrefs();
    native.invoke.mockReset();
    native.invoke.mockImplementation((cmd: string) => {
      if (cmd === "desktop_notification_permission" || cmd === "request_desktop_notification_permission") {
        return Promise.resolve("granted");
      }
      return Promise.resolve(undefined);
    });
  });

  afterEach(() => {
    cleanup();
  });

  it("renders separate OS, sound, and taskbar pulse toggles and persists changes", async () => {
    render(<NotificationsSection />);

    const osSwitch = screen.getByRole("switch", { name: "OS notifications" });
    const soundSwitch = screen.getByRole("switch", { name: "Sound" });
    const pulseSwitch = screen.getByRole("switch", { name: "Taskbar / Dock pulse" });

    expect(osSwitch.getAttribute("aria-checked")).toBe("true");
    expect(soundSwitch.getAttribute("aria-checked")).toBe("true");
    expect(pulseSwitch.getAttribute("aria-checked")).toBe("true");

    fireEvent.click(soundSwitch);
    expect(soundSwitch.getAttribute("aria-checked")).toBe("false");
    expect(getDesktopNotificationPrefs().sound).toBe(false);

    fireEvent.click(screen.getByRole("button", { name: "Test notification" }));
    await waitFor(() => {
      expect(native.invoke).toHaveBeenCalledWith("desktop_notify", {
        title: "Guild notifications are on",
        body: "This is a test notification.",
        chatId: null,
        scope: null,
        osNotification: true,
        attention: true,
        osSound: false,
      });
    });
  });

  it("disables the test button when every channel is turned off", () => {
    render(<NotificationsSection />);
    fireEvent.click(screen.getByRole("switch", { name: "OS notifications" }));
    fireEvent.click(screen.getByRole("switch", { name: "Sound" }));
    fireEvent.click(screen.getByRole("switch", { name: "Taskbar / Dock pulse" }));

    const testButton = screen.getByRole("button", { name: "Test notification" }) as HTMLButtonElement;
    expect(testButton.disabled).toBe(true);
  });
});
