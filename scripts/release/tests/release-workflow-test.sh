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
assert gate["outputs"]["proof_sha256"] == "${{ steps.gate.outputs.proof_sha256 }}"
gate_download = next(
    step["with"]
    for step in gate["steps"]
    if step.get("uses", "").startswith("actions/download-artifact@")
)
assert gate_download["name"] == "oci-release-manifest-${{ steps.qualification.outputs.run_id }}-${{ steps.qualification.outputs.attempt }}"
assert gate_download["run-id"] == "${{ steps.qualification.outputs.run_id }}"
gate_commands = {step["name"]: step["run"] for step in gate["steps"] if "run" in step}
root_preflight = gate_commands["Preflight the OSS root installer"]
assert gate["outputs"]["root_before"] == "${{ steps.root.outputs.before }}"
assert [step.get("name") for step in gate["steps"] if "run" in step][-2:] == [
    "Stamp installer release sources", "Preflight the OSS root installer",
]
with tempfile.TemporaryDirectory() as tmp:
    work = Path(tmp)
    stage = work / "kc-qualification"
    stage.mkdir()
    (stage / "get-kubeclipper.sh").write_bytes(b"DEFAULT_VERSION=v2.0.0\n")
    curl = work / "curl"
    curl.write_text("""#!/usr/bin/env python3
import os, sys
from pathlib import Path
args = sys.argv[1:]
assert args[-1] == "https://fixture.oss-ap-southeast-1.aliyuncs.com/get-kubeclipper.sh"
assert "Cache-Control: no-cache" in args
body, code = os.environ["BODY"], os.environ["STATUS"]
Path(args[args.index("--output") + 1]).write_text(body)
print(code, end="")
""")
    curl.chmod(0o755)
    output = work / "output"
    base = dict(os.environ, PATH=f"{tmp}:{os.environ['PATH']}", RUNNER_TEMP=tmp, GITHUB_OUTPUT=str(output),
                GITHUB_REF_NAME="v2.0.0", OSS_BUCKET="fixture", OSS_ENDPOINT="oss-ap-southeast-1.aliyuncs.com",
                OSS_DESTINATION_SHA=hashlib.sha256(b"oss-ap-southeast-1.aliyuncs.com/fixture").hexdigest())
    standard = "DEFAULT_VERSION=v1.9.0\n"
    matching = "DEFAULT_VERSION=v2.0.0\n"
    missing = "<Error><Code>NoSuchKey</Code><Key>get-kubeclipper.sh</Key></Error>"
    for body, status, changes, expected in (
        (standard, "200", {}, hashlib.sha256(standard.encode()).hexdigest()),
        (matching, "200", {}, hashlib.sha256(matching.encode()).hexdigest()),
        (missing, "404", {}, "missing"),
        (missing, "404", {"OSS_DESTINATION_SHA": "different"}, None),
        ("DEFAULT_VERSION=v2.0.0\nmodified\n", "200", {}, None),
        ("DEFAULT_VERSION=v2.1.0\n", "200", {}, None),
        ("Forbidden", "403", {}, None),
    ):
        output.write_text("")
        result = subprocess.run(["bash", "-eu", "-c", root_preflight], cwd=Path(sys.argv[1]).parents[2],
                                env={**base, "BODY": body, "STATUS": status, **changes}, capture_output=True)
        assert (result.returncode == 0) == (expected is not None), result.stderr
        assert output.read_text() == (f"before={expected}\n" if expected is not None else "")

resolve = gate_commands["Verify the qualification run specified by acceptance"]
assert ".run_attempt" in resolve and "acceptance-record.py" in resolve
assert ".head_repository.full_name" in resolve and '.event == "push"' in resolve

