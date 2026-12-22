#!/usr/bin/env bash
set -euo pipefail

cli=$1
manifest=$2
container=$3
prefix=$4
direct=${5:-}

go test -c -o "$RUNNER_TEMP/restore.test" ./pkg/cli/registry
pid="$(docker inspect -f '{{.State.Pid}}' "$container")"
docker network disconnect bridge "$container"
offline() {
  sudo nsenter --target "$pid" --net --setuid "$(id -u)" --setgid "$(id -g)" "$cli" registry "$@"
}
offline verify --manifest "$manifest" \
  --target "$prefix" --target-scheme http --arch all --deep
offline export --manifest "$manifest" \
  --package-registry "$prefix" --source-scheme http --output "$RUNNER_TEMP/local"
docker rm -fv "$container"

for dir in "$RUNNER_TEMP/local" "$direct"; do
  [[ -n "$dir" ]] || continue
  # Do not reuse the mirror, its network, its storage or the host cache.
  sudo unshare --net bash -euc '
    ip link set lo up
    exec setpriv --reuid "$1" --regid "$2" --clear-groups env \
      KC_TEST_OFFLINE_DIR="$3" KC_TEST_KCCTL="$4" \
      "$5" -test.run "^TestOfflineReleaseRestore$" -test.v -test.timeout 60m
  ' restore "$(id -u)" "$(id -g)" "$dir" "$cli" "$RUNNER_TEMP/restore.test"
done
