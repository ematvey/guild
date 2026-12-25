---
name: guild-release
description: Run the Guild stable release procedure. Use when the user asks for a release PR, release to master, stable desktop build, production deployment, or the standard release process. Covers promotion PR, review wait, master merge, release builds, and production rollout.
---

# Guild stable release

Read `docs/clients.md` section 4, `docs/deploy-nuances.md` sections 1 and 10,
and `AGENTS.md` before you start. Perform a production deployment only when
the user explicitly requests it.

## 1. Choose the target version

Confirm that `origin/develop` has the intended changes and a stable committed
version. Read the current master version and the next patch:

```bash
git fetch origin
node scripts/release.mjs version origin/master
node scripts/release.mjs next-version
```

Use the target stable version `X.Y.Z`. Do not change product version files in
the release branch. Only the master release workflow changes committed
versions.

## 2. Open the release PR

Always cut a dedicated `release/X.Y.Z` branch in its own worktree from the exact
intended cutoff commit on `origin/develop` (default `origin/develop`, or an
earlier commit on `origin/develop` when newer merges must stay out of `X.Y.Z`).
Never open a promotion PR directly from `develop` to `master`:

```bash
git worktree add -b release/X.Y.Z <worktree-path> <cutoff-commit-or-origin/develop>
cd <worktree-path>
git push -u origin release/X.Y.Z
```

Open a PR to `master` with the exact title `Release X.Y.Z`:

```bash
gh pr create --base master --head release/X.Y.Z \
  --title "Release X.Y.Z" --body "<summary of included changes>"
```

Confirm that the PR contains only the intended changes from the cutoff and no
version bump. Because `release/X.Y.Z` is isolated from the moving tip of
`develop`, concurrent merges to `develop` do not leak into the release during
review or CI. If a review or check asks for a code fix, land the fix through a
normal PR to `develop` (branching the fix from the release base when needed),
then merge or cherry-pick only that fix into `release/X.Y.Z` — do not blindly
merge `origin/develop` if unrelated commits have landed since the cutoff. Retire
the `release/X.Y.Z` worktree and branch once the release PR merges.

## 3. Wait for review and checks

Comment `@codex review` on the release PR (automatic review is off), then wait
for all required checks and the Codex review. Read every finding. Fix real
issues, comment `@codex review` again, and wait.

Merge the release PR with a merge commit. Confirm that merge starts the
**Release clients** workflow on `master`.

## 4. Wait for the stable release builds

Wait for the master workflow to finish. Verify:

- The workflow created and published the stable signed GitHub Release for
  `X.Y.Z`.
- `release.json` reports version `X.Y.Z`, the exact source commit, and all
  four platforms.
- `master` has the version commit `release: version X.Y.Z`.
- The workflow synchronized the version back to `develop` through its sync
  PR.

A failed, incomplete, or missing release blocks production deployment. A
`204` from `/api/v1/updates/latest.json` means the release is missing or
incompatible; do not deploy and roll back if already deployed.

Read the exact source commit and version from the published `release.json`.
Build server, gateway, and harness images from that exact commit with the
stable version.

## 5. Deploy production

Get the installation configuration from the operator or its maintained
deployment files:

- Kubernetes context, namespace, Helm release, and maintained values file
- Image registry and Substrate actor registry
- Public origin
- Release repository setting

Confirm that every target is production and that the user requested this
deployment.

Build and push the images from the exact `release.json` commit. Stamp the
server with the same stable version and commit. Push each harness image to the
Substrate actor registry and verify that its digest resolves there.

Update the maintained image values and run the Helm upgrade:

```bash
helm upgrade "<release>" "<chart>" --kube-context "<context>" \
  --namespace "<namespace>" -f "<values-file>" \
  --set image="<server-image>" --wait --timeout 10m
```

Do not deploy a branch commit, a preview version, or a local image to
production.

## 6. Verify production

Verify the running identity:

```bash
curl -fsS "<origin>/api/v1/health" \
  | jq -e --arg version "X.Y.Z" --arg commit "<release-commit>" \
    '.status == "ok" and .version == $version and .commit == $commit'
```

Verify the desktop update manifest. It has no `commit` field; check the commit
through `/api/v1/health` and the published `release.json`:

```bash
curl -fsS "<origin>/api/v1/updates/latest.json" \
  | jq -e --arg version "X.Y.Z" \
    '.version == $version and .server_version == $version and
     (.platforms | length) == 4 and
     ([.platforms[] | (.url | length > 0) and (.signature | length > 0)] | all)'
```

Check that all four platform download URLs are signed and returned with `200`.
Then submit one test turn and verify that the actor starts.

Report the version, commit, release URL, workflow result, Helm revision,
health result, updater manifest result, and test turn result.