with tempfile.TemporaryDirectory() as tmp:
    work = Path(tmp)
    sha = "c" * 40
    repo = {"full_name": "kubeclipper/kubeclipper"}
    record = work / f"acceptance-{sha}.yaml"
    good = (f"candidate_sha: {sha}\nresult: passed\nqualification_run_id: 42\n"
            f"qualification_run_attempt: 3\nrelease_manifest_sha256: {'a' * 64}\n"
            f"release_proof_sha256: {'b' * 64}\nnotes: >-\n  Multiple\n  lines\n")
    record.write_text(good)
    gh = work / "gh"
    gh.write_text('#!/bin/bash\nset -eu\n[[ "$*" == "api repos/kubeclipper/kubeclipper/actions/runs/42" ]]\nprintf "%s" "$RUN_DATA"\n')
    gh.chmod(0o755)
    run = dict(id=42, run_attempt=3, repository=repo, head_repository=repo, event="push",
               path=".github/workflows/publish-oci-qualification.yml", head_branch="oci-qualification-fixture",
               head_sha=sha, status="completed", conclusion="success")
    output = work / "output"
    env = dict(os.environ, PATH=f"{tmp}:{os.environ['PATH']}", RUNNER_TEMP=tmp,
               GITHUB_OUTPUT=str(output), GITHUB_REPOSITORY=repo["full_name"], GITHUB_SHA=sha, GITHUB_REF_NAME="v2.0.0")
    for changes in ({}, {"run_attempt": 4}, {"id": 43}, {"head_repository": {"full_name": "fixture/fork"}},
                    {"repository": {"full_name": "fixture/fork"}}, {"head_sha": "d" * 40},
                    {"head_branch": "master"}, {"event": "workflow_dispatch"}, {"status": "in_progress"},
                    {"path": ".github/workflows/other.yml"}, {"conclusion": "failure"}):
        output.write_text("")
        result = subprocess.run(["bash", "-eu", "-c", resolve], cwd=Path(sys.argv[1]).parents[2],
                                env=dict(env, RUN_DATA=json.dumps({**run, **changes})), capture_output=True)
        assert (result.returncode == 0) == (not changes), result.stderr
        assert output.read_text() == ("" if changes else "run_id=42\nattempt=3\n")

    record.write_text(good + '"result": failed\n')
    output.write_text("")
    result = subprocess.run(["bash", "-eu", "-c", resolve], cwd=Path(sys.argv[1]).parents[2],
                            env=env, capture_output=True)
    assert result.returncode and b"duplicate result" in result.stderr and not output.read_text()

with tempfile.TemporaryDirectory() as tmp:
    git = Path(tmp, "git")
    git.write_text("""#!/bin/bash
set -eu
case "$1" in
  rev-parse) echo "$GITHUB_SHA" ;;
  ls-remote) [[ "$*" == "ls-remote --exit-code origin refs/tags/v2.0.0 refs/tags/v2.0.0^{}" ]]
             [[ -n "$REFS" ]] || exit 2
             printf '%s\n' "$REFS" ;;
  *) exit 22 ;;
esac
""")
    git.chmod(0o755)
    sha = "a" * 40
    other = "b" * 40
    env = dict(os.environ, PATH=f"{tmp}:{os.environ['PATH']}", GITHUB_SHA=sha,
               GITHUB_REF_NAME="v2.0.0", GITHUB_REF="refs/tags/v2.0.0")
    command = gate_commands["Verify release tag still points at the candidate commit"]
    for refs, valid in ((f"{sha}\trefs/tags/v2.0.0", True),
                        (f"{other}\trefs/tags/v2.0.0\n{sha}\trefs/tags/v2.0.0^{{}}", True),
                        (f"{other}\trefs/tags/v2.0.0", False), ("", False)):
        result = subprocess.run(["bash", "-eu", "-c", command], cwd=tmp, env=dict(env, REFS=refs), capture_output=True)
        assert (result.returncode == 0) == valid, result.stderr

manifest = jobs["manifest"]
assert manifest["needs"] == ["release-gate", "acr-preflight"]
plan = jobs["acr-preflight"]
assert plan["needs"] == "release-gate"
assert plan["permissions"] == {"contents": "read", "packages": "read"}
assert "--candidate preflight-mirror" in str(plan)
assert "mirror" not in [step.get("id") for step in plan["steps"]]

