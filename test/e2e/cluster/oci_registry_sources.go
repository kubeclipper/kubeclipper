package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/crane"
	containerv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	kubev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/kubeclipper/kubeclipper/pkg/constatns"
	delivery "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	apierror "github.com/kubeclipper/kubeclipper/pkg/errors"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

type ociRegistrySources struct {
	names    [2]string
	mirrors  [2]corev1.RegistrySpec
	hostSSH  []string
	packages string
	cache    string
	restore  func()
}

// configureOCIRegistrySources runs exclusively against the disposable platform.
func configureOCIRegistrySources(ctx context.Context, client *kc.Client, requests []*corev1.Cluster) ociRegistrySources {
	Expect(os.Getenv("KC_E2E_DISPOSABLE_PLATFORM")).To(Equal("1"), "this scenario creates disposable clusters")
	sources := ociRegistrySources{
		names:    [2]string{os.Getenv("KC_E2E_DEFAULT_IMAGE_REGISTRY"), os.Getenv("KC_E2E_IMAGE_REGISTRY")},
		hostSSH:  strings.Fields(os.Getenv("KC_E2E_REGISTRY_NODE_SSH")),
		packages: os.Getenv("KC_E2E_PACKAGE_REGISTRY_PREFIX"),
		cache:    os.Getenv("KC_E2E_REGISTRY_PACKAGE_CACHE"),
	}
	Expect(sources.hostSSH).To(HaveLen(2))
	Expect(sources.packages).To(MatchRegexp(`^[a-zA-Z0-9.-]+(:[0-9]+)?(/[a-zA-Z0-9._-]+)*$`))
	if sources.cache == "" {
		sources.cache = "/var/lib/kubeclipper/cache"
	}
	Expect(sources.cache).To(MatchRegexp(`^(/[a-zA-Z0-9_.-]+)+$`))
	Expect(sources.names[0]).NotTo(Equal(sources.names[1]))
	for i, ref := range sources.names {
		Expect(ref).NotTo(BeEmpty())
		registries, err := client.DescribeRegistries(ctx, ref)
		Expect(err).NotTo(HaveOccurred())
		Expect(registries.Items).To(HaveLen(1))
		sources.mirrors[i] = registries.Items[0].RegistrySpec
		Expect(sources.mirrors[i].ImageRepository()).NotTo(Equal(sources.packages))
	}
	Expect(sources.mirrors[0].ImageRepository()).NotTo(Equal(sources.mirrors[1].ImageRepository()))

	Expect(sources.names[0]).To(Equal(constatns.DefaultImageRegistryName))
	ginkgo.By("Using the platform default Registry and rejecting an invalid explicit Registry")
	requests[0].ImageRegistry = ""
	invalid := requests[0].DeepCopy()
	invalid.ImageRegistry = requests[0].Name + "-absent"
	status, reason := registrySourceRequest(ctx, client, "POST", "/clusters", invalid)
	Expect(status).To(Equal(http.StatusBadRequest))
	Expect(reason).To(ContainSubstring(invalid.ImageRegistry))
	_, err := client.DescribeCluster(ctx, requests[0].Name)
	Expect(apierror.IsNotFound(err)).To(BeTrue(), "rejected requests must not create a cluster")
	requests[1].ImageRegistry = sources.names[1]
	sources.restore = func() {}
	return sources
}

func registrySourceRequest(ctx context.Context, client *kc.Client, method, endpoint string, payload interface{}) (int, string) {
	body, err := json.Marshal(payload)
	Expect(err).NotTo(HaveOccurred())
	call, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	url := client.Scheme() + "://" + client.Host() + "/api/core.kubeclipper.io/v1" + endpoint
	req, err := http.NewRequestWithContext(call, method, url, bytes.NewReader(body))
	Expect(err).NotTo(HaveOccurred())
	req.Header.Set("Authorization", "Bearer "+client.Token())
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.HTTPClient().Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	message, err := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	Expect(err).NotTo(HaveOccurred())
	return resp.StatusCode, string(message)
}

