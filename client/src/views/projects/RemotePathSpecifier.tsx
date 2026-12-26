// In-app folder browser for a remote paired machine: lists through the server
// over the machine socket using the machine's native filesystem paths.

import { listRemoteDir, remoteHome } from "../../lib/api/folders";
import { FolderBrowser } from "./FolderBrowser";
import { isWindowsOs, isWindowsPath, linuxCanonical, windowsCanonical } from "./projects";

export function RemotePathSpecifier({
  machineId,
  os,
  onConfirm,
}: {
  machineId: string;
  /** Target machine OS (e.g. `"windows"`, `"linux"`, `"darwin"`). */
  os?: string;
  /** Called with the confirmed folder (native path for the target machine). */
  onConfirm: (folder: string) => void;
}) {
  const win = isWindowsOs(os);
  return (
    <FolderBrowser
      key={machineId}
      source={machineId}
      initialRoot={win ? "C:\\" : "/"}
      home={() => remoteHome(machineId)}
      list={(path) => listRemoteDir(machineId, path)}
      canonical={(inner) => (win || isWindowsPath(inner) ? windowsCanonical(inner) : linuxCanonical(inner))}
      onConfirm={onConfirm}
    />
  );
}
