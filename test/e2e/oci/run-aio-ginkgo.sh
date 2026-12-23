#!/usr/bin/env bash
set -euo pipefail

binary="$(realpath "${1:?provide the candidate Ginkgo test binary}")"
mkdir -p "${2:?provide the evidence directory}"
evidence="$(realpath "$2")"
: "${KC_E2E_BACKEND_REVISION:?set the fixture backend revision}"
: "${KC_E2E_MASTERS:?assign the AIO Agent}"
: "${KC_E2E_KUBERNETES_VERSION:?set the Kubernetes version}"
: "${KC_E2E_PROBE_IMAGE:?provide the workload probe image}"
: "${KC_E2E_IMAGE_REGISTRY:?set the candidate image Registry resource}"
: "${KC_E2E_CONTROL_PLANE_CA_FILE:?set the fixture control-plane public CA path}"
: "${KC_E2E_SERVER_ENDPOINT:?set the direct kc-server TLS endpoint}"
: "${KC_E2E_SERVER_CA_FILE:?set the kc-server public CA path}"

# Each selected spec creates its own resources. Cluster specs on the shared
# Agent must remain serial and start after the previous workload has gone.
specs=(
  ResourceRefresh RegistryImport Tokens Accounts AccountExistence NamedWatch DeliveryPolicy RegistryAudit PlatformDiagnostics DNSRecords
  ClusterAccess MasterScheduling ClusterSettings ClusterTemplate InstallFailureCleanup InstallCancellation DNSSync UpgradeAdmission Certificates CustomControlPlaneCA BackupReplay BackupDeleteRetry CronBackup
)
if [[ -n "${KC_E2E_EXTERNAL_API_ENDPOINT:-}" ]]; then
  specs+=(ExternalControlPlane)
fi
if [[ -n "${KC_E2E_EXPECT_MANAGEMENT_IP:-}" || -n "${KC_E2E_EXPECT_KUBE_NODE_IP:-}" ]]; then
  specs+=(NodeAddressDetection)
fi
if [[ -n "${KC_PACKAGE_REGISTRY_CONFIG:-}" ]]; then
  specs+=(DeferredCNI)
fi
if [[ -n "${KC_E2E_DELETE_SYNC_MASTER_SSH:-}" ]]; then
  specs+=(DeleteDuringSync DeleteRetry OperationTimeouts AgentRecovery)
fi
if [[ -n "${KC_E2E_AGENT_FAULT_PROXY_BINARY:-}" ]]; then
  specs+=(AgentTransportFaults)
fi
if [[ "${KC_E2E_RESTART_AGENT:-}" == "1" ]]; then
  specs+=(AgentRestart)
fi
if [[ -n "${KC_E2E_RESTART_SERVER_SSH:-}" ]]; then
  specs+=(ServerRestart)
fi
if [[ "${KC_E2E_UPGRADE_RESET:-}" == "1" ]]; then
  specs+=(UpgradeReset)
fi
if [[ -n "${KC_E2E_DELETE_SYNC_MASTER_SSH:-}" && "${KC_E2E_PACKAGE_CACHE:-}" == "1" ]]; then
  specs+=(PackageCache)
fi
if [[ -n "${KC_E2E_DOCTOR_SERVER_SSH:-}" || -n "${KC_E2E_DOCTOR_AGENT_SSH:-}" || -n "${KC_E2E_DOCTOR_AGENT_ID:-}" ]]; then
  specs+=(Doctor)
fi
if [[ -n "${KC_E2E_PLATFORM_AIO_CONFIG:-}" || -n "${KC_E2E_PLATFORM_JOIN_IP:-}" ]]; then
  specs+=(PlatformDeployAIO)
fi
if [[ -n "${KC_E2E_PLATFORM_SPLIT_CONFIG:-}" ]]; then
  specs+=(PlatformDeploySplit)
fi
if [[ -n "${KC_E2E_PLATFORM_CLEAN_CONFIG:-}" || -n "${KC_E2E_PLATFORM_CLEAN_JOIN_IP:-}" ]]; then
  specs+=(PlatformClean PlatformCleanRetry)
fi
if [[ "${KC_E2E_DISPOSABLE_REGISTRY:-}" == "1" ]]; then
  specs+=(RegistryLifecycle)
fi
if [[ -n "${KC_E2E_PLATFORM_ETCD_CONFIG:-}" ]]; then
  specs+=(PlatformEtcdColdStart)
fi
if [[ -n "${KC_E2E_PLATFORM_SSH_KEY_CONFIG:-}" || -n "${KC_E2E_PLATFORM_SSH_PASSWORD_CONFIG:-}" ]]; then
  specs+=(PlatformSSH)
fi
if [[ -n "${KC_E2E_PLATFORM_HA_CONFIG:-}" ]]; then
  specs+=(PlatformHA)
fi
preserve=KC_E2E_BACKEND_REVISION,KC_E2E_MASTERS,KC_E2E_KUBERNETES_VERSION,KC_E2E_PROBE_IMAGE,KC_E2E_IMAGE_REGISTRY,KC_E2E_CALICO_IPV4_DETECTION,KC_E2E_CONTROL_PLANE_CA_FILE,KC_E2E_JUNIT
failed=0
for spec in "${specs[@]}"; do
  export KC_E2E_JUNIT="$evidence/$spec.xml"
  logfile="$evidence/$spec.log"
  focus="\\[OCI-$spec\\]"
  command=("$binary" -ginkgo.noColor -ginkgo.focus="$focus")
  if [[ -n "${KC_E2E_CLUSTER_INSTALL_TIMEOUT:-}" ]]; then
    command+=("-cluster-install-timeout=$KC_E2E_CLUSTER_INSTALL_TIMEOUT")
  fi
  case "$spec" in
    UpgradeReset)
      command=(env KC_E2E_KUBERNETES_VERSION=v1.37.4 "${command[@]}")
      ;;
    BackupReplay|BackupDeleteRetry|CronBackup)
      command=(sudo --preserve-env="$preserve" env HOME="$HOME" "${command[@]}")
      ;;
  esac
  result=0
  "${command[@]}" 2>&1 | tee "$logfile" || result=$?
  if [[ "$result" == 0 ]] && ! grep -Eq '(^|[^0-9])1 Passed.*0 Failed' "$logfile"; then
    result=1
  fi
  printf '%s\n' "$result" > "$evidence/$spec.exit"
  if [[ "$result" != 0 ]]; then
    failed=1
  fi
done
exit "$failed"
