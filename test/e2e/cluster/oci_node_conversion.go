package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/kubeclipper/kubeclipper/pkg/clusteroperation"
	apierrors "github.com/kubeclipper/kubeclipper/pkg/errors"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/test/framework"
)

func checkOCINodeConversion(ctx context.Context, client *kc.Client, kube *kubernetes.Clientset, config *rest.Config,
	target *corev1.Cluster, nodes map[string]corev1.Node, probe ociWorkload, _ func(func())) {
	master, stable, convert := target.Masters[0].ID, target.Workers[0].ID, target.Workers[1].ID
	hosts := strings.Fields(os.Getenv("KC_E2E_CONVERT_NODE_SSH"))
	for i, id := range []string{master, stable, convert} {
		Expect(runOCIHostCommand(ctx, hosts[i], "hostname")).To(Equal(nodes[id].Status.NodeInfo.Hostname))
	}
	primaryIP := nodes[master].Status.NodeIpv4DefaultIP
	convertedIP := nodes[convert].Status.NodeIpv4DefaultIP
	Expect(net.ParseIP(primaryIP).To4()).NotTo(BeNil())
	Expect(net.ParseIP(convertedIP).To4()).NotTo(BeNil())
	Expect(primaryIP).NotTo(Equal(convertedIP))
	Expect(net.ParseIP(target.Networking.WorkerNodeVip).To4()).NotTo(BeNil())

	timeout := framework.NewTimeoutContextWithDefaults()
	selector := kc.OperationListOptions{FieldSelector: "spec.targetRef.uid=" + string(target.UID)}
	conversions := func() map[types.UID]string {
		list, err := client.ListOperations(ctx, selector)
		Expect(err).NotTo(HaveOccurred())
		result := make(map[types.UID]string)
		for _, operation := range list.Items {
			if operation.Spec.Action == corev1.OperationConvertNodes {
				result[operation.UID] = operation.Name
			}
		}
		return result
	}
	run := func(role common.NodeRole) {
		before := conversions()
		output := runOCICommand(ctx, "cluster", "convert", "--cluster-name", target.Name, "--role", string(role), "--nodes", convert, "-y")
		Expect(output).To(ContainSubstring("node conversion to " + string(role) + " submitted"))
		var name string
		Eventually(func() string {
			for uid, candidate := range conversions() {
				if _, seen := before[uid]; !seen {
					return candidate
				}
			}
			return ""
		}, time.Minute, time.Second).ShouldNot(BeEmpty())
		for uid, candidate := range conversions() {
			if _, seen := before[uid]; !seen {
				Expect(name).To(BeEmpty(), "exactly one new conversion must be submitted")
				name = candidate
			}
		}
		Expect(name).NotTo(BeEmpty())
		operation := waitForOCIOperation(ctx, client, target.UID, corev1.OperationConvertNodes, name, timeout.ClusterInstall)
		tasks, err := client.ListOperationTasks(ctx, string(operation.UID))
		Expect(err).NotTo(HaveOccurred())
		Expect(slices.ContainsFunc(tasks.Items, func(task operations.OperationTask) bool {
			return task.Spec.NodeRef.UID == nodes[convert].UID && task.Status.Phase == operations.TaskSucceeded
		})).To(BeTrue(), "the conversion must execute on the selected Agent")
		waitForOCIClusterRunning(ctx, client, target.Name, target.KubernetesVersion, timeout.CommonTimeout)
	}
	checkTopology := func(masters, workers []string, promoted bool) {
		current, err := client.DescribeCluster(ctx, target.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(current.Items).To(HaveLen(1))
		Expect(current.Items[0].UID).To(Equal(target.UID))
		Expect(current.Items[0].Masters.GetNodeIDs()).To(ConsistOf(masters))
		Expect(current.Items[0].Workers.GetNodeIDs()).To(ConsistOf(workers))
		Expect(current.Items[0].Status.PackagePlan).NotTo(BeNil())
		Expect(current.Items[0].Status.PackagePlan.Raw).To(MatchJSON(target.Status.PackagePlan.Raw))
		checkOCINodes(ctx, kube, nodes, masters, target.KubernetesVersion, target.ContainerRuntime.Version, true)
		item, err := kube.CoreV1().Nodes().Get(ctx, nodes[convert].Status.NodeInfo.Hostname, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		hasControlPlaneTaint := false
		for _, taint := range item.Spec.Taints {
			hasControlPlaneTaint = hasControlPlaneTaint || (taint.Key == "node-role.kubernetes.io/control-plane" && taint.Effect == "NoSchedule")
		}
		Expect(hasControlPlaneTaint).To(Equal(promoted))
		agent, err := client.DescribeNode(ctx, convert)
		Expect(err).NotTo(HaveOccurred())
		Expect(agent.Items).To(HaveLen(1))
		Expect(agent.Items[0].UID).To(Equal(nodes[convert].UID), "the Agent identity is preserved")
		Expect(agent.Items[0].Labels[common.LabelClusterName]).To(Equal(target.Name))
	}
	initial := readOCIEtcdRoster(ctx, hosts[0], nodes[master].Status.NodeInfo.Hostname)
	Expect(initial).To(HaveLen(1))
	checkOCIWorkerAPIRoute(ctx, hosts[1], target.Networking.WorkerNodeVip, primaryIP)
	ginkgo.By("Promoting the second Worker and comparing its real static Pods, etcd member, and the stable Worker's VIP")
	run(common.NodeRoleMaster)
	checkTopology([]string{master, convert}, []string{stable}, true)
	checkOCIMasterStaticPods(ctx, hosts[2], true)
	joined := readOCIEtcdRoster(ctx, hosts[2], nodes[master].Status.NodeInfo.Hostname, nodes[convert].Status.NodeInfo.Hostname)
	Expect(joined).To(HaveKeyWithValue(nodes[master].Status.NodeInfo.Hostname, initial[nodes[master].Status.NodeInfo.Hostname]))
	checkOCIWorkerAPIRoute(ctx, hosts[1], target.Networking.WorkerNodeVip, primaryIP, convertedIP)
	marker, err := kube.CoreV1().ConfigMaps(probe.namespace).Get(ctx, "marker", metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	Expect(marker.Data["value"]).To(Equal("before"))

	ginkgo.By("Demoting the same node and verifying that only the original Master remains")
	run(common.NodeRoleWorker)
	checkTopology([]string{master}, []string{stable, convert}, false)
	checkOCIMasterStaticPods(ctx, hosts[2], false)
	Expect(readOCIEtcdRoster(ctx, hosts[0], nodes[master].Status.NodeInfo.Hostname)).To(Equal(initial))
	checkOCIWorkerAPIRoute(ctx, hosts[1], target.Networking.WorkerNodeVip, primaryIP)
	checkOCIWorkerAPIRoute(ctx, hosts[2], target.Networking.WorkerNodeVip, primaryIP)
	probe.check(ctx, kube, config, "before")

	ginkgo.By("Rejecting demotion of the final Master without changing the cluster or etcd roster")
	before := conversions()
	_, err = client.ConvertClusterNodes(ctx, target.Name, &clusteroperation.PatchConvertNodes{
		Role: common.NodeRoleWorker, Nodes: corev1.WorkerNodeList{{ID: master}},
	})
	Expect(apierrors.CodeForError(err)).To(Equal(int32(http.StatusBadRequest)))
	Expect(err).To(MatchError(ContainSubstring("at least one master must remain")))
	Expect(conversions()).To(Equal(before))
	checkTopology([]string{master}, []string{stable, convert}, false)
	Expect(readOCIEtcdRoster(ctx, hosts[0], nodes[master].Status.NodeInfo.Hostname)).To(Equal(initial))
}

func checkOCIMasterStaticPods(ctx context.Context, host string, present bool) {
	const manifests = "/etc/kubernetes/manifests/"
	for _, component := range []string{"etcd", "kube-apiserver", "kube-controller-manager", "kube-scheduler"} {
		running := runOCIHostCommand(ctx, host, "sudo -n crictl ps -q --name '^"+component+"$'")
		if present {
			Expect(running).NotTo(BeEmpty(), "static Pod %s on %s", component, host)
			runOCIHostCommand(ctx, host, "sudo -n test -f "+manifests+component+".yaml")
		} else {
			Expect(running).To(BeEmpty(), "static Pod %s on %s", component, host)
			runOCIHostCommand(ctx, host, "sudo -n test ! -e "+manifests+component+".yaml")
		}
	}
}

func readOCIEtcdRoster(ctx context.Context, host string, names ...string) map[string]uint64 {
	runOCIHostCommand(ctx, host, ociKubernetesEtcdctl+"endpoint health --cluster")
	var members struct {
		Members []struct {
			ID   uint64 `json:"ID"`
			Name string `json:"name"`
		} `json:"members"`
	}
	Expect(json.Unmarshal([]byte(runOCIHostCommand(ctx, host, ociKubernetesEtcdctl+"member list")), &members)).To(Succeed())
	actual := make(map[string]uint64)
	var found []string
	for _, member := range members.Members {
		Expect(member.ID).NotTo(BeZero())
		actual[member.Name] = member.ID
		found = append(found, member.Name)
	}
	Expect(found).To(ConsistOf(names))
	fmt.Fprintf(ginkgo.GinkgoWriter, "Kubernetes etcd roster through %s: %v\n", host, actual)
	return actual
}

func checkOCIWorkerAPIRoute(ctx context.Context, host, vip string, masters ...string) {
	const kubectl = "sudo -n kubectl --kubeconfig=/etc/kubernetes/kubelet.conf "
	endpoint := runOCIHostCommand(ctx, host, kubectl+"config view --minify -o jsonpath='{.clusters[0].cluster.server}'")
	parsed, err := url.Parse(endpoint)
	Expect(err).NotTo(HaveOccurred())
	Expect(parsed.Scheme).To(Equal("https"))
	Expect(parsed.Hostname()).To(MatchRegexp(`^[a-zA-Z0-9.-]+$`))
	resolved := runOCIHostCommand(ctx, host, "getent ahostsv4 "+parsed.Hostname()+" | awk 'NR==1 {print $1}'")
	rules := runOCIHostCommand(ctx, host, "sudo -n ipvsadm -Sn")
	virtual := net.JoinHostPort(vip, "6443")
	var backends []string
	installed := false
	for _, line := range strings.Split(rules, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[0] == "-A" && fields[1] == "-t" && fields[2] == virtual {
			installed = true
		}
		if len(fields) >= 5 && fields[0] == "-a" && fields[1] == "-t" && fields[2] == virtual && fields[3] == "-r" {
			backends = append(backends, fields[4])
		}
	}
	if len(masters) == 1 {
		Expect(resolved).To(Equal(masters[0]))
		Expect(installed).To(BeFalse(), "the remaining Master is the direct backend")
		Expect(backends).To(BeEmpty())
	} else {
		Expect(resolved).To(Equal(vip))
		Expect(installed).To(BeTrue())
		var expected []string
		for _, ip := range masters {
			expected = append(expected, net.JoinHostPort(ip, "6443"))
		}
		Expect(backends).To(ConsistOf(expected))
	}
	Expect(runOCIHostCommand(ctx, host, kubectl+"get --request-timeout=8s --raw=/readyz")).To(Equal("ok"))
}
