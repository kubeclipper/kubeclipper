/*
 *
 *  * Copyright 2021 KubeClipper Authors.
 *  *
 *  * Licensed under the Apache License, Version 2.0 (the "License");
 *  * you may not use this file except in compliance with the License.
 *  * You may obtain a copy of the License at
 *  *
 *  *     http://www.apache.org/licenses/LICENSE-2.0
 *  *
 *  * Unless required by applicable law or agreed to in writing, software
 *  * distributed under the License is distributed on an "AS IS" BASIS,
 *  * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *  * See the License for the specific language governing permissions and
 *  * limitations under the License.
 *
 */

package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	kubev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	delivery "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	apierror "github.com/kubeclipper/kubeclipper/pkg/errors"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/cni"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/test/framework"
	"github.com/kubeclipper/kubeclipper/test/framework/cluster"
)

var (
	_ = registerOCILifecycle("[OCI-Lifecycle]", "creates, probes and deletes a cluster on the assigned nodes", nil)
	_ = registerOCILifecycle("[OCI-KubernetesHA]", "[2.1-03] cold-creates three control planes and preserves Kubernetes etcd quorum during a control-plane outage", checkOCIKubernetesHA)
	_ = registerOCILifecycle("[OCI-NodeAddressDetection]", "[2.1-20] keeps distinct Agent management and Kubernetes node addresses", checkOCINodeAddressDetection)
	_ = registerOCILifecycle("[OCI-DeferredCNI]", "[2.1-15] creates Kubernetes without a CNI and restores networking with the resolved Calico chart", nil)
	_ = registerOCILifecycle("[OCI-ProxyIPVS]", "[2.1-08] routes ClusterIP traffic across nodes using IPVS", checkOCIProxyMode)
	_ = registerOCILifecycle("[OCI-ProxyIPTables]", "[2.1-08] routes ClusterIP traffic across nodes using iptables", checkOCIProxyMode)
	_ = registerOCILifecycle("[OCI-InstallCancellation]", "[5-06] cancels an in-flight installation before control-plane initialization", nil)
	_ = registerOCILifecycle("[OCI-InstallFailureCleanup]", "[2.1-30, 2.4-02, 5-07] retries and deletes a failed installation and rebuilds on the same Agent", nil)
	_ = registerOCILifecycle("[OCI-NodePreflight]", "[2.1-29] rejects occupied ports and insufficient disk before admission and installs after repair", nil)
	_ = registerOCILifecycle("[OCI-NodeRuntimeReadiness]", "[2.1-29] retries the same installed operation after correcting time synchronization and hostname errors", nil)
	_ = registerOCILifecycle("[OCI-InstallDiagnostics]", "[5-02] identifies the failed control-plane Task and successful Worker Tasks in the API and kcctl", nil)
	_ = registerOCILifecycle("[OCI-DeleteDuringSync]", "[2.4-01] deletes and rebuilds on the same Agent while kubeconfig sync is in flight", nil)
	_ = registerOCILifecycle("[OCI-DeleteRetry]", "[2.4-03] retries a timed-out deletion and rebuilds on the released Agent", nil)
	_ = registerOCILifecycle("[OCI-OperationTimeouts]", "[5-14] independently enforces Step and Operation timeouts and releases the lock", checkOCIOperationTimeouts)
	_ = registerOCILifecycle("[OCI-AgentRecovery]", "[2.2-06] recovers the original Agent and pending Task after lease expiry", checkOCIAgentRecovery)
	_ = registerOCILifecycle("[OCI-AgentRestart]", "[5-03, 5-10] refuses to replay an unknown side effect after the Agent restarts", checkOCIAgentRestart)
	_ = registerOCILifecycle("[OCI-AgentTransportFaults]", "[5-04, 5-09] relists after watch expiry and recovers a committed task after losing its response", checkOCIAgentTransportFaults)
	_ = registerOCILifecycle("[OCI-ServerRestart]", "[5-03] finishes the same in-flight Agent Task after the Server restarts", checkOCIServerRestart)
	_ = registerOCILifecycle("[OCI-PackageCache]", "[2.6-03, 2.6-04, 2.6-05, 2.6-06] validates real cold, warm, offline and repaired package installs", checkOCIPackageCache)
	_ = registerOCILifecycle("[OCI-CRIRegistry]", "[2.1-22] reconciles private Registry credentials and verifies uncached Pod image pulls", checkOCICRIRegistry)
	_ = registerOCILifecycle("[OCI-AgentDrain]", "[2.2-07] drains a released Agent and rejoins it with a new certificate and Node identity", checkOCIAgentDrain)
	_ = registerOCILifecycle("[OCI-Worker]", "[2.2-01, 2.2-02, 2.2-08] adds and removes a Worker while preserving the running cluster", checkOCIWorkerLifecycle)
	_ = registerOCILifecycle("[OCI-ConvertNode]", "[2.2-04] promotes and demotes the same node and protects the last control plane", checkOCINodeConversion)
	_ = registerOCILifecycle("[OCI-MasterScale]", "[2.2-09, 2.2-10] adds and removes control planes and preserves minimum membership", checkOCIMasterScale)
	_ = registerOCILifecycle("[OCI-CustomControlPlaneCA]", "[2.1-16] serves Kubernetes TLS using a caller-supplied CA", nil)
	_ = registerOCILifecycle("[OCI-ExternalControlPlane]", "[2.1-12] validates the external API address and configured certificate SAN", nil)
	_ = registerOCILifecycle("[OCI-Certificates]", "[2.3-04] renews the certificate served by the control plane", checkOCICertificates)
	_ = registerOCILifecycle("[OCI-BackupReplay]", "[5-13] replays concurrent backup requests against one real FS snapshot", checkOCIBackupReplay)
	_ = registerOCILifecycle("[OCI-NFS]", "[4-01, 4-20] retries, provisions, reclaims and uninstalls NFS CSI across two nodes", checkOCINFS)
	_ = registerOCILifecycle("[OCI-UpgradeAdmission]", "[2.3-08, 3-11] rejects invalid upgrades and reads the original operation through kcctl", checkOCIUpgradeAdmission)
	_ = registerOCILifecycle("[OCI-UpgradeReset]", "[2.3-03] resets the platform stage after an actual failed upgrade without changing installed versions", checkOCIUpgradeReset)
	_ = registerOCILifecycle("[OCI-UpgradeRetry]", "[2.3-02] retries the same upgrade after a worker drain is denied by a real PDB", checkOCIUpgradeRetry)
	_ = registerOCILifecycle("[OCI-UpgradeRetryPinned]", "[2.3-06] retries the original upgrade with its pinned package after moving the Registry tag", checkOCIPinnedUpgradeRetry)
	_ = registerOCILifecycle("[OCI-ClusterAccess]", "[4-12, 4-08b] authorizes real cluster access and rejects the viewer's downloads and mutation", checkOCIClusterAccess)
	_ = registerOCILifecycle("[OCI-BackupDeleteRetry]", "[2.5-04, 2.5-10] reports FS backup and deletion failures and retries after repair", checkOCIBackupDeleteRetry)
	_ = registerOCILifecycle("[OCI-CronBackup]", "[2.5-05, 2.5-06, 2.5-07, 2.5-08] schedules real FS snapshots, pauses, resumes and rotates them", checkOCICronBackup)
	_ = registerOCILifecycle("[OCI-RegionPlacement]", "[2.2-13] rejects cross-Region nodes and creates a cluster on the same-Region pair", checkOCIClusterRegion)
	_ = registerOCILifecycle("[OCI-MasterScheduling]", "[2.1-14] excludes ordinary Pods from a tainted control plane and runs tolerating workloads", checkOCIMasterScheduling)
	_ = registerOCILifecycle("[OCI-ClusterSettings]", "[2.1-11, 2.2-05, 3-14, 4-12b] verifies node admission, custom networking, endpoint settings and Pod exec", checkOCIClusterSettings)
	_ = registerOCILifecycle("[OCI-DNSSync]", "[4-10] propagates and removes one domain in CoreDNS while preserving another", checkOCIDNSSync)
)

