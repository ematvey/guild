//! Notifications — per-device alert controls.
//!
//! Desktop shell: native OS notifications, audio chime, and taskbar/Dock pulse
//! driven by the live member WebSocket while Guild is unfocused, minimized, or
//! in the system tray.
//! Browser / installed web app: Web Push subscriptions delivered when the app
//! is closed. Enabling Web Push must run from a click gesture.

import { useCallback, useEffect, useState } from "react";
import { toast } from "sonner";
import { Button } from "@guild/ui/components/button";
import { PageHeader } from "../../../components/page-header";
import { HAS_SHELL } from "../../../lib/session";
import {
  anyDesktopNotificationEnabled,
  desktopNotificationPermission,
  requestDesktopNotificationPermission,
  sendTestDesktopNotification,
  setDesktopNotificationPrefs,
  useDesktopNotificationPrefs,
  type DesktopNotificationPermission,
  type DesktopNotificationPrefs,
} from "../../../lib/desktop-notifications";
import {
  currentSubscription,
  disablePush,
  enablePush,
  notificationPermission,
  pushBlocker,
  pushErrorMessage,
  type PushBlocker,
} from "../../../lib/push";
import { getPushSubscriptions, type PushSubscriptionInfo } from "../../../lib/api/settings";

type DeviceState = "checking" | "on" | "off";

const BLOCKER_TEXT: Record<PushBlocker, string> = {
  desktop: "The desktop app uses native desktop notifications.",
  unsupported: "This browser does not support Web Push.",
  insecure: "Notifications need an HTTPS page.",
  "ios-not-installed":
    "On iPhone and iPad, add this page to the Home Screen first (Share → Add to Home Screen), then open it from there.",
};

function ToggleSwitch({
  checked,
  disabled,
  label,
  onToggle,
}: {
  checked: boolean;
  disabled?: boolean;
  label: string;
  onToggle: () => void;
}) {
  return (
    <button
      type="button"
      role="switch"
      aria-checked={checked}
      aria-label={label}
      disabled={disabled}
      onClick={onToggle}
      className={`relative inline-flex h-5 w-9 shrink-0 items-center rounded-full border border-transparent transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:cursor-not-allowed disabled:opacity-50 ${
        checked ? "bg-primary" : "bg-muted"
      }`}
    >
      <span
        className={`pointer-events-none block size-4 rounded-full bg-background shadow-xs transition-transform ${
          checked ? "translate-x-4" : "translate-x-0.5"
        }`}
      />
    </button>
  );
}

function DesktopNotificationsControls() {
  const prefs = useDesktopNotificationPrefs();
  const [permission, setPermission] = useState<DesktopNotificationPermission>("granted");
  const [testing, setTesting] = useState(false);

  useEffect(() => {
    let live = true;
    void desktopNotificationPermission().then((state) => {
      if (live) setPermission(state);
    });
    return () => {
      live = false;
    };
  }, []);

  const togglePref = async (key: keyof DesktopNotificationPrefs) => {
    const nextValue = !prefs[key];
    if (key === "osNotification" && nextValue && permission !== "granted") {
      const granted = await requestDesktopNotificationPermission();
      setPermission(granted);
      if (granted === "denied") {
        toast.error("Notifications are blocked in your system settings.");
        return;
      }
    }
    setDesktopNotificationPrefs({ [key]: nextValue });
  };

  const sendTest = async () => {
    setTesting(true);
    try {
      const result = await sendTestDesktopNotification();
      if (!result.ok) {
        toast.error(result.error);
      } else {
        toast.success("Test notification sent");
      }
    } finally {
      setTesting(false);
    }
  };

  const rows: ReadonlyArray<{
    key: keyof DesktopNotificationPrefs;
    label: string;
    description: string;
    disabled?: boolean;
  }> = [
    {
      key: "osNotification",
      label: "OS notifications",
      description:
        permission === "denied"
          ? "Blocked by the system. Allow notifications for Guild in your OS notification settings."
          : "Show a native system notification when a run finishes or needs your input.",
      disabled: permission === "denied",
    },
    {
      key: "sound",
      label: "Sound",
      description: "Play a notification chime when an alert fires.",
    },
    {
      key: "taskbarPulse",
      label: "Taskbar / Dock pulse",
      description: "Flash the taskbar icon or bounce the Dock icon until you return to Guild.",
    },
  ];

  const anyEnabled = anyDesktopNotificationEnabled(prefs);

  return (
    <div className="space-y-3">
      <p className="text-base text-muted-foreground">
        Alerts fire when Guild is unfocused, minimized, or in the system tray.
      </p>
      <div className="divide-y divide-border rounded-lg border border-border">
        {rows.map((row) => (
          <div key={row.key} className="flex items-center justify-between gap-4 px-3.5 py-2.5">
            <div className="min-w-0">
              <div className="text-base font-medium">{row.label}</div>
              <p className="text-sm text-muted-foreground">{row.description}</p>
            </div>
            <ToggleSwitch
              checked={row.disabled ? false : prefs[row.key]}
              disabled={row.disabled}
              label={row.label}
              onToggle={() => void togglePref(row.key)}
            />
          </div>
        ))}
      </div>
      <div className="flex items-center justify-between gap-3 pt-1">
        <span className="text-sm text-muted-foreground">
          Taskbar / Dock pulsing activates when Guild is in the background.
        </span>
        <Button variant="outline" size="sm" disabled={testing || !anyEnabled} onClick={() => void sendTest()}>
          {testing ? "Sending…" : "Test notification"}
        </Button>
      </div>
    </div>
  );
}

