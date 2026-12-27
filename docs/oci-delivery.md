# OCI Package Delivery

Status: implemented on the OCI migration branch · Audience: operators, release
engineers, contributors

This document is the system-level overview of how KubeClipper ships and consumes
its install materials through an OCI registry. For the execution model that
carries these artifacts to nodes, see
[Operation Engine v2 design](superpowers/specs/2026-07-26-operation-engine-v2-design.md).

Proposed changes are tracked separately in the
[OCI delivery optimization design (Chinese)](oci-delivery-optimization.md).

## 1. Goal

Replace the legacy "static file server + tarball" delivery (download
`kubeclipper-package-*.tar`, unpack, serve over HTTP) with content-addressed
OCI artifacts published to a registry, so that every install/upgrade is:

- **verifiable** — installation plans record the resolved OCI digests and package provenance;
- **mirrorable** — one command reproduces an entire release in a private
  registry; fully usable offline;
- **uniform** — the same registry serves platform bootstrap binaries, cluster
  install materials, Helm charts and runtime image sets.

## 2. Artifact model

KC package repositories use flat names under the selected registry prefix:

```text
<registry>/package-kubeclipper:<release>   server/agent/kcctl binaries
<registry>/package-etcd:3.6.18
<registry>/package-registry:<ver>
<registry>/package-console:<console-version>
<registry>/package-k8s:v1.38.0                   kubeadm/kubelet/kubectl bundle
<registry>/package-containerd:<ver>
<registry>/package-calico:<ver>
<registry>/package-k8s-extension:v2              helm, etcdctl, etcdutl, calicoctl and node tools
```

