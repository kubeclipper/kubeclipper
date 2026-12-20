package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	kubev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/util/retry"

	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

func checkOCIDNSSync(ctx context.Context, client *kc.Client, k8s *kubernetes.Clientset, config *rest.Config, target *corev1.Cluster, _ map[string]corev1.Node, probe ociWorkload, _ func(func())) {
	ginkgo.By("[4-10] Synchronizing two actual domains to CoreDNS and resolving them from a Pod")
	base := client.Scheme() + "://" + client.Host() + "/api/core.kubeclipper.io/v1/domains"
	request := func(ctx context.Context, method, path string, body any, dest any) (int, error) {
		var payload []byte
		if body != nil {
			var err error
			payload, err = json.Marshal(body)
			if err != nil {
				return 0, err
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(payload))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Authorization", "Bearer "+client.Token())
		req.Header.Set("Content-Type", "application/json")
		res, err := client.HTTPClient().Do(req)
		if err != nil {
			return 0, err
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err == nil && res.StatusCode >= 200 && res.StatusCode < 300 && dest != nil {
			err = json.Unmarshal(data, dest)
		}
		return res.StatusCode, err
	}
	cmClient := k8s.CoreV1().ConfigMaps("kube-system")
	baseline, err := cmClient.Get(ctx, "coredns", metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	services := k8s.CoreV1().Services("kube-system")
	service, err := services.Get(ctx, "kube-dns", metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	versioned := func(path, version string) string { return path + "?resourceVersion=" + url.QueryEscape(version) }
	save := func(ctx context.Context, path string, method string, body any, want int) int {
		var current corev1.Domain
		status, err := request(ctx, http.MethodGet, path, nil, &current)
		Expect(err).NotTo(HaveOccurred())
		if method == http.MethodDelete && (status == http.StatusNotFound || current.Spec.DeleteRequested) {
			return status
		}
		Expect(status).To(Equal(http.StatusOK))
		status, err = request(ctx, method, versioned(path, current.ResourceVersion), body, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(status).To(Equal(want))
		return status
	}
	first := "selected." + target.Name + ".test"
	other := "control." + target.Name + ".test"
	const originalIP = "192.0.2.10"
	manual := fmt.Sprintf("    # OCI DNS acceptance fixture\n    template IN A %s {\n        match (?i)^api[.]%s[.]$\n        answer \"{{ .Name }} 30 IN A %s\"\n        fallthrough\n    }\n",
		first, strings.ReplaceAll(first, ".", "[.]"), originalIP)
	defaultHeader := ".:53 {\n"
	withManual := strings.Replace(baseline.Data["Corefile"], defaultHeader, defaultHeader+manual, 1)
	Expect(withManual).NotTo(Equal(baseline.Data["Corefile"]), "expected the kubeadm default DNS block")
	changeManual := func(ctx context.Context, apply bool) error {
		return retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current, err := cmClient.Get(ctx, "coredns", metav1.GetOptions{})
			if err != nil {
				return err
			}
			if current.UID != baseline.UID {
				return fmt.Errorf("test fixture ConfigMap was replaced")
			}
			if apply {
				if current.Data["Corefile"] != baseline.Data["Corefile"] {
					return fmt.Errorf("Corefile changed before the DNS fixture was inserted")
				}
				current.Data["Corefile"] = withManual
			} else {
				if !strings.Contains(current.Data["Corefile"], manual) {
					return nil
				}
				current.Data["Corefile"] = strings.Replace(current.Data["Corefile"], manual, "", 1)
			}
			_, err = cmClient.Update(ctx, current, metav1.UpdateOptions{})
			return err
		})
	}
	Expect(changeManual(ctx, true)).To(Succeed())
	manualBaseline, err := cmClient.Get(ctx, "coredns", metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		Expect(changeManual(cleanup, false)).To(Succeed())
	}()
	pod := probe.readyPod(ctx, k8s, "probe-0")
	resolve := func(name, family, server string) (string, error) {
		check, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		args := []string{"/bin/busybox", "nslookup", "-type=" + family, name}
		if server != "" {
			args = append(args, server)
		}
		req := k8s.CoreV1().RESTClient().Post().Namespace(probe.namespace).Resource("pods").Name(pod.Name).SubResource("exec").
			VersionedParams(&kubev1.PodExecOptions{
				Container: "echo",
				Command:   args,
				Stdout:    true,
				Stderr:    true,
			}, scheme.ParameterCodec)
		cmd, err := remotecommand.NewSPDYExecutor(config, http.MethodPost, req.URL())
		if err != nil {
			return "", err
		}
		var stdout, stderr bytes.Buffer
		err = cmd.StreamWithContext(check, remotecommand.StreamOptions{Stdout: &stdout, Stderr: &stderr})
		return stdout.String() + stderr.String(), err
	}
	corefile := func() (string, error) {
		cm, err := k8s.CoreV1().ConfigMaps("kube-system").Get(ctx, "coredns", metav1.GetOptions{})
		if err != nil {
			return "", err
		}
		return cm.Data["Corefile"], nil
	}
	checkResolves := func(name, family string, want ...string) {
		slices.Sort(want)
		Eventually(func() error {
			pods, err := k8s.CoreV1().Pods("kube-system").List(ctx, metav1.ListOptions{
				LabelSelector: labels.SelectorFromSet(service.Spec.Selector).String(),
			})
			if err != nil {
				return err
			}
			servers := []string{"", service.Spec.ClusterIP}
			for _, replica := range pods.Items {
				if replica.Status.PodIP != "" && slices.ContainsFunc(replica.Status.Conditions, func(c kubev1.PodCondition) bool {
					return c.Type == kubev1.PodReady && c.Status == kubev1.ConditionTrue
				}) {
					servers = append(servers, replica.Status.PodIP)
				}
			}
			if len(servers) < 3 {
				return fmt.Errorf("there are no Ready CoreDNS replicas")
			}
			for _, server := range servers {
				output, err := resolve(name, family, server)
				if err != nil {
					return fmt.Errorf("query %s %s via %q: %w (%s)", name, family, server, err, output)
				}
				actual := nslookupAddresses(output, family)
				if !slices.Equal(actual, want) {
					return fmt.Errorf("query %s %s via %q returned %v, expected %v (%s)", name, family, server, actual, want, output)
				}
			}
			return nil
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
	}
	firstName, otherName := "api."+first+".", "api."+other+"."
	checkResolves(firstName, "A", originalIP)
	for _, fixture := range []struct{ domain, ip string }{{first, "192.0.2.42"}, {other, "192.0.2.43"}} {
		var domain corev1.Domain
		path := "/" + fixture.domain
		status, err := request(ctx, http.MethodPost, "", map[string]string{"name": fixture.domain}, &domain)
		Expect(err).NotTo(HaveOccurred())
		Expect(status).To(Equal(http.StatusCreated))
		defer func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()
			save(cleanup, path, http.MethodDelete, nil, http.StatusAccepted)
			Eventually(func() int {
				code, _ := request(cleanup, http.MethodGet, path, nil, nil)
				return code
			}, 20*time.Second, time.Second).Should(Equal(http.StatusNotFound))
		}()
		addresses := []corev1.ParseRecord{{Type: "A", IP: fixture.ip}, {Type: "A", IP: "192.0.2.44"}, {Type: "AAAA", IP: "2001:db8::42"}}
		status, err = request(ctx, http.MethodPost, versioned(path+"/records", domain.ResourceVersion), map[string]interface{}{"host": "api", "addresses": addresses}, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(status).To(Equal(http.StatusCreated))
		beforeBind, err := cmClient.Get(ctx, "coredns", metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(beforeBind.Data["Corefile"]).NotTo(ContainSubstring("IN A " + fixture.ip))
		if fixture.domain == first {
			Expect(beforeBind.ResourceVersion).To(Equal(manualBaseline.ResourceVersion))
			Expect(beforeBind.Data["Corefile"]).To(Equal(withManual))
		}
		save(ctx, path, http.MethodPut, map[string]interface{}{"description": "", "clusterUIDs": []string{string(target.UID)}}, http.StatusOK)
	}

	Eventually(corefile, time.Minute, 2*time.Second).Should(And(ContainSubstring("template IN A "+first), ContainSubstring("template IN A "+other)))
	checkResolves(firstName, "A", "192.0.2.42", "192.0.2.44")
	checkResolves(firstName, "AAAA", "2001:db8::42")
	checkResolves(otherName, "A", "192.0.2.43", "192.0.2.44")

	var current corev1.Domain
	status, err := request(ctx, http.MethodGet, "/"+first, nil, &current)
	Expect(err).NotTo(HaveOccurred())
	Expect(status).To(Equal(http.StatusOK))
	status, err = request(ctx, http.MethodPut, versioned("/"+first+"/records/api", current.ResourceVersion),
		map[string]interface{}{"addresses": []corev1.ParseRecord{{Type: "A", IP: "192.0.2.45"}, {Type: "AAAA", IP: "2001:db8::45"}}}, nil)
	Expect(err).NotTo(HaveOccurred())
	Expect(status).To(Equal(http.StatusOK))
	checkResolves(firstName, "A", "192.0.2.45")
	checkResolves(firstName, "AAAA", "2001:db8::45")

	ginkgo.By("[4-10] Unbinding a domain removes its rules while the other continues to resolve")
	save(ctx, "/"+first, http.MethodPut, map[string]interface{}{"description": "", "clusterUIDs": []string{}}, http.StatusOK)
	Eventually(corefile, time.Minute, 2*time.Second).Should(And(Not(ContainSubstring("192.0.2.45")), ContainSubstring(manual), ContainSubstring("template IN A "+other)))
	checkResolves(firstName, "A", originalIP)
	checkResolves(otherName, "A", "192.0.2.43", "192.0.2.44")

	ginkgo.By("[4-10] Deleting the remaining domain restores the original Corefile and leaves Service ports untouched")
	save(ctx, "/"+other, http.MethodDelete, nil, http.StatusAccepted)
	Eventually(corefile, time.Minute, 2*time.Second).Should(Equal(withManual))
	Expect(changeManual(ctx, false)).To(Succeed())
	Eventually(corefile, time.Minute, 2*time.Second).Should(Equal(baseline.Data["Corefile"]))
	clusterDomain := target.Networking.DNSDomain
	if clusterDomain == "" {
		clusterDomain = "cluster.local"
	}
	kubernetesService, err := k8s.CoreV1().Services("default").Get(ctx, "kubernetes", metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	family := "A"
	if ip, err := netip.ParseAddr(kubernetesService.Spec.ClusterIP); err == nil && ip.Is6() {
		family = "AAAA"
	}
	checkResolves("kubernetes.default.svc."+strings.TrimSuffix(clusterDomain, ".")+".", family, kubernetesService.Spec.ClusterIP)
	currentService, err := services.Get(ctx, "kube-dns", metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	Expect(currentService.Spec.Ports).To(Equal(service.Spec.Ports))
}

// nslookupAddresses excludes the resolver address shown before the first name.
func nslookupAddresses(output, family string) []string {
	answers := false
	var result []string
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Name:") {
			answers = true
		}
		prefix, values, ok := strings.Cut(line, ":")
		if !answers || !ok || (prefix != "Address" && !strings.HasPrefix(prefix, "Address ")) {
			continue
		}
		values = strings.TrimSpace(values)
		address, _, _ := strings.Cut(values, " ")
		ip, err := netip.ParseAddr(address)
		if err == nil && (family == "A") == ip.Is4() {
			result = append(result, ip.String())
		}
	}
	slices.Sort(result)
	return result
}
