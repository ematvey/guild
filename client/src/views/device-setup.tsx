// "Set up a device": explains why the desktop app exists, lists installers
// with the visitor's OS preselected, and issues a pairing code.
import { useEffect, useState } from "react";
import { Copy01Icon, Download01Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@guild/ui/components/dialog";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import { toast } from "sonner";
import { createPairingToken, pairingCode } from "../lib/api/folders";
import { downloadRelease, listReleases, type Release } from "../lib/api/releases";
import { serverUrl } from "../lib/session";
import { formatBytes } from "../lib/format";
import { useTransientFlag } from "../lib/use-transient";
import { FadeText } from "@guild/ui/components/fade-text";

type DesktopOs = "mac" | "windows" | "linux";

function detectOs(): DesktopOs {
  const ua = navigator.userAgent;
  if (/Mac/i.test(ua)) return "mac";
  if (/Win/i.test(ua)) return "windows";
  return "linux";
}

const OS_KEY: Record<DesktopOs, string> = { mac: "darwin", windows: "windows", linux: "linux" };

const OS_LABEL: Record<DesktopOs, string> = { mac: "macOS", windows: "Windows", linux: "Linux" };

function platformLabel(platform: string): string {
  if (platform === "darwin-aarch64") return "Mac — Apple Silicon";
  if (platform === "darwin-x86_64") return "Mac — Intel";
  if (platform === "windows-x86_64") return "Windows — 64-bit";
  if (platform === "linux-x86_64") return "Linux — 64-bit";
  if (platform === "linux-aarch64") return "Linux — ARM64";
  return platform;
}

export function DeviceSetupDialog({ open, onOpenChange }: { open: boolean; onOpenChange: (open: boolean) => void }) {
  const [os, setOs] = useState<DesktopOs>("linux");
  const [releases, setReleases] = useState<Release[] | null>(null);
  const [pairCode, setPairCode] = useState<string | null>(null);
  const [pairBusy, setPairBusy] = useState(false);
  const [pairCopied, flashPairCopied] = useTransientFlag(1500);
  const [cmdCopied, flashCmdCopied] = useTransientFlag(1500);
  const [dlBusy, setDlBusy] = useState<string | null>(null);

  useEffect(() => {
    if (!open) return;
    setOs(detectOs());
    setReleases(null);
    setPairCode(null);
    listReleases().then((r) => {
      if (r === null) {
        toast.error("Could not load releases");
        return;
      }
      const desktop = r.filter((x) => x.kind === "desktop");
      // show only the latest version's installers, one per platform
      const latest = desktop[0]?.version ?? null;
      setReleases(latest === null ? desktop : desktop.filter((x) => x.version === latest));
    });
  }, [open]);

  const installers =
    releases === null
      ? null
      : releases.filter((r) => r.platform.startsWith(OS_KEY[os]) && !r.filename.endsWith(".app.tar.gz"));

  const generatePairing = () => {
    setPairBusy(true);
    createPairingToken(30)
      .then((t) => setPairCode(pairingCode(serverUrl(), t.secret)))
      .finally(() => setPairBusy(false));
  };

  const startDownload = (r: Release) => {
    setDlBusy(r.id);
    downloadRelease(r.id)
      .catch(() => {})
      .finally(() => setDlBusy(null));
  };

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        data-scrollable
        className="max-h-[calc(100dvh-2rem)] max-w-[calc(100vw-2rem)] overflow-y-auto sm:max-w-lg"
      >
        <DialogHeader>
          <DialogTitle>Set up a device</DialogTitle>
          <DialogDescription>
            Pair the desktop app to run project tasks and work with files on this computer.
          </DialogDescription>
        </DialogHeader>
        <div className="min-w-0 space-y-4 text-left">
          <section className="space-y-2 rounded-xl border border-border bg-card p-3 sm:p-4">
            <h2 className="text-sm font-semibold">Download Guild</h2>
            <div className="grid grid-cols-3 gap-1 rounded-lg bg-muted p-1">
              {(Object.keys(OS_KEY) as DesktopOs[]).map((k) => (
                <button
                  key={k}
                  type="button"
                  aria-pressed={os === k}
                  onClick={() => setOs(k)}
                  className={`rounded-md px-2 py-1.5 outline-none transition-colors ${
                    os === k ? "bg-card text-foreground shadow-sm" : "text-muted-foreground hover:text-foreground"
                  }`}
                >
                  {OS_LABEL[k]}
                </button>
              ))}
            </div>
            <div className="mt-2 min-w-0 space-y-2">
              {installers === null && [0, 1].map((i) => <SkeletonRows key={i} rows={1} />)}
              {installers !== null && installers.length === 0 && (
                <p className="text-muted-foreground">No {OS_LABEL[os]} installer published yet — check back soon.</p>
              )}
              {installers?.map((r) => (
                <div key={r.id} className="flex items-center gap-2 rounded-md border border-border px-2.5 py-2">
                  <div className="min-w-0 flex-1">
                    <FadeText as="p" className="" title={r.filename}>
                      {platformLabel(r.platform)}
                    </FadeText>
                    <p className="text-muted-foreground">
                      v{r.version} · {formatBytes(r.size_bytes, { binary: true })}
                    </p>
                  </div>
                  <Button size="sm" onClick={() => startDownload(r)} disabled={dlBusy === r.id}>
                    <Icon icon={Download01Icon} /> {dlBusy === r.id ? "…" : "Download"}
                  </Button>
                </div>
              ))}
            </div>
          </section>

          <section className="space-y-2 rounded-xl border border-border bg-card p-3 sm:p-4">
            <h2 className="text-sm font-semibold">Pair with your account</h2>
            {pairCode ? (
              <div className="space-y-1.5">
                <div className="flex items-center gap-2">
                  <FadeText
                    as="code"
                    className="min-w-0 flex-1 rounded-md bg-muted px-2 py-1.5 font-mono"
                    title={pairCode}
                  >
                    {pairCode}
                  </FadeText>
                  <Button
                    size="sm"
                    variant="outline"
                    onClick={() => {
                      void navigator.clipboard?.writeText(pairCode);
                      flashPairCopied();
                    }}
                  >
                    <Icon icon={Copy01Icon} /> {pairCopied ? "Copied" : "Copy"}
                  </Button>
                </div>
                <p className="text-muted-foreground">
                  Paste into the desktop app's pairing screen. Single-use, expires in 30 minutes.
                </p>
              </div>
            ) : (
              <Button size="sm" onClick={generatePairing} disabled={pairBusy}>
                {pairBusy ? "Generating…" : "Generate pairing code"}
              </Button>
            )}
          </section>

          {os === "mac" && (
            <div className="space-y-3 rounded-lg border border-primary/50 bg-primary/10 p-3 text-sm text-foreground ring-1 ring-primary/20">
              <h2 className="flex items-center gap-1.5 font-semibold text-primary">
                <Icon icon={Download01Icon} className="size-4" /> First install on macOS
              </h2>
              <ol className="list-decimal space-y-2 pl-5 text-muted-foreground">
                <li>
                  <span className="font-medium text-foreground">Download the right version.</span> Click the Apple menu
                  in the top-left corner, then About This Mac. If the chip says Apple M1 or newer, download Apple
                  Silicon. If it says Intel, download Intel.
                </li>
                <li>
                  <span className="font-medium text-foreground">Move Guild to Applications.</span> Open Downloads and
                  double-click the Guild .dmg file. Drag Guild into the Applications folder. Close the window.
                </li>
                <li>
                  <span className="font-medium text-foreground">Open Terminal.</span> Press Command and Space at the
                  same time. Type Terminal and press Enter.
                </li>
                <li>
                  <span className="font-medium text-foreground">Remove the macOS block.</span> Copy the command below
                  and paste it into Terminal. Press Enter. Close Terminal.
                </li>
                <li>
                  <span className="font-medium text-foreground">Open Guild.</span> Open the Applications folder and
                  double-click Guild.
                </li>
              </ol>
              <div className="flex items-center gap-2">
                <code className="min-w-0 flex-1 whitespace-pre-wrap break-words rounded-md border border-primary/20 bg-background px-2 py-1 font-mono text-sm">
                  xattr -dr com.apple.quarantine /Applications/Guild.app
                </code>
                <Button
                  size="sm"
                  variant="outline"
                  onClick={() => {
                    void navigator.clipboard?.writeText("xattr -dr com.apple.quarantine /Applications/Guild.app");
                    flashCmdCopied();
                  }}
                >
                  <Icon icon={Copy01Icon} /> {cmdCopied ? "Copied" : "Copy"}
                </Button>
              </div>
              <p className="text-foreground/75">
                You only need these steps once. In-app updates install without this command.
              </p>
            </div>
          )}
        </div>
      </DialogContent>
    </Dialog>
  );
}
