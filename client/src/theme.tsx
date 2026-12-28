// The theme provider lives in the shared UI kit; re-exported for app code.
export { ThemeProvider, useTheme, applyTheme, resolvedDark, type Theme } from "@guild/ui/theme";

import { createContext, useContext, useEffect, useState, type ReactNode } from "react";

export const workPalettes = ["Black & White", "Slate", "Jade", "Ember", "Ocean", "Iris", "Rose"] as const;
export const workFonts = ["System", "Inter", "Serif", "Mono"] as const;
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
const appearanceVersion = 3;
const defaults: WorkAppearance = { palette: "Black & White", font: "System", textSize: "md" };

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
    const rawFont = stored?.font;
    // Earlier versions eagerly wrote the old defaults ("Slate" before v2,
    // "Inter" before v3); upgrade those defaults while preserving explicit
    // non-default choices and versioned selections.
    const migratedPalette =
      stored?.version >= 2 ? rawPalette : rawPalette === "Slate" ? defaults.palette : rawPalette;
    const migratedFont =
      stored?.version >= appearanceVersion ? rawFont : rawFont === "Inter" ? defaults.font : rawFont;
    return {
      palette: workPalettes.includes(migratedPalette) ? migratedPalette : defaults.palette,
      font: workFonts.includes(migratedFont) ? migratedFont : defaults.font,
      textSize: isWorkTextSize(stored?.textSize) ? stored.textSize : defaults.textSize,
    };
  } catch {
    return defaults;
  }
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
    return () => {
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
