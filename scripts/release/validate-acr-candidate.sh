#!/usr/bin/env bash
set -euo pipefail
umask 077
cd "$GITHUB_WORKSPACE/candidate"
work="$RUNNER_TEMP/kc-test"
mkdir -p "$work"
manifest="$work/release-manifest.yaml"
lock="$work/qualification-lock.yaml"
cli="$work/kcctl"
stage=127.0.0.1:5000
test_tag="qualification-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT"
console_source="ghcr.io/kubeclipper/package-console@sha256:98afe820779f7f2c9a7e00c7f6904ced0af8ac9bb89d6f454c5a8acb1dd3596a"
console_revision=a86beac9c00c89d334f73773b27f6f8bcaa92495
console_version=v2.0.0-test.a86beac
start_registry() {
  docker run -d --name "$1" --publish 127.0.0.1:5000:5000 registry:2
  curl --retry 12 --retry-connrefused -fsS "http://$stage/v2/"
}
case "$1" in
stage)
  [[ "$(git rev-parse HEAD)" == "$CANDIDATE" && -z "$(git status --porcelain)" ]]
  [[ "$ACR_REGISTRY" == registry.cn-hangzhou.aliyuncs.com && "$ACR_NAMESPACE" == kubeclipper-release ]]
  start_registry kc-stage
  python3 - "$work" "$stage" "$console_version" <<'PY'
from pathlib import Path
import json, sys, yaml
work, stage, console_version = sys.argv[1:]
p = Path(work)
embedded = Path("pkg/delivery/releasemanifest/embedded/release-manifest.yaml").resolve()
manifest = yaml.safe_load(embedded.read_text())
manifest["registries"] = {"package": stage, "image": stage}
sources = {}
for a in manifest["artifacts"]:
    name = a["component"]["name"]
    if name == "console":
        a["component"]["version"] = console_version
        a["target"] = f"package-console:{console_version}"
    if name not in ("console", "kubeclipper"):
        sources[a["target"]] = a["source"]
    a["source"] = f'{stage}/{a["target"]}'
path = p / "release-manifest.yaml"
path.write_text(yaml.safe_dump(manifest, sort_keys=False))
(p / "overlay.json").write_text(json.dumps({"Replace": {str(embedded): str(path)}}))
(p / "sources.tsv").write_text("".join(f"{source}\t{stage}/{target}\n" for target, source in sorted(sources.items())))
PY
  export KC_OCI_PUBLISH_BIN="$work/oci-publish" KC_PACKAGE_REGISTRY_CONFIG="$work/registry.json"
  printf '{"registry":"%s","scheme":"http"}\n' "$stage" >"$KC_PACKAGE_REGISTRY_CONFIG"
  go build -o "$KC_OCI_PUBLISH_BIN" ./tools/oci-publish
  export GOFLAGS="-overlay=$work/overlay.json"
  go build -o "$cli" ./cmd/kcctl
  go build -o "$work/release-lock" ./tools/release-lock
  export staged_digests="$work/staged-digests.tsv"
  xargs -P 5 -n 2 bash -euc '
    digest=$(crane digest "$1")
    for attempt in 1 2 3 4; do
      if timeout 480 crane copy "${1%:*}@$digest" "$2" && [[ "$(crane digest "$2")" == "$digest" ]]; then
        printf "%s\t%s\n" "$2" "$digest" >> "$staged_digests"
        exit 0
      fi
      if [[ "$attempt" != 4 ]]; then sleep "$((attempt * 5))"; fi
    done
    echo "Unable to stage $1@$digest" >&2
    exit 1
  ' mirror < "$work/sources.tsv"
  export KC_SOURCE_URL=https://github.com/kubeclipper/console KC_SOURCE_REVISION="$console_revision"
  for arch in amd64 arm64; do
    crane config --platform "linux/$arch" "$console_source" |
      jq -e --arg rev "$console_revision" '.config.Labels["org.opencontainers.image.revision"] == $rev' >/dev/null
    root="$work/console-$arch"
    folder="$root/console/$console_version/$arch"
    mkdir -p "$folder"
    crane export --platform "linux/$arch" "$console_source" - |
      tar -xf - -C "$folder" --strip-components=3 opt/kubeclipper/resource/kc-console opt/kubeclipper/resource/caddy
    tar -xOf "$folder/kc-console" kc-console/version.json |
      jq -e --arg rev "$console_revision" '.commit_ref == $rev and .add_workload == "true"' >/dev/null
    tar -xOf "$folder/kc-console" kc-console/kube/index.html > "$work/console-$arch-kube.html"
    [[ -s "$work/console-$arch-kube.html" ]]
    printf '%s\t%s\t%s\n' "$arch" "$console_source" "$console_revision" >> "$work/console-source.tsv"
    tar -czf "$work/console-$arch.tar.gz" -C "$root" console
    "$KC_OCI_PUBLISH_BIN" --package "$work/console-$arch.tar.gz" --kind bootstrap --name console \
      --version "$console_version" --arch "$arch" --registry "$stage" --profile binary
  done
  export KC_SOURCE_URL=https://github.com/kubeclipper/kubeclipper KC_SOURCE_REVISION="$CANDIDATE"
  version=$(awk '$1=="kubeclipperVersion:" {print $2}' packaging/resources.yaml)
  for arch in amd64 arm64; do scripts/release/publish-core.sh --registry-prefix "$stage" --version "$version" --arch "$arch"; done
  "$work/release-lock" --manifest "$manifest" >"$lock"
  "$work/release-lock" --manifest "$manifest" --verify-lock "$lock"
  "$cli" registry verify --manifest "$manifest" --release-lock "$lock" --target "$stage" --target-scheme http --arch all --deep |
    tee "$work/verification.log"
  ;;
