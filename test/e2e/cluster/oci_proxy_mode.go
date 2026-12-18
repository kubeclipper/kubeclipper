package cluster

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/yaml"

	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

func checkOCIProxyMode(ctx context.Context, _ *kc.Client, k8s *kubernetes.Clientset, config *rest.Config,
	target *corev1.Cluster, nodes map[string]corev1.Node, probe ociWorkload, _ func(func())) {
	mode := target.Networking.ProxyMode
	ginkgo.By("[2.1-08] Checking the live kube-proxy configuration and ready replicas for " + mode)
	body, err := k8s.CoreV1().RESTClient().Get().AbsPath("/readyz").Do(ctx).Raw()
	Expect(err).NotTo(HaveOccurred())
	Expect(strings.TrimSpace(string(body))).To(Equal("ok"))
	settings, err := k8s.CoreV1().ConfigMaps("kube-system").Get(ctx, "kube-proxy", metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	var kubeProxySettings struct {
		Mode string `json:"mode"`
	}
	Expect(yaml.Unmarshal([]byte(settings.Data["config.conf"]), &kubeProxySettings)).To(Succeed())
	Expect(kubeProxySettings.Mode).To(Equal(mode))
	daemonSet, err := k8s.AppsV1().DaemonSets("kube-system").Get(ctx, "kube-proxy", metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	Expect(daemonSet.Status.NumberReady).To(Equal(int32(len(nodes))))

	service, err := k8s.CoreV1().Services(probe.namespace).Get(ctx, "echo", metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	Expect(service.Spec.Ports).To(HaveLen(1))
	port := strconv.Itoa(int(service.Spec.Ports[0].Port))
	clusterIP := net.JoinHostPort(service.Spec.ClusterIP, port)
	backend := probe.readyPod(ctx, k8s, "probe-0")
	source := probe.readyPod(ctx, k8s, "probe-1")
	Expect(backend.Spec.NodeName).To(Equal(nodes[target.Workers[0].ID].Status.NodeInfo.Hostname))
	Expect(source.Spec.NodeName).To(Equal(nodes[target.Masters[0].ID].Status.NodeInfo.Hostname))
	Expect(source.Spec.NodeName).NotTo(Equal(backend.Spec.NodeName))
	probe.http(ctx, k8s, config, source.Name, clusterIP)

	ginkgo.By("[2.1-08] Inspecting the ClusterIP rule on the Master that originates the cross-node request")
	remote := os.Getenv("KC_E2E_PROXY_MASTER_SSH")
	ssh := func(command string) ([]byte, error) {
		checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		return exec.CommandContext(checkCtx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8", "--", remote, command).CombinedOutput()
	}
	hostname, err := ssh("hostname")
	Expect(err).NotTo(HaveOccurred(), "%s", hostname)
	Expect(strings.TrimSpace(string(hostname))).To(Equal(source.Spec.NodeName))
	switch mode {
	case "ipvs":
		rules, err := ssh("sudo -n ipvsadm -Ln")
		Expect(err).NotTo(HaveOccurred(), "%s", rules)
		var matchingService, matchingBackend bool
		for _, line := range strings.Split(string(rules), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			switch fields[0] {
			case "TCP", "UDP", "SCTP", "FWM":
				matchingService = fields[0] == "TCP" && fields[1] == clusterIP
			case "->":
				matchingBackend = matchingBackend || matchingService && fields[1] == net.JoinHostPort(backend.Status.PodIP, port)
			}
		}
		Expect(matchingBackend).To(BeTrue(), "%s must route to the actual backend Pod", clusterIP)
	case "iptables":
		rules, err := ssh("sudo -n iptables-save -t nat")
		Expect(err).NotTo(HaveOccurred(), "%s", rules)
		serviceComment := fmt.Sprintf("%s/echo", probe.namespace)
		var matchingRule bool
		for _, line := range strings.Split(string(rules), "\n") {
			if strings.HasPrefix(line, "-A KUBE-SERVICES ") && strings.Contains(line, serviceComment) &&
				strings.Contains(line, "-d "+service.Spec.ClusterIP+"/32 ") && strings.Contains(line, "--dport "+port+" ") &&
				strings.Contains(line, "-j KUBE-SVC-") {
				matchingRule = true
				break
			}
		}
		Expect(matchingRule).To(BeTrue(), "KUBE-SERVICES must route %s to the generated service chain", clusterIP)
	}
	marker, err := k8s.CoreV1().ConfigMaps(probe.namespace).Get(ctx, "marker", metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	marker.Data["value"] = mode
	_, err = k8s.CoreV1().ConfigMaps(probe.namespace).Update(ctx, marker, metav1.UpdateOptions{})
	Expect(err).NotTo(HaveOccurred())
	probe.check(ctx, k8s, config, mode)
	fmt.Fprintf(ginkgo.GinkgoWriter, "proxyMode=%s source=%s service=%s backend=%s/%s\n", mode, source.Spec.NodeName, clusterIP, backend.Spec.NodeName, backend.Status.PodIP)
}