with tempfile.TemporaryDirectory() as tmp:
    work = Path(tmp)
    (work / "kc-preflight").mkdir()
    for name in ("release-manifest.yaml", "release-proof.json"):
        (work / "kc-preflight" / name).write_text(name)
    crane = work / "crane"
    crane.write_text('#!/bin/bash\n[[ "$1 $2" == "auth login" ]] && [[ "$(cat)" == fixture ]]\n')
    crane.chmod(0o755)
    go = work / "go"
    go.write_text("""#!/bin/bash
set -eu
[[ "$*" == "run ./tools/release-proof --manifest $RUNNER_TEMP/kc-preflight/release-manifest.yaml --proof $RUNNER_TEMP/kc-preflight/release-proof.json --registry registry.cn-hangzhou.aliyuncs.com/kubeclipper-release --candidate preflight-mirror" ]]
[[ "$FAULT" == none ]]
""")
    go.chmod(0o755)
    output = work / "output"
    env = dict(os.environ, PATH=f"{tmp}:{os.environ['PATH']}", RUNNER_TEMP=tmp, GITHUB_OUTPUT=str(output),
               GITHUB_RUN_ATTEMPT="2", GITHUB_REPOSITORY="kubeclipper/kubeclipper", GITHUB_EVENT_NAME="push",
               GITHUB_REF="refs/tags/v2.0.0", GITHUB_REF_NAME="v2.0.0", GITHUB_ACTOR="fixture", GH_TOKEN="fixture",
               ACR_REGISTRY="registry.cn-hangzhou.aliyuncs.com", ACR_NAMESPACE="kubeclipper-release",
               ACR_USERNAME="fixture", ACR_PASSWORD="fixture",
               MANIFEST_SHA=hashlib.sha256(b"release-manifest.yaml").hexdigest(),
               PROOF_SHA=hashlib.sha256(b"release-proof.json").hexdigest())
    command = next(step["run"] for step in plan["steps"] if step.get("id") == "preflight")
    for changes, valid in (({}, True), ({"FAULT":"last-conflict"}, False),
                           ({"PROOF_SHA":"bad"}, False), ({"GITHUB_REPOSITORY":"fixture/fork"}, False)):
        output.write_text("")
        result = subprocess.run(["bash", "-eu", "-c", command], cwd=tmp,
                                env={**env, "FAULT":"none", **changes}, capture_output=True)
        assert (result.returncode == 0) == valid, result.stderr
        assert output.read_text() == ("attempt=2\n" if valid else "")
assert manifest["permissions"]["packages"] == "write"
verify = next(step["run"] for step in manifest["steps"] if step.get("name") == "Extract and promote the approved qualification content")
assert verify.index("APPROVED_ROOT_STATE") < verify.index("sha256sum --check") < verify.index(" extract") < verify.index("promote-core-tag.sh")
assert manifest["outputs"]["root_before"] == "${{ needs.release-gate.outputs.root_before }}"
manifest_download = next(
    step["with"] for step in manifest["steps"] if step.get("uses", "").startswith("actions/download-artifact@")
)
assert manifest_download["name"] == "gated-release-${{ github.run_id }}-${{ github.run_attempt }}"
assert "run-id" not in manifest_download

cli = jobs["build-cli"]
assert cli["needs"] == "manifest"
embedded = next(step["with"] for step in cli["steps"]
                if step.get("name") == "Download the extracted qualification CLI")
assert embedded["name"] == "extracted-kcctl-${{ github.run_id }}-${{ github.run_attempt }}"
assert embedded["path"] == "dist"
assert "make" not in str(cli) and "setup-go" not in str(cli)
qualification = yaml.safe_load((Path(sys.argv[1]).parent / "publish-oci-qualification.yml").read_text())
prefix = "ghcr.io/${{ github.repository_owner }}"
assert qualification["jobs"]["publish"]["with"]["registry_prefix"] == prefix
for job in ("manifest", "sync-roundtrip"):
    assert qualification["jobs"][job]["env"]["REGISTRY_PREFIX"] == prefix
assert "index_digest" in str(qualification["jobs"]["manifest"])
assert "release-proof.json" in str(qualification["jobs"]["manifest"])
assert "check-bundle" in str(qualification["jobs"]["sync-roundtrip"])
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
stamp_step = next(step for step in gate["steps"]
                  if step.get("name") == "Stamp installer release sources")
