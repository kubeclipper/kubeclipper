#!/usr/bin/env bash

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"

python3 - "$ROOT/.github/workflows/release.yml" <<'PY'
import sys
import hashlib
import http.server
import json
import os
from pathlib import Path
import shlex
import subprocess
import tempfile
import threading

import yaml

with open(sys.argv[1], encoding="utf-8") as stream:
    workflow = yaml.safe_load(stream)

jobs = workflow["jobs"]
assert jobs["prepare"]["if"] == "github.repository == 'kubeclipper/kubeclipper'"
# Every stable-release job must depend on the repository-gated preparation.
def requires_prepare(name):
    if name == "prepare":
        return True
    dependencies = jobs[name].get("needs") or []
    if isinstance(dependencies, str):
        dependencies = [dependencies]
    return bool(dependencies) and all(requires_prepare(item) for item in dependencies)

assert all(requires_prepare(name) for name in jobs)
assert all("always()" not in str(job.get("if", "")) for job in jobs.values())
assert workflow["concurrency"] == {"group": "stable-release", "cancel-in-progress": False}
assert workflow["permissions"]["packages"] == "read"
assert [name for name, job in jobs.items() if job.get("permissions", {}).get("packages") == "write"] == ["manifest"]
assert "publish" not in jobs, "stable release must reuse the verified candidate"

gate = jobs["release-gate"]
assert gate["outputs"]["qualification_run_id"] == "${{ steps.qualification.outputs.run_id }}"
gate_download = next(
    step["with"]
    for step in gate["steps"]
    if step.get("uses", "").startswith("actions/download-artifact@")
)
assert gate_download["pattern"] == "oci-release-manifest-*"
assert gate_download["run-id"] == "${{ steps.qualification.outputs.run_id }}"

manifest = jobs["manifest"]
assert manifest["needs"] == "release-gate"
assert manifest["permissions"]["packages"] == "write"
verify = next(step["run"] for step in manifest["steps"] if step.get("name") == "Verify approved qualification manifest")
assert verify.index("verify-release-manifest.sh") < verify.index("promote-core-tag.sh")
assert manifest["env"]["REGISTRY_PREFIX"] == (
    "ghcr.io/${{ github.repository_owner }}"
)
manifest_download = next(
    step["with"]
    for step in manifest["steps"]
    if step.get("uses", "").startswith("actions/download-artifact@")
)
assert manifest_download["pattern"] == "oci-release-manifest-*"
assert manifest_download["run-id"] == "${{ needs.release-gate.outputs.qualification_run_id }}"

# A mismatched child must stop promotion before the stable tag is written.
with tempfile.TemporaryDirectory() as tmp:
    work = Path(tmp)
    promote = Path(sys.argv[1]).resolve().parents[2] / "scripts/release/promote-core-tag.sh"
    crane = work / "crane"
    crane.write_text("""#!/usr/bin/env bash
set -eu
case "$1" in
  digest) printf 'sha256:%064d' 0 ;;
  config) cat "$3.json" ;;
  tag) echo "$3" > promoted ;;
  *) exit 1 ;;
esac
""")
    crane.chmod(0o755)
    (work / "linux").mkdir()
    revision = "a" * 40
    version = "v2.0.0"
    for field, value, reason in (("name", "console", "identity mismatch"),
                                 ("version", "v1.0.0", "version mismatch"),
                                 ("sourceRevision", "b" * 40, "revision mismatch"),
                                 ("version", version, "")):
        for arch in ("amd64", "arm64"):
            pkg = dict(kind="bootstrap", name="kubeclipper", version=version, sourceRevision=revision)
            if arch == "arm64":
                pkg[field] = value
            labels = {"io.kubeclipper.package.manifest": json.dumps(pkg),
                      "org.opencontainers.image.title": "bootstrap/" + pkg["name"],
                      "org.opencontainers.image.version": pkg["version"],
                      "org.opencontainers.image.revision": pkg["sourceRevision"]}
            (work / "linux" / (arch + ".json")).write_text(json.dumps(
                {"os": "linux", "architecture": arch, "config": {"Labels": labels}}))
        result = subprocess.run([promote, "test.invalid/kc", version, revision], cwd=work,
                                env=dict(os.environ, PATH=tmp + ":" + os.environ["PATH"]),
                                text=True, capture_output=True)
        if reason:
            assert result.returncode and reason in result.stderr, result
            assert not (work / "promoted").exists()
        else:
            assert result.returncode == 0, result
            assert (work / "promoted").read_text().strip() == version

cli = jobs["build-cli"]
assert cli["needs"] == "manifest"
embedded = next(step["with"] for step in cli["steps"]
                if step.get("name") == "Download verified release inventory")
assert embedded["name"] == "release-manifest-${{ github.run_id }}"
assert embedded["path"] == "${{ runner.temp }}/kc-build-manifest"
qualification = yaml.safe_load((Path(sys.argv[1]).parent / "publish-oci-qualification.yml").read_text())
prefix = manifest["env"]["REGISTRY_PREFIX"]
assert qualification["jobs"]["publish"]["with"]["registry_prefix"] == prefix
for job in ("manifest", "sync-roundtrip"):
    assert qualification["jobs"][job]["env"]["REGISTRY_PREFIX"] == prefix
assert "KC_CANDIDATE_SHA=" in str(qualification["jobs"]["manifest"])
assert "candidateCoreRef=" in str(qualification["jobs"]["sync-roundtrip"])
component_workflow = yaml.safe_load((Path(sys.argv[1]).parent / "_publish-oci-component.yml").read_text())
component_steps = component_workflow["jobs"]["publish"]["steps"]
component_publish = next(step for step in component_steps if step.get("name") == "Build and publish component")
assert "publish-core.sh" in component_publish["run"]
assert "publish-resource-" not in component_publish["run"]
assert "publish-component-release.sh" not in component_publish["run"]
assert "strategy" not in qualification["jobs"]["publish"]
assert "qualification-inventory.py" in str(qualification["jobs"]["manifest"])
assert not list(Path(sys.argv[1]).parent.glob("publish-resource-*.yml"))
steps = qualification["jobs"]["sync-roundtrip"]["steps"]
build = next(step["run"] for step in steps if step.get("name") == "Build kcctl")
assert "source.GlobalPackageRegistry=$REGISTRY_PREFIX" in build
assert "cp " not in build
assert any(step.get("name") == "Verify embedded export inventory" for step in steps)
for name in ("Sync release from ghcr into local registry", "Verify idempotent re-sync"):
    command = next(step["run"] for step in steps if step.get("name") == name)
    assert "--arch all" in command

