package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/types"

	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/test/framework"
	"github.com/kubeclipper/kubeclipper/test/framework/cluster"
)

func submitOCIFailedInstall(ctx context.Context, client *kc.Client, name string, args []string, timeout time.Duration) (*corev1.Cluster, *operations.Operation) {
	directory, err := os.MkdirTemp("", "oci-invalid-pki-")
	Expect(err).NotTo(HaveOccurred())
	defer os.RemoveAll(directory)
	_, certPath, keyPath := createOCIRootCA(directory, name)
	Expect(os.WriteFile(keyPath, []byte("invalid-pem-disposable-fixture\n"), 0600)).To(Succeed())

	ginkgo.By("[2.1-30] Submitting a valid create request whose CA key fails during kubeadm init")
	runOCICommand(ctx, append(slices.Clone(args), "--ca-cert", certPath, "--ca-key", keyPath)...)
	result, err := client.DescribeCluster(ctx, name)
	Expect(err).NotTo(HaveOccurred())
	Expect(result.Items).To(HaveLen(1))
	target := &result.Items[0]
	Expect(target.UID).NotTo(BeEmpty())
	op := waitForOCIOperationTerminal(ctx, client, target.UID, corev1.OperationCreateCluster, "", timeout)
	Expect(op.Status.Phase).To(Equal(operations.OperationFailed))
	Expect(op.Status.Reason).To(Equal(operations.OperationReasonStepFailed))
	return target, op
}

func checkOCIFailedInstallCleanup(ctx context.Context, client *kc.Client, name string, agent corev1.Node, args []string, timeout *framework.TimeoutContext) types.UID {
	target, op := submitOCIFailedInstall(ctx, client, name, args, timeout.ClusterInstall)

	initStepID := ociInitStepID(op)
	tasks, err := client.ListOperationTasks(ctx, string(op.UID))
	Expect(err).NotTo(HaveOccurred())
	keyError := regexp.MustCompile(`(?i)(private key|ca\.key|ca key)`)
	seenKeyError := false
	for _, task := range tasks.Items {
		if task.Spec.StepID != initStepID || task.Status.Phase != operations.TaskFailed {
			continue
		}
		Expect(task.Spec.NodeRef.UID).To(Equal(agent.UID))
		log, err := client.GetOperationTaskLog(ctx, task.Name, 0)
		Expect(err).NotTo(HaveOccurred(), "read the failed init task log via the platform API")
		seenKeyError = seenKeyError || keyError.MatchString(log.Content)
	}
	Expect(seenKeyError).To(BeTrue(), "a failed init task on the assigned Agent must report the invalid CA key")
	checkOCIFailedInstallRetry(ctx, client, op, tasks.Items, initStepID, agent, timeout.ClusterInstall)
	Eventually(func() corev1.ClusterPhase {
		current, err := client.DescribeCluster(ctx, name)
		if err != nil || len(current.Items) != 1 {
			return ""
		}
		return current.Items[0].Status.Phase
	}, timeout.CommonTimeout, 2*time.Second).Should(Equal(corev1.ClusterInstallFailed))

	ginkgo.By("[2.4-02] Deleting via the ordinary CLI, waiting for actual cleanup and release of the original Agent")
	deleteOCICluster(ctx, client, target, timeout.ClusterDelete, nil)
	Expect(cluster.WaitForClusterNotFound(client, name, timeout.ClusterDelete)).To(Succeed())
	nodes, err := client.DescribeNode(ctx, agent.Name)
	Expect(err).NotTo(HaveOccurred())
	Expect(nodes.Items).To(HaveLen(1))
	Expect(nodes.Items[0].UID).To(Equal(agent.UID))
	Expect(nodes.Items[0].Labels[common.LabelNodeRole]).To(BeEmpty())
	Expect(nodes.Items[0].Labels[common.LabelClusterName]).To(BeEmpty())
	return target.UID
}

