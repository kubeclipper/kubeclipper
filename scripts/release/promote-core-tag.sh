#!/usr/bin/env bash
set -euo pipefail

repo="${1%/}/package-kubeclipper"
version="$2"
revision="$3"
[[ "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ && "$revision" =~ ^[0-9a-f]{40}$ ]] || exit 1

# Resolve the candidate once so both platform checks and the tag use the same index.
digest="$(crane digest "$repo:candidate-$revision")"
for arch in amd64 arm64; do
  crane config --platform "linux/$arch" "$repo@$digest" | python3 -c '
import json, sys
config = json.load(sys.stdin)
if config["os"] != "linux" or config["architecture"] != sys.argv[1]:
    raise SystemExit("unexpected core platform")
if config["config"]["Labels"]["org.opencontainers.image.revision"] != sys.argv[2]:
    raise SystemExit("core revision mismatch")
' "$arch" "$revision"
done
crane tag "$repo@$digest" "$version"
[[ "$(crane digest "$repo:$version")" == "$digest" ]] || { echo "release tag digest mismatch" >&2; exit 1; }