type ociScenario func(context.Context, *kc.Client, *kubernetes.Clientset, *rest.Config, *corev1.Cluster, map[string]corev1.Node, ociWorkload, func(func()))

func registerOCILifecycle(label, description string, scenario ociScenario) bool {
	return ginkgo.Describe(label+" [Serial]", func() {
		describeOCILifecycle(label, description, cni.CalicoNetworkVXLANAll, scenario)
	})
}

func describeOCILifecycle(label, description, calicoMode string, scenario ociScenario) {
	f := framework.NewDefaultFramework("oci-lifecycle")
	var backupCleanup, clusterCleanup func()
	var clusterCleanupHandle framework.CleanupActionHandle
	ginkgo.JustAfterEach(func() {
		if backupCleanup != nil {
			cleanup := backupCleanup
			backupCleanup = nil
			cleanup()
		}
	})
	ginkgo.AfterEach(func() {
		if clusterCleanup != nil {
			cleanup := clusterCleanup
			clusterCleanup = nil
			framework.RemoveCleanupAction(clusterCleanupHandle)
			cleanup()
		}
	})

	ginkgo.It(description, func() {
		masterIDs := strings.Fields(os.Getenv("KC_E2E_MASTERS"))
		workerIDs := strings.Fields(os.Getenv("KC_E2E_WORKERS"))
		if label == "[OCI-CRIRegistry]" {
			Expect(masterIDs).To(HaveLen(1))
			Expect(workerIDs).To(BeEmpty(), "assign a dedicated AIO Agent")
			Expect(os.Getenv("KC_E2E_CRI_REGISTRY_FIXTURE")).To(BeAnExistingFile())
			Expect(os.Getenv("KC_E2E_CRI_REGISTRY_SSH")).NotTo(BeEmpty())
		}
		if calicoMode != cni.CalicoNetworkVXLANAll {
			Expect(masterIDs).To(HaveLen(1))
			Expect(workerIDs).To(HaveLen(1), "use one dedicated Master and one dedicated Worker")
			Expect(strings.Fields(os.Getenv("KC_E2E_CALICO_NODE_SSH"))).To(HaveLen(2), "supply Master and Worker SSH destinations")
			Expect(strings.Fields(os.Getenv("KC_E2E_CALICO_UNDERLAY_IPS"))).To(HaveLen(2), "supply the intended Master and Worker Calico addresses")
		}
		startVersion := os.Getenv("KC_E2E_KUBERNETES_VERSION")
		image := os.Getenv("KC_E2E_PROBE_IMAGE")
		revision := os.Getenv("KC_E2E_BACKEND_REVISION")
		Expect(masterIDs).To(Or(HaveLen(1), HaveLen(3)), "set KC_E2E_MASTERS to the assigned Agent IDs")
		Expect(startVersion).NotTo(BeEmpty(), "set KC_E2E_KUBERNETES_VERSION")
		kubernetesHA := label == "[OCI-KubernetesHA]"
		if kubernetesHA {
			Expect(os.Getenv("KC_E2E_DISPOSABLE_NODE")).To(Equal("1"), "the test stops real static control-plane Pods")
			Expect(masterIDs).To(HaveLen(3))
			Expect(workerIDs).To(BeEmpty(), "use a 3M0W topology")
			Expect(strings.Fields(os.Getenv("KC_E2E_KUBERNETES_HA_SSH"))).To(HaveLen(3), "supply three SSH destinations in Master order")
		}
		tlsOnly := label == "[OCI-CustomControlPlaneCA]" || label == "[OCI-ExternalControlPlane]"
		deferCNI := label == "[OCI-DeferredCNI]"
		deleteDuringSync := label == "[OCI-DeleteDuringSync]"
		deleteRetry := label == "[OCI-DeleteRetry]"
		if deleteDuringSync || deleteRetry || label == "[OCI-OperationTimeouts]" || label == "[OCI-AgentRecovery]" || label == "[OCI-PackageCache]" || label == "[OCI-AgentRestart]" || label == "[OCI-ServerRestart]" || label == "[OCI-AgentTransportFaults]" {
			Expect(masterIDs).To(HaveLen(1))
			Expect(workerIDs).To(BeEmpty(), "use a dedicated AIO Agent")
			Expect(os.Getenv("KC_E2E_DELETE_SYNC_MASTER_SSH")).NotTo(BeEmpty(), "assign the fixture Master SSH destination")
		}
		preflightHost := ""
		runtimeReadiness := label == "[OCI-NodeRuntimeReadiness]"
		if label == "[OCI-NodePreflight]" || runtimeReadiness {
			if runtimeReadiness {
				Expect(os.Getenv("KC_E2E_DISPOSABLE_NODE")).To(Equal("1"), "hostname and time faults require a disposable host")
			}
			Expect(masterIDs).To(HaveLen(1))
			Expect(workerIDs).To(BeEmpty())
			preflightHost = os.Getenv("KC_E2E_PREFLIGHT_NODE_SSH")
			Expect(preflightHost).NotTo(BeEmpty())
		}
		installDiagnostics := label == "[OCI-InstallDiagnostics]"
		if installDiagnostics {
			Expect(masterIDs).To(HaveLen(1))
			Expect(workerIDs).To(HaveLen(1), "use a distinct Worker for comparison with the failed control plane")
		}
		var proxyMode string
		switch label {
		case "[OCI-ProxyIPVS]":
			proxyMode = "ipvs"
		case "[OCI-ProxyIPTables]":
			proxyMode = "iptables"
		}
		if proxyMode != "" {
			Expect(masterIDs).To(HaveLen(1))
			Expect(workerIDs).To(HaveLen(1), "proxy verification requires a distinct Worker")
			Expect(os.Getenv("KC_E2E_PROXY_MASTER_SSH")).NotTo(BeEmpty(), "assign the fixture Master SSH destination")
		}
		if deferCNI {
			_, err := exec.LookPath("helm")
			Expect(err).NotTo(HaveOccurred(), "install Helm on the Ginkgo runner")
		}
		if !tlsOnly && !installDiagnostics && label != "[OCI-InstallCancellation]" {
			Expect(image).NotTo(BeEmpty(), "set KC_E2E_PROBE_IMAGE to a BusyBox image the test nodes can pull")
		}
		Expect(revision).To(MatchRegexp("^[0-9a-f]{40}$"), "set KC_E2E_BACKEND_REVISION to the candidate commit")
		if label == "[OCI-AgentDrain]" {
			Expect(masterIDs).To(HaveLen(1))
			Expect(workerIDs).To(BeEmpty())
			Expect(os.Getenv("KC_E2E_DISPOSABLE_PLATFORM")).To(Equal("1"), "join and drain update the platform deployment record")
			Expect(os.Getenv("KC_E2E_DRAIN_AGENT_IP")).NotTo(BeEmpty())
			Expect(os.Getenv("KC_E2E_DRAIN_AGENT_SSH")).NotTo(BeEmpty())
		}
		if label == "[OCI-Worker]" {
			Expect(strings.Fields(os.Getenv("KC_E2E_SPARE_WORKER"))).To(HaveLen(1), "assign one unused Agent via KC_E2E_SPARE_WORKER")
		}
		if label == "[OCI-ConvertNode]" {
			Expect(masterIDs).To(HaveLen(1))
			Expect(workerIDs).To(HaveLen(2), "reserve one Worker to observe its API service during conversion")
			Expect(strings.Fields(os.Getenv("KC_E2E_CONVERT_NODE_SSH"))).To(HaveLen(3), "supply Master and both Workers in fixture order")
		}
		if label == "[OCI-MasterScale]" {
			Expect(masterIDs).To(HaveLen(1))
			Expect(workerIDs).To(HaveLen(1), "keep one Worker to observe its API service")
			Expect(strings.Fields(os.Getenv("KC_E2E_SPARE_MASTERS"))).To(HaveLen(2))
			Expect(strings.Fields(os.Getenv("KC_E2E_MASTER_SCALE_SSH"))).To(HaveLen(4), "supply Master, Worker, and both spare Agents")
		}
		if label == "[OCI-Certificates]" || label == "[OCI-BackupReplay]" || label == "[OCI-BackupDeleteRetry]" || label == "[OCI-CronBackup]" {
			Expect(masterIDs).To(HaveLen(1))
			Expect(workerIDs).To(BeEmpty(), "run this scenario on the AIO fixture")
		}
		if label == "[OCI-NFS]" {
			Expect(masterIDs).To(HaveLen(1))
			Expect(workerIDs).To(HaveLen(1), "NFS RWX verification requires a distinct Worker")
			Expect(strings.Fields(os.Getenv("KC_E2E_NFS_NODE_SSH"))).To(HaveLen(2), "assign Master then Worker SSH destinations")
			Expect(os.Getenv("KC_E2E_NFS_EXPORT_SERVER")).NotTo(BeEmpty(), "set the NFS address reachable from both nodes")
			Expect(os.Getenv("KC_E2E_NFS_EXPORT_SSH")).NotTo(BeEmpty(), "assign access to the isolated export server")
			Expect(os.Getenv("KC_E2E_NFS_EXPORT_ROOT")).To(MatchRegexp(`^(/[a-zA-Z0-9_-]+)+$`), "assign a dedicated writable export path")
			Expect(os.Getenv("KC_E2E_NFS_RELEASE_MANIFEST")).To(BeAnExistingFile(), "supply the qualified release dependency manifest with platform digests")
		}
		if label == "[OCI-UpgradeAdmission]" {
			Expect(masterIDs).To(HaveLen(1))
			Expect(workerIDs).To(BeEmpty(), "run upgrade admission on the AIO fixture")
			Expect(startVersion).To(Equal("v1.37.4"), "this scenario checks the release's v1.37.4 version boundaries")
		}
		if label == "[OCI-UpgradeRetry]" || label == "[OCI-UpgradeRetryPinned]" {
			Expect(masterIDs).To(HaveLen(1))
			Expect(workerIDs).To(HaveLen(1), "use a distinct Worker with routable Kubernetes addresses")
			Expect(startVersion).To(Equal("v1.37.4"))
		}
		if label == "[OCI-UpgradeRetryPinned]" {
			Expect(os.Getenv("KC_E2E_DISPOSABLE_REGISTRY")).To(Equal("1"), "this spec temporarily moves a package tag")
			Expect(os.Getenv("KC_E2E_UPGRADE_REGISTRY_CONFIG")).To(BeAnExistingFile(), "provide write access to the isolated package Registry")
		}
		if label == "[OCI-UpgradeReset]" {
			Expect(masterIDs).To(HaveLen(1))
			Expect(workerIDs).To(BeEmpty(), "use the dedicated AIO fixture")
			Expect(startVersion).To(Equal("v1.37.4"))
			Expect(os.Getenv("KC_E2E_DELETE_SYNC_MASTER_SSH")).NotTo(BeEmpty(), "assign the fixture Master SSH destination")
		}
		if label == "[OCI-RegionPlacement]" {
			Expect(masterIDs).To(HaveLen(1))
			Expect(workerIDs).To(HaveLen(1), "assign a same-Region Worker")
		}
		if label == "[OCI-ClusterSettings]" || label == "[OCI-MasterScheduling]" || label == "[OCI-InstallFailureCleanup]" || label == "[OCI-NodeAddressDetection]" || label == "[OCI-InstallCancellation]" || deferCNI {
			Expect(masterIDs).To(HaveLen(1))
			Expect(workerIDs).To(BeEmpty(), "run this scenario on the AIO fixture")
		}

		timeout := framework.NewTimeoutContextWithDefaults()
		ctx, cancel := context.WithTimeout(context.Background(), 3*timeout.ClusterInstall+2*timeout.ClusterDelete)
		defer cancel()

		version, err := f.Client.Version(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(version.GitCommit).To(Equal(revision))

		ids := append(append([]string{}, masterIDs...), workerIDs...)
		nodes := make(map[string]corev1.Node, len(ids))
		for _, id := range ids {
			Expect(nodes).NotTo(HaveKey(id), "each assigned Agent must appear once")
			result, err := f.Client.DescribeNode(ctx, id)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Items).To(HaveLen(1))
			node := result.Items[0]
			Expect(node.Labels[common.LabelNodeRole]).To(BeEmpty(), "Agent %s is already assigned", id)
			Expect(node.Labels[common.LabelClusterName]).To(BeEmpty(), "Agent %s is already assigned", id)
			Expect(node.Labels[common.LabelNodeDisable]).To(BeEmpty(), "Agent %s is disabled", id)
			Expect(node.Status.NodeInfo.Hostname).NotTo(BeEmpty())
			Expect(slices.ContainsFunc(node.Status.Conditions, func(condition corev1.NodeCondition) bool {
				return condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue
			})).To(BeTrue(), "Agent %s is not Ready", id)
			nodes[id] = node
		}

		name := "oci-e2e-" + string(uuid.NewUUID())[:12]
		fmt.Fprintf(ginkgo.GinkgoWriter, "cluster=%s masters=%v workers=%v kubernetes=%s\n", name, masterIDs, workerIDs, startVersion)
		_, err = f.Client.DescribeCluster(ctx, name)
		Expect(apierror.IsNotFound(err)).To(BeTrue(), "the generated test cluster name must be unused")

		// Register cleanup before submission so an interrupted CLI response cannot leave a cluster behind.
		clusterCleanup = func() {
			cleanupCtx, done := context.WithTimeout(context.Background(), timeout.ClusterInstall+timeout.ClusterDelete)
			defer done()
			Expect(cleanupOCICluster(cleanupCtx, f.Client, name, timeout.ClusterInstall+timeout.ClusterDelete)).
				To(Succeed(), "cleanup of %s", name)
		}
		clusterCleanupHandle = framework.AddCleanupAction(clusterCleanup)

		aio := len(masterIDs) == 1 && len(workerIDs) == 0
		args := []string{"create", "cluster", "--name", name, "--master", strings.Join(masterIDs, ","),
			"--k8s-version", startVersion, "--cri", corev1.CRIContainerd, "--cni", "calico",
			"--calico.net-mode", calicoMode}
		if len(workerIDs) != 0 {
			args = append(args, "--worker", strings.Join(workerIDs, ","))
		}
		taintedMaster := label == "[OCI-MasterScheduling]"
		if aio && !taintedMaster {
			args = append(args, "--untaint-master")
		}
		if registry := os.Getenv("KC_E2E_IMAGE_REGISTRY"); registry != "" {
			args = append(args, "--image-registry", registry)
		}
		ipDetection := os.Getenv("KC_E2E_CALICO_IPV4_DETECTION")
		if ipDetection != "" {
			args = append(args, "--calico.ipv4-auto-detection", ipDetection)
		}
		if label == "[OCI-ClusterSettings]" {
			args = append(args, "--pod-subnet", ociCustomPodSubnet, "--service-subnet", ociCustomServiceSubnet, "--cluster-dns-domain", ociCustomDNSDomain)
			checkOCIDisabledAdmission(ctx, f.Client, nodes[masterIDs[0]], name, args)
		}
		if deferCNI {
			args = append(args, "--only-install-kubernetes-component")
		}
		var customCA []byte
		var customSAN, externalEndpoint string
		if label == "[OCI-ExternalControlPlane]" {
			host, port, err := net.SplitHostPort(os.Getenv("KC_E2E_EXTERNAL_API_ENDPOINT"))
			Expect(err).NotTo(HaveOccurred(), "set KC_E2E_EXTERNAL_API_ENDPOINT to the fixture's reachable IP:port")
			Expect(net.ParseIP(host)).NotTo(BeNil(), "the external IP variant requires a literal IP")
			externalEndpoint = "https://" + net.JoinHostPort(host, port)
			args = append(args, "--external-ip", host, "--external-port", port)
		}
		if tlsOnly {
			directory, err := os.MkdirTemp("", "oci-control-plane-ca-")
			Expect(err).NotTo(HaveOccurred())
			defer os.RemoveAll(directory)
			customSAN = name + ".example.test"
			var certPath, keyPath string
			customCA, certPath, keyPath = createOCIRootCA(directory, name)
			args = append(args, "--only-install-kubernetes-component", "--ca-cert", certPath, "--ca-key", keyPath, "--cert-sans", customSAN)
		}
		if label == "[OCI-RegionPlacement]" {
			checkOCIRegionAdmission(ctx, f.Client, nodes[masterIDs[0]], nodes[workerIDs[0]], name, args)
		}
		if installDiagnostics {
			target, operation := submitOCIFailedInstall(ctx, f.Client, name, args, timeout.ClusterInstall)
			checkOCIInstallDiagnostics(ctx, f.Client, target, operation, nodes[masterIDs[0]], nodes[workerIDs[0]])
			return
		}
		var failedInstallUID types.UID
		if label == "[OCI-InstallFailureCleanup]" {
			failedInstallUID = checkOCIFailedInstallCleanup(ctx, f.Client, name, nodes[masterIDs[0]], args, timeout)
			ginkgo.By("[2.1-30] Rebuilding with the original name and Agent after removing the failed installation")
		}
		var install *operations.Operation
		if proxyMode != "" || preflightHost != "" {
			// The API allows explicit proxy modes and a per-test etcd data path.
			request := initCluster()
			request.Name = name
			request.KubernetesVersion = startVersion
			request.ImageRegistry = os.Getenv("KC_E2E_IMAGE_REGISTRY")
			if proxyMode != "" {
				request.Networking.ProxyMode = proxyMode
			}
			meta, err := f.Client.GetComponentMeta(ctx, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(setSupportedClusterVersion(request, meta)).To(Succeed())
			Expect(request.ContainerRuntime.Version).NotTo(BeEmpty())
			Expect(request.CNI.Version).NotTo(BeEmpty())
			if ipDetection != "" {
				request.CNI.Calico.IPv4AutoDetection = ipDetection
			}
			SetClusterNodes(masterIDs, workerIDs)(request)
			if runtimeReadiness {
				install = verifyOCIRuntimeReadiness(ctx, f.Client, request, nodes[masterIDs[0]], preflightHost, timeout.ClusterInstall)
			} else if preflightHost != "" {
				verifyOCIAdmissionPreflight(ctx, f.Client, request, nodes[masterIDs[0]], preflightHost)
			} else {
				_, err = f.Client.CreateCluster(ctx, request)
				Expect(err).NotTo(HaveOccurred())
			}
		} else {
			ginkgo.By("[3-05] Submitting the OCI cluster through kcctl")
			runOCICommand(ctx, args...)
		}
		created, err := f.Client.DescribeCluster(ctx, name)
		Expect(err).NotTo(HaveOccurred())
		Expect(created.Items).To(HaveLen(1))
		target := created.Items[0]
		Expect(target.UID).NotTo(BeEmpty())
		Expect(target.UID).NotTo(Equal(failedInstallUID))
		Expect(target.Masters.GetNodeIDs()).To(Equal(masterIDs))
		Expect(target.Workers.GetNodeIDs()).To(ConsistOf(workerIDs))
		Expect(target.KubernetesVersion).To(Equal(startVersion))
		Expect(target.ContainerRuntime.Type).To(Equal(corev1.CRIContainerd))
		if proxyMode != "" {
			Expect(target.Networking.ProxyMode).To(Equal(proxyMode))
		}
		Expect(target.CNI.Calico).NotTo(BeNil())
		Expect(target.CNI.Calico.Mode).To(Equal(calicoMode))
		if ipDetection != "" {
			Expect(target.CNI.Calico.IPv4AutoDetection).To(Equal(ipDetection))
		}
		if registry := os.Getenv("KC_E2E_IMAGE_REGISTRY"); registry != "" {
			Expect(target.ImageRegistry).To(Equal(registry))
		}
		ginkgo.By("[2.6-01] Checking the persisted OCI plan")
		checkOCIPlan(&target, nodes, startVersion)

		if label == "[OCI-InstallCancellation]" {
			checkOCIInstallCancellation(ctx, f.Client, &target, timeout)
			return
		}
		if label == "[OCI-ClusterAccess]" {
			ginkgo.By("[4-12] Requesting the direct kubeconfig before the new cluster is ready")
			kubeconfig, err := f.Client.ClusterKubeconfig(ctx, target.Name, false)
			Expect(apierror.CodeForError(err)).To(Equal(int32(http.StatusServiceUnavailable)))
			Expect(len(kubeconfig)).To(BeZero())
		}

		ginkgo.By("[5-01] Observing the new cluster's Operation and Tasks")
		if install == nil {
			install = waitForOCIOperation(ctx, f.Client, target.UID, corev1.OperationCreateCluster, "", timeout.ClusterInstall)
		}
		if kubernetesHA {
			checkOCIControlPlaneInstall(ctx, f.Client, install, masterIDs, nodes)
		}
		waitForOCIClusterRunning(ctx, f.Client, name, startVersion, timeout.ClusterInstallShort)

		k8s, config := ociKubernetesClient(ctx, f.Client, name, timeout.CommonTimeout)
		if externalEndpoint != "" {
			checkOCIExternalControlPlane(ctx, config, name, externalEndpoint, customCA, customSAN)
			return
		}
		if tlsOnly {
			checkOCICustomRootCA(ctx, config, name, customCA, customSAN)
			return
		}
		if deferCNI {
			installDeferredOCICalico(ctx, f.Client, k8s, &target, install, nodes[masterIDs[0]])
		}
		ginkgo.By("[2.1-02, 2.1-24, 2.1-31] Reading the live Kubernetes API and probing workload networking")
		checkOCINodes(ctx, k8s, nodes, masterIDs, startVersion, target.ContainerRuntime.Version, !deferCNI)
		ginkgo.By("[2.1-04] Checking the actual Calico version and readiness")
		checkOCICalico(ctx, k8s, target.CNI.Namespace, target.CNI.Version, len(nodes))
		if calicoMode == cni.CalicoNetworkVXLANAll {
			ginkgo.By("[2.1-18] Checking the default VXLAN IP pools")
		} else {
			ginkgo.By("Checking the selected Calico mode and its IP pools")
			Expect(target.CNI.Calico).NotTo(BeNil())
			Expect(target.CNI.Calico.Mode).To(Equal(calicoMode))
		}
		checkOCICalicoPools(ctx, k8s, target.Networking.Pods.CIDRBlocks, calicoMode)
		probe := startOCIWorkload(ctx, k8s, name, image, target.Networking.DNSDomain, nodes, masterIDs[0], workerIDs, taintedMaster || !aio || deferCNI)
		if kubernetesHA {
			for _, id := range masterIDs[1:] {
				probe.add(ctx, k8s, image, nodes[id].Status.NodeInfo.Hostname, true)
			}
		}
		probe.check(ctx, k8s, config, "before")
		fmt.Fprintf(ginkgo.GinkgoWriter, "verified kubeconfig, Ready nodes, workload, Pod IP and Service DNS for %s\n", name)

		var proxyErr error
		if label != "[OCI-ClusterAccess]" {
			ginkgo.By("[4-12] Reading the real workload marker through the platform proxy")
			proxyErr = checkOCIProxy(ctx, f.Client, name, config.Host)
			if proxyErr != nil {
				fmt.Fprintf(ginkgo.GinkgoWriter, "[4-12] proxy kubeconfig: %v\n", proxyErr)
			}
		}

		if scenario != nil {
			scenario(ctx, f.Client, k8s, config, &target, nodes, probe, func(cleanup func()) {
				backupCleanup = cleanup
			})
		} else if upgradeVersion := os.Getenv("KC_E2E_UPGRADE_VERSION"); label == "[OCI-Lifecycle]" && upgradeVersion != "" {
			Expect(aio).To(BeTrue(), "only the single-node maintenance path is exercised by this upgrade check")
			upgradeOCICluster(ctx, f.Client, k8s, config, &target, probe, nodes, masterIDs, upgradeVersion, timeout.ClusterInstall)
		}
		if label == "[OCI-Lifecycle]" && os.Getenv("KC_E2E_FS_BACKUP") == "1" {
			Expect(aio).To(BeTrue(), "FS snapshot verification runs on the AIO Agent")
			checkOCIFSRecovery(ctx, f.Client, k8s, config, &target, nodes[masterIDs[0]], probe, ociBackupRestore, func(cleanup func()) {
				backupCleanup = cleanup
			})
		}

		ginkgo.By("[3-08] Submitting normal deletion and verifying the target Agents are released")
		selector := kc.OperationListOptions{FieldSelector: "spec.targetRef.uid=" + string(target.UID)}
		var afterSubmit func()
		if deleteDuringSync {
			sshHost := os.Getenv("KC_E2E_DELETE_SYNC_MASTER_SSH")
			resume := pauseOCISyncAgent(ctx, sshHost, nodes[masterIDs[0]])
			defer resume()
			sync := submitOCIKubeconfigSync(ctx, f.Client, selector)
			afterSubmit = func() {
				checkOCISyncActiveAfterDeletion(ctx, f.Client, &target, sync, selector)
				resume()
				waitForOCIOperationTerminal(ctx, f.Client, target.UID, corev1.OperationSyncKubeConfig, sync.Name, timeout.CommonTimeout)
			}
		}
		priorOperations, err := f.Client.ListOperations(ctx, selector)
		Expect(err).NotTo(HaveOccurred())
		Expect(priorOperations.Items).NotTo(BeEmpty())
		var deletion operations.Operation
		if deleteRetry {
			deletion = retryOCIDeletion(ctx, f.Client, &target, nodes[masterIDs[0]], timeout.ClusterDelete)
		} else {
			deletion = deleteOCICluster(ctx, f.Client, &target, timeout.ClusterDelete, afterSubmit)
		}
		Expect(cluster.WaitForClusterNotFound(f.Client, name, timeout.ClusterDelete)).To(Succeed())
		if preflightHost != "" && !runtimeReadiness {
			Expect(target.Etcd.DataDir).To(Equal("/var/tmp/" + name + "-etcd"))
			runOCIHostCommand(ctx, preflightHost, "test ! -e "+target.Etcd.DataDir)
		}
		releaseIDs := ids
		if label == "[OCI-MasterScale]" {
			releaseIDs = append(slices.Clone(ids), strings.Fields(os.Getenv("KC_E2E_SPARE_MASTERS"))...)
		}
		for _, id := range releaseIDs {
			id := id
			Eventually(func() error {
				result, err := f.Client.DescribeNode(ctx, id)
				if err != nil {
					return err
				}
				node := result.Items[0]
				if node.UID != nodes[id].UID || node.Labels[common.LabelNodeRole] != "" || node.Labels[common.LabelClusterName] != "" {
					return fmt.Errorf("Agent %s was replaced or still assigned", id)
				}
				return nil
			}, timeout.ClusterDelete, 2*time.Second).Should(Succeed(), "Agent %s was not released", id)
		}
		ginkgo.By("[2.4-05] Checking that scoped Operations and their Tasks were finalized")
		Eventually(func() error {
			remaining, err := f.Client.ListOperations(ctx, selector)
			if err != nil {
				return err
			}
			if len(remaining.Items) != 0 {
				return fmt.Errorf("%d Operations remain for deleted cluster UID %s", len(remaining.Items), target.UID)
			}
			for _, op := range append(priorOperations.Items, deletion) {
				tasks, err := f.Client.ListOperationTasks(ctx, string(op.UID))
				if err != nil {
					return err
				}
				if len(tasks.Items) != 0 {
					return fmt.Errorf("%d Tasks remain for deleted Operation UID %s", len(tasks.Items), op.UID)
				}
			}
			return nil
		}, timeout.CommonTimeout, 2*time.Second).Should(Succeed())
		if deleteDuringSync || deleteRetry {
			ginkgo.By("Checking host cleanup and no recreation, then rebuilding with the same name and Agent")
			checkOCIDeletionRebuild(ctx, f.Client, &target, nodes, args, image, timeout)
		}
		// Independent lifecycle checks and ordinary deletion should still run if the proxy fails.
		Expect(proxyErr).NotTo(HaveOccurred(), "[4-12] proxy kubeconfig did not reach the workload")
	})
}

func runOCICommand(ctx context.Context, args ...string) string {
	callCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	output, err := exec.CommandContext(callCtx, "kcctl", args...).CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "kcctl %s: %s", strings.Join(args, " "), output)
	return string(output)
}

