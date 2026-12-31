# Install a Guild Machine connector

Guild desktop includes `guild-runner`. Identifying a personal Machine installs
its per-user service. Closing the app leaves the service online. Signing out
removes that workspace's personal registration from the host.

## Headless installation

Build the native executable in `server/` with
`go build -trimpath -o guild-runner ./cmd/guild-runner`, or obtain a trusted
binary for the host OS and architecture. For automatic or remote updates,
use a build with the [release verification key](connector-updates.md).

Use the OS account that should own the files and run commands. Give shared
machines a dedicated, unprivileged account. Set `GUILD_SERVER_URL` to the
installation's HTTPS origin. Supply `GUILD_RUNNER_TOKEN` through the process
environment from a secret store. Use a fresh token for each enrollment.

- For a personal Machine, supply a personal pairing code including its server
  URL and run `guild-runner enroll --personal --install --root /srv/projects`.
- For a Team Machine, supply the one-use Team enrollment token issued by an
  administrator and run `guild-runner enroll --install --root /srv/projects`.
  The token determines pool, Team assignments and Channel access.
- Repeat `--root` for additional folders. For Team Machines, use
  `--root /srv/project:worktree` to give each chat a separate Git worktree
  or an empty directory for a non-Git root. Omit `--install` to run in the
  foreground for this invocation. Record the Machine ID printed at enrollment.

Foreground enrollment saves the scoped Machine credential and roots in
`guild-runner/credentials.json` under the user's configuration directory.
Unset `GUILD_RUNNER_TOKEN` and run `guild-runner` to reconnect. Use a distinct
`--config PATH` or `GUILD_RUNNER_CONFIG` for each foreground registration.
Pass `--config=""` to skip persistence. Installed services keep their own
per-Machine configuration.

The service uses a systemd user unit on Linux, a LaunchAgent on macOS or a
login task on Windows. On a headless Linux server enable lingering for the
service account if it must run after logout. The OS service manager supplies
the execution environment. Make any external harness binaries available to
that account. The connector dials out to Guild and needs no inbound port.

Each registration has a private directory under the user's configuration
directory in `guild/connectors/`. The installed credential permits Machine
ticket requests and telemetry. Personal credentials also permit Skill sync
and access to the member's authorized tool artifacts. Session revocation
invalidates the credential. Re-enroll after expiration or revocation.

Run `guild-runner uninstall --server https://guild.example.com --machine-id ID`
to stop a local service and remove its files. Remove the Machine in Guild to
revoke the server registration. See [connector releases](connector-updates.md)
for status, version selection, signed updates and rollback.
