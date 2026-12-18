package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"

	apierror "github.com/kubeclipper/kubeclipper/pkg/errors"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/test/framework"
	"github.com/kubeclipper/kubeclipper/test/framework/cluster"
)

func runOCIHostCommand(ctx context.Context, host, command string) string {
	call, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	output, err := exec.CommandContext(call, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8", "--", host, command).CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "%s: %s", command, output)
	return strings.TrimSpace(string(output))
}

func pauseOCISyncAgent(ctx context.Context, host string, agent corev1.Node) func() {
	return pauseOCIAgent(ctx, host, agent, 90*time.Second)
}

func pauseOCIAgent(ctx context.Context, host string, agent corev1.Node, recoveryDelay time.Duration) func() {
	Expect(runOCIHostCommand(ctx, host, "hostname")).To(Equal(agent.Status.NodeInfo.Hostname))
	runOCIHostCommand(ctx, host, "sudo -n systemctl is-active --quiet kubeclipper-agent")
	// Restore the dedicated Agent even if the test process gets interrupted.
	unit := "kc-e2e-resume-agent-" + string(uuid.NewUUID())[:12]
	runOCIHostCommand(ctx, host, fmt.Sprintf("sudo -n systemd-run --quiet --unit=%s --on-active=%ds /bin/systemctl kill --kill-whom=main --signal=CONT kubeclipper-agent", unit, int(recoveryDelay.Seconds())))
	runOCIHostCommand(ctx, host, "sudo -n systemctl kill --kill-whom=main --signal=STOP kubeclipper-agent")
	resumed := false
	return func() {
		if !resumed {
			runOCIHostCommand(context.Background(), host, "sudo -n systemctl kill --kill-whom=main --signal=CONT kubeclipper-agent")
			runOCIHostCommand(context.Background(), host, fmt.Sprintf("if systemctl is-active --quiet %[1]s.timer; then sudo -n systemctl stop %[1]s.timer; fi", unit))
			resumed = true
		}
	}
}

func submitOCIKubeconfigSync(ctx context.Context, client *kc.Client, selector kc.OperationListOptions) operations.Operation {
	ginkgo.By("[2.4-01] Replaying the real SyncKubeConfig steps with the assigned Agent paused")
	sync := createOCIOperation(ctx, client, copyOCIKubeconfigSync(ctx, client, selector))
	waitForOCIPendingTask(ctx, client, sync)
	return sync
}

func copyOCIKubeconfigSync(ctx context.Context, client *kc.Client, selector kc.OperationListOptions) operations.Operation {
	prior, err := client.ListOperations(ctx, selector)
	Expect(err).NotTo(HaveOccurred())
	var original *operations.Operation
	for i := range prior.Items {
		op := &prior.Items[i]
		if op.Spec.Action == corev1.OperationSyncKubeConfig && op.Status.Phase == operations.OperationSucceeded {
			original = op
			break
		}
	}
	Expect(original).NotTo(BeNil(), "capture the successful controller-generated sync plan")
	return operations.Operation{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "oci-sync-" + string(uuid.NewUUID())[:12],
			Labels: original.Labels,
		},
		Spec: *original.Spec.DeepCopy(),
	}
}

func createOCIOperation(ctx context.Context, client *kc.Client, operation operations.Operation) operations.Operation {
	payload, err := json.Marshal(operation)
	Expect(err).NotTo(HaveOccurred())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, client.Scheme()+"://"+client.Host()+"/api/operations.kubeclipper.io/v1alpha1/operations", bytes.NewReader(payload))
	Expect(err).NotTo(HaveOccurred())
	req.Header.Set("Authorization", "Bearer "+client.Token())
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.HTTPClient().Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	Expect(resp.StatusCode).To(Equal(http.StatusCreated), "submit the same action and steps through the actual Operation API")
	var created operations.Operation
	Expect(json.NewDecoder(resp.Body).Decode(&created)).To(Succeed())
	Expect(created.UID).NotTo(BeEmpty())
	return created
}

