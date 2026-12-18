#!/usr/bin/env bash

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
workdir="$(mktemp -d -t kc-release-assembly.XXXXXX)"
trap 'rm -rf "$workdir"' EXIT

mkdir -p "$workdir/bin" "$workdir/resource"

cat > "$workdir/bin/crane" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
case "$1" in
digest)
  printf 'sha256:%s\n' "$(sha256sum "$ROOT_INDEX" | cut -d' ' -f1)"
  ;;
manifest)
  cat "$ROOT_INDEX"
  ;;
config)
  while [[ "$1" != --platform ]]; do shift; done
  printf '{"os":"linux","architecture":"%s"}' "${2#linux/}"
  ;;
*) exit 2 ;;
esac
EOF
chmod +x "$workdir/bin/crane"

python3 - "$ROOT/packaging/resources.yaml" "$workdir/resource" <<'PY'
import io
import os
import sys
import tarfile

import yaml

manifest_path, root = sys.argv[1:]
with open(manifest_path, encoding="utf-8") as stream:
    build = yaml.safe_load(stream)

architectures = build["architectures"]
resources = build["resources"]
versions = {
    "k8s": resources["k8s"]["versions"],
    "containerd": resources["cri"]["containerd"]["versions"],
    "k8s-extension": resources["k8sExtension"]["versions"],
    "calico": resources["cni"]["calico"]["versions"],
    "kc-runtime": resources["kcRuntime"]["versions"],
}
for name, image_set in resources["runtimeImageSets"].items():
    versions[name] = image_set["versions"]

package_components = {"k8s", "containerd", "k8s-extension"}
runtime_components = {"k8s", "k8s-extension", "calico", "kc-runtime", "nfs"}

for component, component_versions in versions.items():
    for version in component_versions:
        for arch in architectures:
            leaf = os.path.join(root, component, str(version), arch)
            os.makedirs(leaf, exist_ok=True)
            if component in package_components:
                open(os.path.join(leaf, "configs.tar.gz"), "wb").close()
            if component in runtime_components:
                image_version = str(version).replace("/", "-")
                with open(os.path.join(leaf, "images.txt"), "w", encoding="utf-8") as stream:
                    stream.write(f"registry.example.com/upstream/{component}:{image_version}-{arch}\n")
            if component == "calico":
                chart = (
                    "apiVersion: v2\n"
                    "name: tigera-operator\n"
                    f"version: {version}\n"
                ).encode()
                info = tarfile.TarInfo("tigera-operator/Chart.yaml")
                info.size = len(chart)
                with tarfile.open(os.path.join(leaf, "charts.tgz"), "w:gz") as archive:
                    archive.addfile(info, io.BytesIO(chart))
PY

"$ROOT/scripts/open-packaging/generate-resource-metadata.sh" \
  --resource-dir "$workdir/resource" \
  --image-registry ghcr.io/kubeclipper/kubeclipper

"$ROOT/scripts/open-packaging/generate-release-manifest.sh" \
  --build-manifest "$ROOT/packaging/resources.yaml" \
  --resource-dir "$workdir/resource" \
  --output "$workdir/release.yaml" \
  --package-registry ghcr.io/kubeclipper/kubeclipper \
  --image-registry ghcr.io/kubeclipper/kubeclipper \
  --include-bootstrap \
  --arch all

export ROOT_INDEX="$workdir/index.json"
python3 - "$ROOT/packaging/resources.yaml" "$workdir/release.yaml" <<'PY'
import hashlib
import json
import os
import sys

import yaml

build_path, release_path = sys.argv[1:]
with open(build_path, encoding="utf-8") as stream:
    build = yaml.safe_load(stream)
with open(release_path, encoding="utf-8") as stream:
    release = yaml.safe_load(stream)

assert release["metadata"]["version"] == build["release"]
assert "sourceRevision" not in release["metadata"]
assert release["registries"] == {
    "package": "ghcr.io/kubeclipper/kubeclipper",
    "image": "ghcr.io/kubeclipper/kubeclipper",
}