release = jobs["github-release"]
stamp_step = next(step for step in release["steps"]
                  if step.get("name") == "Stamp installer release sources")
assert "vars.OSS_DOWNLOAD_URL" in workflow["env"]["OSS_DOWNLOAD_URL"]
assert "kubeclipper.oss-ap-southeast-1.aliyuncs.com/kc" in workflow["env"]["OSS_DOWNLOAD_URL"]
stamp = stamp_step["run"]
root = Path(sys.argv[1]).resolve().parents[2]
aio = yaml.safe_load((root / ".github/workflows/test-aio.yml").read_text())
aio_job = aio["jobs"]["build"]
aio_steps = aio_job["steps"]
assert not any("setup-node" in step.get("uses", "") or "build.sh true" in step.get("run", "") for step in component_steps)
aio_checkout = next(step for step in aio_steps if step.get("name") == "Checkout Console browser tests")
assert aio_checkout["with"]["repository"] == "${{ steps.console.outputs.repository }}"
assert aio_checkout["with"]["ref"] == "${{ steps.console.outputs.revision }}"
assert aio_checkout["with"]["path"] == "dist/.console-source"
assert "dist" in (root / ".gitignore").read_text().splitlines(), "Console checkout must stay inside ignored build output"
assert not any("build.sh true" in step.get("run", "") for step in aio_steps)
aio_pin = next(step["run"] for step in aio_steps if step.get("name") == "Resolve pinned Console revision")
with tempfile.TemporaryDirectory() as tmp:
    output = Path(tmp, "output")
    subprocess.run(["bash", "-eu", "-c", aio_pin], cwd=root,
                   env=dict(os.environ, GITHUB_OUTPUT=str(output)), check=True)
    bootstrap = yaml.safe_load((root / "test/e2e/oci/bootstrap-fixtures.yaml").read_text())["console"]
    assert output.read_text() == f'repository={bootstrap["repository"]}\nrevision={bootstrap["revision"]}\n'
