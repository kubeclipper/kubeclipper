#!/usr/bin/env python3
"""Select only KC-supported versions from an immutable packages checkout."""
import argparse
import subprocess
from pathlib import Path
import yaml
from image_repository import target_image

ROOT = Path(__file__).resolve().parents[2]
EMBEDDED = ROOT / "pkg/delivery/releasemanifest/embedded/release-manifest.yaml"
PLATFORMS = ["linux/amd64", "linux/arm64"]


def select(config, catalog):
    bootstrap = config["bootstrap"]
    resources = config["resources"]
    registries = config["registries"]
    selected = {
        "etcd": ("bootstrap", [bootstrap["etcdVersion"]]),
        "registry": ("bootstrap", [bootstrap["registryVersion"]]),
        "k8s": ("k8s", resources["k8s"]["versions"]),
        "k8s-extension": ("k8s-extension", resources["k8sExtension"]["versions"]),
        "containerd": ("cri", resources["cri"]["containerd"]["versions"]),
        "calico": ("cni", resources["cni"]["calico"]["versions"]),
        "kc-runtime": ("kc-runtime", resources["kcRuntime"]["versions"]),
        "nfs": ("addon", resources["runtimeImageSets"]["nfs"]["versions"]),
    }
    artifacts = []
    seen = {}

    def add(kind, name, version, upstream=None):
        runtime = upstream is not None
        prefix = registries["image" if runtime else "package"]
        target = (target_image(upstream, prefix)[len(prefix)+1:] if runtime
                  else f"package-{name}:{version}")
        if target in seen:
            if not runtime or seen[target] != upstream:
                raise ValueError(f"conflicting target: {target}")
            return
        seen[target] = upstream
        for platforms in ([[p] for p in PLATFORMS] if runtime else [PLATFORMS]):
            item = {"type": "runtime-image" if runtime else "package-image",
                    "component": {"kind": kind, "name": name, "version": version},
                    "source": prefix + "/" + target, "target": target, "platforms": list(platforms)}
            if upstream:
                item["upstream"] = upstream
            artifacts.append(item)

    for name in ("console", "kubeclipper"):
        add("bootstrap", name, bootstrap[name+"Version"])
    for name, (kind, versions) in selected.items():
        recipes = yaml.safe_load((catalog / "components" / name / "versions.yaml").read_text())["versions"]
        for version in sorted(versions):
            if version not in recipes:
                raise ValueError(f"missing kubeclipper/packages recipe {name}:{version}")
            if name not in ("kc-runtime", "nfs"):
                add(kind, name, version)
            for image in recipes[version]["images"]:
                add(kind, name, version, image)
            if name == "kc-runtime":
                add(kind, name, version, "ghcr.io/kubeclipper/kubectl:" + resources["kcRuntime"]["kubectlVersion"])
    artifacts.sort(key=lambda a: (a["type"], *a["component"].values(), a["target"]))
    return {"apiVersion": "delivery.kubeclipper.io/v1alpha1", "kind": "ReleaseManifest",
            "metadata": {"name": "kubeclipper-resources", "version": config["release"], "lockRequired": True},
            "registries": registries, "artifacts": artifacts}


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--packages", type=Path, required=True)
    parser.add_argument("--check", action="store_true")
    args = parser.parse_args()
    config = yaml.safe_load((ROOT / "packaging/resources.yaml").read_text())
    path = args.packages.resolve()
    sha = subprocess.check_output(["git", "-C", path, "rev-parse", "HEAD"], text=True).strip()
    if sha != config["packagesRevision"]:
        parser.error(f"checkout must match packagesRevision {config['packagesRevision']}")
    subprocess.run(["git", "-C", path, "diff", "--exit-code", "HEAD", "--", "components"], check=True)
    manifest = select(config, path)
    if args.check:
        if yaml.safe_load(EMBEDDED.read_text()) != manifest:
            parser.error("regenerate the embedded inventory with scripts/release/catalog.py")
    else:
        EMBEDDED.write_text(yaml.safe_dump(manifest, sort_keys=False))
    print(f"{len(manifest['artifacts'])} inventory entries at {sha}")


if __name__ == "__main__":
    main()
