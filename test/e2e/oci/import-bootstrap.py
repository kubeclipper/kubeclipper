"""Import pinned bootstrap packages into the isolated AIO registry."""
import json
from pathlib import Path
import re
import subprocess
import sys

import yaml


def crane(*args):
    return subprocess.check_output(["crane", *args], text=True).strip()


def verify(name, version, fixture):
    image = fixture["image"]
    if not re.fullmatch(r"[^@]+@sha256:[a-f0-9]{64}", image):
        raise ValueError(f"missing digest for {name}")
    for arch in ("amd64", "arm64"):
        config = json.loads(crane("config", "--platform", "linux/" + arch, image))
        labels = config["config"]["Labels"]
        package = json.loads(labels["io.kubeclipper.package.manifest"])
        if (package["schemaVersion"] != 2 or package["kind"] != "bootstrap"
                or package["name"] != name or package["version"] != version
                or package["platform"] != {"os": "linux", "arch": arch}
                or package["sourceRevision"] != fixture["revision"]
                or labels["org.opencontainers.image.revision"] != fixture["revision"]
                or labels["org.opencontainers.image.source"] != "https://github.com/" + fixture["repository"]):
            raise ValueError(f"unexpected {name} {version} metadata for {arch}")
        if name == "console" and sorted(f["name"] for f in package["contents"]) != ["caddy", "kc-console"]:
            raise ValueError("incomplete Console package")


def main(manifest):
    fixtures = yaml.safe_load(Path(__file__).with_name("bootstrap-fixtures.yaml").read_text())
    inventory = yaml.safe_load(Path(manifest).read_text())
    for artifact in inventory["artifacts"]:
        component = artifact["component"]
        name, version = component["name"], component["version"]
        if component["kind"] != "bootstrap" or name == "kubeclipper":
            continue
        fixture = fixtures.pop(name)
        verify(name, version, fixture)
        target = f"127.0.0.1:5000/package-{name}:{version}"
        if inventory["registry"] + "/" + artifact["target"] != target:
            raise ValueError(f"unexpected AIO target for {name}")
        subprocess.run(["crane", "copy", fixture["image"], target], check=True)
        if crane("digest", target) != fixture["image"].split("@")[1]:
            raise ValueError(f"copy changed the digest of {target}")
    if fixtures:
        raise ValueError(f"missing bootstrap entries: {sorted(fixtures)}")


if __name__ == "__main__":
    main(sys.argv[1])
