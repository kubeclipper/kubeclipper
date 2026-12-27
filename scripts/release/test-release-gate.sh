#!/usr/bin/env bash
# Self-test for release-gate.sh: exercises the pass path and every block
# path against local fixtures, without git or network access.
#
# Usage: test-release-gate.sh [path-to-release-gate.sh]

set -euo pipefail

GATE="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/release-gate.sh}"
GATE_DIR="$(cd "$(dirname "$GATE")" && pwd)"
GATE="$GATE_DIR/$(basename "$GATE")"

WORKDIR="$(mktemp -d "${TMPDIR:-/tmp}/release-gate-selftest.XXXXXXXX")"
trap 'rm -rf "$WORKDIR"' EXIT

CANDIDATE="e9d9afe0f2c1aabbccddeeff0011223344556677"
OTHER_CANDIDATE="0123456789abcdef0123456789abcdef01234567"
RELEASE_TAG="v2.0.3"

mkdir -p "$WORKDIR/docs/testing/acceptance"

write_manifest() {
  local file="$1" version="$2"
  cat >"$file" <<EOF
apiVersion: delivery.kubeclipper.io/v1alpha1
kind: ReleaseManifest
metadata:
  name: kubeclipper-resources
  version: $version
registry: ghcr.io/example/kubeclipper
artifacts:
- component:
    kind: bootstrap
    name: kubeclipper
    version: $version
  target: package-kubeclipper:$version
- component:
    kind: k8s
    name: kubernetes
EOF
}

write_record() {
  local file="$1" candidate="$2" result="$3" manifest_sha="$4" release_tag="${5:-}"
  {
    echo "candidate_sha: $candidate"
    echo "result: $result"
    echo "release_manifest_sha256: $manifest_sha"
    echo "qualification_run_id: 42"
    echo "qualification_run_attempt: 3"
    echo "release_proof_sha256: $(manifest_sha "$GOOD_PROOF")"
    if [[ -n "$release_tag" ]]; then
      echo "release_tag: $release_tag"
    fi
  } >"$file"
}

manifest_sha() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  else
    shasum -a 256 "$1" | awk '{print $1}'
  fi
}

PASS_COUNT=0
FAIL_COUNT=0

expect_block() {
  local case_name="$1"
  shift
  local output
  if output="$("$@" 2>&1)"; then
    echo "FAIL: $case_name (expected block, gate passed)" >&2
    echo "$output" >&2
    FAIL_COUNT=$((FAIL_COUNT + 1))
    return
  fi
  if ! grep -q "RELEASE GATE BLOCKED" <<<"$output"; then
    echo "FAIL: $case_name (blocked without the gate banner)" >&2
    echo "$output" >&2
    FAIL_COUNT=$((FAIL_COUNT + 1))
    return
  fi
  echo "ok: $case_name blocked"
  PASS_COUNT=$((PASS_COUNT + 1))
}

expect_pass() {
  local case_name="$1"
  shift
  if "$@" >/dev/null 2>&1; then
    echo "ok: $case_name passed"
    PASS_COUNT=$((PASS_COUNT + 1))
    return
  fi
  echo "FAIL: $case_name (expected pass)" >&2
  "$@" >&2 || true
  FAIL_COUNT=$((FAIL_COUNT + 1))
}

gate() {
  GITHUB_REPOSITORY="${GATE_FIXTURE_REPOSITORY-fixture/release}" "$GATE" --qualification-proof "$GOOD_PROOF" --qualification-run-id 42 --qualification-run-attempt 3 "$@"
}

GOOD_MANIFEST="$WORKDIR/good-manifest.yaml"
write_manifest "$GOOD_MANIFEST" "$RELEASE_TAG" "$CANDIDATE" "$CANDIDATE"
GOOD_SHA="$(manifest_sha "$GOOD_MANIFEST")"
GOOD_PROOF="$WORKDIR/release-proof.json"
cat > "$GOOD_PROOF" <<EOF
{"schema_version":1,"repository":"fixture/release","revision":"$CANDIDATE","version":"$RELEASE_TAG","run_id":"42","run_attempt":"3","release_manifest_sha256":"$GOOD_SHA","core_candidate_tag":"candidate-$CANDIDATE-42-3","kcctl_sha256":{"amd64":"$(printf '%064d' 1)","arm64":"$(printf '%064d' 2)"}}
EOF
GOOD_RECORD="$WORKDIR/docs/testing/acceptance/$CANDIDATE.yaml"
write_record "$GOOD_RECORD" "$CANDIDATE" passed "$GOOD_SHA"

