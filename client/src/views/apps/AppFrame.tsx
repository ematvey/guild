// The App host: frames the App's page from its signed link and answers the
// page's safe-tools-only bridge messages (bridge.ts). A message counts only
// from this frame's window. Apps never trigger tool-confirmation dialogs.

import { useEffect, useRef, useState } from "react";
import { apiUrl } from "../../lib/session";
import { callAppFunction, getAppPageLink, type ViewerFunction } from "./apps-api";
import { answerCall, initMessage, parsePageMessage } from "./bridge";

type Theme = "light" | "dark";

const currentTheme = (): Theme => (document.documentElement.classList.contains("dark") ? "dark" : "light");

/** The app's light/dark theme, following the `dark` class on <html>. */
function useDocumentTheme(): Theme {
  const [theme, setTheme] = useState<Theme>(currentTheme);
  useEffect(() => {
    const observer = new MutationObserver(() => setTheme(currentTheme()));
    observer.observe(document.documentElement, { attributes: true, attributeFilter: ["class"] });
    return () => observer.disconnect();
  }, []);
  return theme;
}

export function AppFrame({
  app,
  functions,
}: {
  app: { id: string; name: string; version: number };
  functions: ViewerFunction[];
}) {
  const frame = useRef<HTMLIFrameElement>(null);
  const [src, setSrc] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const theme = useDocumentTheme();
  const latest = useRef({ app, functions, theme });
  latest.current = { app, functions, theme };

  useEffect(() => {
    let dead = false;
    setSrc(null);
    setError(null);
    getAppPageLink(app.id)
      .then((link) => {
        if (!dead) setSrc(apiUrl(link.path));
      })
      .catch((e: unknown) => {
        if (!dead) setError(e instanceof Error ? e.message : String(e));
      });
    return () => {
      dead = true;
    };
  }, [app.id, app.version]);

  useEffect(() => {
    const post = (message: unknown) => frame.current?.contentWindow?.postMessage(message, "*");
    const onMessage = (event: MessageEvent) => {
      const win = frame.current?.contentWindow;
      if (win === null || win === undefined || event.source !== win) return;
      const message = parsePageMessage(event.data);
      if (message === null) return;
      const { app: current, functions: fns, theme: shown } = latest.current;
      if (message.op === "hello") {
        post(initMessage(current, fns, shown));
        return;
      }
      void answerCall(message, {
        functions: fns,
        call: (name, params) => callAppFunction(current.id, name, params),
      }).then(post);
    };
    window.addEventListener("message", onMessage);
    return () => window.removeEventListener("message", onMessage);
  }, []);

  useEffect(() => {
    frame.current?.contentWindow?.postMessage({ guild: 1, op: "theme", theme }, "*");
  }, [theme]);

  if (error !== null) {
    return (
      <div role="alert" className="flex h-full items-center justify-center p-6 text-sm text-destructive">
        {error}
      </div>
    );
  }
  return src === null ? (
    <div className="flex h-full items-center justify-center text-sm text-muted-foreground">Opening…</div>
  ) : (
    <iframe
      ref={frame}
      key={src}
      src={src}
      title={app.name}
      sandbox="allow-scripts allow-forms allow-modals"
      referrerPolicy="no-referrer"
      className="h-full w-full border-0 bg-background"
    />
  );
}
