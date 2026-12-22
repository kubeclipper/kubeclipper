#!/usr/bin/env bash

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
workdir="$(mktemp -d -t kc-release-skopeo.XXXXXX)"
trap 'rm -rf "$workdir"' EXIT

mkdir -p "$workdir/bin"
chart_manifest='{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{},"layers":[]}'
amd64_digest="sha256:$(printf 'a%.0s' {1..64})"
arm64_digest="sha256:$(printf 'b%.0s' {1..64})"
runtime_manifest="$(printf '{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[{"digest":"%s","platform":{"os":"linux","architecture":"amd64"}},{"digest":"%s","platform":{"os":"linux","architecture":"arm64"}}]}' "$amd64_digest" "$arm64_digest")"

printf '%s' "$runtime_manifest" > "$workdir/package.json"
printf '%s' "$chart_manifest" > "$workdir/chart.json"
printf '%s' "$runtime_manifest" > "$workdir/runtime.json"

cat > "$workdir/bin/skopeo" <<'EOF'
#!/usr/bin/env python3
import json
import os
from pathlib import Path
import sys

args = sys.argv[1:]
assert "inspect" in args and args[args.index("--retry-times") + 1] == "3"
name = args[-1].rsplit("/", 1)[-1].split(":", 1)[0]
if name == "package-kubeclipper":
    name = "package"
if "--raw" in args:
    sys.stdout.write(Path(os.environ[f"FAKE_{name.upper()}_MANIFEST"]).read_text())
else:
    assert "--config" in args
    assert args[args.index("--override-os") + 1] == "linux"
    arch = args[args.index("--override-arch") + 1]
    config = {"os": "linux", "architecture": arch if name == "package" else os.getenv("FAKE_RUNTIME_ARCH") or arch}
    print(json.dumps(config))
EOF
chmod +x "$workdir/bin/skopeo"

cat > "$workdir/release.yaml" <<EOF
apiVersion: delivery.kubeclipper.io/v1alpha1
kind: ReleaseManifest
metadata: {name: test, version: v1.0.0}
registry: registry.example.com/project
artifacts:
- type: package-image
  component: {kind: bootstrap, name: kubeclipper, version: v1.0.0}
  target: package-kubeclipper:v1.0.0
  platforms: [linux/amd64, linux/arm64]
- type: helm-chart
  component: {kind: cni, name: calico, version: v1}
  target: chart:v1
- type: runtime-image
  component: {kind: k8s, name: k8s, version: v1}
  target: runtime:v1
  platforms: [linux/amd64, linux/arm64]
EOF

export FAKE_PACKAGE_MANIFEST="$workdir/package.json"
export FAKE_CHART_MANIFEST="$workdir/chart.json"
export FAKE_RUNTIME_MANIFEST="$workdir/runtime.json"
output="$(PATH="$workdir/bin:$PATH" "$ROOT/scripts/release/verify-release-manifest.sh" \
  --manifest "$workdir/release.yaml" \
  --registry registry.example.com/project \
  --tool skopeo)"
grep -Fq 'verified 3 artifact(s); failures: 0' <<< "$output"

if PATH="$workdir/bin:$PATH" FAKE_CHART_MANIFEST="$workdir/runtime.json" "$ROOT/scripts/release/verify-release-manifest.sh" \
  --manifest "$workdir/release.yaml" --registry registry.example.com/project --tool skopeo > "$workdir/failure.log" 2>&1; then
  echo 'verification accepted an image index as a Helm chart' >&2
  exit 1
fi
grep -Fq 'helm-chart requires a platform-independent manifest' "$workdir/failure.log"

printf '{"schemaVersion":2,"manifests":[{"digest":"%s","platform":{"os":"linux","architecture":"amd64"}}]}' "$amd64_digest" > "$workdir/package.json"
if PATH="$workdir/bin:$PATH" "$ROOT/scripts/release/verify-release-manifest.sh" \
  --manifest "$workdir/release.yaml" --registry registry.example.com/project --tool skopeo > "$workdir/failure.log" 2>&1; then
  echo 'verification accepted a package missing arm64' >&2
  exit 1
fi
grep -Fq 'source index does not contain platform linux/arm64' "$workdir/failure.log"
printf '%s' "$runtime_manifest" > "$workdir/package.json"
if PATH="$workdir/bin:$PATH" FAKE_RUNTIME_ARCH=amd64 "$ROOT/scripts/release/verify-release-manifest.sh" \
  --manifest "$workdir/release.yaml" --registry registry.example.com/project --tool skopeo > "$workdir/failure.log" 2>&1; then
  echo 'verification accepted an amd64 runtime as arm64' >&2
  exit 1
fi
grep -Fq 'source platform mismatch: expected=linux/arm64 actual=linux/amd64' "$workdir/failure.log"

cat > "$workdir/amd64-only.yaml" <<EOF
apiVersion: delivery.kubeclipper.io/v1alpha1
kind: ReleaseManifest
metadata: {name: test, version: v1.0.0}
registry: registry.example.com/project
artifacts:
- type: package-image
  component: {kind: bootstrap, name: kubeclipper, version: v1.0.0}
  target: package-kubeclipper:v1.0.0
  platforms: [linux/amd64]
EOF
if PATH="$workdir/bin:$PATH" "$ROOT/scripts/release/verify-release-manifest.sh" \
  --manifest "$workdir/amd64-only.yaml" --arch arm64 --registry registry.example.com/project --tool skopeo > "$workdir/empty.log" 2>&1; then
  echo 'verification accepted an empty platform selection' >&2
  exit 1
fi
grep -Fq 'no release artifacts selected for arm64' "$workdir/empty.log"

sed '/^  target: runtime:/a\  source: registry.example.com/project/runtime:v1' "$workdir/release.yaml" > "$workdir/legacy.yaml"
if PATH="$workdir/bin:$PATH" "$ROOT/scripts/release/verify-release-manifest.sh" \
  --manifest "$workdir/legacy.yaml" --registry registry.example.com/project --tool skopeo > "$workdir/legacy.log" 2>&1; then
  echo 'verification accepted a legacy source field' >&2
  exit 1
fi
grep -Fq 'field source not found' "$workdir/legacy.log"

echo "release manifest skopeo verification test passed"
