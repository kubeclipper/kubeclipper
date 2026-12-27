"""Exercise production attachment ordering with local recording clients."""
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch


spec = importlib.util.spec_from_file_location("publish_assets", Path(__file__).parents[1] / "publish-version-assets.py")
assets = importlib.util.module_from_spec(spec)
spec.loader.exec_module(assets)

TAG = "v2.0.0"
REPO = "fixture/kc"
NAMES = ("first", "middle", "last")


class VersionAssetsTest(unittest.TestCase):
    def test_github(self):
        for kind in ("create", "partial", "same", "conflict", "read error", "interrupted", "same stat drift"):
            with self.subTest(kind=kind), tempfile.TemporaryDirectory() as tmp:
                d = Path(tmp)
                stored = {}
                release = {"id": 10, "tag_name": TAG, "draft": False, "prerelease": False}
                releases = [] if kind in ("create", "interrupted") else [release]
                interrupted = kind == "interrupted"
                planned = [d / name for name in NAMES]
                for file in planned:
                    file.write_text(file.name)
                if kind in ("partial", "same", "conflict", "read error"):
                    stored.update({name: name for name in (NAMES if kind == "same" else NAMES[1:])})
                if kind == "conflict":
                    stored["last"] = "original"
                if kind == "same stat drift":
                    stored.update({name: name for name in NAMES})
                reads = {}
                writes = []

                def gh(*args, **kwargs):
                    cmd = args[1:3]
                    output = b""
                    if args[1] == "api":
                        if "releases?" in args[-1]:
                            output = json.dumps([releases]).encode()
                        elif "/assets?" in args[-1]:
                            output = json.dumps([[{"name": name} for name in stored]]).encode()
                        else:
                            output = json.dumps(release).encode()
                    elif cmd == ("release", "create"):
                        assert "--verify-tag" in args
                        releases.append(release)
                        writes.append("create")
                    elif cmd == ("release", "download"):
                        name = args[args.index("--pattern") + 1]
                        if kind == "read error" and name == "last":
                            raise subprocess.CalledProcessError(1, args)
                        remote = Path(args[args.index("--dir") + 1]) / name
                        reads[name] = reads.get(name, 0) + 1
                        altered = kind == "same stat drift" and name == "last" and reads[name] == 2
                        remote.write_text("LAST" if altered else stored[name])
                        os.utime(remote, (1700000000, 1700000000))
                    elif cmd == ("release", "upload"):
                        assert "--clobber" not in args
                        file = Path(args[4])
                        assert file.name not in stored
                        if interrupted and file.name == "middle":
                            raise subprocess.CalledProcessError(1, args)
                        stored[file.name] = file.read_text()
                        writes.append(file.name)
                    else:
                        raise AssertionError(args)
                    return subprocess.CompletedProcess(args, 0, output)

                with patch.object(assets, "run", gh):
                    scratch = d / "downloads"
                    scratch.mkdir()
                    if kind in ("conflict", "read error", "same stat drift"):
                        with self.assertRaises((ValueError, subprocess.CalledProcessError)):
                            assets.github(REPO, TAG, planned, scratch)
                    elif kind == "interrupted":
                        with self.assertRaises(subprocess.CalledProcessError):
                            assets.github(REPO, TAG, planned, scratch)
                        self.assertEqual(writes, ["create", "first"])
                        interrupted = False
                        assets.github(REPO, TAG, planned, scratch)
                    else:
                        assets.github(REPO, TAG, planned, scratch)
                self.assertEqual(writes, {"create": ["create", *NAMES], "interrupted": ["create", *NAMES],
                                         "partial": ["first"]}.get(kind, []))
                if kind == "conflict":
                    self.assertEqual(stored["last"], "original")

    def test_oss(self):
        for kind in ("create", "partial", "same", "conflict", "unknown 404", "forbidden", "interrupted", "lost reply"):
            with self.subTest(kind=kind), tempfile.TemporaryDirectory() as tmp:
                d = Path(tmp)
                planned = [d / name for name in NAMES]
                for file in planned:
                    file.write_text(file.name)
                stored = {}
                if kind in ("partial", "conflict", "same"):
                    stored.update({name: name for name in (NAMES if kind == "same" else NAMES[1:])})
                if kind == "conflict":
                    stored["last"] = "original"
                writes = []

                def oss(*args, **kwargs):
                    if args[0] == "curl":
                        key = args[-1].split("/", 3)[3]
                        name = key.split("/")[-1]
                        if name == "last" and kind == "forbidden":
                            body, status = "", 403
                        elif name == "last" and kind == "unknown 404":
                            body, status = "<Error><Code>NoSuchBucket</Code></Error>", 404
                        elif name in stored:
                            body, status = stored[name], 200
                        else:
                            body, status = f"<Error><Code>NoSuchKey</Code><Key>{key}</Key></Error>", 404
                        Path(args[args.index("--output") + 1]).write_text(body)
                        return subprocess.CompletedProcess(args, 0, str(status).encode())
                    assert args[:2] == ("ossutil", "cp") and "-f" not in args
                    assert kwargs["stdin"] == subprocess.DEVNULL
                    file = Path(args[2])
                    writes.append(file.name)
                    if kind == "interrupted" and file.name == "middle":
                        raise subprocess.CalledProcessError(1, args)
                    assert file.name not in stored
                    stored[file.name] = file.read_text()
                    if kind == "lost reply" and file.name == "middle":
                        raise subprocess.CalledProcessError(1, args)
                    return subprocess.CompletedProcess(args, 0)

                with patch.object(assets, "run", oss), patch.dict(os.environ, {
                    "OSS_BUCKET": "fixture", "OSS_ENDPOINT": "oss-ap-southeast-1.aliyuncs.com",
                }, clear=True):
                    scratch = d / "downloads"
                    scratch.mkdir()
                    if kind in ("conflict", "unknown 404", "forbidden", "interrupted"):
                        with self.assertRaises((ValueError, subprocess.CalledProcessError)):
                            assets.oss(TAG, planned, scratch)
                    else:
                        assets.oss(TAG, planned, scratch)
                self.assertEqual(writes, {"create": list(NAMES), "lost reply": list(NAMES), "partial": ["first"],
                                         "interrupted": ["first", "middle"]}.get(kind, []))
                if kind == "conflict":
                    self.assertEqual(stored["last"], "original")

    def test_oss_rereads_same_stat_bytes(self):
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            local = d / "fixture"
            local.write_bytes(b"aa")
            scratch = d / "downloads"
            scratch.mkdir()
            body = b"aa"

            def get(*args, **kwargs):
                assert args[0] == "curl"
                remote = Path(args[args.index("--output") + 1])
                remote.write_bytes(body)
                os.utime(remote, (1700000000, 1700000000))
                return subprocess.CompletedProcess(args, 0, b"200")

            with patch.object(assets, "run", get), patch.dict(os.environ, {
                "OSS_BUCKET": "fixture", "OSS_ENDPOINT": "oss-ap-southeast-1.aliyuncs.com",
            }, clear=True):
                assets.oss(TAG, [local], scratch)
                body = b"bb"
                with self.assertRaisesRegex(ValueError, "conflicts"):
                    assets.oss(TAG, [local], scratch)

    def test_root_installer(self):
        for kind, prior, success, expected_writes in (
            ("first", None, True, 1),
            ("newer candidate", "DEFAULT_VERSION=v1.9.0\n", True, 1),
            ("identical", "DEFAULT_VERSION=v2.0.0\naccepted\n", True, 0),
            ("same version conflict", "DEFAULT_VERSION=v2.0.0\n", False, 0),
            ("older replay", "DEFAULT_VERSION=v2.10.0\n", False, 0),
            ("unreadable version", "malformed\n", False, 0),
            ("ambiguous version", "DEFAULT_VERSION=v1.0.0\nDEFAULT_VERSION=v9.0.0\n", False, 0),
            ("lost reply", None, True, 1),
            ("wrong readback", None, False, 1),
        ):
            with self.subTest(kind=kind), tempfile.TemporaryDirectory() as tmp:
                d = Path(tmp)
                file = d / "get-kubeclipper.sh"
                file.write_text("DEFAULT_VERSION=v2.0.0\naccepted\n")
                scratch = d / "downloads"
                scratch.mkdir()
                writes = []
                state = prior

                def oss(*args, **kwargs):
                    nonlocal state
                    if args[0] == "curl":
                        assert args[-1] == "https://fixture.oss-ap-southeast-1.aliyuncs.com/get-kubeclipper.sh"
                        missing = "<Error><Code>NoSuchKey</Code><Key>get-kubeclipper.sh</Key></Error>"
                        Path(args[args.index("--output") + 1]).write_text(missing if state is None else state)
                        return subprocess.CompletedProcess(args, 0, b"404" if state is None else b"200")
                    flags = ("-f",) if state is not None else ()
                    assert args == ("ossutil", "cp", *flags, str(file), "oss://fixture/get-kubeclipper.sh")
                    writes.append(args)
                    state = "different bytes\n" if kind == "wrong readback" else file.read_text()
                    if kind == "lost reply":
                        raise subprocess.CalledProcessError(1, args)
                    return subprocess.CompletedProcess(args, 0)

                with patch.object(assets, "run", oss), patch.dict(os.environ, {
                    "OSS_BUCKET": "fixture", "OSS_ENDPOINT": "oss-ap-southeast-1.aliyuncs.com",
                }, clear=True):
                    if success:
                        before = assets.preflight_root(TAG, file, scratch)
                        self.assertEqual(len(writes), 0)
                        assets.root_installer(TAG, file, scratch, before)
                        assets.root_installer(TAG, file, scratch, before)
                    elif kind == "wrong readback":
                        before = assets.preflight_root(TAG, file, scratch)
                        with self.assertRaisesRegex(ValueError, "conflicts"):
                            assets.root_installer(TAG, file, scratch, before)
                    else:
                        with self.assertRaisesRegex(ValueError, "unknown version"):
                            assets.preflight_root(TAG, file, scratch)
                self.assertEqual(len(writes), expected_writes)
                if expected_writes == 0:
                    self.assertEqual(state, prior)

    def test_root_preflight_drift(self):
        for prior, later in (
            (None, "DEFAULT_VERSION=v1.8.0\n"),
            ("DEFAULT_VERSION=v1.9.0\n", None),
            ("DEFAULT_VERSION=v1.9.0\n", "DEFAULT_VERSION=v1.8.0\n"),
            ("DEFAULT_VERSION=v1.9.0\n", "DEFAULT_VERSION=v2.1.0-unknown\n"),
        ):
            with self.subTest(prior=prior, later=later), tempfile.TemporaryDirectory() as tmp:
                d = Path(tmp)
                installer = d / "approved"
                installer.write_text("DEFAULT_VERSION=v2.0.0\n")
                scratch = d / "downloads"
                scratch.mkdir()
                state = prior

                def fetch(_base, _key, path):
                    if state is None:
                        return False
                    path.write_text(state)
                    os.utime(path, (1700000000, 1700000000))
                    return True

                with patch.object(assets, "fetch_oss", fetch), patch.object(assets, "upload_oss") as upload, patch.dict(os.environ, {
                    "OSS_BUCKET": "fixture", "OSS_ENDPOINT": "oss-ap-southeast-1.aliyuncs.com",
                }, clear=True):
                    before = assets.preflight_root(TAG, installer, scratch)
                    state = later
                    with self.assertRaisesRegex(ValueError, "changed after preflight"):
                        assets.root_installer(TAG, installer, scratch, before)
                    with self.assertRaisesRegex(ValueError, "invalid root installer preflight"):
                        assets.root_installer(TAG, installer, scratch, "")
                    state = installer.read_text()
                    assets.root_installer(TAG, installer, scratch, before)
                    upload.assert_not_called()

    def check_legacy_root(self, sample):
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            installer = d / "approved"
            installer.write_bytes(b"DEFAULT_VERSION=v2.0.0\n")
            scratch = d / "downloads"
            scratch.mkdir()
            state = sample
            env = {
                "GITHUB_REPOSITORY": "kubeclipper/kubeclipper",
                "GITHUB_EVENT_NAME": "push", "GITHUB_REF": "refs/tags/v2.0.0",
                "OSS_BUCKET": "kubeclipper", "OSS_ENDPOINT": "oss-ap-southeast-1.aliyuncs.com",
            }

            def fetch(_base, key, path):
                self.assertEqual(key, "get-kubeclipper.sh")
                path.write_bytes(state)
                return True

            def write(*args, **kwargs):
                nonlocal state
                state = installer.read_bytes()

            with patch.object(assets, "fetch_oss", fetch), patch.object(assets, "upload_oss", side_effect=write) as upload:
                for changes, tag in (
                    ({"GITHUB_REPOSITORY": "fixture/kubeclipper"}, TAG),
                    ({"GITHUB_EVENT_NAME": "pull_request"}, TAG),
                    ({"GITHUB_REF": "refs/heads/master"}, TAG),
                    ({"OSS_BUCKET": "other-bucket"}, TAG),
                    ({"OSS_ENDPOINT": "oss-cn-hangzhou.aliyuncs.com"}, TAG),
                    ({"GITHUB_REF": "refs/tags/v2.0.1"}, "v2.0.1"),
                ):
                    with self.subTest(changes=changes), patch.dict(os.environ, dict(env, **changes), clear=True):
                        with self.assertRaisesRegex(ValueError, "unknown version"):
                            assets.preflight_root(tag, installer, scratch)
                with patch.dict(os.environ, env, clear=True):
                    before = assets.preflight_root(TAG, installer, scratch)
                    self.assertEqual(before, hashlib.sha256(sample).hexdigest())
                    state = sample + b" "
                    with self.assertRaisesRegex(ValueError, "unknown version"):
                        assets.preflight_root(TAG, installer, scratch)
                    with self.assertRaisesRegex(ValueError, "changed after preflight"):
                        assets.root_installer(TAG, installer, scratch, before)
                    upload.assert_not_called()
                    state = sample
                    assets.root_installer(TAG, installer, scratch, before)
                    assets.root_installer(TAG, installer, scratch, before)
                    upload.assert_called_once_with(installer, "kubeclipper",
                                                   "https://kubeclipper.oss-ap-southeast-1.aliyuncs.com",
                                                   "get-kubeclipper.sh", scratch, overwrite=True)

    def test_legacy_root_scope(self):
        sample = b'if [ -z "$KC_VERSION" ]; then\n  KC_VERSION="v1.7.0"\nfi\n'
        fixture_rule = (*assets.LEGACY_ROOT_MIGRATION[:3], hashlib.sha256(sample).hexdigest())
        with patch.object(assets, "LEGACY_ROOT_MIGRATION", fixture_rule):
            self.check_legacy_root(sample)

    @unittest.skipUnless(os.environ.get("KC_TEST_LEGACY_ROOT_SAMPLE"), "owner backup is external to the repository")
    def test_owner_migration_sample(self):
        sample = Path(os.environ["KC_TEST_LEGACY_ROOT_SAMPLE"]).read_bytes()
        self.assertEqual(hashlib.sha256(sample).hexdigest(), assets.LEGACY_ROOT_MIGRATION[3])
        self.check_legacy_root(sample)


if __name__ == "__main__":
    unittest.main()
