# Release acceptance records

A stable release publishes the OCI roots and the two Linux kcctl files from
one successful qualification attempt. The release gate requires an acceptance
record for the same candidate and verifies both artifact files before promotion.

## Record file

Commit one flat YAML record at `docs/testing/acceptance/<candidate-sha>.yaml`.
Use the full candidate SHA in both the filename and the record.

```yaml
candidate_sha: e9d9afe0f2c1aabbccddeeff0011223344556677
result: passed
qualification_run_id: 123456789
qualification_run_attempt: 1
release_manifest_sha256: 64-hex-sha256
release_proof_sha256: 64-hex-sha256
# Optional. Must match the stable release tag when present.
release_tag: v2.0.0
round: R14
notes: >-
  Record the environment, scope and evidence for this exact qualification
  attempt. Keep credentials, tokens and kubeconfigs out of the record.
```

Both SHA-256 values are lowercase hashes of the original downloaded files.
Quote a SHA if it consists entirely of digits. Use positive decimal integers
for the run ID and attempt. Run selection and final gating read one YAML
mapping with the same parser. Duplicate or unknown fields, aliases, merges
and extra documents are invalid. Folded or literal notes are allowed.
The release workflow resolves the record from the candidate or a fetched
descendant branch and blocks conflicting copies. Records without the run,
attempt and proof hash remain historical evidence.

## Qualification artifacts

For a push of `oci-qualification-*`, download
`oci-release-manifest-<run_id>-<run_attempt>` from the successful attempt.
It contains two files.

- `release-manifest.yaml` lists the versioned public tags and their required
  platforms. Its format is also used by ordinary sync and offline import.
- `release-proof.json` has schema version 1. It records the repository,
  revision, version, run ID, run attempt, registry, qualification core tag,
  source URL, both configured download bases and the manifest hash. Each
  manifest target has a root digest and a child digest for each required
  platform. Platform records include source and revision labels where the
  published image provides them. `kcctl_sha256` binds the exact payload bytes
  for amd64 and arm64.

The core candidate tag includes the SHA, run ID and attempt. The qualification
roundtrip checks the source tags and the actual roots of both exports. For an
acceptance run, record the proof's Console revision and the full inventory
of digest references used by the environment. Use the actual selected
qualification artifact for native tests and preserve its two original files.

Run all jobs to requalify. A rerun changes the attempt and requires a new
acceptance record, even if the candidate SHA or some digests are unchanged.
A tag with drift, a missing artifact, a different release configuration, or
a partial rerun without a full new qualification blocks release.

## Stable release checks

The gate checks the recorded Actions run's repository, workflow, qualification
tag push, head SHA, current attempt and successful completion. It checks both
artifact hashes and resolves the remote stable tag to the candidate SHA. The manifest job uses those
verified artifacts to extract both CLIs by core root digest, verifies their
ELF and Go build provenance, then checks the formal destination before
promotion. The CLI packaging job passes through the extracted bytes and checks
them again against the gate. GitHub and OSS versioned files reuse byte-identical
assets and block conflicting or unreadable assets. The gate stamps the
installer directly from the candidate commit using the two approved download
bases. GitHub and OSS verify all six assets against the gate, including the
installer and both checksum files. OSS verifies the native destination selected
during preparation before configuring uploads. It updates the root after
the six version assets pass public reads. The gate first reads the native OSS
root and passes its digest or confirmed absence to this release attempt. Before
writing the root, the publisher reads it again. A change stops the write unless
the root already matches the approved installer, in which case it verifies
and returns. A newer root, an unknown root version or different bytes for the
same version block the update. Readback must match the gate's installer.

Production ACR checks every source and target before the first official GHCR
write. The early plan uses the approved candidate root for the core package
and can run before the stable core tag exists. After GHCR promotion the ACR writer
rechecks the stable sources and destinations and copies by digest. The ACR
verification checks the proof roots in both the direct and local OCI archives
and exercises existing deep, disconnected restores. A version conflict blocks
the release.
Check historically published ACR dependencies before scheduling release,
including `kubectl:v1.37.4` for v2.0.0. Resolve any incompatible existing
version through the owner's migration procedure and qualify the actual new
inventory. Private mirroring still follows the ordinary registry sync/import
contract.

On a failed stable run, use **Re-run all jobs**. Preparation, the release gate,
ACR preflight, ACR verification and GitHub publication must belong to the
current stable attempt. Stable handoff artifacts use the release run and attempt
in their names. Old artifacts are ineligible for the new attempt. After partial
publication, byte-identical tags and assets are reused. A conflict after a new
qualification attempt requires owner review before continuing.

Before enabling production, verify that the repository and destination registries
enforce immutable version tags or that each destination has one restricted
writer using the protected publishing path. Include historical workflows and
direct publisher access in that check. Check visibility, quota, concurrent
writers and readback in an authorized qualification environment. A successful
local fixture check does not establish qualification, public channel acceptance
or native arm64 execution.


## v1.7.0 root migration for v2.0.0

The historical script predates the current `DEFAULT_VERSION` stamp. The
one-time rule in `scripts/release/publish-version-assets.py` permits the
following transition after the owner reviews and integrates it.

- Official stable tag push `refs/tags/v2.0.0` in `kubeclipper/kubeclipper`.
- Native OSS root `https://kubeclipper.oss-ap-southeast-1.aliyuncs.com/get-kubeclipper.sh`.
- Current root SHA-256 `35417af12cb79b5b1b9caa82d75df25f0c5427d84c1fa6bee7d9b20234d89726`.

Before deciding to publish, the owner verifies the current root and its backup
against the recorded digest, retains the fixed v1.7 access path, and confirms
writer exclusivity. Preserve the historical script as a recovery copy outside
source and release artifacts. A different historical digest requires a new owner
review. The migration only changes the moving root after the versioned v2.0.0
assets have been verified. It does not write under any v1.7 version path.
If a gate or final comparison fails, keep the current root and review the
evidence before rerunning all jobs.

To inspect the stamped v2.0.0 installer locally, set `candidate_sha` to the full
qualified commit, `proof_file` to the absolute path of its gated JSON proof,
and `approved_cn_base` to the proof's approved domestic URL. Run from the
repository root. This reads the candidate template and writes to a temporary
local directory.

```bash
set -euo pipefail
scratch="$(mktemp -d)"
git show "$candidate_sha:scripts/get-kubeclipper.sh" |
  GITHUB_REPOSITORY=kubeclipper/kubeclipper GITHUB_REF_NAME=v2.0.0 \
  GITHUB_SHA="$candidate_sha" OSS_DOWNLOAD_URL="$approved_cn_base" \
  python3 scripts/release/stamp-release-installer.py "$proof_file" > "$scratch/get-kubeclipper.sh"
sha256sum "$scratch/get-kubeclipper.sh"
```

Compare this digest to the gated installer digest. The local stamping command
does not execute the installer or access either public channel.
