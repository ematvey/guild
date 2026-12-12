#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PROTO_DIR="${ROOT_DIR}/proto"
OUT_DIR="${ROOT_DIR}/server/pkg/harnesspb"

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

mkdir -p "${OUT_DIR}"

protoc \
  -I "${PROTO_DIR}" \
  --go_out="${OUT_DIR}" \
  --go_opt=paths=source_relative \
  --go-grpc_out="${OUT_DIR}" \
  --go-grpc_opt=paths=source_relative \
  "${PROTO_DIR}/guild/harness/v1/harness.proto"

# protoc with paths=source_relative places files under guild/harness/v1/;
# flatten into server/pkg/harnesspb/ so the package lives directly at guild.dev/server/pkg/harnesspb.
mv "${OUT_DIR}/guild/harness/v1/harness.pb.go" "${OUT_DIR}/harness.pb.go"
mv "${OUT_DIR}/guild/harness/v1/harness_grpc.pb.go" "${OUT_DIR}/harness_grpc.pb.go"
rm -rf "${OUT_DIR}/guild"

echo "Generated ${OUT_DIR}/harness.pb.go and ${OUT_DIR}/harness_grpc.pb.go"
