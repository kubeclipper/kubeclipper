package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	agentoperation "github.com/kubeclipper/kubeclipper/pkg/agent/operationv2"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

const restartProbeAction = "E2ERestartProbe"

func checkOCIAgentRestart(ctx context.Context, client *kc.Client, kube *kubernetes.Clientset, config *rest.Config,
	target *corev1.Cluster, nodes map[string]corev1.Node, probe ociWorkload, _ func(func())) {
	host := os.Getenv("KC_E2E_DELETE_SYNC_MASTER_SSH")
	agent := nodes[target.Masters[0].ID]
	Expect(runOCIHostCommand(ctx, host, "hostname")).To(Equal(agent.Status.NodeInfo.Hostname))
	const unit = "kubeclipper-agent"

	ginkgo.By("Interrupting the Agent after an observable write and before the Task confirms completion")
	checkOCIRestartMarker(ctx, client, target, host, operations.OperationFailed, func(_ *operations.OperationTask) {
		before := runOCIHostCommand(ctx, host, "systemctl show -p MainPID --value "+unit)
		Expect(before).To(MatchRegexp(`^[1-9][0-9]*$`))
		Expect(runOCIHostCommand(ctx, host, "systemctl show -p KillMode --value "+unit)).To(Equal("control-group"))
		// Kill the Agent first. Restart handles its remaining process group
		// even when a short-lived shell child exits during the interruption.
		runOCIHostCommand(ctx, host, "sudo -n systemctl kill --kill-whom=main --signal=KILL "+unit)
		runOCIHostCommand(ctx, host, "sudo -n systemctl restart "+unit)
		after := runOCIHostCommand(ctx, host, "systemctl show -p MainPID --value "+unit)
		Expect(after).To(MatchRegexp(`^[1-9][0-9]*$`))
		Expect(after).NotTo(Equal(before))
	}, nil)

	ginkgo.By("Confirming the restarted Agent can complete a new Operation and the cluster remains usable")
	selector := kc.OperationListOptions{FieldSelector: "spec.targetRef.uid=" + string(target.UID)}
	next := createOCIOperation(ctx, client, copyOCIKubeconfigSync(ctx, client, selector))
	waitForOCIOperation(ctx, client, target.UID, corev1.OperationSyncKubeConfig, next.Name, time.Minute)
	probe.check(ctx, kube, config, "before")
}

func checkOCIServerRestart(ctx context.Context, client *kc.Client, kube *kubernetes.Clientset, config *rest.Config,
	target *corev1.Cluster, nodes map[string]corev1.Node, probe ociWorkload, _ func(func())) {
	host := os.Getenv("KC_E2E_DELETE_SYNC_MASTER_SSH")
	Expect(runOCIHostCommand(ctx, host, "hostname")).To(Equal(nodes[target.Masters[0].ID].Status.NodeInfo.Hostname))
	server := os.Getenv("KC_E2E_RESTART_SERVER_SSH")
	unit := os.Getenv("KC_E2E_RESTART_SERVER_UNIT")
	Expect(server).NotTo(BeEmpty(), "assign the isolated candidate Server SSH destination")
	Expect(unit).To(MatchRegexp(`^[a-zA-Z0-9_.-]+$`), "name the dedicated kc-server systemd unit")
	candidate, err := client.Version(ctx)
	Expect(err).NotTo(HaveOccurred())

	ginkgo.By("Restarting the dedicated Server during an active Agent Task")
	checkOCIRestartMarker(ctx, client, target, host, operations.OperationSucceeded, func(_ *operations.OperationTask) {
		before := runOCIHostCommand(ctx, server, "systemctl show -p MainPID --value "+unit)
		Expect(before).To(MatchRegexp(`^[1-9][0-9]*$`))
		runOCIHostCommand(ctx, server, "sudo -n systemctl restart "+unit)
		after := runOCIHostCommand(ctx, server, "systemctl show -p MainPID --value "+unit)
		Expect(after).To(MatchRegexp(`^[1-9][0-9]*$`))
		Expect(after).NotTo(Equal(before))
		Eventually(func() bool {
			call, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			live, err := client.Version(call)
			return err == nil && live.GitCommit == candidate.GitCommit
		}, 30*time.Second, time.Second).Should(BeTrue(), "the same candidate revision should answer after restart")
	}, nil)
	probe.check(ctx, kube, config, "before")
}

