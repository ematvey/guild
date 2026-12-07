#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 2 ]]; then
  echo "Usage: $0 KAGENT_CHECKOUT IMAGE" >&2
  exit 2
fi

harness_dir=$(cd "$(dirname "$0")" && pwd)
upstream=$(git -C "$1" rev-parse --show-toplevel)
image=$2
revision=558e3d761d8ed2b0d23bfef1867a9d1915210121
version=1.0.1
build=$(mktemp -d)
trap 'git -C "$upstream" worktree remove --force "$build/source" >/dev/null 2>&1 || true; rm -rf "$build"' EXIT

git -C "$upstream" worktree add --detach "$build/source" "$revision"
git -C "$build/source" apply "$harness_dir/kagent-v1-adk.patch"

cd "$build/source/go"
go test ./adk/pkg/a2a ./adk/pkg/models
go test ./adk/pkg/mcp -run TestLifecycleClient
mkdir -p "$build/image"
CGO_ENABLED=0 go build -trimpath \
  -ldflags "-X github.com/kagent-dev/kagent/go/core/internal/version.Version=$version" \
  -o "$build/image/app" ./adk/cmd
docker build --build-arg "BASE_IMAGE=ghcr.io/kagent-dev/kagent/golang-adk:$version" \
  -f "$harness_dir/Dockerfile" -t "$image" "$build/image"
