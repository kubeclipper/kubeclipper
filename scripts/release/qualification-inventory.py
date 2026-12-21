"""Bind the reviewed inventory to one GHCR owner without rebuilding dependencies."""
from pathlib import Path
import re
import subprocess
from concurrent.futures import ThreadPoolExecutor
import sys
import yaml


def bind(inventory, prefix):
    if not re.fullmatch(r"ghcr.io/[a-z0-9-]+", prefix):
        raise ValueError(f"expected an owner-level GHCR prefix, got {prefix}")
    for item in inventory["artifacts"]:
        if item["source"] != "ghcr.io/kubeclipper/" + item["target"]:
            raise ValueError(f"unexpected source for {item['target']}")
        item["source"] = prefix + "/" + item["target"]
    inventory["registries"] = {"package": prefix, "image": prefix}
    return inventory


def missing(item):
    component = item["component"]
    if component["name"] == "kubeclipper":
        return None
    result = subprocess.run(["crane", "digest", item["source"]], capture_output=True)
    if result.returncode == 0:
        return None
    owner = ("console" if component["name"] == "console" else
             "kubectl" if item["target"].startswith("kubectl:") else "packages")
    return f"{item['source']} unavailable. Check kubeclipper/{owner} publication and package visibility."


if __name__ == "__main__":
    source = Path("pkg/delivery/releasemanifest/embedded/release-manifest.yaml")
    result = bind(yaml.safe_load(source.read_text()), sys.argv[1])
    if "--preflight" in sys.argv:
        with ThreadPoolExecutor(max_workers=4) as pool:
            unique = {a["target"]: a for a in result["artifacts"]}
            failures = list(filter(None, pool.map(missing, unique.values())))
            if failures:
                raise SystemExit("\n".join(failures))
    Path(sys.argv[2]).write_text(yaml.safe_dump(result, sort_keys=False))
