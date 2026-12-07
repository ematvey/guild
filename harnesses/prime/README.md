# Prime Agent harness

This optional kagent BYO Harness runs Prime Agent inside a Substrate Actor. A
small Go shim consumes the compiled kagent configuration, serves kagent's A2A
runtime contract, and forwards turns to Prime Agent's loopback JSON-RPC
endpoint. It uses the stock kagent task store and controller. Prime Agent
state is stored under `/data/prime`.

Build the image from this directory and push it to a registry visible to
atelet. The image uses the official [Prime Agent v0.10.7 release][prime] and
verifies its Linux archive against the pinned SHA-256. The archive's license
and third-party notices remain in the image. The shim is built against the
kagent v1.0.1 source commit.

```sh
image=registry.example.com/guild/prime-harness:0.10.7-kagent1.0.1
docker build -t "$image" .
docker push "$image"
docker inspect --format '{{index .RepoDigests 0}}' "$image"
```

Set the printed digest, worker pool, and snapshot location in
[example.yaml](example.yaml). Apply the Harness to the kagent namespace.
Select it when provisioning an Agent and supply an installation ModelConfig
that routes through the shared Gateway.

The shim maps the Agent instructions, model, directory skills, and compatible
MCP bindings. It skips remote MCP bindings that require approval, declare a
tool allowlist, or use legacy SSE transport. The Harness does not advertise
Guild lifecycle hooks, interactive questions, or cancellation. Use an Agent
and tools configured for those limits.

[prime]: https://github.com/PrimeIntellect-ai/prime-agent/releases/tag/v0.10.7