aio_publish = next(step["run"] for step in aio_steps if step.get("name") == "Publish KC core and import pinned bootstrap packages")
assert "scripts/release/publish-core.sh" in aio_publish
assert "test/e2e/oci/import-bootstrap.py" in aio_publish
assert "publish-bootstrap-" not in aio_publish
assert "bootstrap-fixtures.yaml" not in str(qualification)
assert aio_steps.index(aio_checkout) > next(i for i, step in enumerate(aio_steps) if step.get("name") == "Publish KC core and import pinned bootstrap packages")
aio_deploy = next(step["run"] for step in aio_steps if step.get("name") == "Deploy KubeClipper from OCI")
aio_login = next(step["run"] for step in aio_steps if step.get("name") == "Login and run fast E2E")
aio_ssh = aio_login.split("make build-e2e", 1)[0]
aio_clean = next(step for step in aio_steps if step.get("name") == "Clean test environment")
aio_registry_clean = next(step for step in aio_steps if step.get("name") == "Remove local OCI Registry")
assert aio_clean["if"] == aio_registry_clean["if"] == "always()"
with tempfile.TemporaryDirectory() as tmp:
    dest = Path(tmp)
    log = dest / "commands"
    recording_tool = '''#!/usr/bin/env python3
import json, os, pathlib, sys
name, args = pathlib.Path(sys.argv[0]).name, sys.argv[1:]
with open(os.environ["COMMAND_LOG"], "a") as stream:
    stream.write(json.dumps([name, *args]) + "\\n")
if name == "ip":
    assert args == ["-j", "-4", "route", "get", "1.1.1.1"]
    print(os.environ["ROUTES"])
    sys.exit(int(os.environ["ROUTE_EXIT"]))
if name == "sudo":
    if args == ["tee", "/etc/ssh/sshd_config.d/00-kubeclipper-e2e.conf"]:
        assert sys.stdin.read() == "PasswordAuthentication yes\\nPermitRootLogin yes\\n"
        sys.exit(0)
    if args == ["systemctl", "restart", "ssh"]:
        sys.exit(int(os.environ["SSH_RESTART_EXIT"]))
    if args == ["sshd", "-T"]:
        print(os.environ["SSHD_CONFIG"])
        sys.exit(int(os.environ["SSHD_EFFECTIVE_EXIT"]))
    if args == ["test", "-f", "/root/.kc/deploy-config.yaml"]:
        sys.exit(0 if os.environ["HAS_CONFIG"] == "1" else 1)
    if args[:2] == ["kcctl", "deploy"]:
        sys.exit(int(os.environ["DEPLOY_EXIT"]))
    if args[:2] == ["kcctl", "clean"]:
        sys.exit(int(os.environ["CLEAN_EXIT"]))
    assert args[0] in ("cp", "rm", "chpasswd", "mkdir")
if name == "ps":
    assert args == ["-p", "43210", "-o", "args="]
    print(os.environ["REGISTRY_PROCESS"])
    sys.exit(int(os.environ["REGISTRY_QUERY_EXIT"]))
if name == "record-kill":
    assert args == ["43210"]
    sys.exit(int(os.environ["REGISTRY_REMOVE_EXIT"]))
'''
    for name in ("ip", "sudo", "ps", "record-kill"):
        tool = dest / name
        tool.write_text(recording_tool)
        tool.chmod(0o755)
    env = dict(os.environ, PATH=f"{tmp}:{os.environ['PATH']}", COMMAND_LOG=str(log),
               ROUTES="[]", ROUTE_EXIT="0", DEPLOY_EXIT="0", HAS_CONFIG="0", CLEAN_EXIT="0",
               SSHD_CONFIG="passwordauthentication yes\npermitrootlogin yes\n",
               SSH_RESTART_EXIT="0", SSHD_EFFECTIVE_EXIT="0",
               RUNNER_TEMP=str(dest), REGISTRY_PROCESS="", REGISTRY_QUERY_EXIT="0", REGISTRY_REMOVE_EXIT="0")

    def run_aio_step(command, **settings):
        log.write_text("")
        result = subprocess.run(["bash", "-eu", "-c", command], cwd=dest,
                                env=dict(env, **settings), capture_output=True)
        return result, [json.loads(line) for line in log.read_text().splitlines()]

    for device, route_exit, deploy_exit in (("ens5", "0", "0"), ("enp1s0.100", "0", "0"),
                                            (None, "0", "0"), ("ens5", "1", "0"), ("ens5", "0", "1")):
        result, commands = run_aio_step(aio_deploy, ROUTES=json.dumps([{"dev": device}] if device else []),
                                        ROUTE_EXIT=route_exit, DEPLOY_EXIT=deploy_exit)
        assert (result.returncode == 0) == (bool(device) and route_exit == deploy_exit == "0"), result.stderr
        if device and route_exit == "0":
            args = next(command for command in commands if command[:3] == ["sudo", "kcctl", "deploy"])
            pattern = "interface=^" + device.replace(".", "\\.") + "$"
            assert args[args.index("--ip-detect") + 1] == pattern
            assert args[args.index("--node-ip-detect") + 1] == pattern
        else:
            assert all(command[0] != "sudo" for command in commands), "route discovery must fail before deployment"
    for settings in ({}, {"SSH_RESTART_EXIT": "1"},
                     {"SSHD_EFFECTIVE_EXIT": "1"},
                     {"SSHD_CONFIG": "passwordauthentication no\npermitrootlogin yes\n"},
                     {"SSHD_CONFIG": "passwordauthentication yes\npermitrootlogin without-password\n"}):
        result, commands = run_aio_step(aio_ssh, **settings)
        assert (result.returncode == 0) == (not settings), result.stderr
        restart = ["sudo", "systemctl", "restart", "ssh"]
        effective = ["sudo", "sshd", "-T"]
        assert restart in commands
        expected_effective = settings.get("SSH_RESTART_EXIT", "0") == "0"
        assert commands.count(effective) == int(expected_effective)
        if expected_effective:
            assert commands.index(restart) < commands.index(effective)
        if expected_effective and settings.get("SSHD_EFFECTIVE_EXIT", "0") == "0":
            assert settings.get("SSHD_CONFIG", env["SSHD_CONFIG"]).encode().strip() in result.stdout
    for has_config, clean_exit in (("0", "0"), ("1", "0"), ("1", "1")):
        result, commands = run_aio_step(aio_clean["run"], HAS_CONFIG=has_config, CLEAN_EXIT=clean_exit)
        assert (result.returncode == 0) == (has_config == "0" or clean_exit == "0"), result.stderr
        assert any(command[:3] == ["sudo", "kcctl", "clean"] for command in commands) == (has_config == "1")
    registry_pid = dest / "kc-registry.pid"
    registry_process = str(dest / "kc-e2e-registry")
    registry_cleanup = 'kill() { record-kill "$@"; }\n' + aio_registry_clean["run"]
    for pid, process, query_exit, remove_exit, expect_kill in (
        ("", registry_process, "0", "0", False),
        ("43210", registry_process, "0", "0", True),
        ("43210", "unrelated process", "0", "0", False),
        ("43210", "", "1", "0", False),
        ("43210", registry_process, "0", "1", True),
    ):
        registry_pid.write_text(pid)
        result, commands = run_aio_step(registry_cleanup, REGISTRY_PROCESS=process,
                                        REGISTRY_QUERY_EXIT=query_exit, REGISTRY_REMOVE_EXIT=remove_exit)
        assert (result.returncode == 0) == (not expect_kill or remove_exit == "0"), result.stderr
        assert any(command[0] == "record-kill" for command in commands) == expect_kill

