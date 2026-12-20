package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	containerv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	agentoperation "github.com/kubeclipper/kubeclipper/pkg/agent/operationv2"
	componentcommon "github.com/kubeclipper/kubeclipper/pkg/component/common"
	delivery "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	deliveryregistry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	k8s "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/k8s"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/test/framework"
)

func checkOCIUpgradeRetry(ctx context.Context, client *kc.Client, kube *kubernetes.Clientset, config *rest.Config,
	target *corev1.Cluster, nodes map[string]corev1.Node, probe ociWorkload, _ func(func())) {
	runOCIUpgradeRetry(ctx, client, kube, config, target, nodes, probe, nil)
}

func checkOCIPinnedUpgradeRetry(ctx context.Context, client *kc.Client, kube *kubernetes.Clientset, config *rest.Config,
	target *corev1.Cluster, nodes map[string]corev1.Node, probe ociWorkload, _ func(func())) {
	registry, err := deliveryregistry.Load(os.Getenv("KC_E2E_UPGRADE_REGISTRY_CONFIG"))
	Expect(err).NotTo(HaveOccurred())
	runOCIUpgradeRetry(ctx, client, kube, config, target, nodes, probe, registry)
}

func runOCIUpgradeRetry(ctx context.Context, client *kc.Client, kube *kubernetes.Clientset, config *rest.Config,
	target *corev1.Cluster, nodes map[string]corev1.Node, probe ociWorkload, registry *deliveryregistry.Config) {
	const nextVersion = "v1.38.0"
	upgradeTimeout := framework.NewTimeoutContextWithDefaults().ClusterInstall
	master := nodes[target.Masters[0].ID].Status.NodeInfo.Hostname
	worker := nodes[target.Workers[0].ID].Status.NodeInfo.Hostname
	protected := probe.readyPod(ctx, kube, "probe-0")
	Expect(protected.Spec.NodeName).To(Equal(worker))
	createOCIProtectingPDB(ctx, kube, probe.namespace, "probe-0")
	pdbs := kube.PolicyV1().PodDisruptionBudgets(probe.namespace)
	defer func() {
		call, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = pdbs.Delete(call, "keep-probe", metav1.DeleteOptions{})
	}()

	ginkgo.By("Requesting a real multi-node upgrade and letting the protected Worker's eviction fail")
	runOCICommand(ctx, "cluster", "upgrade", "--cluster-name", target.Name, "--version", nextVersion)
	failed := waitForOCIOperationTerminal(ctx, client, target.UID, corev1.OperationUpgradeCluster, "", upgradeTimeout)
	Expect(failed.Status.Phase).To(Equal(operations.OperationFailed))
	Expect(failed.Status.Reason).To(Equal(operations.OperationReasonStepFailed))
	tasks, err := client.ListOperationTasks(ctx, string(failed.UID))
	Expect(err).NotTo(HaveOccurred())
	succeeded := make(map[string]types.UID)
	drainID := ""
	for _, task := range tasks.Items {
		key := task.Spec.StepID + "/" + string(task.Spec.NodeRef.UID)
		if task.Status.Phase == operations.TaskSucceeded {
			succeeded[key] = task.UID
			continue
		}
		Expect(task.Status.Phase).To(Equal(operations.TaskFailed))
		var command agentoperation.CommandStepPayload
		Expect(json.Unmarshal(task.Spec.Payload.Raw, &command)).To(Succeed())
		Expect(command.Step.Name).To(Equal("DrainNode-" + worker))
		log, err := client.GetOperationTaskLog(ctx, task.Name, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Contains(strings.ToLower(log.Content), "disruption budget")).To(BeTrue(), "expected the API eviction refusal in the real drain log")
		drainID = task.Spec.StepID
	}
	Expect(succeeded).NotTo(BeEmpty())
	Expect(drainID).NotTo(BeEmpty())
	stillProtected, err := kube.CoreV1().Pods(probe.namespace).Get(ctx, protected.Name, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	Expect(stillProtected.UID).To(Equal(protected.UID))
	Expect(stillProtected.DeletionTimestamp).To(BeNil())
	for node, version := range map[string]string{master: nextVersion, worker: target.KubernetesVersion} {
		observed, err := kube.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(observed.Status.NodeInfo.KubeletVersion).To(Equal(version), "running kubelet on %s", node)
	}
	server, err := kube.Discovery().ServerVersion()
	Expect(err).NotTo(HaveOccurred())
	Expect(server.GitVersion).To(Equal(nextVersion), "the control plane finished before the worker drain")

	var checkMovedTag func()
	if registry != nil {
		ginkgo.By("Moving the target tag to the old Kubernetes package while the original digest stays available")
		checkTag, restore := moveOCIUpgradeTag(ctx, registry, target, failed, nextVersion)
		defer restore()
		checkMovedTag = checkTag
	}

	ginkgo.By("Allowing disruption and retrying the same Operation without replaying completed Tasks")
	Expect(pdbs.Delete(ctx, "keep-probe", metav1.DeleteOptions{})).To(Succeed())
	Expect(runOCICommand(ctx, "operation", "retry", failed.Name)).To(ContainSubstring("retry requested"))
	generation := failed.Spec.RetryGeneration + 1
	Eventually(func() error {
		current, err := client.DescribeOperation(ctx, failed.Name)
		if err != nil {
			return err
		}
		if current.UID != failed.UID || current.Status.ObservedRetryGeneration != generation {
			return fmt.Errorf("waiting for the original upgrade to observe retry generation %d", generation)
		}
		return nil
	}, time.Minute, time.Second).Should(Succeed())
	completed := waitForOCIOperation(ctx, client, target.UID, corev1.OperationUpgradeCluster, failed.Name, upgradeTimeout)
	expectSameOCIOperationPlan(completed, failed)
	latest, err := client.ListOperationTasks(ctx, string(failed.UID))
	Expect(err).NotTo(HaveOccurred())
	preserved := make(map[string]types.UID)
	retriedDrain := false
	for _, task := range latest.Items {
		key := task.Spec.StepID + "/" + string(task.Spec.NodeRef.UID)
		if id, found := succeeded[key]; found {
			Expect(task.UID).To(Equal(id), "completed step %s must preserve its original Task", key)
			preserved[key] = id
		}
		if task.Spec.StepID == drainID && task.Spec.RetryGeneration == generation {
			Expect(task.Status.Phase).To(Equal(operations.TaskSucceeded))
			retriedDrain = true
		}
	}
	Expect(preserved).To(Equal(succeeded))
	Expect(retriedDrain).To(BeTrue())
	waitForOCIClusterRunning(ctx, client, target.Name, nextVersion, time.Minute)
	checkOCINodes(ctx, kube, nodes, target.Masters.GetNodeIDs(), nextVersion, target.ContainerRuntime.Version, true)
	Expect(probe.readyPod(ctx, kube, "probe-0").UID).NotTo(Equal(protected.UID))
	probe.check(ctx, kube, config, "before")
	if checkMovedTag != nil {
		checkMovedTag()
	}
	fmt.Fprintf(ginkgo.GinkgoWriter, "verified retriedUpgradeOperationUID=%s generation=%d worker=%s targetVersion=%s\n", completed.UID, generation, worker, nextVersion)
}

func ociUpgradePackage(operation *operations.Operation) k8s.Package {
	for _, step := range operation.Spec.Steps {
		if step.Executor != agentoperation.CommandStepExecutorName {
			continue
		}
		var payload agentoperation.CommandStepPayload
		Expect(json.Unmarshal(step.Payload.Raw, &payload)).To(Succeed())
		if payload.Step.Name == "DownloadUpgradePackage" {
			Expect(payload.Step.Commands).NotTo(BeEmpty())
			Expect(payload.Step.Commands[0].Type).To(Equal(corev1.CommandCustom))
			var upgrade k8s.Package
			Expect(json.Unmarshal(payload.Step.Commands[0].CustomCommand, &upgrade)).To(Succeed())
			return upgrade
		}
	}
	ginkgo.Fail("upgrade Operation is missing its DownloadUpgradePackage step")
	return k8s.Package{}
}

func moveOCIUpgradeTag(ctx context.Context, registry *deliveryregistry.Config, target *corev1.Cluster,
	failed *operations.Operation, nextVersion string) (checkTag, restore func()) {
	initial, err := delivery.DecodeResolvedArtifactPlan(target.Status.PackagePlan)
	Expect(err).NotTo(HaveOccurred())
	old, err := componentcommon.RequireResolvedComponent(initial, k8s.K8s, k8s.K8s, target.KubernetesVersion)
	Expect(err).NotTo(HaveOccurred())
	upgrade := ociUpgradePackage(failed)
	Expect(upgrade.Version).To(Equal(nextVersion))
	Expect(upgrade.Arch).To(Equal(initial.Arch))
	for _, source := range []delivery.TransportRef{old.Transport, upgrade.Transport} {
		Expect(source.Type).To(Equal(delivery.TransportOCI))
		Expect(source.Digest).To(MatchRegexp(`^sha256:[a-f0-9]{64}$`))
		Expect(registry.ValidateReference(source.Ref)).To(Succeed())
	}
	Expect(upgrade.Transport.Digest).NotTo(Equal(old.Transport.Digest))
	tag, err := name.NewTag(upgrade.Transport.Ref, name.StrictValidation)
	Expect(err).NotTo(HaveOccurred())
	oldTag, err := name.NewTag(old.Transport.Ref, name.StrictValidation)
	Expect(err).NotTo(HaveOccurred())
	Expect(oldTag.Context()).To(Equal(tag.Context()), "both package versions must be in the isolated repository")
	Expect(oldTag.TagStr()).NotTo(Equal(tag.TagStr()))
	repo := tag.Context().Name()
	pinned := repo + "@" + upgrade.Transport.Digest
	replacement := repo + "@" + old.Transport.Digest
	opts, err := registry.CraneOptions(ctx)
	Expect(err).NotTo(HaveOccurred())
	original, err := crane.Digest(tag.Name(), opts...)
	Expect(err).NotTo(HaveOccurred())
	// The published tag can point to an index, while the plan pins its image for the node architecture.
	platformOpts := append(opts, crane.WithPlatform(&containerv1.Platform{OS: initial.OS, Architecture: upgrade.Arch}))
	selected, err := crane.Digest(tag.Name(), platformOpts...)
	Expect(err).NotTo(HaveOccurred())
	Expect(selected).To(Equal(upgrade.Transport.Digest))

	restore = func() {
		call, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		options, err := registry.CraneOptions(call)
		Expect(err).NotTo(HaveOccurred())
		current, err := crane.Digest(tag.Name(), options...)
		Expect(err).NotTo(HaveOccurred())
		if current == original {
			return
		}
		Expect(current).To(Equal(old.Transport.Digest), "the target tag changed outside the test")
		Expect(crane.Tag(repo+"@"+original, tag.TagStr(), options...)).To(Succeed())
		restored, err := crane.Digest(tag.Name(), options...)
		Expect(err).NotTo(HaveOccurred())
		Expect(restored).To(Equal(original))
	}
	moved := false
	defer func() {
		if !moved {
			restore()
		}
	}()
	Expect(crane.Tag(replacement, tag.TagStr(), opts...)).To(Succeed())
	checkTag = func() {
		current, err := crane.Digest(tag.Name(), opts...)
		Expect(err).NotTo(HaveOccurred())
		Expect(current).To(Equal(old.Transport.Digest))
		available, err := crane.Digest(pinned, opts...)
		Expect(err).NotTo(HaveOccurred())
		Expect(available).To(Equal(upgrade.Transport.Digest))
	}
	checkTag()
	moved = true
	fmt.Fprintf(ginkgo.GinkgoWriter, "verified targetTag=%s originalTagDigest=%s replacementDigest=%s pinnedDigest=%s\n",
		tag.Name(), original, old.Transport.Digest, upgrade.Transport.Digest)
	return checkTag, restore
}
