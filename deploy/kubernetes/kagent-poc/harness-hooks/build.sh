#!/usr/bin/env bash
set -euo pipefail

if [[ $# -lt 2 || $# -gt 3 ]]; then
  echo "Usage: $0 KAGENT_CHECKOUT IMAGE_PREFIX [ADK_OVERLAY_PATCH]" >&2
  exit 2
fi
patch_dir=$(cd "$(dirname "$0")" && pwd)
upstream=$(git -C "$1" rev-parse --show-toplevel)
prefix=$2
overlay=${3:-}
if [[ -n "$overlay" ]]; then
  overlay=$(realpath "$overlay")
fi
revision=558e3d761d8ed2b0d23bfef1867a9d1915210121
build=$(mktemp -d)
trap 'git -C "$upstream" worktree remove --force "$build/source" >/dev/null 2>&1 || true; rm -rf "$build"' EXIT

git -C "$upstream" worktree add --detach "$build/source" "$revision"
git -C "$build/source" apply "$patch_dir/kagent-v1-hooks.patch"
if [[ -n "$overlay" ]]; then
  git -C "$build/source" apply "$overlay"
fi
cd "$build/source/go"
go test ./adk/pkg/a2a ./core/internal/translator ./core/cmd/guild-memory-hooks ./core/internal/service/agentidentity
for component in adk controller memory; do
  case "$component" in
    adk) package=./adk/cmd; base=ghcr.io/kagent-dev/kagent/golang-adk:1.0.1 ;;
    controller) package=./core/cmd/controller; base=ghcr.io/kagent-dev/kagent/controller:1.0.1 ;;
    memory) package=./core/cmd/guild-memory-hooks; base=alpine:3.24 ;;
  esac
  output="$build/$component"
  mkdir -p "$output"
  CGO_ENABLED=0 go build -trimpath -ldflags "-X github.com/kagent-dev/kagent/go/core/internal/version.Version=1.0.1" -o "$output/app" "$package"
  docker build --build-arg "BASE_IMAGE=$base" -f "$patch_dir/Dockerfile" -t "$prefix-$component" "$output"
done