with tempfile.TemporaryDirectory() as tmp:
    checkout = Path(tmp)
    inventory = checkout / "pkg/delivery/releasemanifest/embedded"
    inventory.mkdir(parents=True)
    (inventory / "release-manifest.yaml").write_bytes((root / "pkg/delivery/releasemanifest/embedded/release-manifest.yaml").read_bytes())
    (checkout / "version.sh").write_bytes((root / "hack/lib/version.sh").read_bytes())
    (checkout / ".gitignore").write_bytes((root / ".gitignore").read_bytes())
    for args in (("init", "-q"), ("add", "."),
                 ("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "fixture"),
                 ("tag", "v9.8.7")):
        subprocess.run(["git", *args], cwd=checkout, check=True, capture_output=True)
    env = {key: value for key, value in os.environ.items() if not key.startswith("KUBE_GIT_")}
    env["KUBE_ROOT"] = str(checkout)
    version_command = ['bash', '-eu', '-c',
                       'source ./version.sh; kube::version::get_version_vars; printf "%s %s" "$KUBE_GIT_VERSION" "$KUBE_GIT_TREE_STATE"']
    actual = subprocess.check_output(version_command, cwd=checkout, env=env, text=True)
    assert actual == "v9.8.7 clean", actual
    console_checkout = checkout / aio_checkout["with"]["path"]
    console_checkout.mkdir(parents=True)
    subprocess.run(["git", "init", "-q"], cwd=console_checkout, check=True, capture_output=True)
    (console_checkout / "package.json").write_text("{}")
    actual = subprocess.check_output(version_command, cwd=checkout, env=env, text=True)
    assert actual == "v9.8.7 clean", "AIO Console source must not dirty core binary metadata: " + actual
    with (checkout / "version.sh").open("a") as stream:
        stream.write("\n# tracked source change\n")
    actual = subprocess.check_output(version_command, cwd=checkout, env=env, text=True)
    assert actual == "v9.8.7-dirty dirty", actual
with tempfile.TemporaryDirectory() as tmp:
    Path(tmp, "release").mkdir()
    for repository, domestic, expected in (
        ("kubeclipper/kubeclipper", "https://downloads.example.com/kc", "https://downloads.example.com/kc"),
        ("fixture/repo", "https://downloads.example.com/kc/", "https://downloads.example.com/kc"),
    ):
        env = dict(os.environ, RUNNER_TEMP=tmp, GITHUB_REF_NAME="v9.8.7",
                   GITHUB_REPOSITORY=repository, OSS_DOWNLOAD_URL=domestic)
        subprocess.run(["bash", "-eu", "-c", stamp], cwd=root, env=env, check=True)
        published = Path(tmp, "release/get-kubeclipper.sh").read_text()
        assert 'DEFAULT_VERSION=v9.8.7' in published
        assert f'DEFAULT_DOWNLOAD_URL=https://github.com/{repository}/releases/download' in published
        assert f'DEFAULT_CN_DOWNLOAD_URL={shlex.quote(expected)}' in published
        subprocess.run(["bash", "-n", str(Path(tmp, "release/get-kubeclipper.sh"))], check=True)

build_release = next(step["run"] for step in cli["steps"] if step.get("name") == "Build kcctl")
with tempfile.TemporaryDirectory() as tmp:
    dest = Path(tmp)
    inventory = dest / "kc-build-manifest/release-manifest.yaml"
    inventory.parent.mkdir(parents=True)
    embedded = root / "pkg/delivery/releasemanifest/embedded/release-manifest.yaml"
    manifest = yaml.safe_load(embedded.read_text())
    manifest["registry"] = "ghcr.io/fixture"
    inventory.write_text(json.dumps(manifest))
    log = dest / "build-flags"
    make = dest / "make"
    make.write_text('#!/usr/bin/env bash\nprintf "%s\\n%s\\n" "$GOLDFLAGS" "$KUBE_BUILD_PLATFORMS" > "$BUILD_LOG"\n')
    make.chmod(0o755)
    env = dict(os.environ, PATH=f"{tmp}:{os.environ['PATH']}", BUILD_LOG=str(log),
               GITHUB_REPOSITORY="fixture/repo", OSS_DOWNLOAD_URL="https://downloads.example.com/kc/", RUNNER_TEMP=str(dest))
    subprocess.run(["bash", "-eu", "-c", build_release], cwd=root, env=env, check=True)
    flags, platforms = log.read_text().splitlines()
    for assignment in (
        "GlobalPackageRegistry=ghcr.io/fixture",
        "GlobalReleaseBaseURL=https://github.com/fixture/repo/releases/download",
        "CNReleaseBaseURL=https://downloads.example.com/kc",
    ):
        assert "github.com/kubeclipper/kubeclipper/pkg/delivery/source." + assignment in shlex.split(flags)
    assert platforms == "linux/amd64 linux/arm64"

    inventory.write_text(yaml.safe_dump(manifest) + "registry: other.example/kc\n")
    invalid = subprocess.run(["bash", "-eu", "-c", build_release], cwd=root, env=env,
                             capture_output=True, text=True)
    assert invalid.returncode != 0 and "field registry already set" in invalid.stderr, invalid.stderr

cn = jobs["cn-registry"]
assert cn["needs"] == ["build-cli", "manifest"]
assert release["needs"] == ["build-cli", "manifest", "cn-registry"]
assert cn["with"]["stable"] is True
assert "CN_PACKAGE_REGISTRY" not in workflow["env"]
fork = qualification["jobs"]["sync-acr"]
assert fork["needs"] == "sync-roundtrip"
assert "github.repository != 'kubeclipper/kubeclipper'" in fork["if"]
acr = yaml.safe_load((root / ".github/workflows/sync-acr.yml").read_text())
triggers = acr[True]  # PyYAML reads the unquoted key 'on' as True.
assert triggers["workflow_dispatch"]["inputs"]["qualification_run_id"]["required"]
assert triggers["workflow_call"]["inputs"]["stable"]["default"] is False
assert "OSS_" not in str(acr)
sync_job = acr["jobs"]["sync"]
for caller in (cn, fork):
    assert caller["uses"] == "./.github/workflows/sync-acr.yml"
    assert caller["permissions"] == acr["permissions"]
    assert caller["secrets"] == {key: "${{ secrets." + key + " }}" for key in ("ACR_USERNAME", "ACR_PASSWORD")}
for name in ("ACR_REGISTRY", "ACR_NAMESPACE"):
    assert sync_job["env"][name] == "${{ vars." + name + " }}"
    assert "vars." + name in fork["if"]
steps = {step["name"]: step["run"] for step in sync_job["steps"] if "run" in step}
cn_registry = "registry.example.org/fixture-release"
ghcr = "ghcr.io/fixture"
with tempfile.TemporaryDirectory() as tmp:
    output = Path(tmp, "env")
    env = dict(os.environ, GITHUB_ENV=str(output), GITHUB_REPOSITORY="fixture/kubeclipper",
               GITHUB_EVENT_NAME="workflow_dispatch", STABLE="false", ACR_USERNAME="fixture",
               ACR_PASSWORD="fixture", ACR_REGISTRY="registry.example.org", ACR_NAMESPACE="fixture-release")
    for changes, valid in [
        ({}, True), ({"ACR_USERNAME": ""}, False), ({"ACR_PASSWORD": ""}, False),
        ({"ACR_REGISTRY": ""}, False), ({"ACR_NAMESPACE": ""}, False),
        ({"ACR_REGISTRY": "https://registry.example.org"}, False), ({"ACR_NAMESPACE": "a/b"}, False),
        ({"GITHUB_REPOSITORY": "kubeclipper/kubeclipper"}, False),
        ({"GITHUB_REPOSITORY": "kubeclipper/kubeclipper", "GITHUB_EVENT_NAME": "push",
          "STABLE": "true", "GITHUB_REF": "refs/tags/v9.8.7"}, True),
    ]:
        output.write_text("")
        result = subprocess.run(["bash", "-c", steps["Validate ACR destination"]],
                                env={**env, **changes}, capture_output=True)
        assert (result.returncode == 0) == valid, (changes.keys(), result.stderr)
        assert output.read_text() == (f"CN_PACKAGE_REGISTRY={cn_registry}\n" if valid else "")

    gh = Path(tmp, "gh")
    gh.write_text('''#!/usr/bin/env bash
set -eu
if [[ "$1" == api ]]; then
  [[ "$2" == repos/fixture/kubeclipper/actions/runs/42 && "$3" == --jq ]]
  jq -r "$4" <<< "$RUN_DATA"
else
  [[ "$*" == "run download 42 --repo fixture/kubeclipper --name oci-release-manifest-42 --dir $RUNNER_TEMP/cn-manifest" ]]
  touch "$RUNNER_TEMP/downloaded"
fi
''')
    gh.chmod(0o755)
    run = dict(path=".github/workflows/publish-oci-qualification.yml", event="push", conclusion="success",
               head_branch="oci-qualification-test", head_sha="b" * 40)
    for changes in ({}, {"conclusion": "failure"}, {"event": "pull_request"}, {"path": "other.yml"},
                    {"head_branch": "master"}, {"head_sha": "bad"}):
        output.write_text("")
        downloaded = Path(tmp, "downloaded")
        downloaded.unlink(missing_ok=True)
        result = subprocess.run(["bash", "-c", steps["Download successful qualification inventory"]],
                                env=dict(env, PATH=f"{tmp}:{os.environ['PATH']}", RUNNER_TEMP=tmp,
                                         RUN_ID="42", RUN_DATA=json.dumps({**run, **changes})), capture_output=True)
        assert (result.returncode == 0) == downloaded.exists() == (not changes), result.stderr
        assert output.read_text() == ("" if changes else "QUALIFICATION_SHA=" + run["head_sha"] + "\n")

# Recording clients exercise workflow wiring and failure propagation without a registry.
probe = next(cmd for name, cmd in steps.items() if name.startswith("Probe ACR"))
cn_sync = steps["Sync release inventory to ACR"]
cn_verify = steps["Verify anonymous ACR reads"]
commands = list(steps.values())
assert commands.index(probe) < commands.index(cn_sync) < commands.index(cn_verify)
assert all("if" not in step and not step.get("continue-on-error") for step in sync_job["steps"]
           if step.get("run") in (probe, cn_sync, cn_verify))
with tempfile.TemporaryDirectory() as tmp:
    dest = Path(tmp)
    (dest / "cn-manifest").mkdir()
    digest = "sha256:" + "a" * 64
    (dest / "cn-manifest/release-manifest.yaml").write_text("kind: ReleaseManifest")
    for name in ("crane", "docker"):
        tool = dest / name
        tool.write_text('''#!/usr/bin/env python3
import hashlib, json, os, pathlib, sys
cmd, *args = sys.argv[1:]
config = pathlib.Path(os.environ["DOCKER_CONFIG"])
if cmd in ("auth", "copy") or (cmd == "digest" and args[0].startswith("ghcr.io/")):
    assert config.name == "writer"
else:
    assert config.name != "writer"
if cmd == "auth":
    assert sys.stdin.read()
elif cmd == "copy":
    assert args == ["ghcr.io/fixture/package-kubeclipper@" + os.environ["ROOT_DIGEST"], os.environ["PROBE_REF"]]
elif cmd == "digest":
    if args == ["ghcr.io/fixture/package-kubeclipper:v9.8.7"]:
        print(os.environ["ROOT_DIGEST"])
    else:
        assert args == [os.environ["PROBE_REF"]]
        print(os.environ["ACTUAL_ROOT"])
elif cmd in ("pull", "create"):
    assert args[2] == os.environ["PROBE_REF"]
    print(args[1].split("/")[1])
elif cmd == "cp":
    arch = args[0].split(":")[0]
    pathlib.Path(args[1]).write_text("wrong" if arch == os.environ["BAD_AGENT"] else arch)
elif cmd == "config":
    assert args[2] == os.environ["PROBE_REF"].rsplit(":", 1)[0] + "@" + os.environ["ROOT_DIGEST"]
    content = {"name": "kubeclipper-agent", "digest": "sha256:" + hashlib.sha256(args[1].split("/")[1].encode()).hexdigest()}
    print(json.dumps({"config": {"Labels": {"io.kubeclipper.package.manifest": json.dumps({"contents": [content]})}}}))
else:
    assert cmd == "rm"
''')
        tool.chmod(0o755)
    env = dict(os.environ, PATH=f"{tmp}:{os.environ['PATH']}", RUNNER_TEMP=tmp,
               GITHUB_ACTOR="fixture", GITHUB_TOKEN="fixture", GITHUB_SHA="rev", CORE_TAG="v9.8.7", GITHUB_REF_NAME="v9.8.7",
               GITHUB_REPOSITORY="fixture/kubeclipper", GITHUB_RUN_ID="11", GITHUB_RUN_ATTEMPT="2",
               ACR_USERNAME="fixture", ACR_PASSWORD="fixture", ACR_REGISTRY="registry.example.org",
               CN_PACKAGE_REGISTRY=cn_registry, GHCR_PREFIX=ghcr,
               ROOT_DIGEST=digest, PROBE_REF=cn_registry + "/qualification-kubeclipper:11-2")
    for actual, bad_agent in ((digest, ""), ("wrong", ""), (digest, "amd64"), (digest, "arm64")):
        result = subprocess.run(["bash", "-eu", "-c", probe], cwd=tmp, capture_output=True,
                                env=dict(env, ACTUAL_ROOT=actual, BAD_AGENT=bad_agent))
        assert (result.returncode == 0) == (actual == digest and not bad_agent), result.stderr

with tempfile.TemporaryDirectory() as tmp:
    dest = Path(tmp)
    (dest / "cn-cli").mkdir()
    (dest / "cn-manifest").mkdir()
    (dest / "cn-manifest/release-manifest.yaml").write_text("manifest fixture")
    client = dest / "cn-cli/kcctl-linux-amd64"
    client.write_text('''#!/usr/bin/env python3
import json, os, pathlib, stat, sys
args = sys.argv[1:]
assert args[:2] == ["registry", "sync"]
assert args[args.index("--arch") + 1] == "all"
assert args[args.index("--package-registry") + 1] == os.environ["GHCR_PREFIX"]
password = pathlib.Path(args[args.index("--target-password-file") + 1])
assert password.read_text() == "fixture-acr-password"
assert stat.S_IMODE(password.stat().st_mode) == 0o600
pathlib.Path(os.environ["CLI_LOG"]).write_text(json.dumps(args))
sys.exit(int(os.environ["FAIL_SYNC"]))
''')
    (dest / "cn-cli/kcctl-linux-arm64").write_bytes(b"arm64 fixture")
    (dest / "cn-cli/kcctl-checksums.txt").write_text(''.join(
        f"{hashlib.sha256(path.read_bytes()).hexdigest()}  {path.name}\n"
        for path in (client, dest / "cn-cli/kcctl-linux-arm64")))
    go = dest / "go"
    go.write_text('''#!/usr/bin/env bash
set -eu
if [[ "$1" == build ]]; then
  [[ "$*" == "build -ldflags -X github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest.candidateCoreRef=ghcr.io/fixture/package-kubeclipper:candidate-rev -o $RUNNER_TEMP/cn-cli/kcctl-linux-amd64 ./cmd/kcctl" ]]
  exit
fi
''')
    go.chmod(0o755)
    env_file = dest / "env"
    env = dict(os.environ, RUNNER_TEMP=tmp, GITHUB_ACTOR="fixture-actor", GITHUB_TOKEN="fixture-token",
               PATH=f"{tmp}:{os.environ['PATH']}", GITHUB_REPOSITORY_OWNER="Fixture", GITHUB_SHA="rev", GITHUB_REF_NAME="v9.8.7",
               STABLE="true", GITHUB_ENV=str(env_file), CN_PACKAGE_REGISTRY=cn_registry,
               CLI_LOG=str(dest / "cli-log"), VERIFY_LOG=str(dest / "verify-log"))
    subprocess.run(["bash", "-c", steps["Prepare registry sync"]], cwd=tmp, env=env, check=True, capture_output=True)
    assert env_file.read_text() == f"CORE_TAG=v9.8.7\nGHCR_PREFIX={ghcr}\n"
    env_file.write_text("")
    subprocess.run(["bash", "-c", steps["Prepare registry sync"]], cwd=tmp, check=True,
                   env=dict(env, STABLE="false", GITHUB_SHA="dispatch", QUALIFICATION_SHA="rev"))
    assert env_file.read_text() == f"CORE_TAG=candidate-rev\nGHCR_PREFIX={ghcr}\n"
    env["GHCR_PREFIX"] = ghcr
    validator = dest / "scripts/release/verify-release-manifest.sh"
    validator.parent.mkdir(parents=True)
    validator.write_text('''#!/usr/bin/env bash
set -eu
[[ ! -e "$DOCKER_CONFIG/config.json" ]]
printf '%s\\n' "$@" > "$VERIFY_LOG"
[[ "$FAIL_VERIFY" == 0 ]]
''')
    validator.chmod(0o755)
    for fail_sync, fail_verify in ((0, 0), (1, 0), (0, 1)):
        (dest / "verify-log").unlink(missing_ok=True)
        result = subprocess.run(["bash", "-eu", "-c", cn_sync], cwd=tmp,
                                env=dict(env, ACR_USERNAME="fixture-user", ACR_PASSWORD="fixture-acr-password",
                                         FAIL_SYNC=str(fail_sync)), capture_output=True)
        assert (result.returncode == 0) == (fail_sync == 0), result.stderr
        if not result.returncode:
            result = subprocess.run(["bash", "-eu", "-c", cn_verify], cwd=tmp,
                                    env=dict(env, FAIL_VERIFY=str(fail_verify)), capture_output=True)
            assert (result.returncode == 0) == (fail_verify == 0), result.stderr
            verify_args = (dest / "verify-log").read_text().splitlines()
            assert verify_args[verify_args.index("--registry") + 1] == cn_registry
        args = json.loads((dest / "cli-log").read_text())
        assert args[args.index("--target") + 1] == cn_registry
        assert args[args.index("--source-username") + 1] == "fixture-actor"
        assert args[args.index("--target-username") + 1] == "fixture-user"
        assert not list(dest.glob("acr-credentials.*")), "credentials must be removed after success or failure"

build_workflow = yaml.safe_load((root / ".github/workflows/build-kc.yml").read_text())
check_workflow = yaml.safe_load((root / ".github/workflows/check-build.yml").read_text())
for workflow_file in (build_workflow, check_workflow):
    build_step = next(step["run"] for step in workflow_file["jobs"]["build"]["steps"]
                      if step.get("name") == "Build")
    assert 'KUBE_BUILD_PLATFORMS="linux/amd64 linux/arm64"' in build_step
for package_step in (
    next(step["run"] for step in cli["steps"] if step.get("name") == "Package kcctl artifacts"),
    next(step["run"] for step in build_workflow["jobs"]["build"]["steps"]
         if step.get("name") == "Package kcctl-only artifacts"),
):
    with tempfile.TemporaryDirectory() as tmp:
        dest = Path(tmp, "dist")
        (dest / "linux_arm64").mkdir(parents=True)
        (dest / "kcctl").write_bytes(b"amd64 fixture")
        (dest / "linux_arm64/kcctl").write_bytes(b"arm64 fixture")
        (dest / "kcctl-darwin-amd64").write_bytes(b"stale fixture")
        subprocess.run(["bash", "-eu", "-c", package_step], cwd=tmp, check=True, capture_output=True)
        assert {line.split()[1] for line in (dest / "kcctl-checksums.txt").read_text().splitlines()} == {
            "kcctl-linux-amd64", "kcctl-linux-arm64"
        }

oss = jobs["oss-release"]
assert oss["needs"] == "github-release"
assert "if" not in oss, "the shared installer entry requires OSS publishing"
preflight = next(step for step in jobs["prepare"]["steps"]
                 if step.get("name") == "Validate OSS and ACR release configuration")
assert "if" not in preflight
required = ("OSS_ENDPOINT", "OSS_BUCKET", "OSS_ACCESS_KEY", "OSS_ACCESS_SECRET", "ACR_USERNAME", "ACR_PASSWORD")
assert all("secrets." + name in preflight["env"][name] for name in required)
assert all(preflight["env"][name] == sync_job["env"][name] for name in ("ACR_REGISTRY", "ACR_NAMESPACE"))
env = dict(os.environ, GITHUB_REPOSITORY="fixture/repo",
           OSS_ENDPOINT="fixture-endpoint", OSS_BUCKET="fixture-bucket",
           OSS_ACCESS_KEY="fixture-key", OSS_ACCESS_SECRET="fixture-secret",
           ACR_USERNAME="fixture-user", ACR_PASSWORD="fixture-password",
           ACR_REGISTRY="registry.example.org", ACR_NAMESPACE="fixture-release",
           OSS_DOWNLOAD_URL="https://downloads.example.com/kc")
subprocess.run(["bash", "-eu", "-c", preflight["run"]], env=env, check=True)
for missing in (*required, "OSS_DOWNLOAD_URL", "ACR_REGISTRY", "ACR_NAMESPACE"):
    result = subprocess.run(["bash", "-eu", "-c", preflight["run"]],
                            env=dict(env, **{missing: ""}), capture_output=True)
    assert result.returncode != 0, f"missing {missing} must fail before publishing"
    assert missing.encode() in result.stderr
for invalid in ("http://downloads.example.com/kc", "https://user:secret@example.com/kc",
                "https://example.com/kc?token=value", "https://example.com/kc#anchor",
                "https://example.com/kc\nmalformed"):
    result = subprocess.run(["bash", "-eu", "-c", preflight["run"]],
                            env=dict(env, OSS_DOWNLOAD_URL=invalid), capture_output=True)
    assert result.returncode != 0, "invalid public download URL must fail before publishing"
upload = next(step["run"] for step in oss["steps"] if step.get("name") == "Upload versioned release files")
public_check = next(step["run"] for step in oss["steps"] if step.get("name") == "Verify public OSS release files")
promote = next(step["run"] for step in oss["steps"] if step.get("name") == "Publish root installer")
step_names = [step.get("name") for step in oss["steps"]]
assert step_names.index("Upload versioned release files") < step_names.index("Verify public OSS release files")
assert step_names.index("Verify public OSS release files") < step_names.index("Publish root installer")
assert all("if" not in step and not step.get("continue-on-error", False) for step in oss["steps"])
# Execute the upload command with a recording ossutil, not a real OSS endpoint.
with tempfile.TemporaryDirectory() as tmp:
    dest = Path(tmp)
    (dest / "oss-release").mkdir()
    log = dest / "uploads"
    tool = dest / "ossutil"
    tool.write_text('#!/usr/bin/env bash\nprintf "%s\\n" "$*" >> "$UPLOAD_LOG"\n'
                    '[[ -z "${FAIL_UPLOAD:-}" || "$3" != "$FAIL_UPLOAD" ]]\n')
    tool.chmod(0o755)
    env = dict(os.environ, PATH=f"{tmp}:{os.environ['PATH']}", RUNNER_TEMP=tmp,
               GITHUB_REF_NAME="v9.8.7", OSS_BUCKET="fixture-bucket", UPLOAD_LOG=str(log))
    subprocess.run(["bash", "-eu", "-c", upload], env=env, check=True)
    commands = log.read_text().splitlines()
    assets = {"kcctl-linux-amd64", "kcctl-linux-arm64", "kcctl-checksums.txt",
              "release-manifest-v9.8.7.yaml", "release-manifest-v9.8.7.yaml.sha256",
              "get-kubeclipper.sh"}
    assert len(commands) == 6
    assert set(commands) == {
        f"cp -f {asset} oss://fixture-bucket/kc/v9.8.7/{asset}" for asset in assets
    }
    subprocess.run(["bash", "-eu", "-c", promote], env=env, check=True)
    root_upload = 'cp -f get-kubeclipper.sh oss://fixture-bucket/get-kubeclipper.sh'
    assert log.read_text().splitlines()[-1] == root_upload
    for failed in ("kcctl-linux-arm64", "release-manifest-v9.8.7.yaml.sha256"):
        log.write_text("")
        result = subprocess.run(["bash", "-eu", "-c", upload],
                                env=dict(env, FAIL_UPLOAD=failed), capture_output=True)
        assert result.returncode != 0
        assert root_upload not in log.read_text().splitlines(), "failed upload must not update root installer"
# Both files must be requested from the same published GitHub release.
download = next(step["run"] for step in oss["steps"] if step.get("name") == "Download the published GitHub assets")
with tempfile.TemporaryDirectory() as tmp:
    log = Path(tmp, "downloads")
    gh = Path(tmp, "gh")
    gh.write_text('#!/usr/bin/env bash\nprintf "%s\\n" "$@" > "$DOWNLOAD_LOG"\n')
    gh.chmod(0o755)
    env = dict(os.environ, PATH=f"{tmp}:{os.environ['PATH']}", RUNNER_TEMP=tmp,
               GITHUB_REF_NAME="v9.8.7", GITHUB_REPOSITORY="fixture/repo", DOWNLOAD_LOG=str(log))
    subprocess.run(["bash", "-eu", "-c", download], env=env, check=True)
    args = log.read_text().splitlines()
    assert {args[i + 1] for i, value in enumerate(args) if value == "--pattern"} == assets

# A local HTTP fixture exercises the public download/install gate, including corrupt files.
with tempfile.TemporaryDirectory() as tmp:
    dest = Path(tmp)
    original = dest / "oss-release"
    original.mkdir()
    (dest / "release").mkdir()
    tools = dest / "tools"
    tools.mkdir()
    (tools / "uname").write_text('#!/usr/bin/env bash\ncase "$1" in -s) echo Linux;; -m) echo x86_64;; esac\n')
    (tools / "ossutil").write_text('#!/usr/bin/env bash\nprintf "%s\\n" "$*" >> "$UPLOAD_LOG"\n')
    for path in tools.iterdir():
        path.chmod(0o755)
    payload = b'''#!/usr/bin/env bash
set -eu
printf '%s\\n' "$*" >> "$CLI_LOG"
case "$*" in
  'version -o json') printf 'kcctl version:\\n{"gitVersion":"%s"}\\n' "${REPORTED_VERSION:-v9.8.7}" ;;
  'registry sync --target verification.invalid/kubeclipper --dry-run') ;;
  *) exit 1 ;;
esac
'''
    documents = {"kcctl-linux-amd64": payload, "kcctl-linux-arm64": b"arm64 fixture",
                 "release-manifest-v9.8.7.yaml": b"manifest fixture"}
    documents["kcctl-checksums.txt"] = ''.join(
        f"{hashlib.sha256(documents[name]).hexdigest()}  {name}\n"
        for name in ("kcctl-linux-amd64", "kcctl-linux-arm64")).encode()
    documents["release-manifest-v9.8.7.yaml.sha256"] = (
        f'{hashlib.sha256(documents["release-manifest-v9.8.7.yaml"]).hexdigest()}  release-manifest-v9.8.7.yaml\n'.encode())
    fault = {}

    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            name = self.path[len("/v9.8.7/"):]
            if not self.path.startswith("/v9.8.7/") or name not in documents or fault.get("missing") == name:
                self.send_error(404)
                return
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"corrupt fixture" if fault.get("corrupt") == name else documents[name])

        def log_message(self, *args):
            pass

    server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    worker = threading.Thread(target=server.serve_forever, daemon=True)
    worker.start()
    try:
        env = dict(os.environ, RUNNER_TEMP=tmp, GITHUB_REF_NAME="v9.8.7", GITHUB_REPOSITORY="fixture/repo",
                   OSS_DOWNLOAD_URL=f"http://127.0.0.1:{server.server_port}", OSS_BUCKET="fixture-bucket",
                   PATH=f"{tools}:{os.environ['PATH']}", UPLOAD_LOG=str(dest / "uploads"), CLI_LOG=str(dest / "cli-log"))
        subprocess.run(["bash", "-eu", "-c", stamp], cwd=root, env=env, check=True)
        documents["get-kubeclipper.sh"] = (dest / "release/get-kubeclipper.sh").read_text().replace(
            "https://github.com/fixture/repo/releases/download", env["OSS_DOWNLOAD_URL"]).encode()
        for name, body in documents.items():
            (original / name).write_bytes(body)
        for failure in ({}, {"missing": "kcctl-linux-arm64"}, {"corrupt": "kcctl-linux-amd64"},
                        {"corrupt": "release-manifest-v9.8.7.yaml"}, {"corrupt": "get-kubeclipper.sh"},
                        {"reported_version": "v0.0.0"}):
            fault.clear()
            fault.update(failure)
            (dest / "uploads").write_text("")
            (dest / "cli-log").write_text("")
            result = subprocess.run(["bash", "-eu", "-c", upload + "\n" + public_check + "\n" + promote],
                                    cwd=root, env=dict(env, REPORTED_VERSION=failure.get("reported_version", "v9.8.7")),
                                    capture_output=True)
            assert (result.returncode == 0) == (not failure), result.stderr
            assert (root_upload in (dest / "uploads").read_text().splitlines()) == (not failure)
            if not failure:
                assert (dest / "cli-log").read_text().splitlines() == [
                    "version -o json", "registry sync --target verification.invalid/kubeclipper --dry-run"] * 2
            assert not list(dest.glob("oss-check.*")), "download workspace must be cleaned on success and failure"
    finally:
        server.shutdown()
        server.server_close()
        worker.join()