func checkOCIInstallDiagnostics(ctx context.Context, client *kc.Client, target *corev1.Cluster, op *operations.Operation, master, worker corev1.Node) {
	ginkgo.By("[5-02] Matching the failed Master and successful Worker Tasks to their Operation and actual Agent references")
	Expect(op.Spec.TargetRef.Name).To(Equal(target.Name))
	Expect(op.Spec.TargetRef.UID).To(Equal(target.UID))
	initStepID := ociInitStepID(op)
	tasks, err := client.ListOperationTasks(ctx, string(op.UID))
	Expect(err).NotTo(HaveOccurred())
	agents := map[string]corev1.Node{master.Name: master, worker.Name: worker}
	for _, agent := range agents {
		Expect(agent.Status.Ipv4DefaultIP).NotTo(BeEmpty())
	}
	Expect(master.Status.Ipv4DefaultIP).NotTo(Equal(worker.Status.Ipv4DefaultIP))
	var failed, succeeded *operations.OperationTask
	for i := range tasks.Items {
		task := &tasks.Items[i]
		Expect(task.UID).NotTo(BeEmpty())
		Expect(task.Spec.OperationRef.Name).To(Equal(op.Name))
		Expect(task.Spec.OperationRef.UID).To(Equal(op.UID))
		Expect(agents).To(HaveKey(task.Spec.NodeRef.Name))
		agent := agents[task.Spec.NodeRef.Name]
		Expect(task.Spec.NodeRef.UID).To(Equal(agent.UID))
		Expect(task.Spec.NodeRef.IP).To(Equal(agent.Status.Ipv4DefaultIP))
		step := slices.IndexFunc(op.Spec.Steps, func(step operations.OperationStep) bool { return step.ID == task.Spec.StepID })
		Expect(step).To(BeNumerically(">=", 0))
		Expect(op.Spec.Steps[step].Targets).To(ContainElement(task.Spec.NodeRef))
		if task.Spec.StepID == initStepID && task.Spec.NodeRef.Name == master.Name && task.Status.Phase == operations.TaskFailed {
			if failed == nil || task.Spec.Attempt > failed.Spec.Attempt {
				failed = task
			}
		}
		if task.Spec.NodeRef.Name == worker.Name && task.Status.Phase == operations.TaskSucceeded {
			succeeded = task
		}
	}
	Expect(failed).NotTo(BeNil(), "initControlPlane must fail on the Master")
	Expect(succeeded).NotTo(BeNil(), "the Worker must finish at least one preparation Task")
	Expect(failed.UID).NotTo(Equal(succeeded.UID))
	keyError := `(?i)(private key|ca\.key|ca key)`
	log, err := client.GetOperationTaskLog(ctx, failed.Name, 0)
	Expect(err).NotTo(HaveOccurred())
	Expect(log.Content).To(MatchRegexp(keyError))

	ginkgo.By("[5-02] Comparing kcctl operation list, describe and logs with the API evidence")
	// The CLI prints one object for a single result and an envelope otherwise.
	var listed struct {
		operations.Operation
		Items []operations.Operation `json:"items"`
	}
	Expect(json.Unmarshal([]byte(runOCICommand(ctx, "operation", "list", "--cluster", target.Name, "--output=json")), &listed)).To(Succeed())
	if listed.UID != "" {
		listed.Items = []operations.Operation{listed.Operation}
	}
	index := slices.IndexFunc(listed.Items, func(item operations.Operation) bool { return item.UID == op.UID })
	Expect(index).To(BeNumerically(">=", 0), "kcctl list must include the failed operation")
	Expect(listed.Items[index].Status.Phase).To(Equal(operations.OperationFailed))
	detail := runOCICommand(ctx, "operation", "describe", op.Name)
	Expect(detail).To(ContainSubstring(initStepID))
	Expect(detail).To(ContainSubstring(fmt.Sprintf("Failed %s (%s)", master.Name, master.UID)))
	Expect(detail).To(ContainSubstring(fmt.Sprintf("Succeeded %s (%s)", worker.Name, worker.UID)))
	logs := runOCICommand(ctx, "operation", "logs", op.Name, "--max-length=0")
	heading := func(task *operations.OperationTask) string {
		return fmt.Sprintf("Step: %s Node: %s Attempt: %d [%s]", task.Spec.StepID, task.Spec.NodeRef.Name, task.Spec.Attempt, task.Status.Phase)
	}
	Expect(logs).To(ContainSubstring(heading(succeeded)))
	_, failedBlock, found := strings.Cut(logs, heading(failed))
	Expect(found).To(BeTrue(), "kcctl logs must identify the failed attempt")
	failedBlock, _, _ = strings.Cut(failedBlock, "\n─────")
	Expect(failedBlock).To(MatchRegexp(keyError))
}