func (sources ociRegistrySources) check(ctx context.Context, client *kc.Client, kube *kubernetes.Clientset,
	target *corev1.Cluster, agent corev1.Node, index int) {
	Expect(target.ImageRegistry).To(Equal(sources.names[index]))
	host := sources.hostSSH[index]
	Expect(runOCIHostCommand(ctx, host, "hostname")).To(Equal(agent.Status.NodeInfo.Hostname))
	plan, err := delivery.DecodeResolvedArtifactPlan(target.Status.PackagePlan)
	Expect(err).NotTo(HaveOccurred())
	Expect(plan).NotTo(BeNil())
	ginkgo.By("Checking the package plan and cached bytes from the dedicated Package Registry")
	for _, component := range plan.Components {
		Expect(component.Transport.Ref).To(HavePrefix(sources.packages + "/"))
		Expect(component.Transport.Digest).To(MatchRegexp(`^sha256:[0-9a-f]{64}$`))
		hex := strings.TrimPrefix(component.Transport.Digest, "sha256:")
		result := runOCIHostCommand(ctx, host, "sudo -n sha256sum -- "+sources.cache+"/content/blobs/sha256/"+hex)
		fields := strings.Fields(result)
		Expect(fields).To(HaveLen(2))
		Expect(fields[0]).To(Equal(hex), "Agent cached the planned package bytes for %s", component.Slot)
	}

	ginkgo.By("Comparing the running API server, Calico and pause images to the selected mirror")
	mirror := sources.mirrors[index]
	prefix := mirror.ImageRepository() + "/"
	var imageTests map[string]kubev1.ContainerStatus
	Eventually(func() error {
		pods, err := kube.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
		if err != nil {
			return err
		}
		imageTests = make(map[string]kubev1.ContainerStatus)
		for _, pod := range pods.Items {
			if pod.DeletionTimestamp != nil || pod.Spec.NodeName != agent.Status.NodeInfo.Hostname {
				continue
			}
			for _, status := range pod.Status.ContainerStatuses {
				if status.Ready && (status.Name == "kube-apiserver" || status.Name == "calico-node") {
					imageTests[status.Name] = status
				}
			}
		}
		if len(imageTests) != 2 {
			return fmt.Errorf("waiting for both the API server and calico-node runtime image status")
		}
		return nil
	}, 3*time.Minute, 2*time.Second).Should(Succeed())
	options := []crane.Option{crane.WithContext(ctx), crane.WithPlatform(&containerv1.Platform{OS: plan.OS, Architecture: plan.Arch})}
	if mirror.Scheme == "http" {
		options = append(options, crane.Insecure)
	}
	for component, image := range imageTests {
		Expect(image.Image).To(HavePrefix(prefix), "%s running image", component)
		want, err := crane.Digest(image.Image, options...)
		Expect(err).NotTo(HaveOccurred())
		Expect(image.ImageID).To(HaveSuffix("@"+want), "%s running image digest", component)
	}
	pauseImage := runOCIHostCommand(ctx, host, `sudo -n awk -F'"' '/^[[:space:]]*(sandbox|sandbox_image) = "/ {print $2}' /etc/containerd/config.toml`)
	Expect(pauseImage).To(HavePrefix(prefix + "pause:"))
	Expect(pauseImage).To(MatchRegexp(`^[a-zA-Z0-9._:/-]+$`))
	pauseDigest, err := crane.Digest(pauseImage, options...)
	Expect(err).NotTo(HaveOccurred())
	criImage := runOCIHostCommand(ctx, host, "sudo -n crictl inspecti "+pauseImage)
	var image struct {
		Status struct{ RepoDigests []string } `json:"status"`
	}
	Expect(json.Unmarshal([]byte(criImage), &image)).To(Succeed())
	Expect(image.Status.RepoDigests).To(ContainElement(prefix + "pause@" + pauseDigest))

	ginkgo.By("Rejecting registry changes through the running cluster and upgrade APIs")
	path := "/clusters/" + target.Name
	const conflictTimeout = 15 * time.Second
	for _, ref := range []string{"", sources.names[1-index]} {
		Eventually(func() bool {
			latest, readErr := client.DescribeCluster(ctx, target.Name)
			Expect(readErr).NotTo(HaveOccurred())
			Expect(latest.Items).To(HaveLen(1))
			Expect(latest.Items[0].UID).To(Equal(target.UID))
			change := latest.Items[0].DeepCopy()
			change.ImageRegistry = ref
			status, message := registrySourceRequest(ctx, client, "PUT", path, change)
			if status == http.StatusConflict && strings.Contains(message, "cluster resourceVersion changed") {
				return false
			}
			Expect(status).To(Equal(http.StatusBadRequest), message)
			Expect(message).To(ContainSubstring("imageRegistry cannot be changed"))
			return true
		}, conflictTimeout, time.Second).Should(BeTrue())
	}
	status, message := registrySourceRequest(ctx, client, "POST", path+"/upgrade", map[string]interface{}{
		"version": "v1.38.0", "singleNodeMaintenance": true, "imageRegistry": sources.names[1-index],
	})
	Expect(status).To(Equal(http.StatusBadRequest))
	Expect(message).To(ContainSubstring("unknown field"))
	current, err := client.DescribeCluster(ctx, target.Name)
	Expect(err).NotTo(HaveOccurred())
	Expect(current.Items).To(HaveLen(1))
	Expect(current.Items[0].UID).To(Equal(target.UID))
	Expect(current.Items[0].ImageRegistry).To(Equal(sources.names[index]))
	Expect(current.Items[0].KubernetesVersion).To(Equal(target.KubernetesVersion))
	Expect(current.Items[0].Status.PackagePlan.Raw).To(MatchJSON(target.Status.PackagePlan.Raw))
}
