package cluster

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	kubeerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	apierror "github.com/kubeclipper/kubeclipper/pkg/errors"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	agentclient "github.com/kubeclipper/kubeclipper/pkg/simple/client/agent"
	"github.com/kubeclipper/kubeclipper/pkg/utils/netutil"
	"github.com/kubeclipper/kubeclipper/test/framework"
)

var (
	_ = registerOCIParallel("[OCI-ParallelClusters]", "[7-03] creates two independent clusters with overlapping Operations and verifies both data planes")
	_ = registerOCIParallel("[OCI-ExtensionIsolation]", "[2.6-11] restores the extension from the original digest without affecting the other cluster")
	_ = registerOCIParallel("[OCI-OperationIsolation]", "[5-08] rejects a conflicting extension while another cluster writes and backs up")
	_ = registerOCIParallel("[OCI-RegistrySources]", "[2.1-21] keeps the Package Registry independent of the default and explicit cluster image mirrors")
	_ = registerOCIParallel("[OCI-AgentIdentity]", "[2.2-11] enforces Node and Task ownership and status concurrency using real Agent certificates")
)

func registerOCIParallel(label, description string) bool {
	return ginkgo.Describe(label+" [Serial]", func() {
		f := framework.NewDefaultFramework("oci-parallel-clusters")
		ginkgo.It(description, func() {
			verifyExtension := label == "[OCI-ExtensionIsolation]"
			verifyMutex := label == "[OCI-OperationIsolation]"
			verifyAgentIdentity := label == "[OCI-AgentIdentity]"
			verifyRegistrySources := label == "[OCI-RegistrySources]"
			masters := strings.Fields(os.Getenv("KC_E2E_PARALLEL_MASTERS"))
			Expect(masters).To(HaveLen(2), "assign two independent AIO Agents via KC_E2E_PARALLEL_MASTERS")
			Expect(masters[0]).NotTo(Equal(masters[1]))
			version := os.Getenv("KC_E2E_KUBERNETES_VERSION")
			image := os.Getenv("KC_E2E_PROBE_IMAGE")
			revision := os.Getenv("KC_E2E_BACKEND_REVISION")
			Expect(version).NotTo(BeEmpty())
			Expect(image).NotTo(BeEmpty())
			Expect(revision).To(MatchRegexp("^[0-9a-f]{40}$"))
			if verifyExtension || verifyMutex || verifyAgentIdentity {
				Expect(os.Getenv("KC_E2E_EXTENSION_A_SSH")).NotTo(BeEmpty(), "assign the first cluster host")
				Expect(os.Getenv("KC_E2E_EXTENSION_B_SSH")).NotTo(BeEmpty(), "assign the second cluster host")
			}

			timeout := framework.NewTimeoutContextWithDefaults()
			ctx, cancel := context.WithTimeout(context.Background(), 3*timeout.ClusterInstall+2*timeout.ClusterDelete)
			defer cancel()
			candidate, err := f.Client.Version(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(candidate.GitCommit).To(Equal(revision))

			agents := make([]corev1.Node, len(masters))
			requests := make([]*corev1.Cluster, len(masters))
			for i, id := range masters {
				list, err := f.Client.DescribeNode(ctx, id)
				Expect(err).NotTo(HaveOccurred())
				Expect(list.Items).To(HaveLen(1))
				agent := list.Items[0]
				Expect(agent.Labels[common.LabelClusterName]).To(BeEmpty(), "Agent %s is already assigned", id)
				Expect(agent.Labels[common.LabelNodeRole]).To(BeEmpty())
				Expect(agent.Labels[common.LabelNodeDisable]).To(BeEmpty())
				Expect(agent.Status.NodeInfo.Hostname).NotTo(BeEmpty())
				Expect(slices.ContainsFunc(agent.Status.Conditions, func(condition corev1.NodeCondition) bool {
					return condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue
				})).To(BeTrue(), "Agent %s is not Ready", id)
				agents[i] = agent

				request := initCluster()
				request.Name = "oci-parallel-" + string(uuid.NewUUID())[:12]
				request.KubernetesVersion = version
				request.ImageRegistry = os.Getenv("KC_E2E_IMAGE_REGISTRY")
				if detection := os.Getenv("KC_E2E_CALICO_IPV4_DETECTION"); detection != "" {
					request.CNI.Calico.IPv4AutoDetection = detection
				}
				SetClusterNodes([]string{id}, nil)(request)
				_, err = f.Client.DescribeCluster(ctx, request.Name)
				Expect(apierror.IsNotFound(err)).To(BeTrue())
				requests[i] = request
			}

			var identities []ociAgentIdentity
			if verifyAgentIdentity {
				identities = []ociAgentIdentity{
					newOCIAgentIdentity(f.Client, os.Getenv("KC_E2E_EXTENSION_A_SSH")),
					newOCIAgentIdentity(f.Client, os.Getenv("KC_E2E_EXTENSION_B_SSH")),
				}
				agents[0] = checkOCIAgentNodeIdentity(ctx, f.Client, identities, agents)
				// The re-registered Node carries the old Ready condition until the Agent restarts.
				const agentRestartTimeout = 45 * time.Second
				endpoint, err := agentclient.Endpoint(&agents[0])
				Expect(err).NotTo(HaveOccurred())
				Eventually(func() error {
					return netutil.Reachable("tcp", strings.TrimPrefix(endpoint, "https://"), time.Second)
				}, agentRestartTimeout, time.Second).Should(Succeed(), "waiting for the restarted Agent at %s", endpoint)
			}

			cleanup := func() {
				var failures []error
				for _, request := range requests {
					budget := timeout.ClusterInstall + timeout.ClusterDelete
					cleanupCtx, done := context.WithTimeout(context.Background(), budget)
					err := cleanupOCICluster(cleanupCtx, f.Client, request.Name, budget)
					done()
					if err != nil {
						failures = append(failures, fmt.Errorf("delete %s: %w", request.Name, err))
					}
				}
				Expect(errors.Join(failures...)).To(Succeed())
			}
			handle := framework.AddCleanupAction(cleanup)
			defer func() {
				framework.RemoveCleanupAction(handle)
				cleanup()
			}()

			var sources ociRegistrySources
			if verifyRegistrySources {
				sources = configureOCIRegistrySources(ctx, f.Client, requests)
				defer func() {
					if sources.restore != nil {
						sources.restore()
					}
				}()
			}
			ginkgo.By("Submitting both real cluster creates together on disjoint Agents")
			start := make(chan struct{})
			results := make(chan error, len(requests))
			for _, request := range requests {
				go func(request *corev1.Cluster) {
					<-start
					_, err := f.Client.CreateCluster(ctx, request)
					if err != nil {
						err = fmt.Errorf("create %s: %w", request.Name, err)
					}
					results <- err
				}(request)
			}
			close(start)
			var submissionErrors []error
			for range requests {
				submissionErrors = append(submissionErrors, <-results)
			}
			Expect(errors.Join(submissionErrors...)).To(Succeed())
			if sources.restore != nil {
				sources.restore()
				sources.restore = nil
			}

			clusters := make([]corev1.Cluster, len(requests))
			installs := make([]*operations.Operation, len(requests))
			for i, request := range requests {
				list, err := f.Client.DescribeCluster(ctx, request.Name)
				Expect(err).NotTo(HaveOccurred())
				Expect(list.Items).To(HaveLen(1))
				cluster := list.Items[0]
				Expect(cluster.UID).NotTo(BeEmpty())
				Expect(cluster.ContainerRuntime.Version).NotTo(BeEmpty(), "admission must persist the resolved containerd version")
				Expect(cluster.CNI.Version).NotTo(BeEmpty(), "admission must persist the resolved Calico version")
				Expect(cluster.Masters.GetNodeIDs()).To(Equal([]string{masters[i]}))
				Expect(cluster.Workers).To(BeEmpty())
				clusters[i] = cluster
				installs[i] = waitForOCIOperation(ctx, f.Client, cluster.UID, corev1.OperationCreateCluster, "", timeout.ClusterInstall)
				Expect(installs[i].Status.StartedAt).NotTo(BeNil())
				Expect(installs[i].Status.FinishedAt).NotTo(BeNil())
				Expect(installs[i].Status.FinishedAt.Time.Before(installs[i].Status.StartedAt.Time)).To(BeFalse())
				fmt.Fprintf(ginkgo.GinkgoWriter, "clusterUID=%s createUID=%s started=%s finished=%s agent=%s\n",
					cluster.UID, installs[i].UID, installs[i].Status.StartedAt.UTC().Format(time.RFC3339), installs[i].Status.FinishedAt.UTC().Format(time.RFC3339), masters[i])
			}
			Expect(clusters[0].UID).NotTo(Equal(clusters[1].UID))
			Expect(installs[0].UID).NotTo(Equal(installs[1].UID))
			Expect(installs[0].Status.StartedAt.Time.Before(installs[1].Status.FinishedAt.Time)).To(BeTrue(), "first operation must start before the second finishes")
			Expect(installs[1].Status.StartedAt.Time.Before(installs[0].Status.FinishedAt.Time)).To(BeTrue(), "second operation must start before the first finishes")

			ginkgo.By("Probing the workloads and checking that Kubernetes objects stay in their respective clusters")
			clients := make([]*kubernetes.Clientset, len(clusters))
			configs := make([]*rest.Config, len(clusters))
			probes := make([]ociWorkload, len(clusters))
			for i, cluster := range clusters {
				waitForOCIClusterRunning(ctx, f.Client, cluster.Name, version, timeout.ClusterInstallShort)
				k8s, config := ociKubernetesClient(ctx, f.Client, cluster.Name, timeout.CommonTimeout)
				clients[i] = k8s
				configs[i] = config
				nodes := map[string]corev1.Node{masters[i]: agents[i]}
				checkOCIPlan(&cluster, nodes, version)
				checkOCINodes(ctx, k8s, nodes, []string{masters[i]}, version, cluster.ContainerRuntime.Version, true)
				probes[i] = startOCIWorkload(ctx, k8s, cluster.Name, image, cluster.Networking.DNSDomain, nodes, masters[i], nil, false)
				probes[i].check(ctx, k8s, config, "before")
				if verifyRegistrySources {
					sources.check(ctx, f.Client, k8s, &cluster, agents[i], i)
				}
			}
			for i, client := range clients {
				_, err := client.CoreV1().Namespaces().Get(ctx, clusters[1-i].Name, metav1.GetOptions{})
				Expect(kubeerrors.IsNotFound(err)).To(BeTrue(), "cluster %s must not see the other cluster's probe namespace", clusters[i].Name)
			}
			if verifyExtension {
				checkOCIExtensionIsolation(ctx, f.Client, clusters, agents, timeout.ClusterInstallShort)
				for i := range clusters {
					probes[i].check(ctx, clients[i], configs[i], "before")
				}
			}
			if verifyAgentIdentity {
				checkOCIAgentTaskIdentity(ctx, f.Client, identities, agents, installs)
			}
			if verifyMutex {
				checkOCIClusterOperationIsolation(ctx, f.Client, clusters, agents, clients[1], configs[1], probes[1])
			}
		})
	})
}
