package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	kubev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	apierror "github.com/kubeclipper/kubeclipper/pkg/errors"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

func checkOCICRIRegistry(ctx context.Context, client *kc.Client, kube *kubernetes.Clientset, cfg *rest.Config,
	target *corev1.Cluster, nodes map[string]corev1.Node, probe ociWorkload, _ func(func())) {
	agent := nodes[target.Masters[0].ID]
	hostname := agent.Status.NodeInfo.Hostname
	ssh := os.Getenv("KC_E2E_CRI_REGISTRY_SSH")
	Expect(runOCIHostCommand(ctx, ssh, "hostname")).To(Equal(hostname))

	path := os.Getenv("KC_E2E_CRI_REGISTRY_FIXTURE")
	info, err := os.Stat(path)
	Expect(err).NotTo(HaveOccurred())
	Expect(info.Mode().IsRegular() && info.Mode().Perm() == 0600).To(BeTrue(), "set the Registry fixture file to mode 0600")
	data, err := os.ReadFile(path)
	Expect(err).NotTo(HaveOccurred())
	var fixture struct {
		Host   string
		Auth   corev1.RegistryAuth
		Images []string
	}
	Expect(json.Unmarshal(data, &fixture) == nil).To(BeTrue(), "invalid CRI Registry fixture JSON")
	Expect(fixture.Auth.Username != "" && fixture.Auth.Password != "").To(BeTrue(), "supply dedicated basic-auth credentials")
	Expect(fixture.Images).To(HaveLen(4), "supply four distinct digest-pinned images with a /bin/sh")
	mirror, err := client.DescribeRegistries(ctx, target.ImageRegistry)
	Expect(err).NotTo(HaveOccurred())
	Expect(mirror.Items).To(HaveLen(1))
	Expect(fixture.Host).NotTo(Equal(mirror.Items[0].Host), "use a separate private Registry host")
	reg := &corev1.Registry{
		ObjectMeta:   metav1.ObjectMeta{Name: "oci-cri-reg-" + string(uuid.NewUUID())[:8]},
		RegistrySpec: corev1.RegistrySpec{Scheme: "https", Host: fixture.Host, RegistryAuth: &fixture.Auth},
	}
	Expect(reg.ValidateImageRepository()).To(Succeed())
	const inventory = "sudo -n crictl images --digests -o json"
	readImages := func() []string {
		var result struct {
			Images []struct{ RepoDigests []string }
		}
		Expect(json.Unmarshal([]byte(runOCIHostCommand(ctx, ssh, inventory)), &result)).To(Succeed())
		var digests []string
		for _, item := range result.Images {
			digests = append(digests, item.RepoDigests...)
		}
		return digests
	}
	cached := readImages()
	digests := map[string]bool{}
	basic := &authn.Basic{Username: fixture.Auth.Username, Password: fixture.Auth.Password}
	for _, image := range fixture.Images {
		ref, err := name.NewDigest(image, name.StrictValidation)
		Expect(err).NotTo(HaveOccurred())
		Expect(ref.Context().RegistryStr()).To(Equal(fixture.Host))
		Expect(digests[ref.DigestStr()]).To(BeFalse(), "each pull must test a unique manifest digest")
		digests[ref.DigestStr()] = true
		for _, local := range cached {
			Expect(local).NotTo(HaveSuffix("@"+ref.DigestStr()), "fixture image must start uncached")
		}
		_, err = crane.Digest(image, crane.WithContext(ctx), crane.WithAuth(authn.Anonymous))
		var response *transport.Error
		Expect(errors.As(err, &response) && response.StatusCode == http.StatusUnauthorized).
			To(BeTrue(), "the fixture Registry must deny anonymous access for %s", image)
		digest, err := crane.Digest(image, crane.WithContext(ctx), crane.WithAuth(basic))
		Expect(err == nil).To(BeTrue(), "fixture credentials must allow fetching %s", image)
		Expect(digest).To(Equal(ref.DigestStr()))
	}

	created, err := client.CreateRegistry(ctx, reg)
	Expect(err == nil).To(BeTrue(), "create the dedicated Registry")
	defer func() {
		cleanup, done := context.WithTimeout(context.Background(), 30*time.Second)
		defer done()
		err := client.DeleteRegistry(cleanup, reg.Name)
		if !apierror.IsNotFound(err) {
			Expect(err).To(Succeed(), "delete the dedicated Registry object")
		}
	}()
	Expect(created.Items).To(HaveLen(1))
	reg.UID = created.Items[0].UID
	Expect(reg.UID).NotTo(BeEmpty())

	operationsQuery := kc.OperationListOptions{FieldSelector: "spec.targetRef.uid=" + string(target.UID)}
	reconcile := func(change func()) {
		old, err := client.ListOperations(ctx, operationsQuery)
		Expect(err).NotTo(HaveOccurred())
		known := make(map[string]bool, len(old.Items))
		for _, item := range old.Items {
			known[item.Name] = true
		}
		change()
		var pending string
		Eventually(func() error {
			result, err := client.ListOperations(ctx, operationsQuery)
			if err != nil {
				return err
			}
			for _, item := range result.Items {
				if item.Spec.Action == corev1.OperationInstallComponents && !known[item.Name] {
					if pending != "" && pending != item.Name {
						return fmt.Errorf("more than one CRI Registry Operation")
					}
					pending = item.Name
				}
			}
			if pending == "" {
				return fmt.Errorf("waiting for a new CRI Registry Operation")
			}
			return nil
		}, 2*time.Minute, time.Second).Should(Succeed())
		op := waitForOCIOperation(ctx, client, target.UID, corev1.OperationInstallComponents, pending, 5*time.Minute)
		tasks, err := client.ListOperationTasks(ctx, string(op.UID))
		Expect(err).NotTo(HaveOccurred())
		Expect(slices.ContainsFunc(tasks.Items, func(task operations.OperationTask) bool {
			return task.Spec.NodeRef.UID == agent.UID && task.Status.Phase == operations.TaskSucceeded
		})).To(BeTrue(), "the assigned Agent must apply the CRI configuration")
	}
	setRef := func(present bool) {
		cluster, err := client.DescribeCluster(ctx, target.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(cluster.Items).To(HaveLen(1))
		current := &cluster.Items[0]
		Expect(current.UID).To(Equal(target.UID))
		current.ContainerRuntime.Registries = nil
		if present {
			current.ContainerRuntime.Registries = []corev1.CRIRegistry{{RegistryRef: &reg.Name}}
		}
		Expect(client.UpdateCluster(ctx, current)).To(Succeed())
	}
	updatePassword := func(password string) {
		current, err := client.DescribeRegistries(ctx, reg.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(current.Items).To(HaveLen(1))
		update := &current.Items[0]
		Expect(update.UID).To(Equal(reg.UID))
		update.RegistryAuth = &corev1.RegistryAuth{Username: fixture.Auth.Username, Password: password}
		status, _ := registrySourceRequest(ctx, client, http.MethodPut, "/registries/"+reg.Name, update)
		Expect(status).To(Equal(http.StatusOK), "update the dedicated Registry credentials")
	}

	pods := kube.CoreV1().Pods(probe.namespace)
	pull := func(index int, authorized bool) {
		image := fixture.Images[index]
		podName := fmt.Sprintf("oci-private-pull-%d", index)
		_, err := pods.Create(ctx, &kubev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: podName},
			Spec: kubev1.PodSpec{
				NodeName: hostname, RestartPolicy: kubev1.RestartPolicyNever,
				Tolerations: []kubev1.Toleration{{Operator: kubev1.TolerationOpExists}},
				Containers: []kubev1.Container{{Name: "pull", Image: image, ImagePullPolicy: kubev1.PullAlways,
					Command: []string{"/bin/sh", "-c", "sleep 300"}}},
			},
		}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() error {
			pod, err := pods.Get(ctx, podName, metav1.GetOptions{})
			if err != nil {
				return err
			}
			if len(pod.Spec.ImagePullSecrets) != 0 {
				return fmt.Errorf("the fixture must authenticate through CRI credentials")
			}
			for _, container := range pod.Status.ContainerStatuses {
				if authorized && container.Ready && container.State.Running != nil {
					return nil
				}
				if !authorized && container.State.Waiting != nil && container.State.Waiting.Reason == "ErrImagePull" {
					message := strings.ToLower(container.State.Waiting.Message)
					if strings.Contains(message, "401") || strings.Contains(message, "unauthorized") ||
						strings.Contains(message, "no basic auth credentials") || strings.Contains(message, "403 forbidden") {
						return nil
					}
				}
			}
			return fmt.Errorf("waiting for expected image pull outcome for Pod %s", podName)
		}, 2*time.Minute, time.Second).Should(Succeed())
		if authorized {
			Expect(readImages()).To(ContainElement(image), "CRI records the pulled manifest digest")
		} else {
			Expect(readImages()).NotTo(ContainElement(image), "denied image never entered the local cache")
		}
		Expect(pods.Delete(ctx, podName, metav1.DeleteOptions{})).To(Succeed())
	}

	ginkgo.By("Adding CRI credentials and pulling an uncached image without an ImagePullSecret")
	reconcile(func() { setRef(true) })
	pull(0, true)
	ginkgo.By("Applying a password-only Registry edit and seeing the next pull denied")
	reconcile(func() { updatePassword("invalid-" + string(uuid.NewUUID())) })
	pull(1, false)
	ginkgo.By("Removing the CRI Registry configuration and seeing a new pull denied")
	reconcile(func() { setRef(false) })
	pull(2, false)
	ginkgo.By("Restoring the Registry credentials and pulling a new uncached image")
	updatePassword(fixture.Auth.Password)
	reconcile(func() { setRef(true) })
	pull(3, true)
	reconcile(func() { setRef(false) })
	probe.check(ctx, kube, cfg, "before")
}
