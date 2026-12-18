#!/usr/bin/env bash

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
workdir="$(mktemp -d)"
trap 'rm -rf "$workdir"' EXIT

cat > "$workdir/images.lock" <<'EOF'
resource	version	arch	source	target
k8s	v1.36.1	amd64	registry.k8s.io/kube-apiserver:v1.36.1	unused
EOF

cat > "$workdir/crane" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
case "$1" in
digest)
  if [[ "$2" == registry.k8s.io/* ]]; then
    echo "${SOURCE_DIGEST:?}"
  elif [[ -n "${TARGET_DIGEST_ERROR:-}" ]]; then
    echo "$TARGET_DIGEST_ERROR" >&2
    exit 1
  elif [[ -s "$COPY_LOG" ]]; then
    echo "${WRITTEN_DIGEST:-$SOURCE_DIGEST}"
  elif [[ -n "${TARGET_DIGEST:-}" ]]; then
    echo "$TARGET_DIGEST"
  else
    echo 'MANIFEST_UNKNOWN: manifest unknown' >&2
    exit 1
  fi
  ;;
copy) printf '%s\n' "$2 -> $3" >> "${COPY_LOG:?}" ;;
*) exit 2 ;;
esac
EOF
chmod +x "$workdir/crane"

export PATH="$workdir:$PATH"
export COPY_LOG="$workdir/copies"
export SOURCE_DIGEST="sha256:1111111111111111111111111111111111111111111111111111111111111111"
old="sha256:2222222222222222222222222222222222222222222222222222222222222222"
publish() {
  : > "$COPY_LOG"
  "$ROOT/scripts/open-packaging/push-runtime-images.sh" \
    --images-lock "$workdir/images.lock" --image-registry registry.example/kubeclipper --tool crane \
    > "$workdir/output" 2> "$workdir/errors"
}

TARGET_DIGEST="$SOURCE_DIGEST" publish
grep -Fq 'already matches source, skip' "$workdir/output"
[[ ! -s "$COPY_LOG" ]]

for digest in "" "$old"; do
  TARGET_DIGEST="$digest" publish
  [[ "$(cat "$COPY_LOG")" == "registry.k8s.io/kube-apiserver:v1.36.1 -> registry.example/kubeclipper/kube-apiserver:v1.36.1" ]]
done

if TARGET_DIGEST="$old" WRITTEN_DIGEST="$old" publish; then
  echo "expected the stale digest after copy to be rejected" >&2
  exit 1
fi
grep -Fq 'target digest mismatch after copy' "$workdir/errors"

if TARGET_DIGEST_ERROR='UNAUTHORIZED: authentication required' publish; then
  echo "expected target inspection errors to stop publication" >&2
  exit 1
fi
grep -Fq 'cannot inspect target image' "$workdir/errors"
[[ ! -s "$COPY_LOG" ]]

echo "runtime image tag update and verification tests passed"

# BuildKit's attestation descriptors must not be copied into the ACR-bound index.
printf 'kc-runtime\tv2.0.0\tamd64\tkubeclipper/kubectl:v1.37.4\tunused\n' > "$workdir/row"
sed -i '2,$d' "$workdir/images.lock"
cat "$workdir/row" >> "$workdir/images.lock"
cat > "$workdir/crane" <<'EOF2'
#!/usr/bin/env bash
set -eu
case "$1" in
  digest)
    if [[ "$2" == kubeclipper/* ]]; then echo "$SOURCE_DIGEST"
    elif [[ -s "$COPY_LOG" ]]; then echo "$SOURCE_DIGEST"
    else echo MANIFEST_UNKNOWN >&2; exit 1; fi ;;
  manifest)
    arm=arm
    extra=""
    if [[ "$2" == kubeclipper/* || "${KEEP_PROOF:-}" == true ]]; then
      extra=',{"platform":{"os":"unknown","architecture":"unknown"},"annotations":{"vnd.docker.reference.type":"attestation-manifest"}}'
    elif [[ "${BAD_ARM:-}" == true ]]; then arm=changed; fi
    printf '{"manifests":[{"platform":{"os":"linux","architecture":"amd64"},"digest":"amd"},{"platform":{"os":"linux","architecture":"arm64"},"digest":"%s"}%s]}\n' "$arm" "$extra" ;;
  index|copy) echo "$*" > "$COPY_LOG" ;;
  *) exit 2 ;;
esac
EOF2
export KC_IMAGE_COPY_RETRIES=1
publish
grep -Fq 'index filter kubeclipper/kubectl@sha256:' "$COPY_LOG"
grep -Fq -- '--platform linux/amd64 --platform linux/arm64' "$COPY_LOG"
if BAD_ARM=true publish || KEEP_PROOF=true publish; then
  echo "expected changed platform digests or retained attestations to fail" >&2
  exit 1
fi
echo "kubectl runtime index test passed"
