package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

func checkOCIAgentRecovery(ctx context.Context, client *kc.Client, k8s *kubernetes.Clientset, config *rest.Config,
	target *corev1.Cluster, nodes map[string]corev1.Node, probe ociWorkload, _ func(func())) {
	agent := nodes[target.Masters[0].ID]
	host := os.Getenv("KC_E2E_DELETE_SYNC_MASTER_SSH")
	Expect(runOCIHostCommand(ctx, host, "hostname")).To(Equal(agent.Status.NodeInfo.Hostname))
	runOCIHostCommand(ctx, host, "sudo -n systemctl is-active --quiet kubeclipper-agent")

	ginkgo.By("Checking the original Agent identity and live Lease before stopping its service")
	before := requireOCIAgentLease(ctx, client, agent.Name)
	Expect(before.UID).NotTo(BeEmpty())
	Expect(before.Spec.HolderIdentity).NotTo(BeNil())
	Expect(*before.Spec.HolderIdentity).To(Equal(agent.Name))
	Expect(before.Spec.LeaseDurationSeconds).NotTo(BeNil())
	Expect(*before.Spec.LeaseDurationSeconds).To(BeNumerically(">", 0))
	leaseDuration := time.Duration(*before.Spec.LeaseDurationSeconds) * time.Second
	// Start a recovery timer before stopping the dedicated Agent.
	restartAfter := leaseDuration + 2*time.Minute
	runOCIHostCommand(ctx, host, fmt.Sprintf("sudo -n systemd-run --quiet --on-active=%ds /bin/systemctl start kubeclipper-agent", int(restartAfter.Seconds())))
	defer runOCIHostCommand(context.Background(), host, "sudo -n systemctl start kubeclipper-agent")
	runOCIHostCommand(ctx, host, "sudo -n systemctl stop kubeclipper-agent")
	stopped := requireOCIAgentLease(ctx, client, agent.Name)
	Expect(stopped.UID).To(Equal(before.UID))

	selector := kc.OperationListOptions{FieldSelector: "spec.targetRef.uid=" + string(target.UID)}
	sync := copyOCIKubeconfigSync(ctx, client, selector)
	sync.Spec.Timeout.Duration = restartAfter + 2*time.Minute
	op := createOCIOperation(ctx, client, sync)
	waitForOCIPendingTask(ctx, client, op)
	pending, err := client.ListOperationTasks(ctx, string(op.UID))
	Expect(err).NotTo(HaveOccurred())
	Expect(pending.Items).To(HaveLen(1))
	Expect(pending.Items[0].UID).NotTo(BeEmpty())

	ginkgo.By("Waiting for Ready to become Unknown while the Lease and its assigned Task stay unchanged")
	waitForOCIAgentReadiness(ctx, client, agent, corev1.ConditionUnknown, "NodeStatusUnknown", leaseDuration+45*time.Second)
	expired := requireOCIAgentLease(ctx, client, agent.Name)
	Expect(expired.UID).To(Equal(stopped.UID))
	Expect(expired.Spec.RenewTime.Time).To(Equal(stopped.Spec.RenewTime.Time))
	waitForOCIPendingTask(ctx, client, op)

	ginkgo.By("Starting the original Agent and checking that the same pending Task succeeds after it renews")
	runOCIHostCommand(ctx, host, "sudo -n systemctl start kubeclipper-agent")
	waitForOCIAgentReadiness(ctx, client, agent, corev1.ConditionTrue, "AgentReady", 90*time.Second)
	Eventually(func() bool {
		l := requireOCIAgentLease(ctx, client, agent.Name)
		Expect(l.UID).To(Equal(before.UID))
		Expect(l.Spec.HolderIdentity).To(Equal(before.Spec.HolderIdentity))
		return l.Spec.RenewTime.Time.After(stopped.Spec.RenewTime.Time)
	}, 90*time.Second, time.Second).Should(BeTrue(), "the original Lease must renew")
	finished := waitForOCIOperation(ctx, client, target.UID, corev1.OperationSyncKubeConfig, op.Name, 90*time.Second)
	Expect(finished.UID).To(Equal(op.UID))
	tasks, err := client.ListOperationTasks(ctx, string(op.UID))
	Expect(err).NotTo(HaveOccurred())
	Expect(tasks.Items).To(HaveLen(1))
	Expect(tasks.Items[0].UID).To(Equal(pending.Items[0].UID))
	Expect(tasks.Items[0].Status.Phase).To(Equal(operations.TaskSucceeded))
	probe.check(ctx, k8s, config, "before")
	fmt.Fprintf(ginkgo.GinkgoWriter, "verified leaseUID=%s resumedOperationUID=%s taskUID=%s\n", before.UID, op.UID, tasks.Items[0].UID)
}

func requireOCIAgentLease(ctx context.Context, client *kc.Client, agent string) coordinationv1.Lease {
	endpoint := client.Scheme() + "://" + client.Host() + "/api/core.kubeclipper.io/v1/leases/" + url.PathEscape(agent) + "?namespace=node-lease"
	call, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(call, http.MethodGet, endpoint, nil)
	Expect(err).NotTo(HaveOccurred())
	req.Header.Set("Authorization", "Bearer "+client.Token())
	resp, err := client.HTTPClient().Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	Expect(resp.StatusCode).To(Equal(http.StatusOK))
	var lease coordinationv1.Lease
	Expect(json.NewDecoder(resp.Body).Decode(&lease)).To(Succeed())
	Expect(lease.Spec.RenewTime).NotTo(BeNil())
	return lease
}

func waitForOCIAgentReadiness(ctx context.Context, client *kc.Client, agent corev1.Node, status corev1.ConditionStatus, reason string, timeout time.Duration) {
	Eventually(func() error {
		call, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		result, err := client.DescribeNode(call, agent.Name)
		if err != nil {
			return err
		}
		if len(result.Items) != 1 || result.Items[0].UID != agent.UID {
			return fmt.Errorf("the original Agent %s must still exist", agent.Name)
		}
		for _, condition := range result.Items[0].Status.Conditions {
			if condition.Type == corev1.NodeReady {
				if condition.Status == status && condition.Reason == reason {
					return nil
				}
				return fmt.Errorf("Agent %s Ready is %s (%s), waiting for %s (%s)", agent.Name, condition.Status, condition.Reason, status, reason)
			}
		}
		return fmt.Errorf("Agent %s has no Ready condition", agent.Name)
	}, timeout, 2*time.Second).Should(Succeed())
}