func checkOCIRestartMarker(ctx context.Context, client *kc.Client, target *corev1.Cluster, host string, phase operations.OperationPhase, beforeRelease, afterTerminal func(*operations.OperationTask)) {
	dir := runOCIHostCommand(ctx, host, "sudo -n mktemp -d /var/tmp/kc-oci-restart.XXXXXXXX")
	Expect(dir).To(MatchRegexp(`^/var/tmp/kc-oci-restart\.[a-zA-Z0-9]+$`))
	marker, release := dir+"/writes", dir+"/release"
	defer runOCIHostCommand(context.Background(), host, "if sudo -n test -d "+dir+"; then sudo -n touch "+release+"; fi")

	selector := kc.OperationListOptions{FieldSelector: "spec.targetRef.uid=" + string(target.UID)}
	op := copyOCIKubeconfigSync(ctx, client, selector)
	op.Spec.Action = restartProbeAction
	op.Labels[common.LabelOperationAction] = restartProbeAction
	op.Spec.Timeout.Duration = 3 * time.Minute
	Expect(op.Spec.Steps).To(HaveLen(1))
	step := &op.Spec.Steps[0]
	step.RetryLimit = 0
	var payload agentoperation.CommandStepPayload
	Expect(json.Unmarshal(step.Payload.Raw, &payload)).To(Succeed())
	payload.Step.BeforeRunCommands = nil
	payload.Step.AfterRunCommands = nil
	payload.Step.Timeout.Duration = 2 * time.Minute
	payload.Step.Commands = []corev1.Command{{
		Type: corev1.CommandShell,
		ShellCommand: []string{"/bin/bash", "-ec",
			"echo executed >>" + marker + "; while test ! -e " + release + "; do sleep 1; done"},
	}}
	wire, err := json.Marshal(payload)
	Expect(err).NotTo(HaveOccurred())
	step.Payload.Raw = wire
	started := createOCIOperation(ctx, client, op)
	var startedTask operations.OperationTask
	Eventually(func() bool {
		tasks, err := client.ListOperationTasks(ctx, string(started.UID))
		if err != nil || len(tasks.Items) != 1 || tasks.Items[0].Status.Phase != operations.TaskRunning {
			return false
		}
		startedTask = tasks.Items[0]
		return true
	}, 30*time.Second, time.Second).Should(BeTrue(), "the actual Agent should enter the Running phase")
	Eventually(func() bool {
		return runOCIHostCommand(ctx, host, "sudo -n sh -c 'if test -s "+marker+"; then echo written; fi'") == "written"
	}, 20*time.Second, time.Second).Should(BeTrue(), "the command must have performed its observable write before the restart")

	beforeRelease(&startedTask)
	runOCIHostCommand(ctx, host, "sudo -n touch "+release)
	finished := waitForOCIOperationTerminal(ctx, client, target.UID, restartProbeAction, started.Name, 2*time.Minute)
	Expect(finished.UID).To(Equal(started.UID))
	tasks, err := client.ListOperationTasks(ctx, string(started.UID))
	Expect(err).NotTo(HaveOccurred())
	Expect(tasks.Items).To(HaveLen(1))
	Expect(tasks.Items[0].UID).To(Equal(startedTask.UID))
	if afterTerminal != nil {
		afterTerminal(&tasks.Items[0])
	}
	writes := runOCIHostCommand(ctx, host, "sudo -n wc -l "+marker)
	Expect(strings.Fields(writes)).To(Equal([]string{"1", marker}), "the side effect must happen exactly once")
	Expect(finished.Status.Phase).To(Equal(phase))
	if phase == operations.OperationFailed {
		result := tasks.Items[0].Status.Result
		Expect(tasks.Items[0].Status.Phase).To(Equal(operations.TaskFailed))
		Expect(result).NotTo(BeNil())
		Expect(strings.ToLower(result.Message)).To(MatchRegexp(`unknown|cannot confirm|could not be confirmed`), "the outcome must be explicitly unknown")
	}
	runOCIHostCommand(ctx, host, "sudo -n rm -rf -- "+dir)
	fmt.Fprintf(ginkgo.GinkgoWriter, "verified restartedOperationUID=%s taskUID=%s writes=1 phase=%s\n", started.UID, startedTask.UID, phase)
}