The Console repository builds `package-console`. Its version comes from
`packaging/resources.yaml`. The kubectl repository publishes the terminal
image directly. [kubeclipper/packages](https://github.com/kubeclipper/packages)
publishes the remaining dependencies. Each repository writes its own flat
names under `ghcr.io/<owner>`. The release manifest lists tags and platforms.

Each manifest must contain a single YAML document with unique keys in each
mapping. Both kcctl and the release build reject duplicate keys and extra
documents.

The manifest uses one `registry` prefix for packages, charts and runtime
images. Each `target` includes its tag and appears once with all supported
platforms. For example, this excerpt resolves to
`ghcr.io/kubeclipper/nfs-plugin:v4.1.0`.

```yaml
registry: ghcr.io/kubeclipper
artifacts:
- type: runtime-image
  component: {kind: addon, name: nfs, version: v4.1.0}
  target: nfs-plugin:v4.1.0
  platforms: [linux/amd64, linux/arm64]
```

For `kcctl registry sync` and `export`, source selection follows this order
from highest to lowest priority. The same rules apply with `--manifest`.

1. `--image-registry` applies to runtime images only.
2. `--package-registry` sets the shared prefix for all artifacts.
3. `KCZONE=cn` selects `registry.cn-hangzhou.aliyuncs.com/kubeclipper-release`.
   `KCZONE=global` selects the global prefix built into kcctl.
4. With no overrides, an explicit manifest uses its `registry`. The embedded
   inventory uses the global prefix built into kcctl.

Changing the prefix preserves each target and tag.

To adopt new dependencies, update `packagesRevision` and the selected versions
in `packaging/resources.yaml`. Check out that packages revision and run
`python3 scripts/release/catalog.py --packages ../packages`. Review the
embedded inventory changes. Changing the KC selection leaves earlier tags in
the registry for existing releases.

Conventions that the tooling enforces:

- Each package target must be `package-<component name>:<component version>`.
  A bootstrap component appears at most once, with all supported platforms
  listed together. The standalone Registry bundle must carry the same package
  version in its OCI reference and image metadata.

- Each release package is an ordinary OCI image index for Linux amd64 and
  arm64. Each platform has an image config and one `tar+gzip` filesystem
  layer per local file. The `io.kubeclipper.package.manifest` config label
  records schema version 2, identity, platform, file digests and layer mappings.
  External references have no layer. Standard OCI labels carry version,
  source and revision. No custom `artifactType` or ORAS client is required.
- The package builder and ordinary mirrors can update changed tags. Publishing
  one package platform retains the other platform in the index. The stable KC
  workflow promotes only the accepted core index, reuses matching official
  tags, and blocks conflicts. Production ACR applies the same rule to all
  release targets. See [release acceptance records](testing/acceptance/README.md).
- Fixed-version bootstrap dependencies and resource packages are published with
  both Linux architectures under `ghcr.io/<owner>`. Subsequent KC
  candidates reuse the complete index, including its original digest and
  packaging source revision. The checked-in inventory supplies runtime image lists
  for release assembly. A first publication verifies both architectures before
  promoting the shared tag. Use a new component version to keep earlier
  releases reproducible. The KubeClipper bootstrap package follows the KC release.
- A **release manifest** (`release-manifest.yaml`) lists every artifact by
  `repository:tag` and platform. Every kcctl build embeds the checked-in tag
  inventory. `catalog.py` generates it from the selected recipes.
  Qualification compares it with the embedded inventory and verifies tag and
  platform availability. Sync and export resolve each tag when reading the source.

## 3. Resolution pipeline (server side)

```text
 SupportPolicy (ConfigMap kubeclipper-delivery-policy)
        │ selects allowed versions/slots
        ▼
 PackageInventory   ←── registry catalog + tag indexer (pkg/delivery/indexer)
        │              tolerant of missing repositories (404/NAME_UNKNOWN = empty)
        ▼
 Resolver (pkg/delivery/apis)
        │ ResolveArtifactsFromStores: OS/arch/version → {slot: digest}
        ▼
 ResolvedArtifactPlan  — persisted on the Cluster as `status.packagePlan`
```

Key properties:

- **Resolve once, reuse forever.** The plan is frozen when the cluster is
  created or upgraded and is carried by every later operation of that cluster:
  AddNodes copies the stored plan (it never re-resolves tags); manual
  operation `/retry` replays the fixed digests already embedded in task
  payloads. This is what makes registry-tag churn unable to affect an
  in-flight installation.
- **Slot gating.** The cluster install/upgrade plan only covers cluster
  material. Slots prefixed `bootstrap*` (platform-deployment inputs for
  `kcctl deploy`) and `extension*` (standalone addons) are excluded; note that
  `k8s-extension` is a cluster component and *does* participate.
- **No blobs in etcd.** Only references (`repository@sha256:...`) and bounded
  metadata are stored; the agents pull content at execution time.
- Credentials are read from `/etc/kubeclipper-{server,agent}/delivery/package-registry.json`
  (mode 0600, path overridable with `KC_PACKAGE_REGISTRY_CONFIG`) and never
  enter operations, task outputs or logs.

## 4. Consumption paths

### 4.1 Platform deployment (`kcctl deploy`)

- Release kcctl binaries use their verified release inventory's GHCR prefix by
  default. `KCZONE=cn` selects `registry.cn-hangzhou.aliyuncs.com/kubeclipper-release`.
  `--package-registry` takes precedence over this
  preset. The effective value and its source are logged.
- Before touching any node, deploy sends a HEAD request for the exact
  `package-kubeclipper` tag in the embedded manifest. This check requires
  pull access and does not list repository tags.
- Deploy pulls the KubeClipper, etcd, Console and Registry tags specified by
  the embedded release manifest. Online Registry setup uses the same Registry
  tag. A missing tag fails the operation even if a newer version is available.
  Joining an agent requires the manifest's KubeClipper tag to match the running
  Server version.
- Deploy uploads bootstrap materials to targets, seeds the delivery-policy
  ConfigMap, and probes the etcd
  **write path** (put+delete roundtrip, retried) before uploading config — the
  cold-start race between `kc-server` boot and etcd readiness is handled here.

### Default cluster image registry

Deploy resolves its package registry from the explicit flag or zone preset.
It creates the `kc-package-registry` Registry with the configured
host, repository prefix, authentication and TLS settings. The platform uses this
fixed Registry name by default. Deploy reuses an identical Registry and rejects
a conflicting resource without deleting or replacing it.

New clusters use the platform default unless an explicit `--image-registry`
Registry name is given. The resolved reference is saved on the cluster.
Kubernetes, pause, Calico and platform addons use that one registry. Upgrade
and scale use the cluster's saved reference; changing the platform default
does not move existing clusters. Upgrade accepts only the target version, and
ordinary edits cannot change or clear the saved registry. Installation packages and Charts continue to
come from the deployment's package registry.

Use a complete address when creating an image Registry:

```bash
kcctl create registry --name internal --address https://harbor.example.com/kubeclipper
```

The API stores the endpoint in `host` and its namespace in `repositoryPrefix`.
The creation UI shows one required image Registry; it does not expose package
source configuration. A Registry resource describes configuration, not a
verified complete mirror. Sync the release manifest and required versions and
architectures before selecting an internal registry.

### 4.2 Cluster create / upgrade

The cluster handler resolves the plan (section 3), stores it on the cluster,
and embeds the digest references into the operation steps. The agent fetcher
(`pkg/delivery/fetcher`) pulls each artifact by digest, verifies the content,
and unpacks to the node's cache; a digest already present in a validated local
cache short-circuits the fetch (works fully offline).

The OCI inventory covers Kubernetes v1.38.0 (default), v1.37.4 and v1.36.8
with containerd 2.3.8 and Calico v3.33.1. The AIO upgrade check starts at
v1.37.4 and targets v1.38.0. The upgrade API requires a source version of
v1.36.4 or later and compatible runtime and CNI versions. It does not migrate
older containerd or Calico installations.

New KC deployments use etcd 3.6.18. The bootstrap and extension packages
ship matching etcdctl and etcdutl binaries because they share the same paths
on AIO nodes. Kubernetes control-plane etcd images follow kubeadm. The
`kcctl upgrade all` command leaves an existing kc-etcd service unchanged.

The v2 extension package adds etcdutl and updates calicoctl. The agent step
protocol stays at v1 for clusters with a previously resolved v1 package.
For Calico v3.33.1 the offline operator chart includes the matching CRDs.
Verify the package tags and platforms before distribution.

Multi-node upgrades use ordinary Pod eviction and honor PodDisruptionBudgets.
Single-node upgrades require a maintenance window and explicit consent. Stop
application writes and create a recoverable backup before proceeding. The
maintenance option allows drain to delete Pods directly, bypassing **all affected
PDBs, including application PDBs**, and causes application downtime.

```bash
kcctl cluster upgrade --cluster my-cluster --version v1.38.0 --single-node-maintenance
```

The equivalent upgrade API body is
`{"version":"v1.38.0","singleNodeMaintenance":true}`. In Console, select the
single-node maintenance checkbox in the cluster upgrade dialog. The option is
restricted to one-master, zero-worker clusters and defaults to disabled.
Upgrade logs include observed API server and kubelet versions after an attempt.
Check the operation result and actual node versions before resuming application
writes. Failed upgrades can leave the control plane ahead of the kubelet and
must be investigated before retrying the operation.

### 4.3 Addons

Charts are stored as `charts.tgz` inside standard component package images
(for example, `<registry>/package-calico:<ver>`). Agents verify
and extract the package, then install the original archive with Helm. Runtime
images remain separate and are pinned via runtime image sets. Native Helm OCI
media types are not required. Registry repository naming restrictions, such as
ACR Personal Edition's single-level repository names, are a separate constraint.

For standalone Helm OCI charts, keep the original SemVer in `Chart.yaml`,
`component.version` and `helm pull --version` (for example, `3.31.5+build.7`).
OCI tags cannot contain `+`, so use `tigera-operator:3.31.5_build.7` in
tagged release `source` and `target` references. The publisher encodes the
tag without repacking the chart. Registry discovery
restores the version for the component while retaining the encoded reference
and digest. This mapping applies only to Helm chart repositories, not to
package images or runtime images.

### 4.4 Platform upgrade (`kcctl upgrade`)

For upgrades between OCI releases, `--version` downloads `release-manifest-<version>.yaml` and its
`.sha256` file from GitHub Releases by default and OSS with `KCZONE=cn`. OSS contains the same files
under `kc/<version>/`, alongside the kcctl binaries and checksums. Both channels serve identical
release files; the manifest is not rewritten for the mirror.

```bash
# Replace vX.Y.Z with the published target version.
kcctl upgrade all --version vX.Y.Z
# Use OSS for manifests and the domestic OCI preset.
KCZONE=cn kcctl upgrade all --version vX.Y.Z
```

The shared installation script is served from OSS. It selects GitHub or OSS binaries using
`KCZONE`. `KC_DOWNLOAD_URL` overrides the installer's binary download base and upgrade manifest
download base. Upgrade's explicit `--release-base-url` takes precedence over that variable.
Package locations use an explicit `--package-registry`, the existing deployment registry,
or the zone preset. Each `package-image` target tag must match the component
version. Deploy and upgrade fetch that tag directly. Before rollout, upgrade
checks that the manifest lists each target platform and verifies the actual
package identity, platform, any declared `sourceRevision` and payload integrity.
Offline upgrades use `--manifest` and can explicitly select their local
`--package-registry`.

The stable release workflow verifies the kcctl and manifest checksums before uploading to OSS.
It downloads the six public versioned files, compares them with the approved release files,
verifies their checksums, installs kcctl from both GitHub and OSS into temporary directories
using the versioned script, and checks the native CLI and embedded inventory. It updates the
root installer after these checks pass. Stable release runs are serialized.
Stable publishing runs only in `kubeclipper/kubeclipper`. Forks run CI and GHCR
qualification against their own packages. Production OSS and ACR credentials
belong to the stable publishing repository.
It reuses the existing `OSS_ENDPOINT`, `OSS_BUCKET`, `OSS_ACCESS_KEY` and `OSS_ACCESS_SECRET` repository secrets.
The version directory contains the same files as the GitHub Release assets.

```text
kc/<version>/
├── kcctl-linux-amd64
├── kcctl-linux-arm64
├── kcctl-checksums.txt
├── release-manifest-<version>.yaml
├── release-manifest-<version>.yaml.sha256
└── get-kubeclipper.sh
```

The installer supports Linux amd64 and arm64. A versioned script defaults to its
release tag, while the root script defaults to the latest promoted stable release.
`KC_VERSION` overrides either default. Binary and checksum paths are identical
for GitHub, OSS and custom download sites.

### GHCR tags

Each component has a fixed package name under `ghcr.io/<owner>`.
Set each new package to Public once for anonymous pulls. All its tags share
visibility, including candidate tags.

For `package-kubeclipper`, pushes to master publish `latest`.
Qualification publishes `candidate-<commit>` with the intended release version
inside the package. The release inventory keeps the version tag. After acceptance,
the stable Git tag workflow checks the package name, version and Git revision
on both amd64 and arm64 before applying the release tag to the candidate index.
Dependency packages keep their own versions.

### Sync GHCR to ACR

Set these repository values under **Settings → Secrets and variables → Actions**:

| Kind | Name | Value |
| --- | --- | --- |
| Variable | `ACR_REGISTRY` | Registry hostname only, e.g. `registry.cn-hangzhou.aliyuncs.com` |
| Variable | `ACR_NAMESPACE` | One namespace, e.g. `kubeclipper-release` for production; use a separate test namespace for a fork |
| Secret | `ACR_USERNAME` | Registry account with write access to the namespace |
| Secret | `ACR_PASSWORD` | Registry password for that account |

Allow anonymous pulls for the probe and all inventory repositories. Ensure the account
can create repositories or provision them in advance. GHCR reads use `GITHUB_TOKEN`.

On a fork, leave both variables unset for GHCR-only qualification. Setting either
enables `sync-acr` after the `oci-qualification-*` tag run passes its GHCR round trip.
Incomplete configuration fails the sync. To copy an existing candidate instead, once
`sync-acr.yml` is on the fork's default branch, choose **Actions → sync-acr → Run workflow**
and enter the numeric `qualification_run_id` from a successful `publish-oci-qualification`
run in that fork. Its inventory artifact must still be available. The job uses that
run's commit for the core candidate tag and its original manifest, not the dispatch
branch's candidate. Neither path requires OSS credentials or creates a GitHub Release.

In `kubeclipper/kubeclipper`, only the gated stable release calls the shared workflow,
using the approved release CLI and manifest. Both ACR variables and both secrets
are required before publishing. Changing them does not change the `KCZONE=cn` default
(`registry.cn-hangzhou.aliyuncs.com/kubeclipper-release`). To use another mirror,
pass `--package-registry <host>/<namespace>`; it takes precedence over `KCZONE`.

Before writing release tags to ACR, the workflow copies the GHCR core index
to `qualification-kubeclipper:<run-id>-<attempt>` in the same ACR namespace.
This probe repository must allow anonymous pulls. The job checks the root digest
and extracts and verifies the Agent with Docker for both Linux architectures.
Only then does the workflow use `kcctl registry sync --arch all`
to copy the approved inventory to `<ACR_REGISTRY>/<ACR_NAMESPACE>`.
The sync replaces stale tags with the source multi-platform indexes and verifies their digests.
The existing manifest verifier then checks the destination references using an empty Docker
configuration so anonymous reads must succeed. The job exports directly from ACR,
syncs to an empty local Registry, then tests offline recovery from both the direct
and mirrored exports. A sync or verification failure stops release promotion.

### Publish release files to OSS

OSS publishing is a required release job because the common installation entry is hosted there.
The existing bucket is `kubeclipper` in `oss-ap-southeast-1`. Its public HTTPS endpoint serves
the root `get-kubeclipper.sh` and the existing `kc/<version>/` directories. The workflow defaults
to that bucket and endpoint, with `OSS_BUCKET` and `OSS_ENDPOINT` Secrets available as overrides.
Publishing requires `OSS_ACCESS_KEY` and `OSS_ACCESS_SECRET`. Repository variable
`OSS_DOWNLOAD_URL` can override the version download base, whose default is
`https://kubeclipper.oss-ap-southeast-1.aliyuncs.com/kc`.

Each released installer is stamped with its version, its own GitHub repository's Release
download URL, and the OSS download base. The standalone kcctl embeds these same HTTP defaults
and the verified inventory's global OCI prefix. The package locations in a manifest can be
resolved against `KCZONE` or `--package-registry`, preserving repository names, tags and
platforms. Existing deployment and cluster registry selections remain authoritative for their
operations.

## 5. Air-gapped and offline delivery

Use the kcctl version that matches the release. To select another tag inventory,
pass `--manifest release-manifest.yaml` to sync or export.

1. **`kcctl registry sync`** — mirror a published release
   into an internal registry:
   ```bash
   KCZONE=cn kcctl registry sync \
     --target registry.corp.example.com/kubeclipper --arch all
   ```
   Copies are digest-preserving and idempotent (a second run reports `0`
   copied). `--dry-run` prints the copy plan. HTTP/private-CA targets are
   supported via `--target-scheme/--target-ca-file/--target-skip-tls-verify`.
2. **`kcctl registry export`** — export a complete release from GHCR by default.
   Use `KCZONE=cn` for ACR or specify a mirror. No prior sync is needed.
   For a local HTTP source:
   ```bash
   kcctl registry export --package-registry 10.0.0.10:5000/kc --source-scheme http \
     --output ./offline
   ```
   Use `--image-registry` for a separate runtime image prefix. Use `--arch all`
   when populating a mirror for export: a single-platform copy cannot reproduce
   a multi-platform index.
3. **`kcctl registry import --bundle`** — seed a registry from the full
   `kubeclipper-offline-<version>.tar.gz`. If no registry is running, use the
   separate `registry-<version>.tar.gz` with `registry deploy` first. No upstream or container runtime is needed.
   See the [offline flow](../scripts/release/README.md#offline-release-export-and-import).

### 5.1 Check a mirror before handoff

Use the same `--target`, optional `--image-target` and `--arch` for preview,
import and verification. Without `--image-target`, all artifacts use `--target`.
With it, only runtime images move; package and Chart paths are unchanged.
Overlapping prefixes that map different artifacts to the same destination are
rejected. Neither command changes the registry saved on an existing cluster.

```bash
kcctl registry import --bundle "$BUNDLE" --target harbor.example.com/kc \
  --image-target harbor.example.com/images --arch all --dry-run
kcctl registry import --bundle "$BUNDLE" --target harbor.example.com/kc \
  --image-target harbor.example.com/images --arch all
kcctl registry verify --bundle "$BUNDLE" --target harbor.example.com/kc \
  --image-target harbor.example.com/images --arch all --deep --output json
```

`$BUNDLE` is the full offline release archive, not the small Registry bootstrap
archive. With `--bundle`, verify compares the destination with the exact OCI
content in the archive. With `--manifest release-manifest.yaml`, it checks
target tags, package identities, platforms and blob availability. The expected
digest is empty because a tag can move. Neither mode contacts the source
registry. Add `--deep` to read and hash the blobs. Use immutable release tags when
repeatable exports are required. Dry runs validate local source and
destination settings, including credential files, without contacting registries.
A sync preview shows the source tag that will be read, including the candidate
tag in qualification builds. An import preview shows `bundle:<target>` for
entries read from the local archive.

Sync, import and verify select artifacts for the requested architecture and
include platform-independent charts. An empty selection fails, including
during a dry run. Omit `platforms` for a `helm-chart` entry. Its tag must
resolve to a single OCI manifest. Sync, import, export and release checks
reject a chart tag that points to an image index.

### 5.2 Parallel import and restart

`--jobs 2` allows two distinct destination references to be processed at once
by `registry sync` or `registry import`. The default is **1**; values below 1
are rejected. Platforms sharing
a tag stay together.
This is not an HTTP connection limit: go-containerregistry v0.20.2 can run
four child or layer jobs per internal group, including nested index writes.

Sync and import skip matching tags after checking referenced content. They
replace a different target digest with the selected source and verify the new
digest. Use `--arch all` to publish a complete index. With a single architecture,
a matching full index stays intact. A replacement points the tag at just the
selected image, so other architectures may no longer be available at that tag.

Use one writer per destination. A lookup followed by a PUT is not atomic,
even with `--jobs 1`. Replacing a tag changes what later syncs and exports will read.
Use separate prefixes if multiple releases need different content at the same
tag. A registry that disallows tag updates will reject the write.

On failure, import cancels outstanding work and waits for workers to exit.
Parallel results are printed in plan order. `copy` means the digest was
read back, `skip` means it already matched, `failed` indicates a check
failed, `not-run` means the target was not started, and `unknown` means a
write was attempted without a confirmed outcome. A server may have committed
even if the response was lost. Rerun the same command with the same bundle
or manifest to recheck targets. Completed targets are not rolled back.
Existing blobs can be reused, but a partial layer may need a full upload.
Use `verify --deep` to detect missing blobs beneath a matching tag.

#### Local measurements

Linux/amd64, Go 1.26.12, eight available CPUs, loopback in-memory registry
(go-containerregistry v0.20.2), 1 ms added per request. Four distinct image
tags each have one seeded 1 MiB layer. Five alternating runs per setting,
fresh registry per cold run, new importer process for each run. Times are
median `Sync` durations excluding fixture preparation and bundle extraction;
RSS is the largest importer process peak from GNU time, excluding the registry.

| Jobs | Cold | Repeat | Cold peak RSS | Peak HTTP requests in flight |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 157.0 ms | 32.7 ms | 18,824 KiB | 2 |
| 2 | 107.0 ms | 18.1 ms | 19,260 KiB | 4 |
| 4 | 82.0 ms | 13.4 ms | 20,256 KiB | 8 |

Every cold run copied four tags (60 requests, 4,198,379 PATCH body bytes
including configs). Each repeat skipped all four (8 requests, zero upload).
Both parallel settings cleared the local 20% time reduction and 1.5x RSS
thresholds. These numbers do not predict production registry limits.

The following single restart trials seeded one completed tag, then interrupted
the fourth target. Cells show **uploaded bytes / skipped tags / elapsed ms /
peak concurrent requests** on retry. Canceling parallel work can leave more
than one layer unfinished.

| Interruption | Jobs 1 | Jobs 2 | Jobs 4 |
| --- | --- | --- | --- |
| After 512 KiB of a layer | 1,049,270 / 3 / 59.3 / 2 | 1,049,270 / 3 / 40.1 / 2 | 3,148,137 / 1 / 63.7 / 5 |
| Blobs stored, before manifest | 0 / 3 / 41.7 / 2 | 0 / 3 / 25.3 / 2 | 0 / 1 / 23.2 / 3 |
| Manifest committed, acknowledgement hidden | 0 / 4 / 21.9 / 1 | 0 / 4 / 14.3 / 2 | 0 / 4 / 5.2 / 4 |

```bash
for round in 1 2 3 4 5; do
  for jobs in 1 2 4; do
    KC_TEST_IMPORT_JOBS=$jobs go test -count=1 -v ./pkg/delivery/releasemanifest -run '^TestSyncColdTrial$'
  done
done
go test -count=1 -v ./pkg/delivery/releasemanifest -run '^TestSyncTransferRecovery$'
```

### 5.3 Registry connections and verification results

Each target uses its own connection flags. For example, a separate HTTP image
registry requires `--image-target-scheme http`; its default is HTTPS.
Use the corresponding `--image-target-username`, `--image-target-password-file`
and `--image-target-ca-file` instead of the package registry's `--target-*` flags.

Verification reads manifests and checks config and layer availability by HEAD.
Without a bundle, verification reads the config of each selected image,
including children of an index, to confirm its actual platform. For packages
it also checks the kind, name, version and any declared source revision.
`--deep` additionally streams each selected blob to check its length and SHA256;
allow for the full transfer cost. Checks never write to the registry. Results
describe the selected registry contents at check time, not node readiness,
future tag values or a guarantee that installation will succeed.

Exit status is zero only for a nonempty, fully matched selection. JSON reports
on stdout include the release, architecture, timestamp, mode, per-platform items,
individual issues and counts. Input errors and command failures go to stderr.
When multiple issues affect an item, the first applicable status below wins:

| Status | Action |
| --- | --- |
| `error` | Resolve a read failure or timeout and repeat the check. |
| `conflict` | Check the bundle and destination. Run sync or import to update the tag if the selected release is correct. |
| `missing` | Copy missing targets. If a matching tag references a missing blob, sync and import fail; repair the registry or use an empty prefix. |
| `unresolved` | Check the manifest type and resolve ambiguous platform entries. |
| `matched` | All selected checks for this item succeeded. |

## 6. Packaging tooling and CI

- [Release scripts](../scripts/release/README.md) build the KC core,
  select dependency versions and verify the release inventory.
- [Dependency recipes](https://github.com/kubeclipper/packages) supply
  third-party packages and runtime images.
- `tools/oci-publish`, `tools/helm-oci-publish`, `tools/oci-verify`,
  `tools/release-policy-verify` — Go implementations of package publishing,
  chart push, artifact verification and manifest policy
  gates; shared by scripts and CI.
- GitHub workflows: `_publish-oci-component.yml` (KC core),
  `publish-bootstrap-kubeclipper.yml`,
  `offline-resource-validate.yml`, and `publish-oci-qualification.yml`
  (end-to-end gates including a **sync-roundtrip job** that runs
  `kcctl registry sync` into a local registry and exercises both direct and
  mirrored exports followed by disconnected import and deep verification).
  [`sync-acr.yml`](../.github/workflows/sync-acr.yml) handles [ACR sync](#sync-ghcr-to-acr)
  for the official release workflow.

### Package format migration

Indexing reads only manifests and configs. On a cold join KC fetches only
the Agent layer and checks the compressed digest, uncompressed tar DiffID
and payload digest before exposing the file. Docker pulls all layers for
the selected platform; these images are not intended to run. `charts.tgz`
and `configs.tar.gz` keep their original bytes inside the gzip layers.
Publishing and extraction require gzip for compatibility with ACR.
Sync preserves the original compressed bytes.

Publish all packages under `package-*`, regenerate the embedded inventory,
verify all tags and platforms and export fresh bundles. Deploy the matching kcctl, Server
and Agent together and resolve new plans. Old single-layer packages, plans and
offline bundles are not compatible. Keep the old tools and references
for rollback. Before promotion, verify an actual dual-platform package through
GHCR and the target ACR Personal Edition repository, including anonymous reads
and Docker platform pulls. A local test does not establish cloud compatibility.
Stop on failure; do not transcode or substitute another registry.

## 7. Compatibility notes

- OCI delivery is a **breaking** change for installs: nodes must be newly
  deployed or re-joined; there is no upgrade path from a static-server
  deployment in place. The legacy static server/downloader stack was removed.
- The retired `nfs-provisioner` addon was removed; use `nfs-csi` (OCI
  runtime-image-set based) instead.
- Supported Kubernetes matrix (aligned with README): v1.36.x, v1.37.x, v1.38.x
  — each published as `k8s/<version>` resource packages.

## 8. Troubleshooting quick reference

| Symptom | Likely cause | Action |
|---|---|---|
| deploy precheck returns HTTP 404 | release not published/synced for that registry | run `kcctl registry sync` or point `--package-registry` at the mirrored registry |
| resolver "no artifact found for slot X" | tag missing from SupportPolicy/inventory | check ConfigMap `kubeclipper-delivery-policy` and `crane ls <repo>` |
| agent task fails with digest mismatch | cache corruption or proxy rewriting | clear the node artifact cache; the fetcher never falls back to tag re-resolution by design |
| re-deploy says "registry precheck: request timed out" | network to registry flapping | check the manifest tag with `crane digest <registry>/package-kubeclipper:<version>` |

Package repositories use one flat name: `package-<name>` for platform
bootstrap assets and `package-<name>` for component packages, including charts.
For a namespace-scoped Registry such as
`registry.cn-hangzhou.aliyuncs.com/kubeclipper-release`, runtime repositories are
also flat (`calico-node`, `nfs-plugin`, etc.). The publisher
and agent templates share the aliases in
`pkg/delivery/registry/image_repositories.json`. Registries configured without a
namespace retain upstream runtime image paths; CoreDNS keeps its kubeadm name
`coredns`. Package kind and platform are verified from the package manifest.
