#!/usr/bin/env bash

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "$SCRIPT_DIR/bootstrap-packages/common.sh"

registry_prefix=""
version=""
arch="$(go env GOARCH 2>/dev/null || echo amd64)"

usage() {
  cat <<'EOF'
Usage:
  publish-bootstrap-console.sh --version <version> [flags]

Copies the pinned dual-platform Console package from GHCR to:
  <registry-prefix>/package-v2-bootstrap-console:<version>

Contents:
  caddy
  kc-console

Flags:
  --registry-prefix <ref>  Registry prefix used to publish the package image. Default: ghcr.io/kubeclipper/kubeclipper.
  --version <version>      KubeClipper/console version, e.g. v2.0.0.
  --arch <arch>            Accepted for bootstrap CLI consistency. Always preserves the full index.
  -h, --help               Show this help.
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
  --registry-prefix) need_value "$@"; registry_prefix="$2"; shift 2 ;;
  --version) need_value "$@"; version="$2"; shift 2 ;;
  --arch) need_value "$@"; arch="$2"; shift 2 ;;
  -h | --help) usage; exit 0 ;;
  *) die "unknown argument: $1" ;;
  esac
done

[[ -n "$version" ]] || die "--version is required"
[[ "$arch" == amd64 || "$arch" == arm64 || "$arch" == all ]] || die "invalid architecture"
exec "$SCRIPT_DIR/publish-component-release.sh" bootstrap-console \
  ghcr.io/kubeclipper/console "${registry_prefix:-$DEFAULT_REGISTRY_PREFIX}" "$version"
