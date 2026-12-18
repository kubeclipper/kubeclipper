package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	kubev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/cni"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

var _ = ginkgo.Describe("[Serial] OCI Calico routing modes", func() {
	for _, variant := range []struct{ label, mode string }{
		{"[OCI-CalicoBGP]", cni.CalicoNetworkBGP},
		{"[OCI-CalicoIPIP]", cni.CalicoNetworkIPIPAll},
		{"[OCI-CalicoIPIPCrossSubnet]", cni.CalicoNetworkIPIPSubnet},
		{"[OCI-CalicoVXLANCrossSubnet]", cni.CalicoNetworkVXLANSubnet},
	} {
		ginkgo.Describe(variant.label, func() {
			describeOCILifecycle(variant.label, "[2.1-19] verifies real routes and cross-node traffic in "+variant.mode,
				variant.mode, checkOCICalicoMode)
		})
	}
})

func checkOCICalicoMode(ctx context.Context, _ *kc.Client, kube *kubernetes.Clientset, config *rest.Config,
	target *corev1.Cluster, agents map[string]corev1.Node, probe ociWorkload, _ func(func())) {
	hosts := strings.Fields(os.Getenv("KC_E2E_CALICO_NODE_SSH"))
	expected := strings.Fields(os.Getenv("KC_E2E_CALICO_UNDERLAY_IPS"))
	ids := []string{target.Masters[0].ID, target.Workers[0].ID}
	mode := target.CNI.Calico.Mode
	crossSubnet := mode == cni.CalicoNetworkIPIPSubnet || mode == cni.CalicoNetworkVXLANSubnet

	ginkgo.By("Checking which underlay addresses Calico selected and where both probes are running")
	var addresses [2]net.IP
	var networks [2]*net.IPNet
	var pods [2]kubev1.Pod
	for i, id := range ids {
		agent := agents[id]
		hostname := agent.Status.NodeInfo.Hostname
		Expect(runOCIHostCommand(ctx, hosts[i], "hostname")).To(Equal(hostname))
		node, err := kube.CoreV1().Nodes().Get(ctx, hostname, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		ip, network, err := net.ParseCIDR(node.Annotations["projectcalico.org/IPv4Address"])
		Expect(err).NotTo(HaveOccurred())
		Expect(ip.To4()).NotTo(BeNil())
		Expect(ip.String()).To(Equal(expected[i]))
		addresses[i], networks[i] = ip, network
		for pod, host := range probe.hosts {
			if host == hostname {
				pods[i] = probe.readyPod(ctx, kube, pod)
				break
			}
		}
		Expect(pods[i].Spec.NodeName).To(Equal(hostname))
		Expect(net.ParseIP(pods[i].Status.PodIP).To4()).NotTo(BeNil())
		fmt.Fprintf(ginkgo.GinkgoWriter, "node=%s management=%s nodeIP=%s calico=%s pod=%s\n",
			hostname, agent.Status.Ipv4DefaultIP, agent.Status.NodeIpv4DefaultIP, node.Annotations["projectcalico.org/IPv4Address"], pods[i].Status.PodIP)
	}
	Expect(addresses[0]).NotTo(Equal(addresses[1]))
	if crossSubnet {
		Expect(networks[0].Contains(addresses[1])).To(BeFalse(), "Master and Worker must use routed underlay subnets")
		Expect(networks[1].Contains(addresses[0])).To(BeFalse(), "Worker and Master must use routed underlay subnets")
	}

	ginkgo.By("Checking the actual route to the peer node and its Pod in both directions")
	type route struct {
		Device   string `json:"dev"`
		Gateway  string `json:"gateway"`
		Protocol string `json:"protocol"`
	}
	for i, host := range hosts {
		peer := 1 - i
		peerIP := addresses[peer].String()
		podIP := pods[peer].Status.PodIP
		readRoutes := func(command string) []route {
			var result []route
			Expect(json.Unmarshal([]byte(runOCIHostCommand(ctx, host, command)), &result)).To(Succeed())
			Expect(result).NotTo(BeEmpty())
			return result
		}
		nodeRoute := readRoutes("ip -j -4 route get " + peerIP + " from " + addresses[i].String())[0]
		Expect(nodeRoute.Device).NotTo(BeEmpty())
		if crossSubnet {
			Expect(net.ParseIP(nodeRoute.Gateway).To4()).NotTo(BeNil(), "underlay traffic must use a router")
		}
		podRoute := readRoutes("ip -j -4 route get " + podIP)[0]
		switch mode {
		case cni.CalicoNetworkBGP:
			Expect(podRoute.Device).To(Equal(nodeRoute.Device))
			Expect(podRoute.Gateway).To(Equal(peerIP))
			Expect(slices.ContainsFunc(readRoutes("ip -j -4 route show match "+podIP), func(r route) bool {
				return r.Gateway == peerIP && r.Device == nodeRoute.Device && r.Protocol == "bird"
			})).To(BeTrue(), "the remote Pod route must be installed by BIRD")
		case cni.CalicoNetworkIPIPAll, cni.CalicoNetworkIPIPSubnet:
			Expect(podRoute.Device).To(Equal("tunl0"))
			Expect(podRoute.Gateway).To(Equal(peerIP))
		case cni.CalicoNetworkVXLANSubnet:
			Expect(podRoute.Device).To(Equal("vxlan.calico"))
		}
		fmt.Fprintf(ginkgo.GinkgoWriter, "mode=%s peer=%s underlayDevice=%s underlayGateway=%s pod=%s podDevice=%s podGateway=%s\n",
			mode, peerIP, nodeRoute.Device, nodeRoute.Gateway, podIP, podRoute.Device, podRoute.Gateway)
	}

	ginkgo.By("Writing and reading a mode-specific marker and probing ClusterIP, DNS, and both Pod paths")
	marker, err := kube.CoreV1().ConfigMaps(probe.namespace).Get(ctx, "marker", metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	marker.Data["value"] = mode
	_, err = kube.CoreV1().ConfigMaps(probe.namespace).Update(ctx, marker, metav1.UpdateOptions{})
	Expect(err).NotTo(HaveOccurred())
	service, err := kube.CoreV1().Services(probe.namespace).Get(ctx, "echo", metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	Expect(service.Spec.Ports).To(HaveLen(1))
	clusterIP := net.JoinHostPort(service.Spec.ClusterIP, fmt.Sprint(service.Spec.Ports[0].Port))
	for _, pod := range pods {
		probe.http(ctx, kube, config, pod.Name, clusterIP)
	}
	probe.check(ctx, kube, config, mode)
}
