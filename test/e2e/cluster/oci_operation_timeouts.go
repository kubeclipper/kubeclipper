package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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
	apierror "github.com/kubeclipper/kubeclipper/pkg/errors"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

func checkOCIOperationTimeouts(ctx context.Context, client *kc.Client, k8s *kubernetes.Clientset, config *rest.Config,
	target *corev1.Cluster, nodes map[string]corev1.Node, probe ociWorkload, _ func(func())) {
	selector := kc.OperationListOptions{FieldSelector: "spec.targetRef.uid=" + string(target.UID)}
	ginkgo.By("[5-14] Rejecting invalid delete and plugin timeouts without admitting an Operation")
	before, err := client.ListOperations(ctx, selector)
	Expect(err).NotTo(HaveOccurred())
	err = client.DeleteClusterWithQuery(ctx, target.Name, url.Values{"timeout": {"0"}})
	Expect(apierror.CodeForError(err)).To(Equal(int32(http.StatusBadRequest)))
	Expect(err.Error()).To(ContainSubstring("invalid operation timeout"))
	path := "/api/core.kubeclipper.io/v1/clusters/" + target.Name + "/plugins?timeout=0"
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, client.Scheme()+"://"+client.Host()+path, strings.NewReader("{}"))
	Expect(err).NotTo(HaveOccurred())
	req.Header.Set("Authorization", "Bearer "+client.Token())
	req.Header.Set("Content-Type", "application/json")
	response, err := client.HTTPClient().Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer response.Body.Close()
	Expect(response.StatusCode).To(Equal(http.StatusBadRequest))
	errorBody, err := io.ReadAll(io.LimitReader(response.Body, 4096))
	Expect(err).NotTo(HaveOccurred())
	Expect(string(errorBody)).To(ContainSubstring("invalid operation timeout"))
	after, err := client.ListOperations(ctx, selector)
	Expect(err).NotTo(HaveOccurred())
	Expect(after.Items).To(HaveLen(len(before.Items)))
	observed, err := client.DescribeCluster(ctx, target.Name)
	Expect(err).NotTo(HaveOccurred())
	Expect(observed.Items).To(HaveLen(1))
	Expect(observed.Items[0].UID).To(Equal(target.UID))
	Expect(observed.Items[0].Status.Phase).To(Equal(corev1.ClusterRunning))
	Expect(observed.Items[0].Addons).To(Equal(target.Addons))

	ginkgo.By("[5-14] Running the real access-capture Task with an expired Step deadline and a longer Operation deadline")
	stepTimeout := copyOCIKubeconfigSync(ctx, client, selector)
	Expect(stepTimeout.Spec.Steps).To(HaveLen(1))
	step := &stepTimeout.Spec.Steps[0]
	Expect(step.Executor).To(Equal(agentoperation.CommandStepExecutorName))
	var payload agentoperation.CommandStepPayload
	Expect(json.Unmarshal(step.Payload.Raw, &payload)).To(Succeed())
	payload.Step.Timeout.Duration = time.Nanosecond
	step.RetryLimit = 0
	step.Payload.Raw, err = json.Marshal(payload)
	Expect(err).NotTo(HaveOccurred())
	submitted := createOCIOperation(ctx, client, stepTimeout)
	completed := waitForOCIOperationTerminal(ctx, client, target.UID, corev1.OperationSyncKubeConfig, submitted.Name, time.Minute)
	Expect(completed.Status.Phase).To(Equal(operations.OperationFailed))
	Expect(completed.Status.Reason).To(Equal(operations.OperationReasonStepFailed))
	stepTasks, err := client.ListOperationTasks(ctx, string(completed.UID))
	Expect(err).NotTo(HaveOccurred())
	Expect(stepTasks.Items).To(HaveLen(1))
	stepTask := stepTasks.Items[0]
	Expect(stepTask.Status.Phase).To(Equal(operations.TaskTimedOut))
	Expect(stepTask.Status.Result).NotTo(BeNil())
	Expect(stepTask.Status.Result.Reason).To(Equal(operations.TaskReasonDeadlineExceeded))
	Expect(stepTask.Status.StartedAt).NotTo(BeNil())
	Expect(stepTask.Status.FinishedAt).NotTo(BeNil())
	Expect(stepTask.Status.FinishedAt.Time.Before(stepTask.Spec.Deadline.Time)).To(BeTrue(), "the Task must time out before its Operation deadline")

	ginkgo.By("[5-14] Pausing the Agent through the Operation deadline and checking the pending Task never starts")
	host := os.Getenv("KC_E2E_DELETE_SYNC_MASTER_SSH")
	resume := pauseOCISyncAgent(ctx, host, nodes[target.Masters[0].ID])
	defer resume()
	operationTimeout := copyOCIKubeconfigSync(ctx, client, selector)
	operationTimeout.Spec.Timeout.Duration = operations.MinOperationTimeout
	op := createOCIOperation(ctx, client, operationTimeout)
	waitForOCIPendingTask(ctx, client, op)
	expired := waitForOCIOperationTerminal(ctx, client, target.UID, corev1.OperationSyncKubeConfig, op.Name, 80*time.Second)
	Expect(expired.Status.Phase).To(Equal(operations.OperationTimedOut))
	Expect(expired.Status.Reason).To(Equal(operations.OperationReasonDeadlineExceeded))
	tasks, err := client.ListOperationTasks(ctx, string(expired.UID))
	Expect(err).NotTo(HaveOccurred())
	Expect(tasks.Items).To(HaveLen(1))
	Expect(tasks.Items[0].Status.Phase).To(Equal(operations.TaskCancelled))
	Expect(tasks.Items[0].Status.StartedAt).To(BeNil())
	Expect(tasks.Items[0].Status.Result).NotTo(BeNil())
	Expect(tasks.Items[0].Status.Result.Reason).To(Equal(operations.TaskReasonOperationDeadlineExceededBeforeStart))

	ginkgo.By("[5-14] Confirming a fresh Task on the same cluster can acquire the lock and finish")
	resume()
	followup := createOCIOperation(ctx, client, copyOCIKubeconfigSync(ctx, client, selector))
	waitForOCIOperation(ctx, client, target.UID, corev1.OperationSyncKubeConfig, followup.Name, time.Minute)
	probe.check(ctx, k8s, config, "before")
	fmt.Fprintf(ginkgo.GinkgoWriter, "stepTimeoutOperationUID=%s operationTimeoutUID=%s successfulFollowupUID=%s\n", completed.UID, expired.UID, followup.UID)
}
