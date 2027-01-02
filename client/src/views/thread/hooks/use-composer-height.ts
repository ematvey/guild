import { useLayoutEffect, useState } from "react";

export function useComposerHeight() {
  const [composerEl, setComposerEl] = useState<HTMLDivElement | null>(null);
  const [composerH, setComposerH] = useState(128);
  useLayoutEffect(() => {
    if (!composerEl) {
      setComposerH(0);
      return;
    }
    const ro = new ResizeObserver(() => setComposerH(composerEl.offsetHeight));
    ro.observe(composerEl);
    setComposerH(composerEl.offsetHeight);
    return () => ro.disconnect();
  }, [composerEl]);

  return { composerH, setComposerEl };
}
