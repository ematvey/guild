# Built-in sandbox runtime

Guild runs sandbox file and shell operations in isolated Substrate Actors.
The built-in image runs `guild-sandboxd` and comes from
[`harnesses/sandbox/Dockerfile`](../harnesses/sandbox/Dockerfile). Build with
the repository root as context.

```sh
docker build -f harnesses/sandbox/Dockerfile -t "$sandbox_image" .
```

Publish the image to a registry the Substrate WorkerPool can pull from.
Set `substrate.sandboxImage` in the Guild chart to the published image
reference. The chart passes it as `GUILD_SANDBOX_IMAGE`.

The worker creates or resumes an Actor when a Turn uses a sandbox tool.
The [`SandboxService` protocol](../proto/guild/sandbox/v1/sandbox.proto)
defines shell execution, cancellation, file staging, and artifact reads.
The daemon serves gRPC through `atenet-router` and exposes `/readyz` on
its health port. Sandboxes have a persistent `/data` volume and deny network
egress by default.

`Exec` stores idempotency records in `/data/.idem/`. A retry can return a
completed result from that volume. If the record indicates that an execution
started but its outcome is unknown, the daemon declines to run it again.
