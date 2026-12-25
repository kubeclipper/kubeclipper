package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"

	agentoperation "github.com/kubeclipper/kubeclipper/pkg/agent/operationv2"
	apierror "github.com/kubeclipper/kubeclipper/pkg/errors"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/pkg/utils/preflight"
)

func verifyOCIAdmissionPreflight(ctx context.Context, client *kc.Client, request *corev1.Cluster,
	agent corev1.Node, host string) {
	Expect(runOCIHostCommand(ctx, host, "hostname")).To(Equal(agent.Status.NodeInfo.Hostname))
	Expect(request.Name).To(MatchRegexp(`^oci-e2e-[a-f0-9-]+$`))
	baseline, err := client.PreflightCluster(ctx, request)
	Expect(err).NotTo(HaveOccurred())
	Expect(baseline.Preflight).NotTo(BeNil())
	Expect(baseline.Preflight.AllowsCreate(true)).To(BeTrue(), "use a healthy idle test host")

	ginkgo.By("Rejecting a real install before admission when the configured etcd volume is too small")
	mount := "/var/tmp/" + request.Name + "-etcd"
	request.Etcd.DataDir = mount
	func() {
		unmount := "if mountpoint -q " + mount + "; then umount -- " + mount + "; fi; if test -d " + mount + "; then rmdir -- " + mount + "; fi"
		runOCIHostCommand(ctx, host, "sudo -n mkdir -- "+mount)
		defer runOCIHostCommand(context.Background(), host, "sudo -n /bin/sh -c '"+unmount+"'")
		timer := request.Name + "-disk-restore"
		runOCIHostCommand(ctx, host, "sudo -n systemd-run --quiet --unit="+timer+" --on-active=3m /bin/sh -c '"+unmount+"'")
		defer runOCIHostCommand(context.Background(), host, "sudo -n systemctl stop "+timer+".timer")
		runOCIHostCommand(ctx, host, "sudo -n mount -t tmpfs -o size=32m tmpfs "+mount+" && mountpoint -q "+mount)
		assertOCIAdmissionRejection(ctx, client, request, agent, "disk", mount, "disk")
	}()
	runOCIHostCommand(ctx, host, "test ! -e "+mount)

	ginkgo.By("Rejecting a real install before admission when the API port is in use")
	func() {
		unit := request.Name + "-port"
		const bind = "import socket,time; s=socket.socket(); s.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1);" +
			" s.bind(('0.0.0.0',6443)); s.listen(); time.sleep(180)"
		Expect(runOCIHostCommand(ctx, host, `ss -Hln 'sport = :6443'`)).To(BeEmpty())
		runOCIHostCommand(ctx, host, fmt.Sprintf("sudo -n systemd-run --quiet --unit=%s --property=RuntimeMaxSec=180s /usr/bin/python3 -c %q", unit, bind))
		defer runOCIHostCommand(context.Background(), host, "sudo -n systemctl stop "+unit)
		Eventually(func() string {
			return runOCIHostCommand(ctx, host, `sudo -n ss -Hltnp 'sport = :6443'`)
		}, 15*time.Second, time.Second).Should(ContainSubstring("python3"))
		assertOCIAdmissionRejection(ctx, client, request, agent, "ports", "", "6443")
	}()
	Expect(runOCIHostCommand(ctx, host, `ss -Hln 'sport = :6443'`)).To(BeEmpty())

	ginkgo.By("Submitting a new installation once the node passes admission")
	preview, err := client.PreflightCluster(ctx, request)
	Expect(err).NotTo(HaveOccurred())
	_, err = client.CreateClusterWithPreflightWarnings(ctx, request, true, preview.Confirmation)
	Expect(err).NotTo(HaveOccurred())
}