func cleanupOCICluster(ctx context.Context, client *kc.Client, name string, timeout time.Duration) error {
	submitted := false
	return wait.PollImmediateWithContext(ctx, 2*time.Second, timeout, func(ctx context.Context) (bool, error) {
		result, err := client.DescribeCluster(ctx, name)
		if apierror.IsNotFound(err) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		current := result.Items[0]
		switch current.Status.Phase {
		case corev1.ClusterInstalling:
			// Once a spec starts cleanup it no longer needs its unfinished
			// install. Release the Agents even when the install timed out
			// from the test's point of view while the controller kept running.
			selector := kc.OperationListOptions{FieldSelector: "spec.targetRef.uid=" + string(current.UID)}
			installations, err := client.ListOperations(ctx, selector)
			if err != nil {
				return false, err
			}
			for i := range installations.Items {
				op := &installations.Items[i]
				if op.Spec.Action != corev1.OperationCreateCluster || op.Status.Phase.IsTerminal() ||
					op.Spec.DesiredState == operations.OperationDesiredStateCancelled {
					continue
				}
				if _, err := client.CancelOperation(ctx, op); err != nil && !apierror.IsConflict(err) && !apierror.IsNotFound(err) {
					return false, fmt.Errorf("cancel unfinished install %s before removing %s: %w", op.Name, name, err)
				}
			}
			return false, nil
		case corev1.ClusterUpdating, corev1.ClusterUpgrading, corev1.ClusterBackingUp, corev1.ClusterRestoring:
			return false, nil
		case corev1.ClusterTerminateFailed:
			if submitted {
				return false, fmt.Errorf("normal deletion of %s entered TerminateFailed", name)
			}
		}
		if !submitted {
			if err := client.DeleteClusterWithQuery(ctx, name, nil); err != nil && !apierror.IsNotFound(err) {
				return false, err
			}
			submitted = true
		}
		return false, nil
	})
}