assert "vars.OSS_DOWNLOAD_URL" in workflow["env"]["OSS_DOWNLOAD_URL"]
assert "kubeclipper.oss-ap-southeast-1.aliyuncs.com/kc" in workflow["env"]["OSS_DOWNLOAD_URL"]
stamp = stamp_step["run"]
assert "git show" in stamp and "release-proof.json" in stamp
def fixture_installer(repo, version, cn_url):
    script = (root / "scripts/get-kubeclipper.sh").read_text()
    fixture = f"https://github.com/{repo}/releases/download"
    import re
    for name, value in (("DEFAULT_VERSION", version), ("DEFAULT_DOWNLOAD_URL", fixture),
                        ("DEFAULT_CN_DOWNLOAD_URL", cn_url)):
        script = re.sub(rf"^{name}=.*$", lambda _: f"{name}={shlex.quote(value)}", script, flags=re.MULTILINE)
    return script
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
    if args == ["test", "-f", "/root/.kc/config"]:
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
        revision = "a" * 40
        proof = {"repository": repository, "revision": revision, "version": "v9.8.7",
                 "global_release_base_url": f"https://github.com/{repository}/releases/download",
                 "cn_release_base_url": expected}
        approved = Path(tmp, "release-proof.json")
        approved.write_text(json.dumps(proof))
        env = dict(os.environ, GITHUB_SHA=revision, GITHUB_REF_NAME="v9.8.7",
                   GITHUB_REPOSITORY=repository, OSS_DOWNLOAD_URL=domestic)
        command = ["python3", "scripts/release/stamp-release-installer.py", str(approved)]
        template = (root / "scripts/get-kubeclipper.sh").read_text()
        received = subprocess.run(command, input=template, cwd=root, env=env, text=True, check=True, capture_output=True)
        published = received.stdout
        Path(tmp, "release/get-kubeclipper.sh").write_text(published)
        for changes in ({"GITHUB_SHA": "b" * 40}, {"GITHUB_REF_NAME": "v9.8.8"},
                        {"OSS_DOWNLOAD_URL": "https://drift.invalid/kc"}):
            rejected = subprocess.run(command, input=template, cwd=root, env=dict(env, **changes),
                                      text=True, capture_output=True)
            assert rejected.returncode and not rejected.stdout
        assert 'DEFAULT_VERSION=v9.8.7' in published
        assert f'DEFAULT_DOWNLOAD_URL=https://github.com/{repository}/releases/download' in published
        assert f'DEFAULT_CN_DOWNLOAD_URL={shlex.quote(expected)}' in published
        subprocess.run(["bash", "-n", str(Path(tmp, "release/get-kubeclipper.sh"))], check=True)

package_cli = next(step["run"] for step in cli["steps"] if step.get("name") == "Package kcctl artifacts")
with tempfile.TemporaryDirectory() as tmp:
    dist = Path(tmp, "dist")
    dist.mkdir()
    env = dict(os.environ)
    for arch in ("amd64", "arm64"):
        payload = arch.encode()
        (dist / f"kcctl-linux-{arch}").write_bytes(payload)
        env[arch.upper() + "_SHA"] = hashlib.sha256(payload).hexdigest()
    subprocess.run(["bash", "-eu", "-c", package_cli], cwd=tmp, env=env, check=True)
    assert (dist / "kcctl-linux-amd64").read_bytes() == b"amd64"
    assert (dist / "kcctl-linux-arm64").read_bytes() == b"arm64"
    (dist / "kcctl-linux-arm64").write_bytes(b"amd64")
    invalid = subprocess.run(["bash", "-eu", "-c", package_cli], cwd=tmp, env=env, capture_output=True)
    assert invalid.returncode != 0, "the stable CLI artifact must retain both approved payloads"