func assertOCIAdmissionRejection(ctx context.Context, client *kc.Client, request *corev1.Cluster,
	agent corev1.Node, checkName, path, reason string) {
	preview, err := client.PreflightCluster(ctx, request)
	Expect(err).NotTo(HaveOccurred())
	Expect(preview.Preflight).NotTo(BeNil())
	Expect(preview.Preflight.Status).To(Equal(corev1.PreflightFailed))
	Expect(preview.Preflight.Nodes).To(HaveLen(1))
	node := preview.Preflight.Nodes[0]
	Expect(node.ID).To(Equal(agent.Name))
	Expect(node.IP).To(Equal(agent.Status.Ipv4DefaultIP))
	index := slices.IndexFunc(node.Checks, func(check corev1.PreflightCheck) bool {
		return check.Name == checkName && check.Path == path
	})
	Expect(index).To(BeNumerically(">=", 0), "expected a %s check for %q", checkName, path)
	Expect(node.Checks[index].Status).To(Equal(corev1.PreflightFailed))
	Expect(node.Checks[index].Reason).To(ContainSubstring(reason))
	_, err = client.CreateClusterWithPreflightWarnings(ctx, request, true, preview.Confirmation)
	var rejected *kc.ClusterPreflightError
	Expect(errors.As(err, &rejected)).To(BeTrue(), "expected the server's structured rejection, got %v", err)
	Expect(rejected.StatusError.Code).To(Equal(int32(http.StatusUnprocessableEntity)))
	Expect(rejected.Report.Status).To(Equal(corev1.PreflightFailed))
	Expect(rejected.Report.Nodes).To(HaveLen(1))
	Expect(rejected.Report.Nodes[0].ID).To(Equal(agent.Name))
	Expect(rejected.Report.Nodes[0].Checks).To(ContainElement(node.Checks[index]))
	Expect(rejected.Error()).To(ContainSubstring(agent.Name))
	_, err = client.DescribeCluster(ctx, request.Name)
	Expect(apierror.IsNotFound(err)).To(BeTrue())
	operations, err := client.ListOperations(ctx, kc.OperationListOptions{LabelSelector: common.LabelClusterName + "=" + request.Name})
	Expect(err).NotTo(HaveOccurred())
	Expect(operations.Items).To(BeEmpty())
}