verify = next(step["run"] for step in oss["steps"] if step.get("name") == "Verify release checksums")
with tempfile.TemporaryDirectory() as tmp:
    dest = Path(tmp, "oss-release")
    dest.mkdir()
    binary = b"kcctl fixture"
    (dest / "kcctl-linux-amd64").write_bytes(binary)
    (dest / "kcctl-checksums.txt").write_text(
        f"{hashlib.sha256(binary).hexdigest()}  kcctl-linux-amd64\n")
    manifest = dest / "release-manifest-v9.8.7.yaml"
    manifest.write_bytes(b"release manifest fixture")
    checksum = dest / (manifest.name + ".sha256")
    checksum.write_text(f"{hashlib.sha256(manifest.read_bytes()).hexdigest()}  {manifest.name}\n")
    env = dict(os.environ, RUNNER_TEMP=tmp, GITHUB_REF_NAME="v9.8.7")
    result = subprocess.run(["bash", "-eu", "-c", verify], env=env, capture_output=True)
    assert result.returncode == 0, result.stderr
    manifest.write_bytes(b"corrupt fixture")
    result = subprocess.run(["bash", "-eu", "-c", verify], env=env, capture_output=True)
    assert result.returncode != 0, "corrupt manifest must fail before OSS upload"
    checksum.unlink()
    result = subprocess.run(["bash", "-eu", "-c", verify], env=env, capture_output=True)
    assert result.returncode != 0, "missing manifest checksum must fail before OSS upload"
assert not (root / ".github/workflows/sync-script.yml").exists()
print("release workflow provenance, ACR sync, installer stamping and OSS upload checks passed")
PY