with tempfile.TemporaryDirectory() as tmp:
    work = Path(tmp)
    run = component_publish["run"]
    # Reject reserved values before attempting to write Registry credentials or build.
    base = dict(os.environ, QUALIFICATION="false", INPUT_PREFIX="", GITHUB_REPOSITORY_OWNER="fixture",
                GITHUB_REF_NAME="master", GITHUB_REF="refs/heads/master", GITHUB_EVENT_NAME="workflow_dispatch",
                GITHUB_WORKFLOW="publish-bootstrap-kubeclipper", RUNNER_TEMP=tmp)
    for requested, ref, ref_name in (
        ("v2.0.0", "refs/heads/master", "master"),
        ("", "refs/tags/v2.0.0", "v2.0.0"),
        ("candidate-test", "refs/heads/master", "master"),
        ("BUILD-test", "refs/heads/master", "master"),
        ("test-run", "refs/tags/oci-qualification-fixture", "oci-qualification-fixture"),
    ):
        env = dict(base, INPUT_VERSION=requested, GITHUB_REF=ref, GITHUB_REF_NAME=ref_name)
        result = subprocess.run(["bash", "-eu", "-c", run], cwd=tmp, env=env, capture_output=True)
        assert result.returncode and b"Reserved release or staging tag" in result.stderr
        assert not (work / "registry.json").exists()

    # The allowed paths use the same workflow shell with recording clients.
    source = work / "scripts/release"
    source.mkdir(parents=True)
    (source / "publish-core.sh").write_text(
        '#!/bin/bash\nprintf "stage=%s arch=%s\\n" "$KC_PACKAGE_STAGING_TAG" "$6" >> "$CALLS"\n')
    (source / "publish-core.sh").chmod(0o755)
    (work / "go").write_text("#!/bin/bash\nexit 0\n")
    (work / "go").chmod(0o755)
    (work / "crane").write_text("""#!/usr/bin/env python3
import json, os, pathlib, sys
sub, *args = sys.argv[1:]
digest = "sha256:" + "b" * 64
if sub == "digest":
    print(digest)
elif sub == "config":
    print(json.dumps({"architecture": args[1].split("/")[-1],
                      "config":{"Labels":{"org.opencontainers.image.revision":os.environ["GITHUB_SHA"],
                                          "org.opencontainers.image.version":os.environ["FINAL_VERSION"]}}}))
elif sub == "tag":
    with pathlib.Path(os.environ["CALLS"]).open("a") as f:
        print("tag=" + args[-1], file=f)
else:
    sys.exit(1)
""")
    (work / "crane").chmod(0o755)
    for qualification_enabled, ref, version, final in (
        ("false", "refs/heads/master", "", "latest"),
        ("false", "refs/heads/release-1.7", "", "release-1.7"),
        ("true", "refs/tags/oci-qualification-fixture", "v2.0.0", ""),
    ):
        calls = work / "calls"
        calls.write_text("")
        sha = "a" * 40
        env = dict(base, PATH=f"{tmp}:{os.environ['PATH']}", QUALIFICATION=qualification_enabled,
                   GITHUB_REF=ref, GITHUB_REF_NAME=ref.split("/")[-1], INPUT_VERSION=version, GITHUB_EVENT_NAME="push",
                   GITHUB_SHA=sha, GITHUB_ACTOR="fixture", GH_TOKEN="synthetic", GITHUB_RUN_ID="123",
                   GITHUB_RUN_ATTEMPT="2", GITHUB_OUTPUT=str(work / "output"), GITHUB_STEP_SUMMARY=str(work / "summary"),
                   FINAL_VERSION=final or version, CALLS=str(calls))
        subprocess.run(["bash", "-eu", "-c", run], cwd=tmp, env=env, check=True, capture_output=True)
        tag = "build-123-2" if final else f"candidate-{sha}-123-2"
        expected = [f"stage={tag} arch=amd64", f"stage={tag} arch=arm64"]
        if final:
            expected.append("tag=" + final)
        assert calls.read_text().splitlines() == expected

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
    identity = ("ACR_USERNAME", "ACR_PASSWORD") if caller is cn else ("ACR_TEST_USERNAME", "ACR_TEST_PASSWORD")
    assert caller["secrets"] == {name: "$" + "{{ secrets." + name + " }}" for name in identity}
credential_steps = [step["env"] for step in sync_job["steps"] if "ACR_PASSWORD" in step.get("env", {})]
assert credential_steps and all("ACR_TEST_PASSWORD" in env["ACR_PASSWORD"] for env in credential_steps)
for name in ("ACR_REGISTRY", "ACR_NAMESPACE"):
    test_var = name.replace("ACR_", "ACR_TEST_")
    assert test_var in sync_job["env"][name] and name in sync_job["env"][name]
    assert "vars." + test_var in fork["if"]
