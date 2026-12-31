// The keyboard shrinks the visual viewport. The shell is `position: fixed`,
// so it stays anchored to the layout viewport: it takes the visible height,
// and the document pan iOS adds to reveal the focused input is undone. Once
// the shell is as tall as the visible area, the composer sits at its bottom,
// just above the keyboard, so iOS has nothing left to reveal: the header
// stays at the top and only the message list shrinks. The shell's position
// is never written. A `top` or transform taken from the pan moves the drawn
// shell away from where iOS hit-tests it.
import { useEffect, type RefObject } from "react";

export function useVisualViewportPin(ref: RefObject<HTMLDivElement | null>) {
  useEffect(() => {
    const vv = window.visualViewport;
    const el = ref.current;
    if (!vv || !el) return;
    let lastHeight = -1;
    const timers: number[] = [];
    const apply = () => {
      const active = document.activeElement;
      const inputFocused =
        active instanceof HTMLInputElement ||
        active instanceof HTMLTextAreaElement ||
        (active instanceof HTMLElement && active.isContentEditable);
      const vvHeight = Math.round(vv.height);
      const height = !inputFocused && window.innerHeight > vvHeight ? Math.round(window.innerHeight) : vvHeight;
      if (height !== lastHeight) {
        lastHeight = height;
        el.style.height = `${height}px`;
      }
      if (vv.offsetTop !== 0 || window.scrollY !== 0) window.scrollTo(0, 0);
    };
    const onFocusOut = () => {
      timers.push(window.setTimeout(apply, 100));
      timers.push(window.setTimeout(apply, 350));
    };
    apply();
    vv.addEventListener("resize", apply);
    vv.addEventListener("scroll", apply);
    window.addEventListener("resize", apply);
    window.addEventListener("focusout", onFocusOut);
    window.addEventListener("orientationchange", apply);
    return () => {
      for (const t of timers) window.clearTimeout(t);
      vv.removeEventListener("resize", apply);
      vv.removeEventListener("scroll", apply);
      window.removeEventListener("resize", apply);
      window.removeEventListener("focusout", onFocusOut);
      window.removeEventListener("orientationchange", apply);
      el.style.height = "";
    };
  }, [ref]);
}