# 1. positive path
expect_pass "full pass" \
  gate --release-tag "$RELEASE_TAG" --candidate-sha "$CANDIDATE" \
  --qualification-manifest "$GOOD_MANIFEST" \
  --acceptance-dir "$WORKDIR/docs/testing/acceptance"

# 2. acceptance record missing
expect_block "missing acceptance record" \
  gate --release-tag "$RELEASE_TAG" --candidate-sha "$OTHER_CANDIDATE" \
  --qualification-manifest "$GOOD_MANIFEST" \
  --acceptance-dir "$WORKDIR/docs/testing/acceptance"

# 3. record result: failed
FAILED_RECORD_DIR="$WORKDIR/failed/docs/testing/acceptance"
mkdir -p "$FAILED_RECORD_DIR"
write_record "$FAILED_RECORD_DIR/$CANDIDATE.yaml" "$CANDIDATE" failed "$GOOD_SHA"
expect_block "acceptance result failed" \
  gate --release-tag "$RELEASE_TAG" --candidate-sha "$CANDIDATE" \
  --qualification-manifest "$GOOD_MANIFEST" \
  --acceptance-dir "$WORKDIR/failed/docs/testing/acceptance"

# 4. record candidate mismatch
MISMATCH_RECORD_DIR="$WORKDIR/mismatch/docs/testing/acceptance"
mkdir -p "$MISMATCH_RECORD_DIR"
write_record "$MISMATCH_RECORD_DIR/$CANDIDATE.yaml" "$OTHER_CANDIDATE" passed "$GOOD_SHA"
expect_block "record candidate mismatch" \
  gate --release-tag "$RELEASE_TAG" --candidate-sha "$CANDIDATE" \
  --qualification-manifest "$GOOD_MANIFEST" \
  --acceptance-dir "$WORKDIR/mismatch/docs/testing/acceptance"

# 5. record manifest checksum mismatch
BAD_CHECKSUM_DIR="$WORKDIR/badchecksum/docs/testing/acceptance"
mkdir -p "$BAD_CHECKSUM_DIR"
write_record "$BAD_CHECKSUM_DIR/$CANDIDATE.yaml" "$CANDIDATE" passed \
  "0000000000000000000000000000000000000000000000000000000000000000"
expect_block "record manifest checksum mismatch" \
  gate --release-tag "$RELEASE_TAG" --candidate-sha "$CANDIDATE" \
  --qualification-manifest "$GOOD_MANIFEST" \
  --acceptance-dir "$WORKDIR/badchecksum/docs/testing/acceptance"

# 6. bootstrap component version differs from the release tag.
REV_MANIFEST="$WORKDIR/rev-manifest.yaml"
write_manifest "$REV_MANIFEST" "$RELEASE_TAG"
sed 's/    version: .*/    version: v0.0.1/' "$REV_MANIFEST" > "$REV_MANIFEST.next"
mv "$REV_MANIFEST.next" "$REV_MANIFEST"
expect_block "bootstrap component tag mismatch" \
  gate --release-tag "$RELEASE_TAG" --candidate-sha "$CANDIDATE" \
  --qualification-manifest "$REV_MANIFEST" \
  --acceptance-record "$GOOD_RECORD"

# 7. manifest version mismatch
VERSION_MANIFEST="$WORKDIR/version-manifest.yaml"
write_manifest "$VERSION_MANIFEST" "v2.0.2" "$CANDIDATE" "$CANDIDATE"
expect_block "manifest version mismatch" \
  gate --release-tag "$RELEASE_TAG" --candidate-sha "$CANDIDATE" \
  --qualification-manifest "$VERSION_MANIFEST" \
  --acceptance-record "$GOOD_RECORD"

# 8. bootstrap target uses a different tag.
BOOTSTRAP_MANIFEST="$WORKDIR/bootstrap-manifest.yaml"
write_manifest "$BOOTSTRAP_MANIFEST" "$RELEASE_TAG"
sed 's/package-kubeclipper:.*/package-kubeclipper:v0.0.1/' "$BOOTSTRAP_MANIFEST" > "$BOOTSTRAP_MANIFEST.next"
mv "$BOOTSTRAP_MANIFEST.next" "$BOOTSTRAP_MANIFEST"
expect_block "bootstrap target tag mismatch" \
  gate --release-tag "$RELEASE_TAG" --candidate-sha "$CANDIDATE" \
  --qualification-manifest "$BOOTSTRAP_MANIFEST" \
  --acceptance-record "$GOOD_RECORD"