steps = {step["name"]: step["run"] for step in sync_job["steps"] if "run" in step}
cn_registry = "registry.example.org/qualification-fixture"
ghcr = "ghcr.io/fixture"
with tempfile.TemporaryDirectory() as tmp:
    output = Path(tmp, "env")
    env = dict(os.environ, GITHUB_ENV=str(output), GITHUB_REPOSITORY="fixture/kubeclipper",
               GITHUB_EVENT_NAME="workflow_dispatch", STABLE="false", ACR_USERNAME="fixture",
               ACR_PASSWORD="fixture", ACR_REGISTRY="registry.example.org", ACR_NAMESPACE="qualification-fixture")
    for changes, valid in [
        ({}, True), ({"ACR_USERNAME": ""}, False), ({"ACR_PASSWORD": ""}, False),
        ({"ACR_REGISTRY": ""}, False), ({"ACR_NAMESPACE": ""}, False),
        ({"ACR_REGISTRY": "https://registry.example.org"}, False), ({"ACR_NAMESPACE": "a/b"}, False),
        ({"ACR_REGISTRY": "registry.cn-hangzhou.aliyuncs.com", "ACR_NAMESPACE": "kubeclipper-release"}, False),
        ({"ACR_REGISTRY": "registry.cn-hangzhou.aliyuncs.com", "ACR_NAMESPACE": "kubeclipper-release",
          "GITHUB_EVENT_NAME": "push", "GITHUB_REF": "refs/tags/oci-qualification-fixture"}, False),
        ({"GITHUB_EVENT_NAME": "push", "GITHUB_REF": "refs/tags/oci-qualification-fixture"}, True),
        ({"GITHUB_EVENT_NAME": "pull_request", "GITHUB_REF": "refs/pull/4/merge"}, False),
        ({"GITHUB_REPOSITORY": "kubeclipper/kubeclipper"}, False),
        ({"GITHUB_REPOSITORY": "kubeclipper/kubeclipper", "GITHUB_EVENT_NAME": "push",
          "STABLE": "true", "GITHUB_REF": "refs/tags/v9.8.7"}, False),
        ({"GITHUB_REPOSITORY": "kubeclipper/kubeclipper", "GITHUB_EVENT_NAME": "push",
          "STABLE": "true", "GITHUB_REF": "refs/tags/v9.8.7", "ACR_REGISTRY": "registry.cn-hangzhou.aliyuncs.com",
          "ACR_NAMESPACE": "kubeclipper-release"}, True),
    ]:
        output.write_text("")
        result = subprocess.run(["bash", "-c", steps["Validate ACR destination"]],
                                env={**env, **changes}, capture_output=True)
        assert (result.returncode == 0) == valid, (changes.keys(), result.stderr)
        target = changes.get("ACR_REGISTRY", env["ACR_REGISTRY"]) + "/" + changes.get("ACR_NAMESPACE", env["ACR_NAMESPACE"])
        assert output.read_text() == (f"CN_PACKAGE_REGISTRY={target}\n" if valid else "")

    gh = Path(tmp, "gh")
    gh.write_text('''#!/usr/bin/env bash
set -eu
if [[ "$1" == api ]]; then
  [[ "$2" == repos/fixture/kubeclipper/actions/runs/42 ]]
  printf "%s" "$RUN_DATA"
else
  [[ "$*" == "run download 42 --repo fixture/kubeclipper --name oci-release-manifest-42-3 --dir $RUNNER_TEMP/cn-manifest" ]]
  touch "$RUNNER_TEMP/downloaded"
  mkdir -p "$RUNNER_TEMP/cn-manifest"
  jq -n --arg sha "$(jq -r .head_sha <<< "$RUN_DATA")" \\
    '{revision:$sha,run_id:"42",run_attempt:"3"}' > "$RUNNER_TEMP/cn-manifest/release-proof.json"
fi
''')
    gh.chmod(0o755)
    run = dict(path=".github/workflows/publish-oci-qualification.yml", event="push", conclusion="success",
               head_branch="oci-qualification-test", head_sha="b" * 40, run_attempt=3, status="completed",
               repository={"full_name": "fixture/kubeclipper"}, head_repository={"full_name": "fixture/kubeclipper"})
    for changes in ({}, {"conclusion": "failure"}, {"event": "pull_request"}, {"path": "other.yml"},
                    {"head_branch": "master"}, {"head_sha": "bad"}):
        output.write_text("")
        downloaded = Path(tmp, "downloaded")
        downloaded.unlink(missing_ok=True)
        result = subprocess.run(["bash", "-c", steps["Download successful qualification inventory"]],
                                env=dict(env, PATH=f"{tmp}:{os.environ['PATH']}", RUNNER_TEMP=tmp,
                                         RUN_ID="42", RUN_DATA=json.dumps({**run, **changes})), capture_output=True)
        assert (result.returncode == 0) == downloaded.exists() == (not changes), result.stderr
        assert output.read_text() == ""

# Recording clients exercise workflow wiring and failure propagation without a registry.
probe = next(cmd for name, cmd in steps.items() if name.startswith("Probe ACR"))
cn_sync = steps["Sync release inventory to ACR"]
cn_verify = steps["Verify anonymous ACR reads"]
commands = list(steps.values())
assert commands.index(steps["Authenticate the protected production sync"]) < commands.index(probe)
assert commands.index(probe) < commands.index(steps["Publish protected production tags to ACR"]) < commands.index(cn_verify)
assert commands.index(probe) < commands.index(cn_sync) < commands.index(cn_verify)
assert "preflight-mirror" in steps["Authenticate the protected production sync"]
assert next(step["if"] for step in sync_job["steps"] if step.get("run") == cn_sync) == "${{ !inputs.stable }}"

