#!/usr/bin/env bash
set -euo pipefail
case "$1" in
stage)
  [[ "$(git rev-parse HEAD)" == "$KC_CANDIDATE" && -z "$(git status --porcelain)" ]]
  for arch in amd64 arm64; do
    crane config --platform "linux/$arch" "$CONSOLE_IMAGE" |
      jq -e --arg rev "$CONSOLE_CANDIDATE" --arg arch "$arch"         '.architecture == $arch and .config.Labels["org.opencontainers.image.revision"] == $rev and
         (.config.Labels["io.kubeclipper.package.manifest"] | fromjson |
           .name == "console" and .version == "latest" and .sourceRevision == $rev)' >/dev/null
  done
  stage="$RUNNER_TEMP/console-stage"
  folder="$stage/console/$CONSOLE_VERSION/amd64"
  mkdir -p "$folder"
  crane export --platform linux/amd64 "$CONSOLE_IMAGE" - |
    tar -xf - -C "$folder" --strip-components=3 opt/kubeclipper/resource/kc-console opt/kubeclipper/resource/caddy
  entry=$(tar -tf "$folder/kc-console" | awk '/(^|\/)version.json$/ {print; exit}')
  tar -xOf "$folder/kc-console" "$entry" |
    jq -e --arg rev "$CONSOLE_CANDIDATE" '.commit_ref == $rev and .add_workload == "true"'
  sha256sum "$folder/kc-console" > "$RUNNER_TEMP/console-payload.sha256"
  tar -czf "$RUNNER_TEMP/console.tar.gz" -C "$stage" console
  export KC_OCI_PUBLISH_BIN="$RUNNER_TEMP/oci-publish"
  go build -o "$KC_OCI_PUBLISH_BIN" ./tools/oci-publish
  export KC_SOURCE_URL=https://github.com/kubeclipper/console KC_SOURCE_REVISION="$CONSOLE_CANDIDATE"
  "$KC_OCI_PUBLISH_BIN" --package "$RUNNER_TEMP/console.tar.gz" --kind bootstrap     --name console --version "$CONSOLE_VERSION" --arch amd64 --registry 127.0.0.1:5000 --profile binary
  for target in package-etcd:3.6.18 package-registry:3.1.1; do
    source="ghcr.io/kubeclipper/$target"
    digest=$(crane digest "$source")
    crane copy "${source%:*}@$digest" "127.0.0.1:5000/$target"
    [[ "$(crane digest "127.0.0.1:5000/$target")" == "$digest" ]]
  done
  export KC_SOURCE_URL=https://github.com/kubeclipper/kubeclipper KC_SOURCE_REVISION="$KC_CANDIDATE"
  scripts/release/publish-core.sh --registry-prefix 127.0.0.1:5000 --version "$KUBE_GIT_VERSION" --arch amd64
  ;;
installed)
  curl -fsS http://localhost/version.json |
    jq -e --arg rev "$CONSOLE_CANDIDATE" '.commit_ref == $rev and .add_workload == "true"'
  curl -fsS http://localhost/version | jq -e --arg rev "$KC_CANDIDATE" '.gitCommit == $rev'
  curl -fsS http://localhost/kube/index.html > "$RUNNER_TEMP/workload.html"
  grep -q '<title>Kube-Console</title>' "$RUNNER_TEMP/workload.html"
  ;;
*) exit 2 ;;
esac
