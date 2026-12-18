package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	apierror "github.com/kubeclipper/kubeclipper/pkg/errors"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

const ociAgentNodesPath = "/api/core.kubeclipper.io/v1/nodes"
const ociAgentTasksPath = "/api/operations.kubeclipper.io/v1alpha1/operationtasks"

type ociAgentIdentity struct {
	host, dial, url, pki string
}

func newOCIAgentIdentity(client *kc.Client, host string) ociAgentIdentity {
	Expect(client.Scheme()).To(Equal("https"))
	address, port, err := net.SplitHostPort(client.Host())
	Expect(err).NotTo(HaveOccurred(), "use the direct HTTPS fixture endpoint with an explicit port")
	Expect(address).To(MatchRegexp(`^[a-zA-Z0-9.-]+$`))
	Expect(port).To(MatchRegexp(`^[0-9]+$`))
	pki := os.Getenv("KC_E2E_AGENT_AUTH_PKI_DIR")
	if pki == "" {
		pki = options.DefaultKcAgentConfigPath + "/" + options.DefaultAgentPKIPath
	}
	Expect(pki).To(MatchRegexp(`^(/[a-zA-Z0-9_.-]+)+$`))
	return ociAgentIdentity{
		host: host, pki: pki,
		dial: options.KCServerAltName + ":" + port + ":" + address + ":" + port,
		url:  "https://" + options.KCServerAltName + ":" + port,
	}
}

// Keep the private key on the Agent and assert on response metadata without logging raw resource bodies.
func (a ociAgentIdentity) request(ctx context.Context, method, path string, payload, result interface{}, status int) {
	call, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	Expect(path).To(MatchRegexp(`^(/[a-zA-Z0-9_.-]+)+$`))
	command := "sudo -n curl -sS --noproxy '*' --max-time 8 --connect-to " + a.dial +
		" --cacert " + a.pki + "/ca.crt --cert " + a.pki + "/agent.crt --key " + a.pki + "/agent.key" +
		" -X " + method + " --write-out '\n%{http_code}'"
	cmd := exec.CommandContext(call, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8", "--", a.host)
	if payload != nil {
		wire, err := json.Marshal(payload)
		Expect(err).NotTo(HaveOccurred())
		cmd.Stdin = bytes.NewReader(wire)
		command += " -H 'Content-Type: application/json' --data-binary @-"
	}
	cmd.Args = append(cmd.Args, command+" "+a.url+path)
	output, err := cmd.Output()
	Expect(err).NotTo(HaveOccurred(), "request %s %s from Agent on %s", method, path, a.host)
	i := bytes.LastIndexByte(output, '\n')
	Expect(i).To(BeNumerically(">=", 0))
	code, err := strconv.Atoi(strings.TrimSpace(string(output[i+1:])))
	Expect(err).NotTo(HaveOccurred())
	Expect(code).To(Equal(status), "%s %s from Agent on %s", method, path, a.host)
	if result != nil {
		Expect(json.Unmarshal(output[:i], result)).To(Succeed())
	}
}

func checkOCIAgentNodeIdentity(ctx context.Context, client *kc.Client, identities []ociAgentIdentity, agents []corev1.Node) corev1.Node {
	a, b := identities[0], identities[1]
	original := agents[0]
	for i, identity := range identities {
		Expect(runOCIHostCommand(ctx, identity.host, "hostname")).To(Equal(agents[i].Status.NodeInfo.Hostname))
		var own corev1.Node
		identity.request(ctx, http.MethodGet, ociAgentNodesPath+"/"+agents[i].Name, nil, &own, http.StatusOK)
		Expect(own.UID).To(Equal(agents[i].UID))
	}
	bPath := ociAgentNodesPath + "/" + agents[1].Name
	a.request(ctx, http.MethodGet, bPath, nil, nil, http.StatusForbidden)
	a.request(ctx, http.MethodPut, bPath+"/status", agents[1], nil, http.StatusForbidden)
	a.request(ctx, http.MethodPost, ociAgentNodesPath, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: agents[1].Name}}, nil, http.StatusForbidden)
	var stillB corev1.Node
	b.request(ctx, http.MethodGet, bPath, nil, &stillB, http.StatusOK)
	Expect(stillB.UID).To(Equal(agents[1].UID))

	ginkgo.By("Registering the idle dedicated Node with its own Agent certificate and enforcing Node status preconditions")
	unit := os.Getenv("KC_E2E_AGENT_AUTH_SERVICE")
	if unit == "" {
		unit = "kc-agent"
	}
	Expect(unit).To(BeElementOf("kc-agent", "kubeclipper-agent"))
	runOCIHostCommand(ctx, a.host, "sudo -n systemctl is-active --quiet "+unit)
	runOCIHostCommand(ctx, a.host, "sudo -n systemd-run --quiet --on-active=90s /bin/systemctl start "+unit)
	defer runOCIHostCommand(context.Background(), a.host, "sudo -n systemctl start "+unit)
	runOCIHostCommand(ctx, a.host, "sudo -n systemctl stop "+unit)
	Expect(client.DeleteNode(ctx, original.Name)).To(Succeed())
	_, err := client.DescribeNode(ctx, original.Name)
	Expect(apierror.IsNotFound(err)).To(BeTrue())

	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: original.Name, Labels: original.Labels, Annotations: original.Annotations,
	}, Status: original.Status}
	var registered corev1.Node
	a.request(ctx, http.MethodPost, ociAgentNodesPath, node, &registered, http.StatusCreated)
	Expect(registered.UID).NotTo(BeEmpty())
	Expect(registered.UID).NotTo(Equal(original.UID))
	updated := registered.DeepCopy()
	updated.Status.Conditions = append(updated.Status.Conditions, corev1.NodeCondition{
		Type: corev1.NodeConditionType("E2EIdentityFixture"), Status: corev1.ConditionTrue, Reason: "UpdatedByOwner",
	})
	self := ociAgentNodesPath + "/" + registered.Name
	var persisted corev1.Node
	a.request(ctx, http.MethodPut, self+"/status", updated, &persisted, http.StatusOK)
	Expect(persisted.Status.Conditions).To(Equal(updated.Status.Conditions))
	Expect(persisted.ResourceVersion).NotTo(Equal(registered.ResourceVersion))
	a.request(ctx, http.MethodPut, self+"/status", registered, nil, http.StatusConflict)
	wrongUID := persisted.DeepCopy()
	wrongUID.UID = original.UID
	wrongUID.Status = original.Status
	a.request(ctx, http.MethodPut, self+"/status", wrongUID, nil, http.StatusConflict)
	var current corev1.Node
	a.request(ctx, http.MethodGet, self, nil, &current, http.StatusOK)
	Expect(current.UID).To(Equal(registered.UID))
	Expect(current.Status.Conditions).To(Equal(updated.Status.Conditions))
	return current
}