func waitForOCIClusterRunning(ctx context.Context, client *kc.Client, name, version string, timeout time.Duration) {
	err := wait.PollImmediateWithContext(ctx, 2*time.Second, timeout, func(ctx context.Context) (bool, error) {
		result, err := client.DescribeCluster(ctx, name)
		if err != nil {
			return false, err
		}
		cluster := result.Items[0]
		if strings.HasSuffix(string(cluster.Status.Phase), "Failed") {
			return false, fmt.Errorf("cluster %s entered %s", name, cluster.Status.Phase)
		}
		return cluster.Status.Phase == corev1.ClusterRunning && cluster.KubernetesVersion == version, nil
	})
	Expect(err).NotTo(HaveOccurred(), "waiting for %s to be Running on %s", name, version)
}

func deleteOCICluster(ctx context.Context, client *kc.Client, target *corev1.Cluster, timeout time.Duration, afterSubmit func()) operations.Operation {
	return watchOCIDeletion(ctx, client, target, timeout, 0, func() {
		Expect(runOCICommand(ctx, "delete", "cluster", target.Name)).To(ContainSubstring("deletion requested"))
		if afterSubmit != nil {
			afterSubmit()
		}
	})
}

func watchOCIDeletion(ctx context.Context, client *kc.Client, target *corev1.Cluster, timeout time.Duration, generation int64, submit func()) operations.Operation {
	watchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Subscribe before submission because the cluster finalizer removes its Operations.
	stream, err := client.StreamList(watchCtx, "/api/operations.kubeclipper.io/v1alpha1/operations", kc.Queries{
		Watch:         true,
		FieldSelector: "spec.targetRef.uid=" + string(target.UID),
	})
	Expect(err).NotTo(HaveOccurred())
	defer stream.Close()
	submit()
	decoder := json.NewDecoder(stream)
	for {
		var event struct {
			Type   string               `json:"type"`
			Object operations.Operation `json:"object"`
		}
		Expect(decoder.Decode(&event)).To(Succeed(), "waiting for the DeleteCluster watch event")
		Expect(event.Type).NotTo(Equal("ERROR"), "the Operation watch returned an error")
		op := event.Object
		if op.Spec.Action != corev1.OperationDeleteCluster || op.Status.ObservedRetryGeneration != generation || !op.Status.Phase.IsTerminal() {
			continue
		}
		Expect(op.Spec.TargetRef.UID).To(Equal(target.UID))
		Expect(op.UID).NotTo(BeEmpty())
		fmt.Fprintf(ginkgo.GinkgoWriter, "action=%s operation=%s operationUID=%s clusterUID=%s phase=%s\n",
			op.Spec.Action, op.Name, op.UID, target.UID, op.Status.Phase)
		Expect(op.Status.Phase).To(Equal(operations.OperationSucceeded), "%s", op.Status.Reason)
		return op
	}
}