with tempfile.TemporaryDirectory() as tmp:
    dest = Path(tmp)
    (dest / "cn-manifest").mkdir()
    digest = "sha256:" + "a" * 64
    (dest / "cn-manifest/release-manifest.yaml").write_text("kind: ReleaseManifest")
    (dest / "cn-manifest/release-proof.json").write_text(json.dumps(
        {"artifacts":{"package-kubeclipper:v9.8.7":{"root":digest}}}))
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
               SYNC_PROOF=str(dest / "cn-manifest/release-proof.json"), ROOT_DIGEST=digest, PROBE_REF=cn_registry + "/qualification-kubeclipper:11-2")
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
    client.chmod(0o755)
    env = dict(os.environ, RUNNER_TEMP=tmp, GITHUB_ACTOR="fixture-actor", GITHUB_TOKEN="fixture-token",
               PATH=f"{tmp}:{os.environ['PATH']}", GHCR_PREFIX=ghcr, GITHUB_REPOSITORY="fixture/kubeclipper",
               CN_PACKAGE_REGISTRY=cn_registry, CLI_LOG=str(dest / "cli-log"), VERIFY_LOG=str(dest / "verify-log"))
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
assert oss["needs"] == ["github-release", "manifest"]
assert "if" not in oss, "the shared installer entry requires OSS publishing"
preflight = next(step for step in jobs["prepare"]["steps"]
                 if step.get("name") == "Validate OSS and ACR release configuration")
assert "if" not in preflight
required = ("OSS_ENDPOINT", "OSS_BUCKET", "OSS_ACCESS_KEY", "OSS_ACCESS_SECRET", "ACR_USERNAME", "ACR_PASSWORD")
assert all("secrets." + name in preflight["env"][name] for name in required)
assert all(name in preflight["env"] for name in ("ACR_REGISTRY", "ACR_NAMESPACE"))
env = dict(os.environ, GITHUB_REPOSITORY="fixture/repo",
           OSS_ENDPOINT="oss-ap-southeast-1.aliyuncs.com", OSS_BUCKET="fixture-bucket",
           OSS_ACCESS_KEY="fixture-key", OSS_ACCESS_SECRET="fixture-secret",
           ACR_USERNAME="fixture-user", ACR_PASSWORD="fixture-password",
           ACR_REGISTRY="registry.cn-hangzhou.aliyuncs.com", ACR_NAMESPACE="kubeclipper-release",
           OSS_DOWNLOAD_URL="https://downloads.example.com/kc", GITHUB_RUN_ATTEMPT="3", GITHUB_OUTPUT="/dev/null")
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
root_write = next(step for step in oss["steps"] if step.get("name") == "Publish root installer")
promote = root_write["run"]
assert root_write["env"]["APPROVED_ROOT_STATE"] == "${{ needs.manifest.outputs.root_before }}"
step_names = [step.get("name") for step in oss["steps"]]
assert step_names.index("Upload versioned release files") < step_names.index("Verify public OSS release files")
assert step_names.index("Verify public OSS release files") < step_names.index("Publish root installer")
assert all("if" not in step and not step.get("continue-on-error", False) for step in oss["steps"])
assert "publish-version-assets.py oss" in upload
assets = {"kcctl-linux-amd64", "kcctl-linux-arm64", "kcctl-checksums.txt",
          "release-manifest-v9.8.7.yaml", "release-manifest-v9.8.7.yaml.sha256",
          "get-kubeclipper.sh"}
