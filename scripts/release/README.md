# KubeClipper release assembly

KC builds Server, Agent and kcctl in `package-kubeclipper`.
[Console](https://github.com/kubeclipper/console) publishes `package-console`.
[kubectl](https://github.com/kubeclipper/kubectl) publishes the terminal image.
[packages](https://github.com/kubeclipper/packages) maintains versioned
third-party resource packages and mirrors runtime images.
A resource package is an OCI image that carries installation files.

## Select versions

1. Publish new dependency versions in the owning repository. Check both
   architectures and anonymous access before qualifying a KC release.
2. Update `packagesRevision` and the selected versions in
   `packaging/resources.yaml`. Removing a version from the KC selection
   leaves its published tags available to older releases.
3. Check out the selected packages revision in an empty `dist/packages`
   directory. Run these commands from the KC root with Python and PyYAML.

```bash
git clone https://github.com/kubeclipper/packages.git dist/packages
git -C dist/packages checkout --detach "$(awk '$1 == "packagesRevision:" {print $2}' packaging/resources.yaml)"
python3 scripts/release/catalog.py --packages dist/packages
git diff -- pkg/delivery/releasemanifest/embedded/release-manifest.yaml
python3 scripts/release/catalog.py --packages dist/packages --check
go test -count=1 -tags packages_integration ./pkg/delivery/publisher
```

Review and commit the selection and generated inventory together.
The pinned checkout supplies the recipes for catalog validation, Calico chart
tests and publisher integration tests. KC publication uses the embedded inventory.

## Publish and qualify

The master workflow builds the KC core for both architectures and updates
`latest`. Qualification checks dependency availability, builds a KC candidate,
verifies package metadata and locks the selected root and platform digests.
The stable workflow promotes that candidate and syncs the locked inventory.
See [OCI delivery](../../docs/oci-delivery.md) for the release gates.

AIO builds KC locally. Its isolated registry imports external bootstrap
packages pinned in `test/e2e/oci/bootstrap-fixtures.yaml`. These test inputs
are separate from the release selection.

## Offline release export and import

Use a kcctl binary from the release being exported. No Docker, containerd,
Skopeo or Python installation is required for this flow.

Release kcctl binaries embed the tag-based inventory with package and image
references and platforms. Both standalone and bootstrap kcctl builds consume
this inventory. Obtain the matching `release-lock-<version>.yaml` independently,
verify it and save it as `release-lock.yaml`. `--manifest <file>` selects an
external inventory, available as `release-manifest-<version>.yaml` in the
corresponding GitHub Release assets. Choose one export route. No prior `sync`
is needed unless you want to stage a local mirror first.

```bash
# On a connected machine: export every artifact and its complete image index.
KCZONE=global kcctl registry export --release-lock release-lock.yaml
# Use the domestic mirror with the same embedded inventory.
KCZONE=cn kcctl registry export --release-lock release-lock.yaml
# Override the source registry explicitly.
kcctl registry export --package-registry harbor.example.com/kubeclipper --release-lock release-lock.yaml
# Or sync a complete mirror, then disconnect from upstream before exporting.
LOCAL=10.0.0.10:5000/kubeclipper-release
KCZONE=cn kcctl registry sync --release-lock release-lock.yaml --target "$LOCAL" --target-scheme http --arch all
kcctl registry export --package-registry "$LOCAL" --source-scheme http --release-lock release-lock.yaml
```

This writes two independent OCI Image Layout archives:

- `kubeclipper-offline-<version>.tar.gz`: all release package images, charts and runtime images.
- `registry-<version>.tar.gz`: only the bootstrap/registry package, including
  its published architectures, for starting the first offline Registry.

The locked release archive contains `release-manifest.yaml`, `release-lock.yaml`, `oci-layout`, `index.json`,
`blobs/` and `SHA256SUMS`. Repository/tag mappings use OCI reference annotations;
there is no custom TSV inventory. All original index and manifest bytes, media
types and compressed layers are preserved. Complete source indexes may include
platforms beyond Linux amd64/arm64; these are included to preserve their digests.
The output directory defaults to `./offline` and is created when needed.
Export rejects an existing full release archive. On retry, an existing
Registry-only archive is verified and reused when its reference and digest match
the requested release. Credentials use the same
`--source-username` and `--source-password` flags as `registry sync`. Use
`--source-ca-file` for private CAs. A separate runtime prefix can be selected
with `--image-registry`; both sources share the scheme and CA settings, and
explicit credentials require a shared host.

Online `kcctl registry sync --target <registry-prefix>` also defaults to the embedded inventory.
`KCZONE=cn` selects the Aliyun source, while `--package-registry <registry-prefix>` explicitly
selects another source. Local bundle import reads the archive's manifest and content directly.

Export and import can be chained when the target Registry is already available.

```bash
kcctl registry export --output ./offline --release-lock release-lock.yaml && \
  kcctl registry import --bundle ./offline/kubeclipper-offline-v2.0.0.tar.gz \
    --release-lock release-lock.yaml --target registry.example.com/kubeclipper
```

```bash
kcctl registry export \
  --source-username your-user --source-password 'your-password'
```

Copy kcctl, both archives, the trusted lock and deployment configuration into
the offline environment. A lock inside an archive is not independent evidence.

```bash
# Bootstrap from the small Registry-only archive.
kcctl registry deploy --node 10.0.0.10 --pk-file ~/.ssh/id_ed25519 \
  --bundle ./offline/registry-3.1.1.tar.gz --release-lock release-lock.yaml

# Seed the Registry from the complete release archive.
BUNDLE=./offline/kubeclipper-offline-v2.0.0.tar.gz
kcctl registry import --bundle "$BUNDLE" --release-lock release-lock.yaml \
  --target 10.0.0.10:5000/kubeclipper-release --target-scheme http
kcctl registry verify --bundle "$BUNDLE" --release-lock release-lock.yaml --deep \
  --target 10.0.0.10:5000/kubeclipper-release --target-scheme http

# Install through the normal package Registry flow.
kcctl deploy --deploy-config deploy.yaml \
  --package-registry 10.0.0.10:5000/kubeclipper-release \
  --package-registry-scheme http --release-lock release-lock.yaml
```

Registry deploy detects the target architecture over SSH; `--arch` can specify
amd64 or arm64 explicitly. Online deploy selects the standard bootstrap/registry
package using `--package-registry` (the official Registry by default).
Local archives must contain all referenced blobs. Missing or corrupt content
fails without falling back to any online source. Offline import shares online
sync's target authentication, digest verification, identical-content skip and
tag replacement behavior. A single-platform update can replace an existing
index with a single image. Use `--arch all` (the default) for complete indexes.
The Registry-only archive is not an import source.
The obsolete `registry push` command and loose-binary/Docker-archive bootstrap
source flags have been removed.
