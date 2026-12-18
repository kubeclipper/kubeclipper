package cluster

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	kubev1 "k8s.io/api/core/v1"
	kubeerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/kubeclipper/kubeclipper/pkg/component"
	componentcommon "github.com/kubeclipper/kubeclipper/pkg/component/common"
	delivery "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/cni"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/pkg/simple/downloader"
	tmplutil "github.com/kubeclipper/kubeclipper/pkg/utils/template"
)

func installDeferredOCICalico(ctx context.Context, kcClient *kc.Client, k8s *kubernetes.Clientset, target *corev1.Cluster, operation *operations.Operation, agent corev1.Node) {
	ginkgo.By("[2.1-15] Confirming the create plan and live Kubernetes node have no CNI")
	for _, step := range operation.Spec.Steps {
		var payload struct {
			Step struct {
				Name string `json:"name"`
			} `json:"step"`
		}
		Expect(json.Unmarshal(step.Payload.Raw, &payload)).To(Succeed())
		Expect(payload.Step.Name).NotTo(BeElementOf("renderCniYaml", "calico-chartLoad"))
	}
	_, err := k8s.AppsV1().DaemonSets(target.CNI.Namespace).Get(ctx, "calico-node", metav1.GetOptions{})
	Expect(kubeerrors.IsNotFound(err)).To(BeTrue(), "Calico must be absent before installing the chart")
	_, err = k8s.CoreV1().Namespaces().Get(ctx, "tigera-operator", metav1.GetOptions{})
	Expect(kubeerrors.IsNotFound(err)).To(BeTrue(), "the Tigera Operator namespace must be absent")
	node, err := k8s.CoreV1().Nodes().Get(ctx, agent.Status.NodeInfo.Hostname, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	Expect(slices.ContainsFunc(node.Status.Conditions, func(condition kubev1.NodeCondition) bool {
		return condition.Type == kubev1.NodeReady && condition.Status == kubev1.ConditionFalse &&
			strings.Contains(condition.Message, "NetworkPluginNotReady")
	})).To(BeTrue(), "the kubelet must report that the network plugin is missing")

	ginkgo.By("[2.1-15] Installing the exact Calico chart from the cluster's recorded OCI package plan")
	plan, err := delivery.DecodeResolvedArtifactPlan(target.Status.PackagePlan)
	Expect(err).NotTo(HaveOccurred())
	resolved, err := componentcommon.RequireResolvedComponent(plan, "cni", "calico", target.CNI.Version)
	Expect(err).NotTo(HaveOccurred())
	Expect(cni.UseCalicoOperator(resolved.Version)).To(BeTrue(), "this fixture exercises the currently supported Calico operator release")
	namespaces := "calico-system"
	if cni.IsHighCalicoVersion(resolved.Version) {
		namespaces = "tigera-operator"
	}
	registries, err := kcClient.DescribeRegistries(ctx, target.ImageRegistry)
	Expect(err).NotTo(HaveOccurred())
	Expect(registries.Items).To(HaveLen(1))

	dir, err := os.MkdirTemp("", "kc-oci-deferred-cni-")
	Expect(err).NotTo(HaveOccurred())
	defer os.RemoveAll(dir)
	kubeconfig, err := kcClient.ClusterKubeconfig(ctx, target.Name, false)
	Expect(err).NotTo(HaveOccurred())
	configPath := filepath.Join(dir, "kubeconfig")
	Expect(os.WriteFile(configPath, kubeconfig, 0600)).To(Succeed())

	metadata := &component.ExtraMetadata{
		ImageRegistry:  registries.Items[0].RegistrySpec.ImageRepository(),
		CRI:            target.ContainerRuntime.Type,
		KubeletDataDir: target.Kubelet.RootDir,
	}
	runnable := (&cni.CalicoRunnable{}).InitStep(metadata, &target.CNI, &target.Networking).(*cni.CalicoRunnable)
	runnable.CNI.ImageRegistry = runnable.ResolvedImageRegistry
	template, err := runnable.CalicoTemplate()
	Expect(err).NotTo(HaveOccurred())
	valuesPath := filepath.Join(dir, "values.yaml")
	values, err := os.OpenFile(valuesPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	Expect(err).NotTo(HaveOccurred())
	_, renderErr := tmplutil.New().RenderTo(values, template, runnable)
	closeErr := values.Close()
	Expect(renderErr).NotTo(HaveOccurred())
	Expect(closeErr).NotTo(HaveOccurred())

	for name, value := range map[string]string{"KUBECONFIG": configPath, downloader.CacheDirEnv: filepath.Join(dir, "cache")} {
		previous, present := os.LookupEnv(name)
		defer func() {
			if present {
				Expect(os.Setenv(name, previous)).To(Succeed())
			} else {
				Expect(os.Unsetenv(name)).To(Succeed())
			}
		}()
		Expect(os.Setenv(name, value)).To(Succeed())
	}
	chart := componentcommon.Chart{Release: &componentcommon.ChartRelease{Name: "calico", Namespace: namespaces, ValuesFile: valuesPath}}
	Expect(componentcommon.ApplyResolvedComponent(&chart, resolved)).To(Succeed())
	_, err = chart.Install(ctx, component.Options{})
	Expect(err).NotTo(HaveOccurred())
}