func waitForOCIPendingTask(ctx context.Context, client *kc.Client, sync operations.Operation) {
	// A Pending Task proves the controller acquired its lock and actually
	// dispatched the work. The stopped Agent cannot acknowledge it yet.
	Eventually(func() error {
		taskList, err := client.ListOperationTasks(ctx, string(sync.UID))
		if err != nil {
			return err
		}
		if len(taskList.Items) != 1 || taskList.Items[0].Status.Phase != operations.TaskPending {
			return fmt.Errorf("waiting for the dispatched Task to remain Pending")
		}
		return nil
	}, 20*time.Second, 250*time.Millisecond).Should(Succeed())
}

func checkOCISyncActiveAfterDeletion(ctx context.Context, client *kc.Client, target *corev1.Cluster, sync operations.Operation, selector kc.OperationListOptions) {
	ginkgo.By("[2.4-01] Confirming the normal delete request was admitted while sync still held the execution lock")
	current, err := client.DescribeOperation(ctx, sync.Name)
	Expect(err).NotTo(HaveOccurred())
	Expect(current.UID).To(Equal(sync.UID))
	Expect(current.Status.Phase).To(Equal(operations.OperationRunning))
	clusterList, err := client.DescribeCluster(ctx, target.Name)
	Expect(err).NotTo(HaveOccurred())
	Expect(clusterList.Items).To(HaveLen(1))
	Expect(clusterList.Items[0].Status.Phase).To(Equal(corev1.ClusterTerminating))
	list, err := client.ListOperations(ctx, selector)
	Expect(err).NotTo(HaveOccurred())
	for _, op := range list.Items {
		if op.Spec.Action == corev1.OperationDeleteCluster {
			Expect(op.Status.Phase).To(Equal(operations.OperationPending))
			fmt.Fprintf(ginkgo.GinkgoWriter, "deleteOperationUID=%s queuedWhileSyncOperationUID=%s\n", op.UID, sync.UID)
			return
		}
	}
	ginkgo.Fail("ordinary deletion must create a queued Operation for this Cluster UID")
}

func checkOCIDeletionRebuild(ctx context.Context, client *kc.Client, target *corev1.Cluster, nodes map[string]corev1.Node, args []string, image string, timeout *framework.TimeoutContext) {
	host := os.Getenv("KC_E2E_DELETE_SYNC_MASTER_SSH")
	runOCIHostCommand(ctx, host, "sudo -n test ! -f /etc/kubernetes/manifests/kube-apiserver.yaml && ! systemctl is-active --quiet kubelet")
	Consistently(func() bool {
		_, err := client.DescribeCluster(ctx, target.Name)
		return apierror.IsNotFound(err)
	}, 8*time.Second, time.Second).Should(BeTrue(), "the deleted cluster must not reappear before the explicit rebuild")

	runOCICommand(ctx, args...)
	list, err := client.DescribeCluster(ctx, target.Name)
	Expect(err).NotTo(HaveOccurred())
	Expect(list.Items).To(HaveLen(1))
	rebuilt := &list.Items[0]
	Expect(rebuilt.UID).NotTo(BeEmpty())
	Expect(rebuilt.UID).NotTo(Equal(target.UID))
	masters := target.Masters.GetNodeIDs()
	Expect(rebuilt.Masters.GetNodeIDs()).To(Equal(masters))
	waitForOCIOperation(ctx, client, rebuilt.UID, corev1.OperationCreateCluster, "", timeout.ClusterInstall)
	waitForOCIClusterRunning(ctx, client, rebuilt.Name, rebuilt.KubernetesVersion, timeout.ClusterInstallShort)
	k8s, config := ociKubernetesClient(ctx, client, rebuilt.Name, timeout.CommonTimeout)
	checkOCINodes(ctx, k8s, nodes, masters, rebuilt.KubernetesVersion, rebuilt.ContainerRuntime.Version, true)
	probe := startOCIWorkload(ctx, k8s, rebuilt.Name, image, rebuilt.Networking.DNSDomain, nodes, masters[0], nil, false)
	probe.check(ctx, k8s, config, "before")
	deleteOCICluster(ctx, client, rebuilt, timeout.ClusterDelete, nil)
	Expect(cluster.WaitForClusterNotFound(client, rebuilt.Name, timeout.ClusterDelete)).To(Succeed())
}
