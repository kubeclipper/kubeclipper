#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../../.."
python3 -B - <<'PY'
import json
from pathlib import Path
import runpy
import yaml

verify = runpy.run_path("test/e2e/oci/import-bootstrap.py")["verify"]
fixtures = yaml.safe_load(Path("test/e2e/oci/bootstrap-fixtures.yaml").read_text())
build = yaml.safe_load(Path("packaging/resources.yaml").read_text())["bootstrap"]
assert set(fixtures) == {"console", "etcd", "registry"}
for name, fixture in fixtures.items():
    version = fixture.get("version", build[name + "Version"])

    def config(command, flag, platform, image):
        assert (command, flag, image) == ("config", "--platform", fixture["image"])
        rev = fixture["revision"]
        if mismatch and platform == "linux/arm64":
            rev = "0" * 40
        pkg = dict(schemaVersion=2, kind="bootstrap", name=name, version=version,
                   platform=dict(os="linux", arch=platform.split("/")[1]), sourceRevision=rev,
                   contents=[{"name": "kc-console"}, {"name": "caddy"}])
        return json.dumps({"config": {"Labels": {
            "org.opencontainers.image.revision": rev,
            "org.opencontainers.image.source": "https://github.com/" + fixture["repository"],
            "io.kubeclipper.package.manifest": json.dumps(pkg),
        }}})

    verify.__globals__["crane"] = config
    mismatch = False
    verify(name, version, fixture)
    mismatch = True
    try:
        verify(name, version, fixture)
    except ValueError as error:
        assert "arm64" in str(error)
    else:
        raise AssertionError(f"accepted a mixed revision for {name}")
PY
