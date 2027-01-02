"""Disposable verification workspace on the same isolated evaluation VM."""

import asyncio
from contextlib import asynccontextmanager
import json
import re


async def docker(*args):
    proc = await asyncio.create_subprocess_exec(
        "docker", *args, stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.PIPE
    )
    out, err = await proc.communicate()
    if proc.returncode:
        raise RuntimeError(f"Docker {args[0]} failed: {err.decode(errors='replace')}")
    return out.decode().strip()


@asynccontextmanager
async def verification_workspace(container_id):
    """Use the immutable trial image without copying live mounts, secrets or writable layers."""
    if not re.fullmatch("[a-f0-9]{12,64}", container_id):
        raise ValueError("Expected a Docker container ID")
    image, memory, cpus = json.loads(await docker(
        "inspect", "--format",
        "[{{json .Image}},{{.HostConfig.Memory}},{{.HostConfig.NanoCpus}}]", container_id,
    ))
    args = ["create", "--network", "none", "--label", f"guild.verifies={container_id}", "--entrypoint", "/bin/sh"]
    if memory:
        args.extend(["--memory", str(memory)])
    if cpus:
        args.extend(["--cpus", str(cpus / 1e9)])
    peer = await docker(*args, image, "-c", "exec sleep infinity")
    try:
        await docker("start", peer)
        yield peer[:12]
    finally:
        await docker("rm", "-f", "-v", peer)
