// In-app folder browser for a remote paired machine: lists through the server
// over the machine socket using the machine's native filesystem paths.

import { listRemoteDir, remoteHome } from "../../lib/api/folders";
import { FolderBrowser } from "./FolderBrowser";
import { linuxCanonical } from "./projects";

export function RemotePathSpecifier({
  machineId,
  onConfirm,
}: {
  machineId: string;
  /** Called with the confirmed folder (canonical Linux path). */
  onConfirm: (folder: string) => void;
}) {
  return (
    <FolderBrowser
      source={machineId}
      home={() => remoteHome(machineId)}
      list={(path) => listRemoteDir(machineId, path)}
      canonical={linuxCanonical}
      onConfirm={onConfirm}
    />
  );
}
