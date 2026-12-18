package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	agentoperation "github.com/kubeclipper/kubeclipper/pkg/agent/operationv2"
	coreapi "github.com/kubeclipper/kubeclipper/pkg/apis/core/v1"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

func checkOCIUpgradeReset(ctx context.Context, client *kc.Client, kube *kubernetes.Clientset, config *rest.Config,
	target *corev1.Cluster, nodes map[string]corev1.Node, probe ociWorkload, _ func(func())) {
	host := os.Getenv("KC_E2E_DELETE_SYNC_MASTER_SSH")
	agent := nodes[target.Masters[0].ID]
	Expect(runOCIHostCommand(ctx, host, "hostname")).To(Equal(agent.Status.NodeInfo.Hostname))
	Expect(target.KubernetesVersion).To(Equal("v1.37.4"))
	versionCommand := "kubelet --version && kubeadm version -o short"
	binaries := runOCIHostCommand(ctx, host, versionCommand)
	Expect(binaries).To(Equal("Kubernetes " + target.KubernetesVersion + "\n" + target.KubernetesVersion))
	originalPod := probe.readyPod(ctx, kube, "probe-0")

	ginkgo.By("Submitting a real upgrade with a controlled failure in its preflight Task")
	var failed *operations.Operation
	func() {
		kubectl := runOCIHostCommand(ctx, host, "sudo -n /bin/sh -c 'command -v kubectl'")
		Expect(kubectl).To(MatchRegexp(`^(/[a-zA-Z0-9_.-]+)+/kubectl$`))
		Expect(target.Name).To(MatchRegexp(`^[a-z0-9-]+$`))
		backup := kubectl + "." + target.Name + ".bak"
		restore := "if test -e " + backup + "; then mv -- " + backup + " " + kubectl + "; fi"
		runOCIHostCommand(ctx, host, "sudo -n test ! -e "+backup+" && sudo -n test -x "+kubectl)
		runOCIHostCommand(ctx, host, "sudo -n systemd-run --quiet --on-active=3m /bin/sh -c '"+restore+"'")
		defer runOCIHostCommand(context.Background(), host, "sudo -n /bin/sh -c '"+restore+"'")
		runOCIHostCommand(ctx, host, "sudo -n mv -- "+kubectl+" "+backup+" && sudo -n /bin/sh -c '! command -v kubectl'")
		Expect(client.UpgradeCluster(ctx, target.Name, &coreapi.ClusterUpgrade{Version: "v1.38.0", SingleNodeMaintenance: true})).To(Succeed())
		failed = waitForOCIOperationTerminal(ctx, client, target.UID, corev1.OperationUpgradeCluster, "", 2*time.Minute)
		Expect(failed.Status.Phase).To(Equal(operations.OperationFailed))
		Expect(failed.Status.Reason).To(Equal(operations.OperationReasonStepFailed))
	}()

	tasks, err := client.ListOperationTasks(ctx, string(failed.UID))
	Expect(err).NotTo(HaveOccurred())
	Expect(tasks.Items).NotTo(BeEmpty())
	foundPreflight := false
	for _, task := range tasks.Items {
		Expect(task.Status.Phase.IsTerminal()).To(BeTrue())
		if task.Status.Phase != operations.TaskFailed {
			continue
		}
		Expect(task.Spec.NodeRef.UID).To(Equal(agent.UID))
		var payload agentoperation.CommandStepPayload
		Expect(json.Unmarshal(task.Spec.Payload.Raw, &payload)).To(Succeed())
		Expect(payload.Step.Name).To(Equal("UpgradePreflight"))
		log, err := client.GetOperationTaskLog(ctx, task.Name, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Contains(log.Content, "kubectl: command not found")).To(BeTrue(), "the actual Task log must identify missing kubectl")
		foundPreflight = true
	}
	Expect(foundPreflight).To(BeTrue())

	expectCluster := func(phase corev1.ClusterPhase) {
		Eventually(func() error {
			result, err := client.DescribeCluster(ctx, target.Name)
			if err != nil {
				return err
			}
			if len(result.Items) != 1 || result.Items[0].UID != target.UID {
				return fmt.Errorf("the original cluster %s must still exist", target.Name)
			}
			current := result.Items[0]
			if current.Status.Phase != phase {
				return fmt.Errorf("expected %s, got %s", phase, current.Status.Phase)
			}
			Expect(current.KubernetesVersion).To(Equal(target.KubernetesVersion))
			Expect(current.Status.PackagePlan).NotTo(BeNil())
			Expect(current.Status.PackagePlan.Raw).To(MatchJSON(target.Status.PackagePlan.Raw))
			return nil
		}, time.Minute, time.Second).Should(Succeed())
	}
	expectCluster(corev1.ClusterUpgradeFailed)

	ginkgo.By("Checking the status endpoint dry-run leaves the failure projected, then resetting the stage")
	patchOCIUpgradeStatus(ctx, client, target.Name, true)
	expectCluster(corev1.ClusterUpgradeFailed)
	patchOCIUpgradeStatus(ctx, client, target.Name, false)
	expectCluster(corev1.ClusterRunning)

	ginkgo.By("Checking the original failed Operation and Task history, installed versions and unaffected workload")
	historical, err := client.DescribeOperation(ctx, failed.Name)
	Expect(err).NotTo(HaveOccurred())
	Expect(historical.UID).To(Equal(failed.UID))
	// List and describe indent embedded step JSON differently.
	currentSpec, err := json.Marshal(historical.Spec)
	Expect(err).NotTo(HaveOccurred())
	failedSpec, err := json.Marshal(failed.Spec)
	Expect(err).NotTo(HaveOccurred())
	Expect(currentSpec).To(MatchJSON(failedSpec))
	Expect(historical.Annotations).To(Equal(failed.Annotations))
	Expect(historical.Status).To(Equal(failed.Status))
	after, err := client.ListOperationTasks(ctx, string(failed.UID))
	Expect(err).NotTo(HaveOccurred())
	Expect(after.Items).To(ConsistOf(tasks.Items))
	Expect(runOCIHostCommand(ctx, host, versionCommand)).To(Equal(binaries))
	checkOCINodes(ctx, kube, nodes, target.Masters.GetNodeIDs(), target.KubernetesVersion, target.ContainerRuntime.Version, true)
	Expect(probe.readyPod(ctx, kube, "probe-0").UID).To(Equal(originalPod.UID))
	probe.check(ctx, kube, config, "before")
	fmt.Fprintf(ginkgo.GinkgoWriter, "verified resetClusterUID=%s failedUpgradeOperationUID=%s installedVersion=%s\n", target.UID, failed.UID, target.KubernetesVersion)
}

func patchOCIUpgradeStatus(ctx context.Context, client *kc.Client, cluster string, dryRun bool) {
	endpoint := client.Scheme() + "://" + client.Host() + "/api/core.kubeclipper.io/v1/clusters/" + url.PathEscape(cluster) + "/status"
	if dryRun {
		endpoint += "?dryRun=true"
	}
	call, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(call, http.MethodPatch, endpoint, nil)
	Expect(err).NotTo(HaveOccurred())
	req.Header.Set("Authorization", "Bearer "+client.Token())
	resp, err := client.HTTPClient().Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	Expect(resp.StatusCode).To(Equal(http.StatusOK))
}