func checkOCIAgentTaskIdentity(ctx context.Context, client *kc.Client, identities []ociAgentIdentity, agents []corev1.Node, installs []*operations.Operation) {
	ginkgo.By("Checking each real Agent receives only its own Tasks and can write status only on those Tasks")
	for i, identity := range identities {
		var list operations.OperationTaskList
		identity.request(ctx, http.MethodGet, ociAgentTasksPath, nil, &list, http.StatusOK)
		Expect(list.Items).NotTo(BeEmpty())
		var readiness string
		for _, step := range installs[i].Spec.Steps {
			var payload struct {
				Step struct{ Name string }
			}
			Expect(json.Unmarshal(step.Payload.Raw, &payload)).To(Succeed())
			if payload.Step.Name == "nodeReadinessPrecheck" {
				readiness = step.ID
				break
			}
		}
		Expect(readiness).NotTo(BeEmpty())
		var owned *operations.OperationTask
		for j := range list.Items {
			t := &list.Items[j]
			Expect(t.Spec.NodeRef.Name).To(Equal(agents[i].Name))
			if t.Spec.OperationRef.UID == installs[i].UID && t.Spec.StepID == readiness &&
				t.Status.Phase == operations.TaskSucceeded {
				owned = t
			}
		}
		Expect(owned).NotTo(BeNil(), "select the succeeded node readiness Task")
		Expect(owned.Spec.NodeRef.UID).To(Equal(agents[i].UID))
		path := ociAgentTasksPath + "/" + owned.Name
		identities[1-i].request(ctx, http.MethodGet, path, nil, nil, http.StatusForbidden)
		write := operations.OperationTask{
			ObjectMeta: metav1.ObjectMeta{Name: owned.Name, UID: owned.UID, ResourceVersion: owned.ResourceVersion},
			Status:     *owned.Status.DeepCopy(),
		}
		if write.Status.Result == nil {
			write.Status.Result = &operations.TaskResult{}
		}
		write.Status.Result.Message = "status updated by the assigned Agent"
		identities[1-i].request(ctx, http.MethodPut, path+"/status", write, nil, http.StatusForbidden)
		var updated operations.OperationTask
		identity.request(ctx, http.MethodPut, path+"/status", write, &updated, http.StatusOK)
		Expect(updated.Status.Result).To(Equal(write.Status.Result))
		Expect(updated.ResourceVersion).NotTo(Equal(owned.ResourceVersion))
		write.Status = *owned.Status.DeepCopy()
		identity.request(ctx, http.MethodPut, path+"/status", write, nil, http.StatusConflict)
		write.ResourceVersion = updated.ResourceVersion
		write.UID = agents[i].UID
		identity.request(ctx, http.MethodPut, path+"/status", write, nil, http.StatusConflict)
		current, err := client.ListOperationTasks(ctx, string(installs[i].UID))
		Expect(err).NotTo(HaveOccurred())
		var observed *operations.OperationTask
		for j := range current.Items {
			if current.Items[j].UID == owned.UID {
				observed = &current.Items[j]
				break
			}
		}
		Expect(observed).NotTo(BeNil())
		Expect(observed.Status.Result).To(Equal(updated.Status.Result))
	}
}