func checkOCIFailedInstallRetry(ctx context.Context, client *kc.Client, op *operations.Operation, tasks []operations.OperationTask, initStepID string, agent corev1.Node, timeout time.Duration) {
	ginkgo.By("[5-07] Checking automatic attempts and retrying the failed Operation through kcctl")
	succeededSteps := make(map[string]types.UID)
	var automaticAttempts []int32
	for _, task := range tasks {
		Expect(task.Spec.NodeRef.UID).To(Equal(agent.UID))
		Expect(task.Spec.RetryGeneration).To(Equal(op.Spec.RetryGeneration))
		if task.Status.Phase == operations.TaskSucceeded {
			succeededSteps[task.Spec.StepID] = task.UID
		}
		if task.Spec.StepID == initStepID && task.Status.Phase == operations.TaskFailed {
			automaticAttempts = append(automaticAttempts, task.Spec.Attempt)
		}
	}
	Expect(succeededSteps).NotTo(BeEmpty())
	Expect(automaticAttempts).To(ConsistOf(int32(0), int32(1)))

	Expect(runOCICommand(ctx, "operation", "retry", op.Name)).To(ContainSubstring("retry requested"))
	generation := op.Spec.RetryGeneration + 1
	Eventually(func() error {
		current, err := client.DescribeOperation(ctx, op.Name)
		if err != nil {
			return err
		}
		if current.UID != op.UID || current.Spec.RetryGeneration != generation ||
			current.Status.ObservedRetryGeneration != generation || current.Status.Phase != operations.OperationFailed {
			return fmt.Errorf("operation %s returned UID %s, retry generation %d, observed generation %d, phase %s",
				op.Name, current.UID, current.Spec.RetryGeneration, current.Status.ObservedRetryGeneration, current.Status.Phase)
		}
		return nil
	}, timeout, 2*time.Second).Should(Succeed())

	latest, err := client.ListOperationTasks(ctx, string(op.UID))
	Expect(err).NotTo(HaveOccurred())
	var retriedAttempts []int32
	preserved := make(map[string]types.UID)
	for _, task := range latest.Items {
		Expect(task.Spec.OperationRef.UID).To(Equal(op.UID))
		Expect(task.Spec.NodeRef.UID).To(Equal(agent.UID))
		if previous, found := succeededSteps[task.Spec.StepID]; found {
			Expect(task.UID).To(Equal(previous), "completed step %s must retain its original Task", task.Spec.StepID)
			Expect(task.Spec.RetryGeneration).To(Equal(op.Spec.RetryGeneration))
			preserved[task.Spec.StepID] = task.UID
		}
		if task.Spec.RetryGeneration == generation {
			Expect(task.Spec.StepID).To(Equal(initStepID))
			Expect(task.Status.Phase).To(Equal(operations.TaskFailed))
			retriedAttempts = append(retriedAttempts, task.Spec.Attempt)
		}
	}
	Expect(preserved).To(Equal(succeededSteps))
	Expect(retriedAttempts).To(Equal([]int32{2}), "manual replay must advance the failed step attempt")
}

func ociInitStepID(op *operations.Operation) string {
	for _, step := range op.Spec.Steps {
		var payload struct {
			Step struct {
				Name string `json:"name"`
			} `json:"step"`
		}
		Expect(json.Unmarshal(step.Payload.Raw, &payload)).To(Succeed())
		if payload.Step.Name == "initControlPlane" {
			return step.ID
		}
	}
	ginkgo.Fail("expected a control-plane init step in the accepted operation")
	return ""
}

func checkOCIInstallCancellation(ctx context.Context, client *kc.Client, target *corev1.Cluster, timeout *framework.TimeoutContext) {
	ginkgo.By("[5-06] Cancelling the current CreateCluster while the Agent has an in-flight Task")
	var running *operations.Operation
	Eventually(func() error {
		result, err := client.ListOperations(ctx, kc.OperationListOptions{FieldSelector: "spec.targetRef.uid=" + string(target.UID)})
		if err != nil {
			return err
		}
		for i := range result.Items {
			op := &result.Items[i]
			if op.Spec.Action != corev1.OperationCreateCluster || op.Status.Phase != operations.OperationRunning {
				continue
			}
			tasks, err := client.ListOperationTasks(ctx, string(op.UID))
			if err != nil {
				return err
			}
			if slices.ContainsFunc(tasks.Items, func(task operations.OperationTask) bool {
				return task.Status.Phase == operations.TaskRunning
			}) {
				running = op
				return nil
			}
		}
		return fmt.Errorf("no active installation Task for cluster UID %s", target.UID)
	}, timeout.CommonTimeout, 200*time.Millisecond).Should(Succeed())

	initStepID := ociInitStepID(running)
	Expect(runOCICommand(ctx, "operation", "cancel", running.Name)).To(ContainSubstring("cancellation requested"))
	finished := waitForOCIOperationTerminal(ctx, client, target.UID, corev1.OperationCreateCluster, running.Name, timeout.ClusterInstall)
	Expect(finished.UID).To(Equal(running.UID))
	Expect(finished.Status.Phase).To(Equal(operations.OperationCancelled))
	Expect(finished.Status.Reason).To(Equal(operations.OperationReasonCancelledByRequest))
	tasks, err := client.ListOperationTasks(ctx, string(running.UID))
	Expect(err).NotTo(HaveOccurred())
	for _, task := range tasks.Items {
		Expect(task.Spec.StepID).NotTo(Equal(initStepID), "control-plane initialization must not be dispatched after cancellation")
	}
}
