package cluster

import (
	"context"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	kubeerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/deploy"
	"github.com/kubeclipper/kubeclipper/pkg/cli/join"
	"github.com/kubeclipper/kubeclipper/pkg/clusteroperation"
	apierror "github.com/kubeclipper/kubeclipper/pkg/errors"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
	"github.com/kubeclipper/kubeclipper/test/framework"
)

func checkOCIAgentDrain(ctx context.Context, client *kc.Client, kube *kubernetes.Clientset, config *rest.Config,
	target *corev1.Cluster, nodes map[string]corev1.Node, probe ociWorkload, _ func(func())) {
	timeout := framework.NewTimeoutContextWithDefaults()
	address := os.Getenv("KC_E2E_DRAIN_AGENT_IP")
	host := os.Getenv("KC_E2E_DRAIN_AGENT_SSH")
	Expect(net.ParseIP(address).To4()).NotTo(BeNil())
	readDeploy := func(call context.Context) *options.DeployConfig {
		deployment, err := deploy.GetDeployConfig(call, client, false)
		Expect(err).NotTo(HaveOccurred())
		return deployment
	}
	baseline := readDeploy(ctx)
	id := baseline.Agents[address].AgentID
	Expect(id).To(MatchRegexp(`^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`), "the spare Agent must be managed by this deployment")
	Expect(nodes).NotTo(HaveKey(id), "use a dedicated spare Agent outside the initial AIO cluster")
	old := waitForOCIDrainAgent(ctx, client, id)
	Expect(old.Status.Ipv4DefaultIP).To(Equal(address))
	Expect(old.Labels[common.LabelClusterName]).To(BeEmpty())
	Expect(old.Labels[common.LabelNodeRole]).To(BeEmpty())
	Expect(old.Labels[common.LabelNodeDisable]).To(BeEmpty())
	Expect(runOCIHostCommand(ctx, host, "hostname")).To(Equal(old.Status.NodeInfo.Hostname))
	Expect(baseline.ServerIPs).NotTo(BeEmpty())
	Expect(baseline.PackageRegistry).NotTo(BeEmpty())
	Expect(baseline.SSHConfig).NotTo(BeNil())
	Expect(baseline.SSHConfig.User).To(Equal("root"), "the drain CLI removes service and files as the deployment SSH user")
	Expect(baseline.SSHConfig.PkFile).To(BeAnExistingFile())
	Expect(baseline.SSHConfig.PkPassword == "").To(BeTrue(), "use the test deployment's unencrypted SSH fixture key")
	Expect(baseline.OpLog).NotTo(BeNil())
	Expect(baseline.OpLog.Dir).To(Equal("/var/log/kc-agent"), "use the dedicated Agent's standard log path")
	expectedOthers := maps.Clone(baseline.Agents)
	delete(expectedOthers, address)
	stillOtherAgents := func(deployment *options.DeployConfig) {
		current := maps.Clone(deployment.Agents)
		delete(current, address)
		Expect(current).To(Equal(expectedOthers))
	}

	identity := newOCIAgentIdentity(client, host)
	Expect(identity.pki).To(Equal(options.DefaultKcAgentConfigPath + "/" + options.DefaultAgentPKIPath))
	const files = "/usr/local/bin/kubeclipper-agent /usr/lib/systemd/system/kc-agent.service /etc/kubeclipper-agent/kubeclipper-agent.yaml"
	runOCIHostCommand(ctx, host, "sudo -n systemctl is-active --quiet kc-agent")
	baselineFiles := runOCIHostCommand(ctx, host, "sudo -n sha256sum -- "+files)
	oldSerial := runOCIHostCommand(ctx, host, "sudo -n openssl x509 -in "+identity.pki+"/agent.crt -noout -serial")
	oldSubject := runOCIHostCommand(ctx, host, "sudo -n openssl x509 -in "+identity.pki+"/agent.crt -noout -subject -nameopt RFC2253")
	Expect(oldSerial).To(MatchRegexp(`^serial=[0-9A-F]+$`))
	Expect(oldSubject).To(ContainSubstring("CN=system:kc-agent:" + id))
	// Keep the old test credential on the VM for the post-join authorization check.
	saved := runOCIHostCommand(ctx, host, "sudo -n mktemp -d /var/tmp/kc-e2e-drain.XXXXXXXX")
	Expect(saved).To(MatchRegexp(`^/var/tmp/kc-e2e-drain\.[a-zA-Z0-9]+$`))
	defer runOCIHostCommand(context.Background(), host, "sudo -n rm -rf -- "+saved)
	runOCIHostCommand(ctx, host, "sudo -n install -m 0600 "+identity.pki+"/ca.crt "+identity.pki+"/agent.crt "+identity.pki+"/agent.key "+saved)

	joinDir, err := os.MkdirTemp("", "kc-e2e-join-")
	Expect(err).NotTo(HaveOccurred())
	defer os.RemoveAll(joinDir)
	joinPath := filepath.Join(joinDir, "join.yaml")
	metadata := baseline.Agents[address]
	metadata.AgentID = ""
	joinConfig, err := yaml.Marshal(join.JoinConfig{
		Agents:       options.Agents{address: metadata},
		IPDetect:     baseline.IPDetect,
		NodeIPDetect: baseline.NodeIPDetect,
		SSHConfig:    &sshutils.SSH{User: "root", PkFile: baseline.SSHConfig.PkFile, Port: baseline.SSHConfig.Port},
	})
	Expect(err).NotTo(HaveOccurred())
	Expect(os.WriteFile(joinPath, joinConfig, 0600)).To(Succeed())
	rejoin := func(call context.Context) {
		output, err := runOCIDrainCLI(call, "", 5*time.Minute, "join", "--join-config", joinPath, "-y")
		Expect(err).NotTo(HaveOccurred())
		Expect(output).To(ContainSubstring("agent node join completed"))
	}
	selector := kc.OperationListOptions{FieldSelector: "spec.targetRef.uid=" + string(target.UID)}
	updateWorker := func(worker corev1.Node, change clusteroperation.NodesPatchOperation, action string, budget time.Duration) {
		before, err := client.ListOperations(ctx, selector)
		Expect(err).NotTo(HaveOccurred())
		_, err = client.AddOrRemoveNode(ctx, initPatchNode(change, worker.Name), target.Name)
		Expect(err).NotTo(HaveOccurred())
		var name string
		Eventually(func() error {
			after, err := client.ListOperations(ctx, selector)
			if err != nil {
				return err
			}
			for _, operation := range after.Items {
				if operation.Spec.Action == action && !slices.ContainsFunc(before.Items, func(prior operations.Operation) bool {
					return prior.UID == operation.UID
				}) {
					name = operation.Name
					return nil
				}
			}
			return fmt.Errorf("waiting for %s on the test Worker", action)
		}, timeout.CommonTimeout, time.Second).Should(Succeed())
		operation := waitForOCIOperation(ctx, client, target.UID, action, name, budget)
		tasks, err := client.ListOperationTasks(ctx, string(operation.UID))
		Expect(err).NotTo(HaveOccurred())
		Expect(slices.ContainsFunc(tasks.Items, func(task operations.OperationTask) bool {
			return task.Status.Phase == operations.TaskSucceeded && task.Spec.NodeRef.UID == worker.UID
		})).To(BeTrue(), "successful %s Task on Worker UID %s", action, worker.UID)
		waitForOCIClusterRunning(ctx, client, target.Name, target.KubernetesVersion, timeout.CommonTimeout)
	}
	kubernetesNode := kube.CoreV1().Nodes()
	add := func(agent corev1.Node) {
		updateWorker(agent, clusteroperation.NodesOperationAdd, corev1.OperationAddNodes, timeout.ClusterInstall)
		joined, err := kubernetesNode.Get(ctx, agent.Status.NodeInfo.Hostname, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(joined.Name).To(Equal(old.Status.NodeInfo.Hostname))
	}
	remove := func(agent corev1.Node) {
		updateWorker(agent, clusteroperation.NodesOperationRemove, corev1.OperationRemoveNodes, timeout.ClusterDelete)
		Eventually(func() bool {
			_, err := kubernetesNode.Get(ctx, agent.Status.NodeInfo.Hostname, metav1.GetOptions{})
			return kubeerrors.IsNotFound(err)
		}, timeout.CommonTimeout, time.Second).Should(BeTrue())
		Eventually(func() error {
			result, err := client.DescribeNode(ctx, agent.Name)
			if err != nil {
				return err
			}
			if len(result.Items) != 1 || result.Items[0].UID != agent.UID {
				return fmt.Errorf("waiting for the original Agent %s with UID %s", agent.Name, agent.UID)
			}
			current := result.Items[0]
			if current.Labels[common.LabelClusterName] != "" || current.Labels[common.LabelNodeRole] != "" {
				return fmt.Errorf("waiting for ownership labels to clear on Agent %s", agent.Name)
			}
			if !slices.ContainsFunc(current.Status.Conditions, func(condition corev1.NodeCondition) bool {
				return condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue
			}) {
				return fmt.Errorf("waiting for released Agent %s to become Ready", agent.Name)
			}
			return nil
		}, timeout.CommonTimeout, 2*time.Second).Should(Succeed())
	}

	ginkgo.By("Proving an occupied Worker cannot be drained and refusing the force confirmation")
	add(old)
	output, err := runOCIDrainCLI(ctx, "", time.Minute, "drain", "--agent", id)
	Expect(err).To(BeAssignableToTypeOf(&exec.ExitError{}))
	Expect(output).To(ContainSubstring("used by the cluster " + target.Name))
	output, err = runOCIDrainCLI(ctx, "no\n", time.Minute, "drain", "--agent", id, "--force")
	Expect(err).NotTo(HaveOccurred())
	Expect(output).To(ContainSubstring("Please input (yes/no)"))
	current := waitForOCIDrainAgent(ctx, client, id)
	Expect(current.UID).To(Equal(old.UID))
	Expect(current.Labels[common.LabelClusterName]).To(Equal(target.Name))
	Expect(readDeploy(ctx).Agents[address]).To(Equal(baseline.Agents[address]))
	Expect(runOCIHostCommand(ctx, host, "sudo -n sha256sum -- "+files)).To(Equal(baselineFiles))
	runOCIHostCommand(ctx, host, "sudo -n systemctl is-active --quiet kc-agent")

	ginkgo.By("Releasing the Worker, draining it through kcctl and checking the deployment record and node files")
	remove(old)
	needsJoin := false
	defer func() {
		if !needsJoin {
			return
		}
		call, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
		defer cancel()
		if !readDeploy(call).Agents.Exists(address) {
			rejoin(call)
		}
	}()
	needsJoin = true
	output, err = runOCIDrainCLI(ctx, "", time.Minute, "drain", "--agent", id, "-y")
	Expect(err).NotTo(HaveOccurred())
	Expect(output).To(ContainSubstring("agent node drain completed"))
	_, err = client.DescribeNode(ctx, id)
	Expect(apierror.IsNotFound(err)).To(BeTrue())
	deployment := readDeploy(ctx)
	Expect(deployment.Agents.Exists(address)).To(BeFalse())
	stillOtherAgents(deployment)
	runOCIHostCommand(ctx, host, "! systemctl is-active --quiet kc-agent && sudo -n test ! -e /etc/kubeclipper-agent && test ! -e /usr/lib/systemd/system/kc-agent.service && test ! -e /usr/local/bin/kubeclipper-agent")
	probe.check(ctx, kube, config, "before")

	ginkgo.By("Joining the same VM, checking its new certificate and refusing an old-identity status update")
	func() {
		unit := "oci-agent-drain-" + id
		runOCIHostCommand(ctx, host, "sudo -n systemd-run --quiet --unit="+unit+
			" --description='Unrelated test service mentioning kc-agent' /bin/sleep 360")
		defer runOCIHostCommand(context.Background(), host, "sudo -n systemctl stop "+unit+".service")
		rejoin(ctx)
	}()
	deployment = readDeploy(ctx)
	stillOtherAgents(deployment)
	newID := deployment.Agents[address].AgentID
	Expect(newID).To(MatchRegexp(`^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`))
	Expect(newID).NotTo(Equal(id))
	newNode := waitForOCIDrainAgent(ctx, client, newID)
	Expect(newNode.UID).NotTo(Equal(old.UID))
	Expect(newNode.Status.Ipv4DefaultIP).To(Equal(address))
	Expect(newNode.Status.NodeInfo.Hostname).To(Equal(old.Status.NodeInfo.Hostname))
	runOCIHostCommand(ctx, host, "sudo -n systemctl is-active --quiet kc-agent")
	serial := runOCIHostCommand(ctx, host, "sudo -n openssl x509 -in "+identity.pki+"/agent.crt -noout -serial")
	subject := runOCIHostCommand(ctx, host, "sudo -n openssl x509 -in "+identity.pki+"/agent.crt -noout -subject -nameopt RFC2253")
	Expect(serial).To(MatchRegexp(`^serial=[0-9A-F]+$`))
	Expect(serial).NotTo(Equal(oldSerial))
	Expect(subject).To(ContainSubstring("CN=system:kc-agent:" + newID))
	path := ociAgentNodesPath + "/" + newID
	oldIdentity := identity
	oldIdentity.pki = saved
	oldIdentity.request(ctx, http.MethodPut, path+"/status", newNode, nil, http.StatusForbidden)
	var observed corev1.Node
	identity.request(ctx, http.MethodGet, path, nil, &observed, http.StatusOK)
	Expect(observed.UID).To(Equal(newNode.UID))
	_, err = client.DescribeNode(ctx, id)
	Expect(apierror.IsNotFound(err)).To(BeTrue())
	needsJoin = false
	fmt.Fprintf(ginkgo.GinkgoWriter, "oldAgent=%s oldNodeUID=%s oldCert=%s newAgent=%s newNodeUID=%s newCert=%s\n", id, old.UID, oldSerial, newID, newNode.UID, serial)

	ginkgo.By("Running new Tasks on the rejoined Agent while preserving the original Master and probe workload")
	add(newNode)
	remove(newNode)
	master := nodes[target.Masters[0].ID]
	operation := createOCIOperation(ctx, client, copyOCIKubeconfigSync(ctx, client, selector))
	sync := waitForOCIOperation(ctx, client, target.UID, corev1.OperationSyncKubeConfig, operation.Name, time.Minute)
	tasks, err := client.ListOperationTasks(ctx, string(sync.UID))
	Expect(err).NotTo(HaveOccurred())
	Expect(slices.ContainsFunc(tasks.Items, func(task operations.OperationTask) bool {
		return task.Status.Phase == operations.TaskSucceeded && task.Spec.NodeRef.UID == master.UID
	})).To(BeTrue())
	probe.check(ctx, kube, config, "before")
}

func runOCIDrainCLI(ctx context.Context, input string, timeout time.Duration, args ...string) (string, error) {
	call, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	command := exec.CommandContext(call, "kcctl", args...)
	command.Stdin = strings.NewReader(input)
	output, err := command.CombinedOutput()
	return string(output), err
}

func waitForOCIDrainAgent(ctx context.Context, client *kc.Client, id string) corev1.Node {
	var node corev1.Node
	Eventually(func() error {
		result, err := client.DescribeNode(ctx, id)
		if err != nil {
			return err
		}
		if len(result.Items) != 1 || result.Items[0].UID == "" {
			return fmt.Errorf("waiting for Agent %s with its persisted UID", id)
		}
		node = result.Items[0]
		if !slices.ContainsFunc(node.Status.Conditions, func(condition corev1.NodeCondition) bool {
			return condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue
		}) {
			return fmt.Errorf("waiting for Agent %s to become Ready", id)
		}
		return nil
	}, 90*time.Second, 2*time.Second).Should(Succeed())
	return node
}
