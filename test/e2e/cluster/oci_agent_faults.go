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

	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

type ociAgentFaultState struct {
	Dropped, Expired, Listed, Watches int
	WatchActive                       bool
}

func checkOCIAgentTransportFaults(ctx context.Context, client *kc.Client, kube *kubernetes.Clientset, config *rest.Config,
	target *corev1.Cluster, nodes map[string]corev1.Node, probe ociWorkload, _ func(func())) {
	host := os.Getenv("KC_E2E_DELETE_SYNC_MASTER_SSH")
	Expect(runOCIHostCommand(ctx, host, "hostname")).To(Equal(nodes[target.Masters[0].ID].Status.NodeInfo.Hostname))
	proxy, service, cleanup := startOCIAgentFaultProxy(ctx, host, target.Name)
	defer cleanup()

	ginkgo.By("[5-04] Interrupting a real watch, returning 410 to the next watch, and observing a relist")
	var initial ociAgentFaultState
	Eventually(func() bool {
		initial = proxy("")
		return initial.Listed > 0 && initial.WatchActive
	}, 40*time.Second, time.Second).Should(BeTrue(), "the real Agent must list and start a watch")
	proxy("expire-watch")
	Eventually(func() bool {
		resumed := proxy("")
		return resumed.Expired == initial.Expired+1 && resumed.Listed > initial.Listed &&
			resumed.Watches > initial.Watches && resumed.WatchActive
	}, time.Minute, time.Second).Should(BeTrue(), "a disconnected watch and expired resourceVersion must cause a relist and a fresh watch")
	selector := kc.OperationListOptions{FieldSelector: "spec.targetRef.uid=" + string(target.UID)}
	next := createOCIOperation(ctx, client, copyOCIKubeconfigSync(ctx, client, selector))
	waitForOCIOperation(ctx, client, target.UID, corev1.OperationSyncKubeConfig, next.Name, time.Minute)

	ginkgo.By("[5-09] Dropping only the successful response to the real terminal status write")
	dropped := proxy("").Dropped
	checkOCIRestartMarker(ctx, client, target, host, operations.OperationSucceeded, func(task *operations.OperationTask) {
		Expect(task.Name).To(MatchRegexp(`^[a-z0-9-]+$`))
		proxy("drop-task/" + task.Name)
	}, func(confirmed *operations.OperationTask) {
		Expect(proxy("").Dropped).To(Equal(dropped + 1))
		pid := runOCIHostCommand(ctx, host, "systemctl show -p MainPID --value "+service)
		runOCIHostCommand(ctx, host, "sudo -n systemctl restart "+service)
		Expect(runOCIHostCommand(ctx, host, "systemctl show -p MainPID --value "+service)).NotTo(Equal(pid))
		operationUID := string(confirmed.Spec.OperationRef.UID)
		list, err := client.ListOperationTasks(ctx, operationUID)
		Expect(err).NotTo(HaveOccurred())
		Expect(list.Items).To(HaveLen(1))
		Expect(list.Items[0].UID).To(Equal(confirmed.UID))
		Expect(list.Items[0].Status).To(Equal(confirmed.Status))
		// Run another real task after restart. The marker is counted after this
		// proves that the new worker has observed the current API state.
		followup := createOCIOperation(ctx, client, copyOCIKubeconfigSync(ctx, client, selector))
		waitForOCIOperation(ctx, client, target.UID, corev1.OperationSyncKubeConfig, followup.Name, time.Minute)
	})
	probe.check(ctx, kube, config, "before")
}

func startOCIAgentFaultProxy(ctx context.Context, host, name string) (func(string) ociAgentFaultState, string, func()) {
	binary := os.Getenv("KC_E2E_AGENT_FAULT_PROXY_BINARY")
	Expect(binary).To(MatchRegexp(`^(/[a-zA-Z0-9_.-]+)+$`), "set the fixture-host path of the compiled agentfaultproxy")
	service := os.Getenv("KC_E2E_AGENT_FAULT_SERVICE")
	if service == "" {
		service = "kc-agent"
	}
	Expect(service).To(BeElementOf("kc-agent", "kubeclipper-agent"))
	Expect(name).To(MatchRegexp(`^[a-z0-9-]+$`))
	runOCIHostCommand(ctx, host, "sudo -n test -x "+binary+" && systemctl is-active --quiet "+service)
	work := runOCIHostCommand(ctx, host, "sudo -n mktemp -d /var/tmp/kc-oci-agent-faults.XXXXXXXX")
	Expect(work).To(MatchRegexp(`^/var/tmp/kc-oci-agent-faults\.[a-zA-Z0-9]+$`))
	proxyUnit := name + "-agent-proxy"
	timerUnit := name + "-agent-proxy-rollback"
	original := "/etc/kubeclipper-agent/kubeclipper-agent.yaml"
	dropin := "/run/systemd/system/" + service + ".service.d/99-" + name + "-proxy.conf"
	rollback := "set -e; " +
		"if test -f " + dropin + "; then rm -- " + dropin + "; systemctl daemon-reload; systemctl restart " + service + "; fi; " +
		"if systemctl is-active --quiet " + proxyUnit + "; then systemctl stop " + proxyUnit + "; fi; " +
		"rm -rf -- " + work
	runOCIHostCommand(ctx, host, "sudo -n test ! -e "+dropin)
	runOCIHostCommand(ctx, host, "sudo -n systemd-run --quiet --unit="+timerUnit+" --on-active=12m /bin/sh -c '"+rollback+"'")
	cleanup := func() {
		runOCIHostCommand(context.Background(), host, "sudo -n /bin/sh -c '"+rollback+"'")
		runOCIHostCommand(context.Background(), host, "sudo -n systemctl stop "+timerUnit+".timer")
	}
	ready := false
	defer func() {
		if !ready {
			cleanup()
		}
	}()

	runOCIHostCommand(ctx, host, "sudo -n openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1"+
		" -subj /CN=oci-agent-fault-proxy -addext subjectAltName=IP:127.0.0.1 -keyout "+work+"/proxy.key -out "+work+"/proxy.crt")
	runOCIHostCommand(ctx, host, "sudo -n systemd-run --quiet --unit="+proxyUnit+" --property=RuntimeMaxSec=13m "+binary+" "+original+" "+work)
	Eventually(func() bool {
		return runOCIHostCommand(ctx, host, "if sudo -n test -s "+work+"/agent.yaml; then echo ready; fi") == "ready"
	}, 20*time.Second, time.Second).Should(BeTrue(), "the local TLS fixture must render the temporary Agent config")
	runOCIHostCommand(ctx, host, "sudo -n mkdir -p "+strings.TrimSuffix(dropin, "/99-"+name+"-proxy.conf"))
	runOCIHostCommand(ctx, host, fmt.Sprintf("printf '%%s\\n' '[Service]' 'BindReadOnlyPaths=%s/agent.yaml:%s' | sudo -n tee %s >/dev/null && sudo -n systemctl daemon-reload && sudo -n systemctl restart %s",
		work, original, dropin, service))

	poll := func(operation string) ociAgentFaultState {
		method, path := "GET", "state"
		if operation != "" {
			method, path = "POST", operation
		}
		output := runOCIHostCommand(ctx, host, "sudo -n curl -fsS --max-time 6 --unix-socket "+work+"/control.sock -X "+method+" http://localhost/"+path)
		var state ociAgentFaultState
		Expect(json.Unmarshal([]byte(output), &state)).To(Succeed())
		return state
	}
	ready = true
	return poll, service, cleanup
}