artifacts = release["artifacts"]
packages = {
    (item["component"]["kind"], item["component"]["name"], item["component"]["version"])
    for item in artifacts if item["type"] == "package-image"
}
expected_packages = {
    ("bootstrap", "kubeclipper", build["bootstrap"]["kubeclipperVersion"]),
    ("bootstrap", "etcd", build["bootstrap"]["etcdVersion"]),
    ("bootstrap", "console", build["bootstrap"]["consoleVersion"]),
    ("bootstrap", "registry", build["bootstrap"]["registryVersion"]),
}
expected_packages.update(("k8s", "k8s", version) for version in build["resources"]["k8s"]["versions"])
expected_packages.update(("cri", "containerd", version) for version in build["resources"]["cri"]["containerd"]["versions"])
expected_packages.update(("k8s-extension", "k8s-extension", version) for version in build["resources"]["k8sExtension"]["versions"])
expected_packages.update(("cni", "calico", version) for version in build["resources"]["cni"]["calico"]["versions"])
assert packages == expected_packages

for item in artifacts:
    if item["type"] == "package-image":
        assert item["platforms"] == ["linux/amd64", "linux/arm64"]
    assert "sourceRevision" not in item
    assert "digest" not in item

assert not any(item["type"] == "helm-chart" for item in artifacts)

runtime = {
    (item["component"]["name"], item["component"]["version"], item["platforms"][0])
    for item in artifacts if item["type"] == "runtime-image"
}
runtime_versions = {
    "k8s": build["resources"]["k8s"]["versions"],
    "k8s-extension": build["resources"]["k8sExtension"]["versions"],
    "calico": build["resources"]["cni"]["calico"]["versions"],
    "kc-runtime": build["resources"]["kcRuntime"]["versions"],
}
runtime_versions.update({
    name: image_set["versions"]
    for name, image_set in build["resources"]["runtimeImageSets"].items()
})
expected_runtime = {
    (name, version, f"linux/{arch}")
    for name, versions in runtime_versions.items()
    for version in versions
    for arch in build["architectures"]
}
assert runtime == expected_runtime
assert len(artifacts) == len(expected_packages) + len(expected_runtime)
assert release["metadata"]["lockRequired"]
index = {"schemaVersion": 2, "mediaType": "application/vnd.oci.image.index.v1+json", "manifests": [
    {"digest": "sha256:%064d" % i, "platform": {"os": "linux", "architecture": arch}}
    for i, arch in enumerate(("amd64", "arm64"), 1)
]}
raw = json.dumps(index).encode()
with open(os.environ["ROOT_INDEX"], "wb") as stream:
    stream.write(raw)
root_digest = "sha256:" + hashlib.sha256(raw).hexdigest()
targets = {}
for a in artifacts:
    entry = targets.setdefault(a["target"], {"target": a["target"], "rootDigest": root_digest,
        "type": a["type"], "component": a["component"], "mediaType": index["mediaType"], "platforms": []})
    for platform in a["platforms"]:
        entry["platforms"].append({"platform": platform, "digest": "sha256:%064d" % (1 if platform == "linux/amd64" else 2)})
    a["source"] = a["target"]
release["registries"] = {"package": "", "image": ""}
release["metadata"] = {"lockRequired": True, **release["metadata"]}
inventory = hashlib.sha256(json.dumps(release, separators=(",", ":")).encode()).hexdigest()
with open(release_path + ".lock", "w", encoding="utf-8") as stream:
    yaml.safe_dump({"schemaVersion": "v1", "release": build["release"], "inventorySHA256": inventory,
                    "artifacts": [targets[target] for target in sorted(targets)]}, stream)
PY

PATH="$workdir/bin:$PATH" \
  "$ROOT/scripts/open-packaging/verify-release-manifest.sh" \
  --manifest "$workdir/release.yaml" \
  --release-lock "$workdir/release.yaml.lock" \
  --registry ghcr.io/kubeclipper/kubeclipper

sed 's/^inventorySHA256:.*/inventorySHA256: incorrect/' "$workdir/release.yaml.lock" > "$workdir/invalid.lock"
if PATH="$workdir/bin:$PATH" "$ROOT/scripts/open-packaging/verify-release-manifest.sh" \
  --manifest "$workdir/release.yaml" --release-lock "$workdir/invalid.lock" \
  --registry ghcr.io/kubeclipper/kubeclipper > "$workdir/invalid.log" 2>&1; then
  echo 'verification accepted an unrelated inventory hash' >&2
  exit 1
fi
grep -q 'release lock mismatch' "$workdir/invalid.log"

echo "release assembly test passed"
