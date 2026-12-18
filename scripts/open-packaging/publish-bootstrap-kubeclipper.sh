#!/usr/bin/env bash

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "$SCRIPT_DIR/bootstrap-packages/common.sh"

registry_prefix=""
version=""
arch="$(go env GOARCH 2>/dev/null || echo amd64)"
arch_explicit=false

usage() {
  cat <<'EOF'
Usage:
  publish-bootstrap-kubeclipper.sh --version <version> [flags]

Publishes:
  <registry-prefix>/package-v2-bootstrap-kubeclipper:<version>

Contents:
  kubeclipper-server
  kubeclipper-agent
  kcctl

Flags:
  --registry-prefix <ref>  Registry prefix used to publish the package image. Default: ghcr.io/kubeclipper/kubeclipper.
  --version <version>      Package image version, e.g. v2.0.0.
  --arch <arch>            Target architecture. Default: go env GOARCH.
  -h, --help               Show this help.
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
  --registry-prefix) need_value "$@"; registry_prefix="$2"; shift 2 ;;
  --version) need_value "$@"; version="$2"; shift 2 ;;
  --arch) need_value "$@"; arch="$2"; arch_explicit=true; shift 2 ;;
  -h | --help) usage; exit 0 ;;
  *) die "unknown argument: $1" ;;
  esac
done

# Guard against publishing the host's default architecture implicitly from a
# developer machine. CI passes each Linux target architecture explicitly.
guard_bootstrap_publish_arch "$arch" "$arch_explicit"

init_bootstrap_publish_workspace

build_core_binaries

server_path="$(find_asset kubeclipper-server)" || die "missing kubeclipper-server after build"
agent_path="$(find_asset kubeclipper-agent)" || die "missing kubeclipper-agent after build"
kcctl_path="$(find_asset kcctl)" || die "missing kcctl after build"

verify_core_binary_metadata "$server_path"
verify_core_binary_metadata "$agent_path"
verify_core_binary_metadata "$kcctl_path"

publish_bootstrap_package "kubeclipper" \
  "$server_path" "kubeclipper-server" \
  "$agent_path" "kubeclipper-agent" \
  "$kcctl_path" "kcctl"
