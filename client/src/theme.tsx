// The theme provider lives in the shared UI kit; re-exported for app code.
export { ThemeProvider, useTheme, applyTheme, resolvedDark, type Theme } from "@guild/ui/theme";

import { createContext, useContext, useEffect, useState, type ReactNode } from "react";

export const workPalettes = ["Black & White", "Slate", "Jade", "Ember", "Ocean", "Iris", "Rose"] as const;
export const workFonts = ["Inter", "System", "Serif", "Mono"] as const;
type WorkAppearance = {
  palette: (typeof workPalettes)[number];
  font: (typeof workFonts)[number];
};

const appearanceKey = "guild.work.appearance";
const appearanceVersion = 2;
const defaults: WorkAppearance = { palette: "Black & White", font: "Inter" };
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
    try {
      localStorage.setItem(appearanceKey, JSON.stringify({ ...appearance, version: appearanceVersion }));
    } catch {}
    return () => {
      delete root.dataset.workPalette;
      delete root.dataset.workFont;
    };
  }, [appearance]);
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
