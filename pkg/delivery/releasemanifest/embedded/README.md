`release-manifest.yaml` is the checked-in tag inventory for the release. Every
kcctl build embeds it, including the copy inside the bootstrap package.

Regenerate it from the complete resource build using
`scripts/open-packaging/generate-release-manifest.sh --include-bootstrap --arch all`
and the desired `--output` path. Qualification compares the assembled inventory
with this file and verifies every published tag and platform. Release builds
bind their global registry prefix through the existing source configuration.

The inventory records versions and tags. OCI content digests and offline
checksums are computed and verified during transport.

## Release locks

Qualification runs `go run ./tools/release-lock --manifest release-manifest.yaml`
against the published candidate. The resulting qualification-lock.yaml is
checked against the embedded inventory and used for sync, both export routes
and the disconnected import round trip.
Only after qualification succeeds does the release workflow rename those same
bytes to release-lock.yaml, mirror by digest, and publish the versioned lock
and checksum. Obtain both from a trusted channel. A checksum detects damage
but does not authenticate the publisher.

Keep top-level `lockRequired: true` in packaging/resources.yaml and regenerate
the embedded inventory for each release using `package-v2-*` repositories.
This sets metadata.lockRequired. Leave older inventories unchanged. The lock
uses SHA-256 over the compact JSON inventory with registry fields cleared
and sources replaced by their matching relative targets. The order of the
inventory is preserved. Lock entries are ordered by target.

For locked builds the embedded registry commands fetch
`release-lock-<version>.yaml` and its checksum from the release channel.
For a local manifest or private mirror pass `--release-lock <trusted-file>`.
Both exported archives include the lock. Bundle import and Registry bootstrap
and offline verification require an independently obtained `--release-lock`
that matches the bundled bytes. They never contact the source registry.

Use the same lock for deploy and join. Server nodes keep
`/etc/kubeclipper-server/delivery/release-lock-<version>.yaml`.
Platform upgrades stage a separate file for the target version. Keep the old
file for recovery. The lock protects delivery and pre-install checks. For
later tag-based runtime pulls, enforce immutable tags at the destination.
