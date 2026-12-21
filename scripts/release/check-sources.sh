#!/usr/bin/env bash

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

cd "$ROOT"

patterns=(
  'oss\.kubeclipper\.io/packages'
  'OFFLINE_URL'
  '/data/tarball'
  '/data/tarballs'
  'scp .*tarball'
  '192\.168\.'
  'aliyuncs\.com/.*99cloud'
  'sh-package'
)

failed=false
for pattern in "${patterns[@]}"; do
  if command -v rg >/dev/null 2>&1; then
    if rg -n "$pattern" scripts/release packaging .github \
      --glob '!*.md' \
      --glob '!scripts/release/check-sources.sh'; then
      failed=true
    fi
  else
    if find scripts/release packaging .github \
      -type f ! -name '*.md' ! -path '*/check-sources.sh' \
      -exec grep -nE "$pattern" {} +; then
      failed=true
    fi
  fi
done

if [[ "$failed" == true ]]; then
  echo "open packaging source check failed: internal/static-server dependency detected" >&2
  exit 1
fi

echo "open packaging source check passed"