export function NotificationsSection() {
  const [device, setDevice] = useState<DeviceState>("checking");
  const [permission, setPermission] = useState(notificationPermission());
  const [blocker] = useState<PushBlocker | null>(() => pushBlocker());
  const [busy, setBusy] = useState(false);
  const [rows, setRows] = useState<PushSubscriptionInfo[] | null>(null);

  const refresh = useCallback(() => {
    if (!HAS_SHELL) {
      void currentSubscription().then((sub) => setDevice(sub === null ? "off" : "on"));
    }
    void getPushSubscriptions()
      .then((r) => setRows(r.subscriptions))
      .catch(() => setRows(null));
  }, []);

  useEffect(refresh, [refresh]);

  const toggle = async () => {
    setBusy(true);
    try {
      const result = device === "on" ? await disablePush() : await enablePush();
      if (!result.ok) {
        toast.error(pushErrorMessage(result.error));
      } else {
        toast.success(device === "on" ? "Notifications off for this device" : "Notifications on for this device");
      }
    } finally {
      setPermission(notificationPermission());
      refresh();
      setBusy(false);
    }
  };

  return (
    <div className="space-y-4">
      <PageHeader
        inlineActions
        title="Notifications"
        description="Manage alerts when an agent finishes a run or needs your input."
      />
      <div className="divide-y divide-border">
        <section className="space-y-2 py-3">
          <h2 className="font-semibold">This device</h2>
          {HAS_SHELL ? (
            <DesktopNotificationsControls />
          ) : (
            <div className="flex items-center justify-between gap-3">
              <span className="text-base text-muted-foreground">
                {blocker !== null
                  ? BLOCKER_TEXT[blocker]
                  : device === "checking"
                    ? "Checking…"
                    : device === "on"
                      ? "On — this device gets a notification when a run finishes while the app is closed."
                      : permission === "denied"
                        ? "Blocked by the browser. Allow notifications for this site in its settings."
                        : "Off. Nothing is sent to this device."}
              </span>
              {blocker === null && (
                <Button
                  variant="outline"
                  size="sm"
                  disabled={busy || device === "checking" || permission === "denied"}
                  onClick={() => void toggle()}
                >
                  {device === "on" ? "Turn off" : "Turn on"}
                </Button>
              )}
            </div>
          )}
        </section>
        <section className="space-y-2 py-3">
          <h2 className="font-semibold">Devices on this account</h2>
          {rows === null ? (
            <span className="text-base text-muted-foreground">Unavailable</span>
          ) : rows.length === 0 ? (
            <span className="text-base text-muted-foreground">None</span>
          ) : (
            <ul className="divide-y divide-border text-base text-muted-foreground">
              {rows.map((row) => (
                <li key={row.device_id} className="py-2">
                  {row.platform === "android" ? "Android" : "Browser"} · registered{" "}
                  {new Date(row.created_at).toLocaleDateString()}
                  {row.last_error !== null && (
                    <span className="text-destructive">
                      {row.last_error.trim() ? ` · Delivery failed (${row.last_error.trim()})` : " · Delivery failed"}
                    </span>
                  )}
                </li>
              ))}
            </ul>
          )}
        </section>
      </div>
    </div>
  );
}
