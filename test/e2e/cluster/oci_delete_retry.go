package cluster

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"github.com/pelletier/go-toml"

	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

func retryOCIDeletion(ctx context.Context, client *kc.Client, target *corev1.Cluster, agent corev1.Node, timeout time.Duration) operations.Operation {
	host := os.Getenv("KC_E2E_DELETE_SYNC_MASTER_SSH")
	Expect(runOCIHostCommand(ctx, host, "hostname")).To(Equal(agent.Status.NodeInfo.Hostname))
	rootLine := runOCIHostCommand(ctx, host, "sudo -n grep -E '^root[[:space:]]*=' /etc/containerd/config.toml")
	config, err := toml.Load(rootLine)
	Expect(err).NotTo(HaveOccurred())
	root := config.Get("root")
	Expect(root).To(BeAssignableToTypeOf(""))
	paths := []string{root.(string), target.Etcd.DataDir, target.Kubelet.RootDir, "/etc/cni/net.d", "/var/lib/cni"}
	for _, path := range paths {
		Expect(path).To(MatchRegexp(`^(/[a-zA-Z0-9_.-]+)+$`), "expected a dedicated absolute fixture path")
	}
	runOCIHostCommand(ctx, host, "sudo -n test -d "+paths[0]+" && sudo -n test -f /etc/kubernetes/manifests/kube-apiserver.yaml")

	ginkgo.By("Pausing the dedicated Agent, submitting the ordinary deletion, and expiring its dispatched Task")
	const deleteDeadline = 2 * time.Minute
	resume := pauseOCIAgent(ctx, host, agent, deleteDeadline+time.Minute)
	defer resume()
	query := url.Values{"timeout": {strconv.Itoa(int(deleteDeadline.Seconds()))}}
	Expect(client.DeleteClusterWithQuery(ctx, target.Name, query)).To(Succeed())
	selector := kc.OperationListOptions{FieldSelector: "spec.targetRef.uid=" + string(target.UID)}
	var submitted operations.Operation
	Eventually(func() error {
		result, err := client.ListOperations(ctx, selector)
		if err != nil {
			return err
		}
		for _, op := range result.Items {
			if op.Spec.Action == corev1.OperationDeleteCluster {
				if submitted.UID != "" && submitted.UID != op.UID {
					return fmt.Errorf("more than one active deletion was admitted")
				}
				submitted = op
			}
		}
		if submitted.UID == "" {
			return fmt.Errorf("waiting for the deletion Operation")
		}
		return nil
	}, 20*time.Second, time.Second).Should(Succeed())
	Expect(submitted.Spec.Timeout.Duration).To(Equal(deleteDeadline))
	waitForOCIPendingTask(ctx, client, submitted)
	// Repeating an already admitted DELETE must not start a second uninstall.
	Expect(client.DeleteClusterWithQuery(ctx, target.Name, query)).To(Succeed())
	failed := waitForOCIOperationTerminal(ctx, client, target.UID, corev1.OperationDeleteCluster, "", deleteDeadline+20*time.Second)
	Expect(failed.UID).To(Equal(submitted.UID))
	Expect(failed.Status.Phase).To(Equal(operations.OperationTimedOut))
	Expect(failed.Status.Reason).To(Equal(operations.OperationReasonDeadlineExceeded))
	tasks, err := client.ListOperationTasks(ctx, string(failed.UID))
	Expect(err).NotTo(HaveOccurred())
	Expect(tasks.Items).To(HaveLen(1))
	Expect(tasks.Items[0].Spec.NodeRef.UID).To(Equal(agent.UID))
	Expect(tasks.Items[0].Status.StartedAt).To(BeNil())
	Expect(tasks.Items[0].Status.Phase).To(Equal(operations.TaskCancelled))
	Eventually(func() corev1.ClusterPhase {
		result, err := client.DescribeCluster(ctx, target.Name)
		if err != nil || len(result.Items) != 1 || result.Items[0].UID != target.UID {
			return ""
		}
		return result.Items[0].Status.Phase
	}, 20*time.Second, time.Second).Should(Equal(corev1.ClusterTerminateFailed))
	runOCIHostCommand(ctx, host, "sudo -n test -f /etc/kubernetes/manifests/kube-apiserver.yaml && sudo -n test -d "+paths[0])

	ginkgo.By("Resuming the Agent and retrying the same deletion Operation")
	resume()
	nextGeneration := failed.Spec.RetryGeneration + 1
	completed := watchOCIDeletion(ctx, client, target, timeout, nextGeneration, func() {
		retried, err := client.RetryOperation(ctx, failed)
		Expect(err).NotTo(HaveOccurred())
		Expect(retried.UID).To(Equal(failed.UID))
		Expect(retried.Spec.RetryGeneration).To(Equal(nextGeneration))
		expectSameOCIOperationPlan(retried, failed)
	})
	Expect(completed.UID).To(Equal(failed.UID))

	ginkgo.By("Checking the real containerd, kubelet, static manifest, etcd, CNI, and mount cleanup after retry")
	checks := []string{
		"! systemctl is-active --quiet kubelet",
		"! systemctl is-active --quiet containerd",
		"sudo -n test ! -f /etc/kubernetes/manifests/kube-apiserver.yaml",
		"sudo -n test ! -e " + paths[0],
		"sudo -n test ! -e " + paths[1],
		"sudo -n test ! -e " + paths[2],
		"sudo -n test ! -e " + paths[3],
		"sudo -n test ! -e " + paths[4],
		"! ip link show dev vxlan.calico >/dev/null 2>&1",
		fmt.Sprintf("! findmnt -rn -o TARGET | grep -F -- '%s/'", paths[2]),
	}
	runOCIHostCommand(ctx, host, strings.Join(checks, " && "))
	fmt.Fprintf(ginkgo.GinkgoWriter, "verified retryOperationUID=%s generation=%d\n", completed.UID, nextGeneration)
	return completed
}
