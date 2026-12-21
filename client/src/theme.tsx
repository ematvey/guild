// The theme provider lives in the shared UI kit; re-exported for app code.
export { ThemeProvider, useTheme, applyTheme, resolvedDark, type Theme } from "@guild/ui/theme";

import { createContext, useContext, useEffect, useState, type ReactNode } from "react";
import { HAS_SHELL } from "./lib/session";

export const workPalettes = ["Black & White", "Slate", "Jade", "Ember", "Ocean", "Iris", "Rose"] as const;
export const workFonts = ["Inter", "System", "Serif", "Mono"] as const;
export const workTextSizes = [
  { id: "xs", label: "Extra small" },
  { id: "sm", label: "Small" },
  { id: "md", label: "Medium" },
  { id: "lg", label: "Large" },
  { id: "xl", label: "Extra large" },
  { id: "xxl", label: "2XL" },
  { id: "xxxl", label: "3XL" },
] as const;
export type WorkTextSize = (typeof workTextSizes)[number]["id"];
type WorkAppearance = {
  palette: (typeof workPalettes)[number];
  font: (typeof workFonts)[number];
  textSize: WorkTextSize;
};

const appearanceKey = "guild.work.appearance";
const appearanceVersion = 2;
const defaults: WorkAppearance = { palette: "Black & White", font: "Inter", textSize: "md" };

function isWorkTextSize(value: unknown): value is WorkTextSize {
  return workTextSizes.some((size) => size.id === value);
}

function stepTextSize(current: WorkTextSize, delta: -1 | 1): WorkTextSize {
  const index = workTextSizes.findIndex((size) => size.id === current);
  const next = Math.max(0, Math.min(workTextSizes.length - 1, index + delta));
  return workTextSizes[next]?.id ?? current;
}
const Appearance = createContext({
  appearance: defaults,
  setAppearance: (_next: Partial<WorkAppearance>) => {},
});

function readWorkAppearance(): WorkAppearance {
  try {
    const stored = JSON.parse(localStorage.getItem(appearanceKey) ?? "{}");
    const rawPalette = stored?.palette;
    // Earlier versions eagerly wrote the old default ("Slate") without a version tag;
    // upgrade unversioned "Slate" to the new "Black & White" default while keeping
    // explicit non-default palette choices and any v2+ selections intact.
    const migratedPalette =
      stored?.version >= appearanceVersion ? rawPalette : rawPalette === "Slate" ? defaults.palette : rawPalette;
    return {
      palette: workPalettes.includes(migratedPalette) ? migratedPalette : defaults.palette,
      font: workFonts.includes(stored?.font) ? stored.font : defaults.font,
      textSize: isWorkTextSize(stored?.textSize) ? stored.textSize : defaults.textSize,
    };
  } catch {
    return defaults;
  }
}

/** Tell the desktop shell the effective UI scale so it can keep the native
 *  window controls aligned with the scaled top row. */
function syncWindowChromeScale() {
  if (!HAS_SHELL || typeof getComputedStyle !== "function") return;
  const raw = getComputedStyle(document.documentElement).getPropertyValue("--ui-scale").trim();
  const scale = Number.parseFloat(raw);
  if (!Number.isFinite(scale)) return;
  void import("@tauri-apps/api/core")
    .then(({ invoke }) => invoke("set_window_chrome_scale", { scale }))
    .catch(() => {});
}

export function WorkAppearanceProvider({ children }: { children: ReactNode }) {
  const [appearance, update] = useState(readWorkAppearance);
  useEffect(() => {
    const root = document.documentElement;
    root.dataset.workPalette = appearance.palette;
    root.dataset.workFont = appearance.font;
    root.dataset.workTextSize = appearance.textSize;
    try {
      localStorage.setItem(appearanceKey, JSON.stringify({ ...appearance, version: appearanceVersion }));
    } catch {}
    syncWindowChromeScale();
    const narrow = typeof window.matchMedia === "function" ? window.matchMedia("(max-width: 640px)") : null;
    narrow?.addEventListener("change", syncWindowChromeScale);
    return () => {
      narrow?.removeEventListener("change", syncWindowChromeScale);
      delete root.dataset.workPalette;
      delete root.dataset.workFont;
      delete root.dataset.workTextSize;
    };
  }, [appearance]);

  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (!(event.ctrlKey || event.metaKey) || event.altKey) return;
      const zoomIn = event.key === "+" || event.key === "=" || event.code === "NumpadAdd";
      const zoomOut = event.key === "-" || event.key === "_" || event.code === "NumpadSubtract";
      const reset = event.key === "0" || event.code === "Numpad0";
      if (!zoomIn && !zoomOut && !reset) return;
      event.preventDefault();
      update((current) => {
        const textSize = reset ? defaults.textSize : stepTextSize(current.textSize, zoomIn ? 1 : -1);
        return textSize === current.textSize ? current : { ...current, textSize };
      });
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, []);
  return (
    <Appearance.Provider
      value={{
        appearance,
        setAppearance: (next) => update((current) => ({ ...current, ...next })),
      }}
    >
      {children}
    </Appearance.Provider>
  );
}

export const useWorkAppearance = () => useContext(Appearance);
