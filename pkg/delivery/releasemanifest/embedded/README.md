`release-manifest.yaml` is the checked-in tag inventory for the release. Every
kcctl build embeds it, including the copy inside the bootstrap package.

The shared `registry` prefix applies to every tagged `target`. Each target
lists its platforms in a single entry.

Regenerate it with `python3 scripts/release/catalog.py --packages ../packages`
from the KC repository root. The packages checkout must match packagesRevision
in packaging/resources.yaml. CI runs the same command with --check.
Qualification checks the selected tags and platforms. Sync and export resolve
tags at read time. Use immutable release tags to keep repeated exports identical.
The full offline archive includes this inventory and the OCI content needed to
verify a mirror without contacting the source registry.
