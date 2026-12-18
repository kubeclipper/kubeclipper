package cluster

import (
	"context"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	kubeerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/kubeclipper/kubeclipper/pkg/clusteroperation"
	apierrors "github.com/kubeclipper/kubeclipper/pkg/errors"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/test/framework"
)

func checkOCIMasterScale(ctx context.Context, client *kc.Client, kube *kubernetes.Clientset, config *rest.Config,
	target *corev1.Cluster, nodes map[string]corev1.Node, probe ociWorkload, _ func(func())) {
	master, worker := target.Masters[0].ID, target.Workers[0].ID
	spares := strings.Fields(os.Getenv("KC_E2E_SPARE_MASTERS"))
	hosts := strings.Fields(os.Getenv("KC_E2E_MASTER_SCALE_SSH"))
	released := spares[1]
	for _, id := range spares {
		Expect(nodes).NotTo(HaveKey(id), "new Masters must be distinct unassigned Agents")
		result, err := client.DescribeNode(ctx, id)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Items).To(HaveLen(1))
		entry := result.Items[0]
		Expect(entry.UID).NotTo(BeEmpty())
		Expect(entry.Labels[common.LabelClusterName]).To(BeEmpty())
		Expect(entry.Labels[common.LabelNodeRole]).To(BeEmpty())
		Expect(entry.Labels[common.LabelNodeDisable]).To(BeEmpty())
		nodes[id] = entry
	}
	for i, id := range []string{master, worker, spares[0], spares[1]} {
		Expect(runOCIHostCommand(ctx, hosts[i], "hostname")).To(Equal(nodes[id].Status.NodeInfo.Hostname))
	}
	ip := func(id string) string {
		address := nodes[id].Status.NodeIpv4DefaultIP
		Expect(net.ParseIP(address).To4()).NotTo(BeNil())
		return address
	}
	hostname := func(id string) string { return nodes[id].Status.NodeInfo.Hostname }
	vip := target.Networking.WorkerNodeVip
	Expect(net.ParseIP(vip).To4()).NotTo(BeNil())
	initial := readOCIEtcdRoster(ctx, hosts[0], hostname(master))
	checkOCIWorkerAPIRoute(ctx, hosts[1], vip, ip(master))
	timeout := framework.NewTimeoutContextWithDefaults()
	patch := func(action clusteroperation.NodesPatchOperation, ids ...string) error {
		request := &clusteroperation.PatchNodes{Operation: action, Role: common.NodeRoleMaster}
		for _, id := range ids {
			request.Nodes = append(request.Nodes, corev1.WorkerNode{ID: id})
		}
		_, err := client.AddOrRemoveNode(ctx, request, target.Name)
		return err
	}
	active := maps.Clone(nodes)
	verifyCluster := func(masters []string) {
		waitForOCIClusterRunning(ctx, client, target.Name, target.KubernetesVersion, timeout.CommonTimeout)
		latest, err := client.DescribeCluster(ctx, target.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(latest.Items).To(HaveLen(1))
		Expect(latest.Items[0].UID).To(Equal(target.UID))
		Expect(latest.Items[0].Masters.GetNodeIDs()).To(ConsistOf(masters))
		Expect(latest.Items[0].Workers.GetNodeIDs()).To(Equal([]string{worker}))
		Expect(latest.Items[0].Status.PackagePlan).NotTo(BeNil())
		Expect(latest.Items[0].Status.PackagePlan.Raw).To(MatchJSON(target.Status.PackagePlan.Raw))
		checkOCINodes(ctx, kube, active, masters, target.KubernetesVersion, target.ContainerRuntime.Version, true)
	}

	ginkgo.By("[2.2-09] Joining two real Masters, reading existing data from the new API servers, and checking Worker failover backends")
	Expect(patch(clusteroperation.NodesOperationAdd, spares...)).To(Succeed())
	waitForOCIOperation(ctx, client, target.UID, corev1.OperationAddNodes, "", timeout.ClusterInstall)
	verifyCluster([]string{master, spares[0], spares[1]})
	expanded := readOCIEtcdRoster(ctx, hosts[0], hostname(master), hostname(spares[0]), hostname(spares[1]))
	Expect(expanded).To(HaveKeyWithValue(hostname(master), initial[hostname(master)]))
	for i, id := range spares {
		checkOCIMasterStaticPods(ctx, hosts[i+2], true)
		direct := rest.CopyConfig(config)
		direct.Host = "https://" + net.JoinHostPort(ip(id), "6443")
		direct.ServerName = ""
		direct.Timeout = 8 * time.Second
		api, err := kubernetes.NewForConfig(direct)
		Expect(err).NotTo(HaveOccurred())
		marker, err := api.CoreV1().ConfigMaps(probe.namespace).Get(ctx, "marker", metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(marker.Data["value"]).To(Equal("before"))
	}
	checkOCIWorkerAPIRoute(ctx, hosts[1], vip, ip(master), ip(spares[0]), ip(spares[1]))

	ginkgo.By("[2.2-10] Removing one Master and checking actual Kubernetes nodes, etcd, and the Worker API")
	Expect(patch(clusteroperation.NodesOperationRemove, released)).To(Succeed())
	waitForOCIOperation(ctx, client, target.UID, corev1.OperationRemoveNodes, "", timeout.ClusterDelete)
	delete(active, released)
	verifyCluster([]string{master, spares[0]})
	runOCIHostCommand(ctx, hosts[3], `set -eu
for unit in kubelet containerd; do
    test "$(systemctl show -p ActiveState --value "$unit")" = inactive
done
sudo -n test ! -S /run/containerd/containerd.sock
for component in etcd kube-apiserver kube-controller-manager kube-scheduler; do
    sudo -n test ! -e "/etc/kubernetes/manifests/$component.yaml"
done`)
	Eventually(func() error {
		current, err := client.DescribeNode(ctx, released)
		if err != nil {
			return err
		}
		if len(current.Items) != 1 || current.Items[0].UID != nodes[released].UID ||
			current.Items[0].Labels[common.LabelClusterName] != "" || current.Items[0].Labels[common.LabelNodeRole] != "" {
			return fmt.Errorf("the removed Agent was replaced or still belongs to the cluster")
		}
		_, err = kube.CoreV1().Nodes().Get(ctx, hostname(released), metav1.GetOptions{})
		if !kubeerrors.IsNotFound(err) {
			return fmt.Errorf("removed node is still registered, Kubernetes API result %v", err)
		}
		return nil
	}, timeout.CommonTimeout, time.Second).Should(Succeed())
	remaining := map[string]uint64{hostname(master): expanded[hostname(master)], hostname(spares[0]): expanded[hostname(spares[0])]}
	Expect(readOCIEtcdRoster(ctx, hosts[0], hostname(master), hostname(spares[0]))).To(Equal(remaining))
	checkOCIWorkerAPIRoute(ctx, hosts[1], vip, ip(master), ip(spares[0]))

	ginkgo.By("[2.2-10] Refusing ordinary removal when only one Master would remain")
	operationUIDs := func() []string {
		list, err := client.ListOperations(ctx, kc.OperationListOptions{FieldSelector: "spec.targetRef.uid=" + string(target.UID)})
		Expect(err).NotTo(HaveOccurred())
		var uids []string
		for _, operation := range list.Items {
			if operation.Spec.Action == corev1.OperationRemoveNodes {
				uids = append(uids, string(operation.UID))
			}
		}
		slices.Sort(uids)
		return uids
	}
	before := operationUIDs()
	err := patch(clusteroperation.NodesOperationRemove, spares[0])
	Expect(apierrors.CodeForError(err)).To(Equal(int32(http.StatusBadRequest)))
	Expect(err).To(MatchError(ContainSubstring("at least 2 masters must remain")))
	Expect(operationUIDs()).To(Equal(before))
	verifyCluster([]string{master, spares[0]})
	Expect(readOCIEtcdRoster(ctx, hosts[0], hostname(master), hostname(spares[0]))).To(Equal(remaining))
	checkOCIWorkerAPIRoute(ctx, hosts[1], vip, ip(master), ip(spares[0]))
	probe.check(ctx, kube, config, "before")
}
