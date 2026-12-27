"""Publish a stable version's six files with byte-identical replay."""
from pathlib import Path
import hashlib
import json
import os
import re
import subprocess
import sys
import tempfile
import xml.etree.ElementTree as ET


def run(*args, **kwargs):
    return subprocess.run(args, check=True, **kwargs)


def sha256(path):
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def compare(local, remote):
    if sha256(local) != sha256(remote):
        raise ValueError(f"release asset conflicts with existing bytes: {local.name}")


def github(repo, tag, files, scratch):
    pages = run("gh", "api", "--paginate", "--slurp", f"repos/{repo}/releases?per_page=100",
                stdout=subprocess.PIPE).stdout
    matching = [item for page in json.loads(pages) for item in page if item["tag_name"] == tag]
    if len(matching) > 1:
        raise ValueError(f"multiple GitHub releases use {tag}")

    def verify_existing(release):
        if release["draft"] or release["prerelease"]:
            raise ValueError(f"existing GitHub release {tag} is not a published stable release")
        # Fetch the full asset list independently so pagination cannot hide a conflict.
        assets = json.loads(run("gh", "api", "--paginate", "--slurp",
                                f"repos/{repo}/releases/{release['id']}/assets?per_page=100",
                                stdout=subprocess.PIPE).stdout)
        names = [asset["name"] for page in assets for asset in page]
        if len(names) != len(set(names)):
            raise ValueError(f"duplicate GitHub asset names for {tag}")
        for file in files:
            if file.name in names:
                fetched = scratch / file.name
                fetched.unlink(missing_ok=True)
                run("gh", "release", "download", tag, "--repo", repo, "--pattern", file.name,
                    "--dir", str(scratch))
                compare(file, fetched)
        return set(names)

    exists = verify_existing(matching[0]) if matching else set()
    if not matching:
        run("gh", "release", "create", tag, "--repo", repo, "--verify-tag", "--generate-notes")
    for file in files:
        if file.name not in exists:
            run("gh", "release", "upload", tag, str(file), "--repo", repo)
    current = json.loads(run("gh", "api", f"repos/{repo}/releases/tags/{tag}",
                             stdout=subprocess.PIPE).stdout)
    if not {file.name for file in files}.issubset(verify_existing(current)):
        raise ValueError(f"incomplete GitHub release {tag}")


def oss_destination():
    bucket = os.environ["OSS_BUCKET"]
    endpoint = os.environ["OSS_ENDPOINT"]
    if (not re.fullmatch(r"[a-z0-9-]+", bucket)
            or not re.fullmatch(r"oss-[a-z0-9-]+\.aliyuncs\.com", endpoint)):
        raise ValueError("expected the production OSS bucket and native endpoint")
    return bucket, f"https://{bucket}.{endpoint}"


def fetch_oss(base, key, remote):
    status = run("curl", "--silent", "--show-error", "--proto", "=https",
                 "--header", "Cache-Control: no-cache", "--connect-timeout", "15", "--max-time", "300",
                 "--write-out", "%{http_code}", "--output", str(remote),
                 f"{base}/{key}", stdout=subprocess.PIPE).stdout
    if status == b"200":
        return True
    if status == b"404" and remote.stat().st_size < 65536:
        response = ET.parse(remote).getroot()
        if response.tag == "Error" and response.findtext("Code") == "NoSuchKey" and response.findtext("Key") == key:
            return False
    raise ValueError(f"could not confirm OSS object state: {key}, HTTP {status.decode()}")


def upload_oss(file, bucket, base, key, scratch, overwrite=False):
    remote = scratch / file.name
    args = ["ossutil", "cp"]
    if overwrite:
        args.append("-f")
    try:
        run(*args, str(file), f"oss://{bucket}/{key}", stdin=subprocess.DEVNULL)
    except subprocess.CalledProcessError:
        # The response may have been lost after the write. Read back once.
        if not fetch_oss(base, key, remote):
            raise
        compare(file, remote)
        return
    if not fetch_oss(base, key, remote):
        raise ValueError(f"OSS did not confirm the uploaded bytes: {file.name}")
    compare(file, remote)


def oss(tag, files, scratch):
    bucket, base = oss_destination()

    def exists(file):
        remote = scratch / file.name
        if fetch_oss(base, f"kc/{tag}/{file.name}", remote):
            compare(file, remote)
            return True
        return False

    missing = [file for file in files if not exists(file)]
    for file in missing:
        if not exists(file):
            # Keep ossutil's overwrite confirmation enabled for version objects.
            upload_oss(file, bucket, base, f"kc/{tag}/{file.name}", scratch)


def version_tuple(tag):
    return tuple(map(int, tag[1:].split(".")))


def root_installer(tag, file, scratch):
    bucket, base = oss_destination()
    key = "get-kubeclipper.sh"
    current = scratch / key
    if fetch_oss(base, key, current):
        if sha256(file) == sha256(current):
            return
        content = current.read_text(encoding="utf-8")
        versions = re.findall(r"^DEFAULT_VERSION=(v[0-9]+\.[0-9]+\.[0-9]+)$", content, re.MULTILINE)
        assignments = re.findall(r"^\s*DEFAULT_VERSION=", content, re.MULTILINE)
        if len(versions) != 1 or len(assignments) != 1 or version_tuple(versions[0]) >= version_tuple(tag):
            raise ValueError("root installer is current, newer or has an unknown version")
    upload_oss(file, bucket, base, key, scratch, overwrite=True)


def main():
    provider, directory = sys.argv[1:]
    tag = os.environ["GITHUB_REF_NAME"]
    if not re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+", tag):
        raise ValueError("expected a stable release tag")
    files = [Path(directory, name) for name in (
        "kcctl-linux-amd64", "kcctl-linux-arm64", "kcctl-checksums.txt",
        f"release-manifest-{tag}.yaml", f"release-manifest-{tag}.yaml.sha256",
        "get-kubeclipper.sh",
    )]
    if any(not file.is_file() for file in files):
        raise ValueError("incomplete release asset set")
    with tempfile.TemporaryDirectory(prefix="release-asset-check-") as scratch:
        if provider == "github":
            github(os.environ["GITHUB_REPOSITORY"], tag, files, Path(scratch))
        elif provider == "oss":
            oss(tag, files, Path(scratch))
        elif provider == "root":
            root_installer(tag, Path(directory, "get-kubeclipper.sh"), Path(scratch))
        else:
            raise ValueError("expected github, oss or root")


if __name__ == "__main__":
    main()
