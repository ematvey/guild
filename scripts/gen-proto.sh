#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PROTO_DIR="${ROOT_DIR}/proto"

if ! command -v protoc >/dev/null 2>&1; then
  echo "error: protoc is required" >&2
  exit 1
fi

for plugin in protoc-gen-go protoc-gen-go-grpc; do
  if ! command -v "${plugin}" >/dev/null 2>&1; then
    echo "error: ${plugin} not found on PATH (install via go install)" >&2
    exit 1
  fi
done

protos=(guild/sandbox/v1/sandbox.proto)
if [[ -f "${PROTO_DIR}/guild/harness/v1/harness.proto" ]]; then
  protos+=(guild/harness/v1/harness.proto)
fi

protoc -I "${PROTO_DIR}" \
  --go_out="${ROOT_DIR}/server" --go_opt=module=guild.dev/server \
  --go-grpc_out="${ROOT_DIR}/server" --go-grpc_opt=module=guild.dev/server \
  "${protos[@]}"
