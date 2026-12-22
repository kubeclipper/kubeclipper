#!/usr/bin/env bash

set -euo pipefail

manifest=""
registry=""
arch=""
insecure=false
tool=""

usage() {
  cat <<'EOF'
Usage:
  verify-release-manifest.sh --manifest <file> --registry <prefix> [flags]

Checks the exact package, chart, and runtime image references declared by a
release manifest. It is an optional delivery/CI check and never blocks kcctl
cluster creation.

Flags:
  --manifest <file>       release-manifest.yaml.
  --registry <prefix>     Destination Registry prefix.
  --arch <amd64|arm64>    Verify only artifacts supporting this architecture.
  --tool <crane|skopeo>   Registry inspection tool. Default: auto-detect.
  --insecure              Use plain HTTP / skip TLS verification where supported.
  -h, --help              Show this help.
EOF
}

die() {
  echo "error: $*" >&2
  exit 1
}

need_value() {
  [[ $# -ge 2 && -n "$2" ]] || die "$1 requires a value"
}

while [[ $# -gt 0 ]]; do
  case "$1" in
  --manifest) need_value "$@"; manifest="$2"; shift 2 ;;
  --registry) need_value "$@"; registry="${2%/}"; shift 2 ;;
  --arch) need_value "$@"; arch="$2"; shift 2 ;;
  --tool) need_value "$@"; tool="$2"; shift 2 ;;
  --insecure) insecure=true; shift ;;
  -h | --help) usage; exit 0 ;;
  *) die "unknown argument: $1" ;;
  esac
done

[[ -f "$manifest" ]] || die "manifest not found: $manifest"
[[ -n "$registry" ]] || die "--registry is required"
case "$arch" in
"" | amd64 | arm64) ;;
*) die "--arch must be amd64 or arm64" ;;
esac
command -v go >/dev/null 2>&1 || die "Go is required for release manifest validation"
command -v python3 >/dev/null 2>&1 || die "python3 is required"

if [[ -z "$tool" ]]; then
  if command -v crane >/dev/null 2>&1; then
    tool=crane
  elif command -v skopeo >/dev/null 2>&1; then
    tool=skopeo
  else
    die "crane or skopeo is required"
  fi
fi
case "$tool" in
crane | skopeo) command -v "$tool" >/dev/null 2>&1 || die "$tool is required" ;;
*) die "unsupported tool: $tool" ;;
esac

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
python3 - "$root" "$manifest" "$registry" "$arch" "$tool" "$insecure" <<'PY'
import os
import json
import subprocess
import sys

root, manifest, registry, arch, tool, insecure = sys.argv[1:]
result = subprocess.run(
    ["go", "run", "./tools/release-manifest", "--arch", arch or "all", os.path.abspath(manifest)],
    cwd=root, stdout=subprocess.PIPE)
if result.returncode:
    raise SystemExit(result.returncode)
artifacts = json.loads(result.stdout)


def inspect(reference, mode, platform=None):
    if tool == "crane":
        args = ["crane", mode]
        if insecure == "true":
            args.append("--insecure")
        if platform:
            args.extend(["--platform", platform])
        args.append(reference)
    else:
        args = ["skopeo"]
        if platform:
            os_name, architecture = platform.split("/", 1)
            args.extend(["--override-os", os_name, "--override-arch", architecture])
        args.extend(["inspect", "--raw" if mode == "manifest" else "--config", "--retry-times", "3"])
        if insecure == "true":
            args.append("--tls-verify=false")
        args.append("docker://" + reference)
    try:
        return subprocess.run(args, check=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE).stdout
    except subprocess.CalledProcessError as error:
        detail = error.stderr.decode("utf-8", errors="replace").strip() or str(error)
        raise ValueError(f"inspect {reference}: {detail}") from error


def verify(reference, platforms):
    raw = inspect(reference, "manifest")
    image = json.loads(raw)
    descriptors = image.get("manifests")
    indexed = isinstance(descriptors, list)
    if indexed and not platforms:
        raise ValueError("helm-chart requires a platform-independent manifest")
    if not indexed and len(platforms) > 1:
        raise ValueError("single image does not contain all requested platforms")
    for platform in platforms:
        if indexed:
            os_name, architecture = platform.split("/", 1)
            children = [item for item in descriptors
                        if (item.get("platform") or {}).get("os") == os_name
                        and (item.get("platform") or {}).get("architecture") == architecture]
            if not children:
                raise ValueError(f"source index does not contain platform {platform}")
            if len(children) != 1:
                raise ValueError(f"duplicate platform {platform}")
        config = json.loads(inspect(reference, "config", platform))
        actual = f'{config.get("os", "")}/{config.get("architecture", "")}'
        if actual != platform:
            raise ValueError(f"source platform mismatch: expected={platform} actual={actual}")


failed = 0
for artifact in artifacts:
    reference = registry + "/" + artifact["target"]
    if artifact["target"].startswith("package-kubeclipper:") and os.getenv("KC_CANDIDATE_SHA"):
        reference = reference.rsplit(":", 1)[0] + ":candidate-" + os.environ["KC_CANDIDATE_SHA"]
    platforms = artifact.get("platforms") or []
    try:
        verify(reference, [f"linux/{arch}"] if arch and platforms else platforms)
        print(f"ok: {artifact['type']} {reference}")
    except (ValueError, KeyError, TypeError, OSError) as error:
        print(f"invalid: {artifact['type']} {reference}: {error}", file=sys.stderr)
        failed += 1
print(f"verified {len(artifacts) - failed} artifact(s); failures: {failed}")
if failed:
    raise SystemExit(1)
PY
