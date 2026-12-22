#!/usr/bin/env bash
# Validate the actual kubeadm inputs and the packaged Calico chart on Linux amd64.
set -euo pipefail
cd "$(dirname "$0")/../.."
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
export KUBEADM_TEST_DIR="${KUBEADM_TEST_DIR:-$work}"
export PYTHONDONTWRITEBYTECODE=1
if ! command -v helm >/dev/null; then
  curl -fsSL --retry 3 https://get.helm.sh/helm-v3.18.6-linux-amd64.tar.gz -o "$work/helm.tgz"
  echo "3f43c0aa57243852dd542493a0f54f1396c0bc8ec7296bbb2c01e802010819ce  $work/helm.tgz" | sha256sum -c -
  tar -xzf "$work/helm.tgz" -C "$work" linux-amd64/helm
  export PATH="$work/linux-amd64:$PATH"
fi

manifest=pkg/delivery/releasemanifest/embedded/release-manifest.yaml
calico="$(python3 -c 'import yaml; print(yaml.safe_load(open("packaging/resources.yaml"))["resources"]["cni"]["calico"]["versions"][0])')"
python3 - "$calico" > "$work/images.txt" <<'PYTHON'
import sys, yaml
with open("dist/packages/components/calico/versions.yaml") as stream:
    print(*yaml.safe_load(stream)["versions"][sys.argv[1]]["images"], sep="\n")
PYTHON
dist/packages/scripts/open-packaging/resource-builders/build-calico-package.sh \
  --images-file "$work/images.txt" --version "$calico" --arch all --output "$work" "$@"
export CALICO_TEST_CHART="$work/calico/$calico/amd64/charts.tgz"
cmp "$CALICO_TEST_CHART" "$work/calico/$calico/arm64/charts.tgz"

python3 - "$manifest" "$work" <<'PY'
import os
from pathlib import Path
import subprocess
import sys

import yaml

sys.path.insert(0, "scripts/release")
from image_repository import target_image

build = yaml.safe_load(Path("packaging/resources.yaml").read_text())
inventory = yaml.safe_load(Path(sys.argv[1]).read_text())["artifacts"]
calico = build["resources"]["cni"]["calico"]["versions"][0]
for arch in build["architectures"]:
    path = Path(sys.argv[2]) / "calico" / calico / arch / "images.txt"
    expected = set(path.read_text().splitlines())
    for version in build["resources"]["k8s"]["versions"]:
        exe = Path(os.environ["KUBEADM_TEST_DIR"]).resolve() / version
        if not exe.exists():
            url = f"https://dl.k8s.io/release/{version}/bin/linux/amd64/kubeadm"
            subprocess.run(["curl", "-fsSL", "--retry", "3", url, "-o", exe], check=True)
            checksum = subprocess.check_output(["curl", "-fsSL", "--retry", "3", url + ".sha256"], text=True)
            subprocess.run(["sha256sum", "-c", "-"], input=f"{checksum.strip()}  {exe}\n", text=True, check=True)
            exe.chmod(0o700)
        actual = subprocess.check_output([exe, "version", "-o", "short"], text=True).strip()
        if actual != version:
            raise SystemExit(f"expected kubeadm {version}, got {actual}")
        images = subprocess.check_output([exe, "config", "images", "list", "--kubernetes-version", version], text=True)
        expected.update(images.splitlines())
    expected = {target_image(image, build["registry"]) for image in expected}
    recorded = {build["registry"] + "/" + a["target"] for a in inventory if a["type"] == "runtime-image"
                and a["component"]["name"] in {"calico", "k8s"} and f"linux/{arch}" in a["platforms"]}
    if expected != recorded:
        raise SystemExit(f"{arch}: missing {expected - recorded}, stale {recorded - expected}")
PY
python3 test/e2e/oci/dependencies.py "$manifest" registry.example/kc "$work/dependencies"
go test -count=1 ./pkg/scheme/core/v1/{k8s,cni} -run '^(TestSupportedKubeadmConfigs|TestCalico3331FreshInstall)$' -v