assert "publish-version-assets.py root" in promote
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
        documents["get-kubeclipper.sh"] = fixture_installer(
            "fixture/repo", "v9.8.7", env["OSS_DOWNLOAD_URL"]).replace(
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
            result = subprocess.run(["bash", "-eu", "-c", public_check],
                                    cwd=root, env=dict(env, REPORTED_VERSION=failure.get("reported_version", "v9.8.7")),
                                    capture_output=True)
            assert (result.returncode == 0) == (not failure), result.stderr
            if not failure:
                assert (dest / "cli-log").read_text().splitlines() == [
                    "version -o json", "registry sync --target verification.invalid/kubeclipper --dry-run"] * 2
            assert not list(dest.glob("oss-check.*")), "download workspace must be cleaned on success and failure"
    finally:
        server.shutdown()
        server.server_close()
        worker.join()

verify = next(step["run"] for step in oss["steps"] if step.get("name") == "Verify release checksums against the release gate")
with tempfile.TemporaryDirectory() as tmp:
    dest = Path(tmp, "oss-release")
    dest.mkdir()
    binary = b"kcctl fixture"
    (dest / "kcctl-linux-amd64").write_bytes(binary)
    (dest / "kcctl-linux-arm64").write_bytes(b"arm fixture")
    digests = {arch: hashlib.sha256((dest / f"kcctl-linux-{arch}").read_bytes()).hexdigest()
               for arch in ("amd64", "arm64")}
    (dest / "kcctl-checksums.txt").write_text("".join(f"{sha}  kcctl-linux-{arch}\n" for arch, sha in digests.items()))
    manifest = dest / "release-manifest-v9.8.7.yaml"
    manifest.write_bytes(b"release manifest fixture")
    checksum = dest / (manifest.name + ".sha256")
    checksum.write_text(f"{hashlib.sha256(manifest.read_bytes()).hexdigest()}  {manifest.name}\n")
    installer = dest / "get-kubeclipper.sh"
    installer.write_bytes(b"qualified installer")
    approved = Path(tmp, "kc-gate")
    approved.mkdir()
    (approved / installer.name).write_bytes(installer.read_bytes())
    bucket, endpoint = "fixture-bucket", "oss-ap-southeast-1.aliyuncs.com"
    env = dict(os.environ, RUNNER_TEMP=tmp, GITHUB_REF_NAME="v9.8.7", AMD64_SHA=digests["amd64"],
               ARM64_SHA=digests["arm64"], MANIFEST_SHA=hashlib.sha256(manifest.read_bytes()).hexdigest(),
               INSTALLER_SHA=hashlib.sha256(installer.read_bytes()).hexdigest(), OSS_BUCKET=bucket, OSS_ENDPOINT=endpoint,
               OSS_DESTINATION_SHA=hashlib.sha256(f"{endpoint}/{bucket}".encode()).hexdigest())
    result = subprocess.run(["bash", "-eu", "-c", verify], env=env, capture_output=True)
    assert result.returncode == 0, result.stderr
    result = subprocess.run(["bash", "-eu", "-c", verify], env=dict(env, OSS_BUCKET="other-bucket"), capture_output=True)
    assert result.returncode != 0, "destination drift must block uploads"
    installer.write_bytes(b"substituted installer")
    result = subprocess.run(["bash", "-eu", "-c", verify], env=env, capture_output=True)
    assert result.returncode != 0, "substituting just the installer must block uploads"
    installer.write_bytes((approved / installer.name).read_bytes())
    (dest / "kcctl-linux-amd64").write_bytes(b"substituted")
    original_checksums = (dest / "kcctl-checksums.txt").read_text()
    replaced = hashlib.sha256(b"substituted").hexdigest()
    (dest / "kcctl-checksums.txt").write_text(original_checksums.replace(digests["amd64"], replaced))
    result = subprocess.run(["bash", "-eu", "-c", verify], env=env, capture_output=True)
    assert result.returncode != 0, "substituting a CLI and rewriting checksums must still fail"
    (dest / "kcctl-linux-amd64").write_bytes(binary)
    (dest / "kcctl-checksums.txt").write_text(original_checksums)
    manifest.write_bytes(b"corrupt fixture")
    result = subprocess.run(["bash", "-eu", "-c", verify], env=env, capture_output=True)
    assert result.returncode != 0, "corrupt manifest must fail before OSS upload"
    checksum.unlink()
    result = subprocess.run(["bash", "-eu", "-c", verify], env=env, capture_output=True)
    assert result.returncode != 0, "missing manifest checksum must fail before OSS upload"
for job, variable in (("release-gate", "PREPARE_ATTEMPT"), ("manifest", "PREFLIGHT_ATTEMPT"),
                      ("github-release", "ACR_ATTEMPT"), ("oss-release", "GITHUB_RELEASE_ATTEMPT")):
    command = jobs[job]["steps"][0]["run"]
    for previous, valid in (("1", False), ("2", True), ("", False)):
        result = subprocess.run(["bash", "-eu", "-c", command],
                                env=dict(os.environ, GITHUB_RUN_ATTEMPT="2", **{variable: previous}), capture_output=True)
        assert (result.returncode == 0) == valid
for definition in (jobs, acr["jobs"]):
    for job in definition.values():
        for step in job.get("steps", ()):
            name = step.get("with", {}).get("name", "")
            if name.startswith(("gated-release-", "kcctl-release-", "extracted-kcctl-", "release-manifest-")):
                assert name.endswith("-${{ github.run_attempt }}") and not step["with"].get("overwrite")
roundtrip = steps["Verify offline recovery from ACR and its local mirror"]
assert roundtrip.index("/direct/$archive") < roundtrip.index("registry-roundtrip.sh") < roundtrip.index("/local/$archive")
assert not (root / ".github/workflows/sync-script.yml").exists()
print("release workflow provenance, ACR sync, installer stamping and OSS upload checks passed")
PY
