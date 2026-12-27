"""Stamp the installer from the candidate checkout and gated qualification proof."""
import json
import os
from pathlib import Path
import re
import shlex
import sys
from urllib.parse import urlsplit


def https_base(value):
    url = urlsplit(value)
    if (url.scheme != "https" or not url.hostname or url.username is not None or url.password is not None
            or value.endswith("/") or any(c.isspace() or c in "?#'\\\"" for c in value)):
        raise ValueError("expected a canonical public HTTPS download base")
    return value


def stamp(template, proof, repo, revision, version, configured_cn):
    if (proof["repository"], proof["revision"], proof["version"]) != (repo, revision, version):
        raise ValueError("installer proof refers to a different repository, SHA or version")
    global_url = https_base(proof["global_release_base_url"])
    cn_url = https_base(proof["cn_release_base_url"])
    if global_url != f"https://github.com/{repo}/releases/download" or cn_url != configured_cn.rstrip("/"):
        raise ValueError("release download sources differ from the qualification proof")
    for name, value in (("DEFAULT_VERSION", version), ("DEFAULT_DOWNLOAD_URL", global_url),
                        ("DEFAULT_CN_DOWNLOAD_URL", cn_url)):
        template, count = re.subn(rf"^{name}=.*$", lambda _: f"{name}={shlex.quote(value)}", template, flags=re.MULTILINE)
        if count != 1:
            raise ValueError(f"expected exactly one {name} assignment")
    return template


if __name__ == "__main__":
    proof = json.loads(Path(sys.argv[1]).read_text(encoding="utf-8"))
    sys.stdout.write(stamp(sys.stdin.read(), proof, os.environ["GITHUB_REPOSITORY"],
                           os.environ["GITHUB_SHA"], os.environ["GITHUB_REF_NAME"],
                           os.environ["OSS_DOWNLOAD_URL"]))