func verifyOCIRuntimeReadiness(ctx context.Context, client *kc.Client, request *corev1.Cluster,
	agent corev1.Node, host string, installTimeout time.Duration) *operations.Operation {
	hostname := runOCIHostCommand(ctx, host, "hostname")
	Expect(hostname).To(Equal(agent.Status.NodeInfo.Hostname))
	Expect(hostname).To(MatchRegexp(`^[a-z0-9][a-z0-9.-]*$`))
	services := strings.Fields(runOCIHostCommand(ctx, host, `for name in chrony chronyd ntp ntpd systemd-timesyncd; do
  if systemctl is-active --quiet "$name"; then systemctl show -p Id --value "$name"; fi
done | sort -u`))
	Expect(services).NotTo(BeEmpty())
	for _, service := range services {
		Expect(service).To(MatchRegexp(`^(chrony|chronyd|ntp|ntpd|systemd-timesyncd)\.service$`))
	}
	serviceArgs := strings.Join(services, " ")
	const readiness = "nodeReadinessPrecheck"
	var failed *operations.Operation
	var installed corev1.Cluster
	ginkgo.By("Disabling time synchronization on the dedicated fixture and observing a real task failure")
	func() {
		runOCIHostCommand(ctx, host, "sudo -n systemd-run --quiet --on-active=3m /bin/systemctl start "+serviceArgs)
		defer runOCIHostCommand(context.Background(), host, "sudo -n systemctl start "+serviceArgs)
		runOCIHostCommand(ctx, host, "sudo -n systemctl stop "+serviceArgs)
		for _, service := range services {
			runOCIHostCommand(ctx, host, "! systemctl is-active --quiet "+service)
		}
		preview, err := client.PreflightCluster(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		created, err := client.CreateClusterWithPreflightWarnings(ctx, request, true, preview.Confirmation)
		Expect(err).NotTo(HaveOccurred())
		Expect(created.Items).To(HaveLen(1))
		installed = created.Items[0]
		failed = waitForOCIOperationTerminal(ctx, client, installed.UID, corev1.OperationCreateCluster, "", 2*time.Minute)
		assertOCIPreflightFailure(ctx, client, failed, agent, readiness, "no supported time synchronization service is running")
	}()
	for _, service := range services {
		runOCIHostCommand(ctx, host, "systemctl is-active --quiet "+service)
	}
	waitForOCIPreflightTimeSync(ctx, host)

	ginkgo.By("Retrying with an invalid kernel hostname on the same Agent")
	func() {
		runOCIHostCommand(ctx, host, "sudo -n systemd-run --quiet --on-active=3m /bin/hostname "+hostname)
		defer runOCIHostCommand(context.Background(), host, "sudo -n hostname "+hostname)
		runOCIHostCommand(ctx, host, `sudo -n /usr/bin/python3 -c 'import socket; socket.sethostname("kc_e2e_invalid")' && test "$(hostname)" = kc_e2e_invalid`)
		failed = retryOCINodePreflight(ctx, client, failed, 2*time.Minute)
		assertOCIPreflightFailure(ctx, client, failed, agent, readiness, "invalid Kubernetes node hostname: kc_e2e_invalid")
	}()
	Expect(runOCIHostCommand(ctx, host, "hostname")).To(Equal(hostname))

	ginkgo.By("Retrying the same Operation after repairing the Agent")
	completed := retryOCINodePreflight(ctx, client, failed, installTimeout)
	Expect(completed.Status.Phase).To(Equal(operations.OperationSucceeded))
	expectSameOCIOperationPlan(completed, failed)
	current, err := client.DescribeCluster(ctx, request.Name)
	Expect(err).NotTo(HaveOccurred())
	Expect(current.Items).To(HaveLen(1))
	Expect(current.Items[0].UID).To(Equal(installed.UID))
	return completed
}

func waitForOCIPreflightTimeSync(ctx context.Context, host string) {
	// Poll the same real time provider without changing the VM clock.
	command := "{ (\n" + preflight.TimeSyncCommand + "\n); } >/dev/null 2>&1 && echo synchronized || true"
	Eventually(func() string {
		return runOCIHostCommand(ctx, host, command)
	}, 2*time.Minute, 2*time.Second).Should(Equal("synchronized"))
}

func retryOCINodePreflight(ctx context.Context, client *kc.Client, previous *operations.Operation, timeout time.Duration) *operations.Operation {
	Expect(runOCICommand(ctx, "operation", "retry", previous.Name)).To(ContainSubstring("retry requested"))
	generation := previous.Spec.RetryGeneration + 1
	Eventually(func() (int64, error) {
		current, err := client.DescribeOperation(ctx, previous.Name)
		if err != nil {
			return 0, err
		}
		return current.Status.ObservedRetryGeneration, nil
	}, time.Minute, time.Second).Should(Equal(generation))
	current := waitForOCIOperationTerminal(ctx, client, previous.Spec.TargetRef.UID, corev1.OperationCreateCluster, previous.Name, timeout)
	Expect(current.UID).To(Equal(previous.UID))
	Expect(current.Spec.RetryGeneration).To(Equal(generation))
	return current
}

func assertOCIPreflightFailure(ctx context.Context, client *kc.Client, operation *operations.Operation,
	agent corev1.Node, step, message string) {
	Expect(operation.Status.Phase).To(Equal(operations.OperationFailed))
	Expect(operation.Status.Reason).To(Equal(operations.OperationReasonStepFailed))
	tasks, err := client.ListOperationTasks(ctx, string(operation.UID))
	Expect(err).NotTo(HaveOccurred())
	found := false
	for _, task := range tasks.Items {
		if task.Spec.RetryGeneration != operation.Spec.RetryGeneration || task.Status.Phase != operations.TaskFailed {
			continue
		}
		Expect(task.Spec.NodeRef.UID).To(Equal(agent.UID))
		Expect(task.Spec.OperationRef.UID).To(Equal(operation.UID))
		var payload agentoperation.CommandStepPayload
		Expect(json.Unmarshal(task.Spec.Payload.Raw, &payload)).To(Succeed())
		Expect(payload.Step.Name).To(Equal(step))
		log, err := client.GetOperationTaskLog(ctx, task.Name, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(log.Content).To(ContainSubstring(message))
		found = true
	}
	Expect(found).To(BeTrue(), "expected a recorded failure for %s on %s in retry generation %d", step, agent.Name, operation.Spec.RetryGeneration)
}
