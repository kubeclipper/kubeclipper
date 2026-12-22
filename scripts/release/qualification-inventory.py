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
    if inventory["registry"] != "ghcr.io/kubeclipper":
        raise ValueError("unexpected embedded registry")
    inventory["registry"] = prefix
    return inventory


def missing(prefix, item):
    source = prefix + "/" + item["target"]
    component = item["component"]
    if component["name"] == "kubeclipper":
        return None
    if subprocess.run(["crane", "digest", source], capture_output=True).returncode == 0:
        return None
    owner = ("console" if component["name"] == "console" else
             "kubectl" if item["target"].startswith("kubectl:") else "packages")
    return f"{source} unavailable. Check kubeclipper/{owner} publication and package visibility."


if __name__ == "__main__":
    source = Path("pkg/delivery/releasemanifest/embedded/release-manifest.yaml")
    result = bind(yaml.safe_load(source.read_text()), sys.argv[1])
    if "--preflight" in sys.argv:
        with ThreadPoolExecutor(max_workers=4) as pool:
            failures = list(filter(None, pool.map(lambda a: missing(result["registry"], a), result["artifacts"])))
            if failures:
                raise SystemExit("\n".join(failures))
    Path(sys.argv[2]).write_text(yaml.safe_dump(result, sort_keys=False))
