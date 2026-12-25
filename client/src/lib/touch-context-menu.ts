// Global mobile long-press → contextmenu bridge.
//
// iOS Safari and iOS Home Screen PWAs do not synthesize a `contextmenu` event
// on touch long-press. Converting a stationary single-finger hold into a
// bubbling cancelable `contextmenu` MouseEvent at the touch coordinates lets
// every `onContextMenu` surface across Work open its menu on mobile without
// cluttering touch rows with ellipsis buttons.

export const LONG_PRESS_MS = 460;
export const MOVE_TOLERANCE_PX = 10;
const CLICK_SUPPRESS_MS = 450;
const NATIVE_CTX_SUPPRESS_MS = 650;
const HOLD_GRACE_AFTER_END_MS = 250;

const EDITABLE_SELECTOR =
  'input, textarea, select, [contenteditable="true"], [contenteditable=""], .ProseMirror, [data-no-touch-context-menu]';

function resolveElement(target: EventTarget | null): Element | null {
  if (!target) return null;
  if (typeof Element !== "undefined" && target instanceof Element) return target;
  if (typeof Node !== "undefined" && target instanceof Node) return target.parentElement;
  return null;
}

function isEditableOrOptOut(el: Element): boolean {
  return typeof el.closest === "function" && el.closest(EDITABLE_SELECTOR) !== null;
}