// Retry and list responses may serialize the same embedded JSON differently.
func expectSameOCIOperationPlan(current, original *operations.Operation) {
	canonical := func(steps []operations.OperationStep) []byte {
		wire, err := json.Marshal(steps)
		Expect(err).NotTo(HaveOccurred())
		decoder := json.NewDecoder(bytes.NewReader(wire))
		decoder.UseNumber()
		var plan interface{}
		Expect(decoder.Decode(&plan)).To(Succeed())
		wire, err = json.Marshal(plan)
		Expect(err).NotTo(HaveOccurred())
		return wire
	}
	Expect(bytes.Equal(canonical(current.Spec.Steps), canonical(original.Spec.Steps))).To(BeTrue(),
		"retry must preserve the execution plan for Operation %s", original.Name)
}

func waitForOCIOperation(ctx context.Context, client *kc.Client, targetUID types.UID, action, name string, timeout time.Duration) *operations.Operation {
	current := waitForOCIOperationTerminal(ctx, client, targetUID, action, name, timeout)
	Expect(current.Status.Phase).To(Equal(operations.OperationSucceeded), "%s: %s", action, current.Status.Reason)
	return current
}

func waitForOCIOperationTerminal(ctx context.Context, client *kc.Client, targetUID types.UID, action, name string, timeout time.Duration) *operations.Operation {
	selector := "spec.targetRef.uid=" + string(targetUID)
	var current *operations.Operation
	err := wait.PollImmediateWithContext(ctx, 2*time.Second, timeout, func(ctx context.Context) (bool, error) {
		result, err := client.ListOperations(ctx, kc.OperationListOptions{FieldSelector: selector})
		if err != nil {
			return false, err
		}
		for i := range result.Items {
			op := &result.Items[i]
			if op.Spec.Action != action || (name != "" && op.Name != name) {
				continue
			}
			if current != nil && current.UID != op.UID {
				return false, fmt.Errorf("ambiguous %s for cluster UID %s", action, targetUID)
			}
			current = op
		}
		return current != nil && current.Status.Phase.IsTerminal(), nil
	})
	if err != nil && current != nil {
		fmt.Fprintf(ginkgo.GinkgoWriter, "last observed operation=%s action=%s phase=%s reason=%s\n",
			current.Name, action, current.Status.Phase, current.Status.Reason)
	}
	Expect(err).NotTo(HaveOccurred(), "waiting for %s on cluster UID %s", action, targetUID)
	Expect(current).NotTo(BeNil())
	Expect(current.UID).NotTo(BeEmpty())
	Expect(current.Spec.TargetRef.UID).To(Equal(targetUID))
	tasks, err := client.ListOperationTasks(ctx, string(current.UID))
	Expect(err).NotTo(HaveOccurred())
	Expect(tasks.Items).NotTo(BeEmpty())
	fmt.Fprintf(ginkgo.GinkgoWriter, "action=%s operation=%s operationUID=%s clusterUID=%s phase=%s\n",
		action, current.Name, current.UID, targetUID, current.Status.Phase)
	for _, task := range tasks.Items {
		Expect(task.Spec.OperationRef.UID).To(Equal(current.UID))
		Expect(task.Spec.NodeRef.UID).NotTo(BeEmpty())
		Expect(task.Spec.StepID).NotTo(BeEmpty())
		Expect(task.Status.Phase.IsTerminal()).To(BeTrue())
		fmt.Fprintf(ginkgo.GinkgoWriter, "taskUID=%s step=%s node=%s attempt=%d phase=%s\n",
			task.UID, task.Spec.StepID, task.Spec.NodeRef.Name, task.Spec.Attempt, task.Status.Phase)
	}
	return current
}

