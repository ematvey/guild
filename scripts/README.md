# scripts

Run every script from the repo root. Each file's header comment has the full
usage.

## Gate and release

| Script | What it does |
| --- | --- |
| `check.sh` | The quality gate: every baseline check concurrently, one summary (`--fast`, `--only <name>`). |
| `check-windows.sh` | Windows compile check for the engine; exits 2 (SKIP) without the `x86_64-pc-windows-gnu` target. Run by `check.sh`. |
| `check-identifiers.py` | Fails on personal identifiers and email domains outside the documentation domains. Run by `check.sh`. |
| `coherence/` | The coherence floor and domain model (`npm run coherence`); see `coherence/README.md`. |
| `bump-version.sh <semver>` | Sets the committed product version on master; `--sync` synchronizes master’s version; `--build` stamps a disposable preview (`docs/clients.md` §4). |
| `release-clients.sh` | Local preview entry point; cross-builds all six signed desktop artifacts through the isolated release orchestrator. |
| `release.mjs` | Version policy, automatic release support, pinned preview retention (`pin`, `prune`), isolated preview builds, native artifact collection and complete GitHub publication; `configure` installs the repository rule and master-only release credentials (`--help`). |
| `release.test.mjs` | Executable version-policy and publication checks (`node --test scripts/release.test.mjs`). |
| `zig-link-dedup.sh` | Linker wrapper `release-clients.sh` uses for the macOS builds: drops repeated `-framework` flags before zig links. |

## Development tools

| Script | What it does |
| --- | --- |
| `gen-proto.sh` | Regenerates the Go harness protobuf bindings in `server/pkg/harnesspb` from `proto/`. |
| `e2e-browser.sh` | Runs the Chromium browser E2E suite against the Work client, Control Center, Go server, embedded PostgreSQL, and mock backends. |