# 9. non-stable release tag
expect_block "non-stable release tag" \
  gate --release-tag "v2.0.2" --candidate-sha "$CANDIDATE" \
  --qualification-manifest "$GOOD_MANIFEST" \
  --acceptance-record "$GOOD_RECORD"

# 10. record release_tag mismatch
TAGGED_RECORD_DIR="$WORKDIR/tagged/docs/testing/acceptance"
mkdir -p "$TAGGED_RECORD_DIR"
write_record "$TAGGED_RECORD_DIR/$CANDIDATE.yaml" "$CANDIDATE" passed "$GOOD_SHA" "v2.0.2"
expect_block "record release_tag mismatch" \
  gate --release-tag "$RELEASE_TAG" --candidate-sha "$CANDIDATE" \
  --qualification-manifest "$GOOD_MANIFEST" \
  --acceptance-dir "$WORKDIR/tagged/docs/testing/acceptance"

# 11. missing qualification manifest
expect_block "missing qualification manifest" \
  gate --release-tag "$RELEASE_TAG" --candidate-sha "$CANDIDATE" \
  --qualification-manifest "$WORKDIR/does-not-exist.yaml" \
  --acceptance-record "$GOOD_RECORD"

# 12–16. A different successful run or attempt is never a substitute.
args=(--release-tag "$RELEASE_TAG" --candidate-sha "$CANDIDATE"
      --qualification-manifest "$GOOD_MANIFEST" --acceptance-record "$GOOD_RECORD")
expect_block "missing qualification proof" gate "${args[@]}" --qualification-proof "$WORKDIR/missing.json"
expect_block "qualification run mismatch" gate "${args[@]}" --qualification-run-id 43
expect_block "qualification attempt changed" gate "${args[@]}" --qualification-run-attempt 4
cp "$GOOD_PROOF" "$WORKDIR/changed.json"
echo ' ' >> "$WORKDIR/changed.json"
expect_block "qualification proof bytes changed" gate "${args[@]}" --qualification-proof "$WORKDIR/changed.json"
cp "$GOOD_RECORD" "$WORKDIR/duplicate.yaml"
echo 'qualification_run_id: 43' >> "$WORKDIR/duplicate.yaml"
expect_block "duplicate qualification run ID" gate "${args[@]}" --acceptance-record "$WORKDIR/duplicate.yaml"

GATE_FIXTURE_REPOSITORY= expect_pass "pure local environment" gate "${args[@]}" --qualification-proof "$GOOD_PROOF"
GATE_FIXTURE_REPOSITORY=wrong/fork expect_block "wrong proof repository" gate "${args[@]}"
sed 's/"repository":"fixture\/release",//' "$GOOD_PROOF" > "$WORKDIR/no-repo.json"
sed "s/$(manifest_sha "$GOOD_PROOF")/$(manifest_sha "$WORKDIR/no-repo.json")/" "$GOOD_RECORD" > "$WORKDIR/no-repo.yaml"
expect_block "missing proof repository" gate "${args[@]}" --qualification-proof "$WORKDIR/no-repo.json" --acceptance-record "$WORKDIR/no-repo.yaml"

for fragment in '"result": failed' '"release_tag": v9.8.7' 'extra: invalid' '<<: {result: failed}' 'notes: {hidden: failed}'; do
  cp "$GOOD_RECORD" "$WORKDIR/invalid.yaml"
  printf '%s\n' "$fragment" >> "$WORKDIR/invalid.yaml"
  expect_block "ambiguous field $fragment" gate "${args[@]}" --acceptance-record "$WORKDIR/invalid.yaml"
done
for substitution in 's/result: passed/result: passed\n  pending/' 's/attempt: 3/attempt: true/' 's/attempt: 3/attempt: 0x3/' 's/attempt: 3/attempt: "3"/'; do
  sed "$substitution" "$GOOD_RECORD" > "$WORKDIR/invalid.yaml"
  expect_block "invalid typed field" gate "${args[@]}" --acceptance-record "$WORKDIR/invalid.yaml"
done
printf '\n---\nresult: failed\n' >> "$WORKDIR/invalid.yaml"
expect_block "multiple YAML documents" gate "${args[@]}" --acceptance-record "$WORKDIR/invalid.yaml"
cp "$GOOD_RECORD" "$WORKDIR/notes.yaml"
printf '\nnotes: >-\n  First line.\n  result: pending is an example.\n' >> "$WORKDIR/notes.yaml"
expect_pass "folded notes" gate "${args[@]}" --acceptance-record "$WORKDIR/notes.yaml"

echo
echo "release-gate self-test: $PASS_COUNT passed, $FAIL_COUNT failed"
[[ "$FAIL_COUNT" -eq 0 ]]