func checkOCIPlan(target *corev1.Cluster, nodes map[string]corev1.Node, version string) {
	plan, err := delivery.DecodeResolvedArtifactPlan(target.Status.PackagePlan)
	Expect(err).NotTo(HaveOccurred())
	Expect(plan).NotTo(BeNil(), "the admission path must persist its resolved OCI plan")
	Expect(plan.KubernetesVersion).To(Equal(version))
	for id, node := range nodes {
		Expect(plan.Arch).To(Equal(node.Labels[common.LabelArchStable]), "Agent %s architecture", id)
	}
	Expect(plan.Components).NotTo(BeEmpty())
	slots := make(map[string]string, len(plan.Components))
	for _, component := range plan.Components {
		Expect(component.Transport.Type).To(Equal(delivery.TransportOCI))
		Expect(component.Transport.Digest).To(MatchRegexp("^sha256:[0-9a-f]{64}$"))
		ref, digest, qualified := strings.Cut(component.Transport.Ref, "@")
		Expect(ref).NotTo(BeEmpty())
		if qualified {
			Expect(digest).To(Equal(component.Transport.Digest))
		}
		slots[component.Slot] = component.Version
		fmt.Fprintf(ginkgo.GinkgoWriter, "slot=%s version=%s digest=%s\n", component.Slot, component.Version, component.Transport.Digest)
	}
	Expect(slots).To(HaveKeyWithValue("k8s", version))
	Expect(slots).To(HaveKeyWithValue("cri", target.ContainerRuntime.Version))
	Expect(slots).To(HaveKeyWithValue("cni", target.CNI.Version))
}

