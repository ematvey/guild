---
name: guild-dev-deploy
description: Deploy a merged Guild commit to a development installation. Use after a Guild server, client, or migration change is merged to develop and the user asks to deploy or test it on a development environment. Never use this skill for production.
---

# Guild development deployment

This skill deploys a merged commit to a development installation. Do not use
it for production. Read `docs/deploy-nuances.md` sections 1, 2, 7, and 10 and
`docs/clients.md` section 4 first.

## 1. Resolve the installation and source

Get the installation configuration from the operator or its maintained
deployment files:

- Kubernetes context, namespace, Helm release, and maintained values file
- Image registry or node image import method
- Public origin
- Release pin name, when the installation uses release pins
- Development database access, when verification needs it

Confirm that the target is the development installation. Stop if any value
points to production.

Use the exact merged commit from `origin/develop`:

```bash
git fetch origin
git rev-parse origin/develop
```

Start from a clean checkout of that commit. Do not edit version files on the
branch.

## 2. Choose the server version

Use the preview version for the source commit. The committed product version
must stay stable. A preview version uses the form
`<next-stable>-dev.<build-number>`.

When the installation uses a published preview release, prefer the version and
commit that the develop CI release records for that commit. Pin the preview
release for the installation before rolling the server:

```bash
node scripts/release.mjs pin "<installation>" "client-v<version>" --pending
```

The local builder can also calculate a preview version. Pass a positive build
number such as the current millisecond timestamp:

```bash
build="$(date +%s%3N)"
version="$(node scripts/release.mjs preview-version "$build")"
```

## 3. Build the image

Build from the repository root with the exact commit and preview version:

```bash
commit="<full-commit-sha>"
version="<preview-version>"
image="<registry>/server:${commit:0:8}"

DOCKER_BUILDKIT=1 docker build -f Dockerfile.server \
  --build-arg "GUILD_BUILD_COMMIT=$commit" \
  --build-arg "GUILD_BUILD_VERSION=$version" \
  -t "$image" .
```

Use an immutable tag that identifies the commit. Run long builds detached as
described in `docs/deploy-nuances.md` section 7. Check the job exit status
before you deploy.

## 4. Publish and roll out

Push the image to the installation registry, or import it into the cluster
runtime according to the installation configuration. Confirm that every
eligible node can pull or resolve the image.

Update the installation's maintained image value and run the Helm upgrade:

```bash
helm upgrade "<release>" "<chart>" --kube-context "<context>" \
  --namespace "<namespace>" -f "<values-file>" \
  --set image="$image" --wait --timeout 10m
```

Do not put deployment credentials or values in the repository.

## 5. Verify

Verify the running identity:

```bash
curl -fsS "<origin>/api/v1/health" \
  | jq -e --arg version "$version" --arg commit "$commit" \
    '.status == "ok" and .version == $version and .commit == $commit'
```

Verify that the served Work bundle matches the image:

```bash
curl -fsS "<origin>/thread/x" | grep -oE 'index-[A-Za-z0-9_-]+\.js'
```

When the installation has a desktop preview release, verify
`/api/v1/updates/latest.json` returns `200` with that version in `version` and
`server_version`, plus signed download URLs for all four platform keys in
`platforms`. Verify the commit through `/api/v1/health` and the published
`release.json`. Then finish the pin change:

```bash
node scripts/release.mjs pin "<installation>" "client-v<version>" \
  && node scripts/release.mjs unpin "<installation>" --pending
```

Run the relevant smoke test. For a schema migration, verify the migration row
exists and inspect the affected data. When the change affects the UI, record
the pull-request proof video from this deployed origin, as the `guild-sdlc`
skill requires. Replace or delete proof videos that the UI change made
obsolete.

Report the version, commit, Helm revision, health result, and checks that
passed.
