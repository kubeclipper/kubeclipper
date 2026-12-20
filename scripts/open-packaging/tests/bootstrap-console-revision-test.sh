#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "$0")/../../.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
export PATH="$tmp:$PATH" KC_BUILD_MANIFEST="$tmp/resources.yaml"
export REVISION=$(printf '%040d' 1)
export DIGEST="sha256:$(printf '%064d' 2)"
export TEST_DIR="$tmp"
cat > "$KC_BUILD_MANIFEST" <<YAML
bootstrap:
  consoleRepository: fixture/console
  consoleVersion: v2.0.0
  consoleSourceRevision: "$REVISION"
  consoleImageDigest: $DIGEST
YAML
cat > "$tmp/crane" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
source_ref="ghcr.io/fixture/console/package-v2-bootstrap-console@$DIGEST"
target="mirror/package-v2-bootstrap-console:v2.0.0"
case "$1" in
  digest)
    [[ "$2" == "$target" ]]
    if [[ -f "$TEST_DIR/copied" ]]; then echo "$DIGEST"; else echo MANIFEST_UNKNOWN >&2; exit 1; fi ;;
  copy)
    [[ "$2" == "$source_ref" && "$3" == "$target" ]]
    echo copy >> "$TEST_DIR/copied" ;;
  manifest|config)
    [[ "${!#}" == "$source_ref" ]]
    python3 - "$@" <<'PY'
import json, os, sys
command = sys.argv[1]
platform = sys.argv[3] if len(sys.argv) > 3 else ""
oci = "application/vnd.oci.image."
layers = ["sha256:" + digit * 64 for digit in "34"]
if not platform:
    data = dict(mediaType=oci+"index.v1+json", manifests=[
        dict(platform=dict(os="linux",architecture=arch)) for arch in ("amd64","arm64")])
elif command == "manifest":
    data = dict(mediaType=oci+"manifest.v1+json", config=dict(mediaType=oci+"config.v1+json"),
                layers=[dict(mediaType=oci+"layer.v1.tar+gzip",digest=d) for d in layers])
else:
    arch = platform.split("/")[1]
    rev = os.environ["REVISION"]
    if arch == "arm64" and os.getenv("WRONG_REVISION"):
        rev = "a"*40
    pkg = dict(schemaVersion=2,kind="bootstrap",name="console",version="v2.0.0",sourceRevision=rev,
               platform=dict(os="linux",arch=arch),
               contents=[dict(name=n,layerDigest=d) for n,d in zip(["caddy","kc-console"],layers)])
    labels = {"org.opencontainers.image."+k:v for k,v in dict(title="bootstrap/console",
        version="v2.0.0",source="https://github.com/fixture/console",revision=rev).items()}
    labels["io.kubeclipper.package.manifest"]=json.dumps(pkg)
    data = dict(os="linux",architecture=arch,rootfs=dict(type="layers",diff_ids=layers),config=dict(Labels=labels))
print(json.dumps(data))
PY
    ;;
  *) exit 2 ;;
esac
STUB
chmod +x "$tmp/crane"
mirror() {
  "$root/scripts/open-packaging/publish-bootstrap-console.sh" --registry-prefix mirror --version "$1" --arch amd64
}
if WRONG_REVISION=1 mirror v2.0.0; then exit 1; fi
if mirror v2.0.1; then exit 1; fi
[[ ! -f "$tmp/copied" ]]
mirror v2.0.0
mirror v2.0.0
[[ $(cat "$tmp/copied") == copy ]]
echo "verified pinned Console mirror and idempotent copy"