export function installTouchContextMenu(targetWindow: Window = window): () => void {
  const doc = targetWindow.document;
  let timer: number | null = null;
  let holdGraceTimer: number | null = null;
  let startX = 0;
  let startY = 0;
  let screenX = 0;
  let screenY = 0;
  let pressTarget: Element | null = null;
  // True from the moment a long-press contextmenu is claimed until the user
  // lifts that finger (or starts a new touch). Prevents continued holding from
  // triggering native drag/selection/contextmenu or dismissing the open menu.
  let touchMenuActive = false;
  let suppressClickUntil = 0;
  let suppressNativeCtxUntil = 0;

  const setHoldingFlag = (holding: boolean) => {
    if (holdGraceTimer !== null) {
      targetWindow.clearTimeout(holdGraceTimer);
      holdGraceTimer = null;
    }
    const root = doc.documentElement;
    if (!root) return;
    if (holding) {
      root.dataset.touchContextHolding = "1";
    } else {
      delete root.dataset.touchContextHolding;
    }
  };

  const scheduleClearHoldingFlag = () => {
    if (holdGraceTimer !== null) {
      targetWindow.clearTimeout(holdGraceTimer);
    }
    holdGraceTimer = targetWindow.setTimeout(() => {
      holdGraceTimer = null;
      if (!touchMenuActive && doc.documentElement) {
        delete doc.documentElement.dataset.touchContextHolding;
      }
    }, HOLD_GRACE_AFTER_END_MS);
  };

  const cancelPress = () => {
    if (timer !== null) {
      targetWindow.clearTimeout(timer);
      timer = null;
    }
    pressTarget = null;
  };

  const onTouchStart = (event: TouchEvent) => {
    // A fresh finger down starts a new gesture, so clear any hold/suppression
    // state immediately and never block taps inside or outside the open menu.
    touchMenuActive = false;
    suppressClickUntil = 0;
    setHoldingFlag(false);
    cancelPress();

    if (event.touches.length !== 1) return;
    const el = resolveElement(event.target);
    if (!el || isEditableOrOptOut(el)) return;

    const touch = event.touches[0];
    startX = touch.clientX;
    startY = touch.clientY;
    screenX = touch.screenX;
    screenY = touch.screenY;
    pressTarget = el;

    timer = targetWindow.setTimeout(() => {
      timer = null;
      const target = pressTarget;
      pressTarget = null;
      if (!target || !target.isConnected) return;

      // Mark holding BEFORE dispatching so PointerContextMenu sees it during
      // mount (preventing auto-focus churn and outside-interaction dismiss).
      setHoldingFlag(true);

      const MouseEventCtor = (targetWindow as Window & { MouseEvent?: typeof MouseEvent }).MouseEvent ?? MouseEvent;
      const ctxEvent = new MouseEventCtor("contextmenu", {
        bubbles: true,
        cancelable: true,
        view: targetWindow,
        clientX: startX,
        clientY: startY,
        screenX,
        screenY,
        button: 2,
        buttons: 2,
      });

      target.dispatchEvent(ctxEvent);
      if (!ctxEvent.defaultPrevented) {
        setHoldingFlag(false);
        return;
      }

      touchMenuActive = true;
      suppressClickUntil = Date.now() + CLICK_SUPPRESS_MS;
      suppressNativeCtxUntil = Date.now() + NATIVE_CTX_SUPPRESS_MS;
      targetWindow.getSelection?.()?.removeAllRanges();
      try {
        targetWindow.navigator?.vibrate?.(10);
      } catch {
        // Ignore browsers that reject vibrate outside active gesture rules.
      }
    }, LONG_PRESS_MS);
  };

  const onTouchMove = (event: TouchEvent) => {
    if (timer === null) return;
    if (event.touches.length !== 1) {
      cancelPress();
      return;
    }
    const touch = event.touches[0];
    const dx = touch.clientX - startX;
    const dy = touch.clientY - startY;
    if (dx * dx + dy * dy > MOVE_TOLERANCE_PX * MOVE_TOLERANCE_PX) {
      cancelPress();
    }
  };

  const onTouchEnd = (event: TouchEvent) => {
    cancelPress();
    if (!touchMenuActive) return;
    touchMenuActive = false;
    suppressClickUntil = Date.now() + CLICK_SUPPRESS_MS;
    suppressNativeCtxUntil = Date.now() + NATIVE_CTX_SUPPRESS_MS;
    scheduleClearHoldingFlag();
    // Preventing default on touchend after a handled long-press stops mobile
    // Safari/Chrome from synthesizing compatibility mousedown/click events that
    // would otherwise open the row or dismiss the freshly opened menu.
    if (event.cancelable) event.preventDefault();
  };

  const onTouchCancel = () => {
    cancelPress();
    if (!touchMenuActive) return;
    touchMenuActive = false;
    suppressClickUntil = Date.now() + CLICK_SUPPRESS_MS;
    suppressNativeCtxUntil = Date.now() + NATIVE_CTX_SUPPRESS_MS;
    scheduleClearHoldingFlag();
  };

  const onClickCapture = (event: MouseEvent) => {
    if (touchMenuActive || Date.now() < suppressClickUntil) {
      suppressClickUntil = 0;
      event.preventDefault();
      event.stopPropagation();
    }
  };

  const onContextMenuCapture = (event: MouseEvent) => {
    if (event.isTrusted && (touchMenuActive || Date.now() < suppressNativeCtxUntil)) {
      if (!touchMenuActive) suppressNativeCtxUntil = 0;
      event.preventDefault();
      event.stopPropagation();
    }
  };

  const onDragOrSelectStart = (event: Event) => {
    if (touchMenuActive || Date.now() < suppressClickUntil) {
      event.preventDefault();
      event.stopPropagation();
    }
  };

  const onScroll = () => cancelPress();
  const onBlur = () => cancelPress();

  doc.addEventListener("touchstart", onTouchStart, { capture: true, passive: true });
  doc.addEventListener("touchmove", onTouchMove, { capture: true, passive: true });
  doc.addEventListener("touchend", onTouchEnd, { capture: true, passive: false });
  doc.addEventListener("touchcancel", onTouchCancel, { capture: true, passive: true });
  doc.addEventListener("scroll", onScroll, { capture: true, passive: true });
  doc.addEventListener("click", onClickCapture, { capture: true });
  doc.addEventListener("contextmenu", onContextMenuCapture, { capture: true });
  doc.addEventListener("dragstart", onDragOrSelectStart, { capture: true });
  doc.addEventListener("selectstart", onDragOrSelectStart, { capture: true });
  targetWindow.addEventListener("blur", onBlur);

  return () => {
    cancelPress();
    touchMenuActive = false;
    setHoldingFlag(false);
    doc.removeEventListener("touchstart", onTouchStart, { capture: true });
    doc.removeEventListener("touchmove", onTouchMove, { capture: true });
    doc.removeEventListener("touchend", onTouchEnd, { capture: true });
    doc.removeEventListener("touchcancel", onTouchCancel, { capture: true });
    doc.removeEventListener("scroll", onScroll, { capture: true });
    doc.removeEventListener("click", onClickCapture, { capture: true });
    doc.removeEventListener("contextmenu", onContextMenuCapture, { capture: true });
    doc.removeEventListener("dragstart", onDragOrSelectStart, { capture: true });
    doc.removeEventListener("selectstart", onDragOrSelectStart, { capture: true });
    targetWindow.removeEventListener("blur", onBlur);
  };
}
