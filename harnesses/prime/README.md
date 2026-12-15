# Legacy Prime Agent kagent BYO Harness

`harnesses/prime` is a legacy kagent BYO Harness for the old A2A contract. It is not compatible with the current `guild.harness.v1.HarnessService` gRPC contract. The server does not seed this image, and the Helm chart does not reference it. Use [`harnesses/prime-v2`](../prime-v2/README.md) for the current Prime Harness. See [docs/harnesses.md](../../docs/harnesses.md) for the current authoring contract.

The image runs Prime Agent v0.10.7 inside a Substrate Actor. A Go shim consumes the compiled kagent configuration, serves kagent's A2A runtime contract, and forwards turns to Prime Agent's loopback JSON-RPC endpoint. It uses the old kagent task store and controller. Prime Agent state is stored under `/data/prime`.

The image uses the official [Prime Agent v0.10.7 release](https://github.com/PrimeIntellect-ai/prime-agent/releases/tag/v0.10.7) and verifies its Linux archive against a pinned SHA-256. The shim builds against kagent 1.0.1 source.

```sh
image=registry.example.com/platform/prime-harness:0.10.7-kagent1.0.1
docker build -f harnesses/prime/Dockerfile -t "$image" harnesses
docker push "$image"
docker inspect --format '{{index .RepoDigests 0}}' "$image"
```

The old shim maps Agent instructions, model, directory skills, and compatible MCP bindings. It skips remote MCP bindings that require approval, declare a tool allowlist, or use legacy SSE transport. In `--mode a2a`, Prime keeps the old A2A Task `WORKING` while spawned RLM subagents are active and settles only after they finish. The shim forwards `CancelTask` so active subagents stop when a Task is cancelled. `example.yaml` is the old kagent `Harness` manifest.

The old shim implements the legacy A2A extensions for turn instructions, manual compaction, context occupancy, and runtime phases. It does not advertise streaming thinking because `prime-agent` v0.10.7 does not emit thinking parts over its A2A endpoint. It also supports `KAGENT_LIFECYCLE_MCP` lifecycle hooks.

The current Prime v2 image replaces this A2A shim with `server/cmd/guild-harness-prime` and the `guild.harness.v1` gRPC contract.
