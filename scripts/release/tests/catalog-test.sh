#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../../.."
export PYTHONDONTWRITEBYTECODE=1
python3 - <<'PY'
from pathlib import Path
import sys, tempfile, yaml
sys.path.insert(0, "scripts/release")
from catalog import select

cfg = yaml.safe_load(Path("packaging/resources.yaml").read_text())
with tempfile.TemporaryDirectory() as d:
    repo = Path(d)
    def write(name, versions):
        directory = repo / "components" / name
        directory.mkdir(parents=True)
        (directory / "versions.yaml").write_text(yaml.safe_dump({"versions": versions}))

    for name in ("registry", "etcd"):
        write(name, {cfg["bootstrap"][name+"Version"]: {"images": []}})
    res = cfg["resources"]
    for name, group in (("kc-runtime", res["kcRuntime"]), ("nfs", res["runtimeImageSets"]["nfs"]),
                        ("calico", res["cni"]["calico"]), ("containerd", res["cri"]["containerd"]),
                        ("k8s-extension", res["k8sExtension"])):
        write(name, {v: {"images": []} for v in group["versions"]})
    versions = ["v1.36.8", "v1.37.4", "v1.38.0", "v1.39.0"]
    write("k8s", {v: {"images": ["registry.k8s.io/pause:3.10.2", "registry.k8s.io/kube-proxy:"+v]} for v in versions})
    for i in (0, 1):
        chosen = versions[i:i+3]
        res["k8s"]["versions"] = chosen
        items = select(cfg, repo)["artifacts"]
        assert {a["component"]["version"] for a in items if a["component"]["name"] == "k8s"} == set(chosen)
        pause, = [a for a in items if a["target"] == "pause:3.10.2"]
        assert pause["platforms"] == ["linux/amd64", "linux/arm64"]
        assert all("source" not in a and "upstream" not in a for a in items)
    res["k8s"]["versions"] = ["v1.99.9"]
    try:
        select(cfg, repo)
    except ValueError as e:
        assert "missing kubeclipper/packages recipe" in str(e)
    else:
        raise AssertionError("accepted missing recipe")
PY
