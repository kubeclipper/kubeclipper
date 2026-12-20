"""Mirror the two runnable kubectl manifests before computing the release lock."""

import json
from pathlib import Path
import subprocess
import sys
import tempfile


def read_index(tool, ref):
    cmd = (["crane", "manifest", ref] if tool == "crane" else
           ["skopeo", "inspect", "--raw", "docker://" + ref])
    return json.loads(subprocess.check_output(cmd))


def runnable(index):
    manifests = [d for d in index["manifests"]
                 if d.get("annotations", {}).get("vnd.docker.reference.type") != "attestation-manifest"]
    platforms = sorted((d["platform"]["os"], d["platform"]["architecture"]) for d in manifests)
    if platforms != [("linux", "amd64"), ("linux", "arm64")]:
        raise ValueError(f"unexpected kubectl platforms: {platforms}")
    return manifests


def copy_index(tool, source, target):
    index = read_index(tool, source)
    expected = runnable(index)
    if tool == "crane":
        subprocess.run(["crane", "index", "filter", source, "--platform", "linux/amd64",
                        "--platform", "linux/arm64", "-t", target], check=True)
    else:
        with tempfile.TemporaryDirectory() as path:
            copy = ["skopeo", "copy", "--all"]
            subprocess.run([*copy, "docker://" + source, "dir:" + path], check=True)
            index["manifests"] = expected
            Path(path, "manifest.json").write_text(json.dumps(index))
            subprocess.run([*copy, "dir:" + path, "docker://" + target], check=True)

    # The root changes when attestations are removed. Every child descriptor
    # (including its platform and digest) must still match the pinned source.
    if read_index(tool, target)["manifests"] != expected:
        raise ValueError(f"kubectl platform descriptor mismatch after publishing {target}")


if __name__ == "__main__":
    copy_index(*sys.argv[1:])
