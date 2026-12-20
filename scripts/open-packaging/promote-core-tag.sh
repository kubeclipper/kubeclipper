#!/usr/bin/env bash
set -euo pipefail

# Publish the exact approved index even if the candidate tag moves after verification.
repo="${1%/}/package-v2-bootstrap-kubeclipper"
version="$3"
digest="$(python3 - "$2" "$version" "$4" <<'PY'
import re, sys, yaml

path, version, revision = sys.argv[1:]
with open(path, encoding="utf-8") as stream:
    lock = yaml.safe_load(stream)
if lock["release"] != version or not re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+", version):
    raise SystemExit("unexpected release version")
target = "package-v2-bootstrap-kubeclipper:" + version
core, = [a for a in lock["artifacts"] if a["target"] == target and a["type"] == "package-image"]
if core["sourceRevision"] != revision or not re.fullmatch("[0-9a-f]{40}", revision):
    raise SystemExit("core revision mismatch")
if not re.fullmatch("sha256:[0-9a-f]{64}", core["rootDigest"]):
    raise SystemExit("invalid core digest")
print(core["rootDigest"])
PY
)"
crane tag "$repo@$digest" "$version"
[[ "$(crane digest "$repo:$version")" == "$digest" ]] || { echo "release tag digest mismatch" >&2; exit 1; }
