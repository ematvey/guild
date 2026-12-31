# Machine connector releases

The installed `guild-runner run --config PATH` service has one stable launcher
and one worker per registration. The launcher selects and verifies the worker
on every start. This works on Windows without overwriting a running image.
The launcher itself ships with the installation. A trusted desktop attachment
or standalone installation refreshes an older launcher on disk and can add a
missing public key. A running service picks up this change on the next launch.
An installation preserves existing keys, version pins and newer signed workers.
A foreground runner launched
without a registration file does not update itself.

## Sign a worker

Use a separate Ed25519 key for connector releases. Keep its base64-encoded
32-byte seed in a private file on the signing host, outside the release tree.
Set `GUILD_RUNNER_SEED_FILE` to that path. Run these commands in `server/`
with `OUT` set to a staging directory, `GOOS` and `GOARCH` set to the target,
and `GUILD_RUNNER_VERSION` set to a strictly increasing positive decimal
release number. Use the same sequence for desktop bundles and standalone
builds. Unix seconds are suitable for one release per second.

```sh
export GUILD_RUNNER_PUBLIC_KEY="$(go run ./cmd/guild-runner-release -public-key)"
platform="$GOOS-$GOARCH"
GOOS="$GOOS" GOARCH="$GOARCH" CGO_ENABLED=0 go build -trimpath \
  -ldflags "-X main.connectorVersion=$GUILD_RUNNER_VERSION -X main.connectorPublicKey=$GUILD_RUNNER_PUBLIC_KEY" \
  -o "$OUT/runner-$platform" ./cmd/guild-runner
go run ./cmd/guild-runner-release -platform "$platform" \
  -version "$GUILD_RUNNER_VERSION" -out "$OUT/releases" "$OUT/runner-$platform"
```

Keep target variables local to the build command when cross-compiling so
the signer runs on the host. Complete any platform signing of the executable
before signing its release manifest. Supply the public key and release number
to the desktop build as well. Distribute the initial launcher through a trusted
installer. A build without a pinned public key needs a trusted local
`GUILD_RUNNER_PUBLIC_KEY` in the service environment to enable updates.

Publish the contents of `$OUT/releases` to a durable read-only mount on
each Guild server replica. Set `GUILD_RUNNER_RELEASE_DIR` to the mount path.
Publish the immutable numbered binary and manifest first, then replace
`latest.json` atomically for the target. Keep numbered releases available
for pinned machines. The public endpoint serves only platform-specific
numbered binaries, numbered manifests and the latest manifest.
The request carries no Machine credential.

## Choose and verify an update

The service checks the paired server on first Machine socket admission and
every 15 minutes. Set `GUILD_RUNNER_UPDATES` in the service environment to
`auto` (default), `manual` (only apply on request), or `off` (disable both).
The Machine owner for a personal registration or an Org admin for a Team
registration uses a signed-in session for these operations.

- `GET /api/v1/machines/{id}/connector` returns installed and available release
  numbers, pin, update state and automatic mode from the connected worker.
- `POST /api/v1/machines/{id}/connector` with `{"version":"123"}` requests and
  pins a specific signed version. `{"version":"latest"}` follows the latest
  release again. HTTP 202 means the worker queued the request. A busy,
  offline or disabled worker rejects it. Check the installed version and
  state after reconnection.

The worker verifies the signed platform, release number, size and SHA-256
digest against its local key. It rejects downgrades. Once the candidate is
staged it closes admission, waits for outstanding work and exits. The launcher
starts the new worker. Its first server `hello` commits the active release.
If the candidate fails to start or misses admission within 90 seconds, the
launcher resumes the previous worker and suppresses automatic retries for
that release. A remote request can retry it. Check service logs for the cause.
The admission deadline applies only to the trial worker before it accepts work.
