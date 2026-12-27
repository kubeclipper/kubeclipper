#!/usr/bin/env bash
set -euo pipefail

[[ $# == 3 && -x "$1" && -d "$2" && -d "$3" ]] || {
  echo 'usage: promote-core-tag.sh RELEASE_PROOF_BIN GATED_INVENTORY_DIR EXTRACTED_CLI_DIR' >&2
  exit 2
}
"$1" --manifest "$2/release-manifest.yaml" --proof "$2/release-proof.json" --output "$3" promote