acr)
  [[ "$ACR_REGISTRY" == registry.cn-hangzhou.aliyuncs.com && "$ACR_NAMESPACE" == kubeclipper-release ]]
  : "${ACR_USERNAME:?Missing ACR_USERNAME}" "${ACR_PASSWORD:?Missing ACR_PASSWORD}"
  export ACR_PREFIX="$ACR_REGISTRY/$ACR_NAMESPACE" DOCKER_CONFIG="$work/acr-auth"
  mkdir -m 700 "$DOCKER_CONFIG"
  trap 'unlink "$DOCKER_CONFIG/config.json" 2>/dev/null || true' EXIT
  printf '%s' "$ACR_PASSWORD" | crane auth login "$ACR_REGISTRY" -u "$ACR_USERNAME" --password-stdin
  unset ACR_USERNAME ACR_PASSWORD
  python3 - "$lock" "$stage" "$ACR_PREFIX" "$test_tag" <<'PY' >"$work/acr-plan.tsv"
import sys, yaml
lock, source, target, suffix = sys.argv[1:]
for e in yaml.safe_load(open(lock))["artifacts"]:
    repo, tag = e["target"].rsplit(":", 1)
    digest = e["rootDigest"]
    print(f"{source}/{repo}@{digest}", f"{target}/{repo}:{suffix}-{tag}", digest, e["target"], sep="\t")
PY
  mkdir -p "$work/anonymous"
  export receipts="$work/acr-receipts.tsv" anonymous="$work/anonymous"
  : > "$receipts"
  xargs -P 3 -n 4 bash -euc '
    for attempt in 1 2 3; do
      if [[ "$(crane digest "$2" 2>/dev/null)" == "$3" ]] || timeout 480 crane copy "$1" "$2"; then
        [[ "$(DOCKER_CONFIG="$anonymous" crane digest "$2")" == "$3" ]]
        printf "%s\t%s\t%s\n" "$2" "$3" "$4" >> "$receipts"
        exit 0
      fi
    done
    echo "Unable to mirror $4" >&2
    exit 1
  ' copy <"$work/acr-plan.tsv"
  diff -u <(cut -f2-4 "$work/acr-plan.tsv" | sort) <(sort "$receipts")
  ;;
offline)
  export GOFLAGS="-overlay=$work/overlay.json"
  docker rm -fv kc-stage
  start_registry kc-acr-roundtrip
  export stage
  xargs -P 4 -n 3 bash -euc '
    crane copy "${1%:*}@$2" "$stage/$3"
    [[ "$(crane digest "$stage/$3")" == "$2" ]]
  ' read-back <"$work/acr-receipts.tsv"
  bash test/e2e/oci/registry-roundtrip.sh "$cli" "$manifest" "$lock" kc-acr-roundtrip "$stage" | tee -a "$work/verification.log"
  ;;
*) exit 2 ;;
esac