func loadOCIKubeconfig(ctx context.Context, client *kc.Client, name string, proxy bool) (*rest.Config, error) {
	data, err := client.ClusterKubeconfig(ctx, name, proxy)
	if err != nil {
		return nil, err
	}
	config, err := clientcmd.RESTConfigFromKubeConfig(data)
	if err != nil {
		return nil, fmt.Errorf("parse returned kubeconfig: %w", err)
	}
	config.Timeout = 10 * time.Second
	return config, nil
}

func ociKubernetesClient(ctx context.Context, client *kc.Client, name string, timeout time.Duration) (*kubernetes.Clientset, *rest.Config) {
	var config *rest.Config
	err := wait.PollImmediateWithContext(ctx, 2*time.Second, timeout, func(ctx context.Context) (bool, error) {
		current, err := loadOCIKubeconfig(ctx, client, name, false)
		if apierror.CodeForError(err) == http.StatusServiceUnavailable {
			// The cluster controller publishes kubeconfig asynchronously after creation.
			return false, nil
		}
		config = current
		return err == nil, err
	})
	Expect(err).NotTo(HaveOccurred(), "waiting for kubeconfig for %s after cluster creation", name)
	k8s, err := kubernetes.NewForConfig(config)
	Expect(err).NotTo(HaveOccurred())
	return k8s, config
}

