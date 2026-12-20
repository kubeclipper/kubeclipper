package cluster

import (
	"context"
	"net"
	"os"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	kubev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

func checkOCINodeAddressDetection(ctx context.Context, _ *kc.Client, client *kubernetes.Clientset, _ *rest.Config, target *corev1.Cluster, agents map[string]corev1.Node, _ ociWorkload, _ func(func())) {
	managementIP := os.Getenv("KC_E2E_EXPECT_MANAGEMENT_IP")
	kubernetesIP := os.Getenv("KC_E2E_EXPECT_KUBE_NODE_IP")
	Expect(net.ParseIP(managementIP).To4()).NotTo(BeNil(), "set KC_E2E_EXPECT_MANAGEMENT_IP to the fixture's management IPv4 address")
	Expect(net.ParseIP(kubernetesIP).To4()).NotTo(BeNil(), "set KC_E2E_EXPECT_KUBE_NODE_IP to the separate Kubernetes IPv4 address")
	Expect(kubernetesIP).NotTo(Equal(managementIP))

	ginkgo.By("[2.1-20] Comparing the two addresses reported by the Agent and the live kubelet")
	agent := agents[target.Masters.GetNodeIDs()[0]]
	Expect(agent.Status.Ipv4DefaultIP).To(Equal(managementIP))
	Expect(agent.Status.NodeIpv4DefaultIP).To(Equal(kubernetesIP))
	node, err := client.CoreV1().Nodes().Get(ctx, agent.Status.NodeInfo.Hostname, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	var internalIPs []string
	for _, address := range node.Status.Addresses {
		if address.Type == kubev1.NodeInternalIP {
			internalIPs = append(internalIPs, address.Address)
		}
	}
	Expect(internalIPs).To(ContainElement(kubernetesIP))
	Expect(internalIPs).NotTo(ContainElement(managementIP))
}