func checkOCIProxy(ctx context.Context, client *kc.Client, name, directURL string) error {
	config, cleanupIssuer, err := loadOCIProxyKubeconfig(ctx, client, name)
	defer cleanupIssuer()
	if err != nil {
		return err
	}
	if config.Host == directURL {
		return fmt.Errorf("proxy and direct kubeconfig use the same API server URL")
	}
	proxy, err := kubernetes.NewForConfig(config)
	if err != nil {
		return err
	}
	marker, err := proxy.CoreV1().ConfigMaps(name).Get(ctx, "marker", metav1.GetOptions{})
	if err != nil {
		return err
	}
	if marker.Data["value"] != "before" {
		return fmt.Errorf("proxy read an unexpected workload marker")
	}
	return nil
}

func checkOCINodes(ctx context.Context, k8s *kubernetes.Clientset, agents map[string]corev1.Node, masterIDs []string, version, containerdVersion string, expectKubectlTerminal bool) {
	containerd := "containerd://" + strings.TrimPrefix(containerdVersion, "v")
	deployments := []string{"coredns"}
	if expectKubectlTerminal {
		deployments = append(deployments, "kc-kubectl")
	}
	Eventually(func() error {
		server, err := k8s.Discovery().ServerVersion()
		if err != nil {
			return err
		}
		if server.GitVersion != version {
			return fmt.Errorf("API server version = %s, expected %s", server.GitVersion, version)
		}
		if _, err := k8s.CoreV1().RESTClient().Get().AbsPath("/readyz").DoRaw(ctx); err != nil {
			return err
		}
		for _, name := range deployments {
			deployment, err := k8s.AppsV1().Deployments("kube-system").Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			if deployment.Status.AvailableReplicas == 0 || deployment.Status.AvailableReplicas != deployment.Status.Replicas {
				return fmt.Errorf("kube-system deployment %s has %d available of %d replicas", name, deployment.Status.AvailableReplicas, deployment.Status.Replicas)
			}
		}
		nodes, err := k8s.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		if err != nil {
			return err
		}
		if len(nodes.Items) != len(agents) {
			return fmt.Errorf("registered %d of %d expected Kubernetes nodes", len(nodes.Items), len(agents))
		}
		for id, agent := range agents {
			node, err := k8s.CoreV1().Nodes().Get(ctx, agent.Status.NodeInfo.Hostname, metav1.GetOptions{})
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(node.Status.Conditions, func(condition kubev1.NodeCondition) bool {
				return condition.Type == kubev1.NodeReady && condition.Status == kubev1.ConditionTrue
			}) {
				return fmt.Errorf("Kubernetes node %s is not Ready", node.Name)
			}
			if node.Status.NodeInfo.KubeletVersion != version {
				return fmt.Errorf("kubelet on %s reports %s, expected %s", node.Name, node.Status.NodeInfo.KubeletVersion, version)
			}
			if runtime := node.Status.NodeInfo.ContainerRuntimeVersion; runtime != containerd {
				return fmt.Errorf("container runtime on %s reports %s, expected %s", node.Name, runtime, containerd)
			}
			_, controlPlane := node.Labels["node-role.kubernetes.io/control-plane"]
			if controlPlane != slices.Contains(masterIDs, id) {
				return fmt.Errorf("control-plane label on %s does not match the assigned role", node.Name)
			}
		}
		return nil
	}, 4*time.Minute, 3*time.Second).Should(Succeed())
}

func checkOCICalico(ctx context.Context, k8s *kubernetes.Clientset, namespace, version string, nodeCount int) {
	Eventually(func() error {
		daemonSet, err := k8s.AppsV1().DaemonSets(namespace).Get(ctx, "calico-node", metav1.GetOptions{})
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(daemonSet.Spec.Template.Spec.Containers, func(container kubev1.Container) bool {
			return container.Name == "calico-node" && strings.HasSuffix(container.Image, ":"+version)
		}) {
			return fmt.Errorf("the calico-node DaemonSet does not select Calico %s", version)
		}
		if int(daemonSet.Status.DesiredNumberScheduled) != nodeCount || int(daemonSet.Status.NumberReady) != nodeCount {
			return fmt.Errorf("Calico is Ready on %d of %d assigned nodes", daemonSet.Status.NumberReady, nodeCount)
		}
		return nil
	}, 4*time.Minute, 3*time.Second).Should(Succeed())
}

func checkOCICalicoPools(ctx context.Context, k8s *kubernetes.Clientset, expected []string, mode string) {
	ipip, vxlan := "Never", "Never"
	switch mode {
	case cni.CalicoNetworkIPIPAll:
		ipip = "Always"
	case cni.CalicoNetworkIPIPSubnet:
		ipip = "CrossSubnet"
	case cni.CalicoNetworkVXLANAll:
		vxlan = "Always"
	case cni.CalicoNetworkVXLANSubnet:
		vxlan = "CrossSubnet"
	}
	type ipPool struct {
		Spec struct {
			CIDR      string `json:"cidr"`
			IPIPMode  string `json:"ipipMode"`
			VXLANMode string `json:"vxlanMode"`
			Disabled  bool   `json:"disabled"`
		} `json:"spec"`
	}
	Expect(expected).NotTo(BeEmpty())
	Eventually(func() error {
		data, err := k8s.Discovery().RESTClient().Get().
			AbsPath("/apis/crd.projectcalico.org/v1/ippools").DoRaw(ctx)
		if err != nil {
			return err
		}
		var pools struct {
			Items []ipPool `json:"items"`
		}
		if err := json.Unmarshal(data, &pools); err != nil {
			return err
		}
		for _, network := range expected {
			wantIPIP, wantVXLAN := ipip, vxlan
			if strings.Contains(network, ":") {
				wantIPIP, wantVXLAN = "Never", "Never"
			}
			if !slices.ContainsFunc(pools.Items, func(p ipPool) bool {
				return p.Spec.CIDR == network && !p.Spec.Disabled && p.Spec.IPIPMode == wantIPIP && p.Spec.VXLANMode == wantVXLAN
			}) {
				return fmt.Errorf("no active IP pool for %s with IP-in-IP %s and VXLAN %s", network, wantIPIP, wantVXLAN)
			}
		}
		return nil
	}, 45*time.Second, 2*time.Second).Should(Succeed())
}
