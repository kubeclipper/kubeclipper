package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"

	componentcommon "github.com/kubeclipper/kubeclipper/pkg/component/common"
	delivery "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/k8s"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

func checkOCIExtensionIsolation(ctx context.Context, client *kc.Client, clusters []corev1.Cluster, agents []corev1.Node, timeout time.Duration) {
	const helm = "/usr/local/bin/helm"
	first, second := clusters[0], clusters[1]
	firstHost, secondHost := os.Getenv("KC_E2E_EXTENSION_A_SSH"), os.Getenv("KC_E2E_EXTENSION_B_SSH")
	Expect(runOCIHostCommand(ctx, firstHost, "hostname")).To(Equal(agents[0].Status.NodeInfo.Hostname))
	Expect(runOCIHostCommand(ctx, secondHost, "hostname")).To(Equal(agents[1].Status.NodeInfo.Hostname))
	Expect(agents[0].Status.NodeInfo.Hostname).NotTo(Equal(agents[1].Status.NodeInfo.Hostname))
	plans := make([]*delivery.ResolvedArtifactPlan, len(clusters))
	for i := range clusters {
		plan, err := delivery.DecodeResolvedArtifactPlan(clusters[i].Status.PackagePlan)
		Expect(err).NotTo(HaveOccurred())
		Expect(plan).NotTo(BeNil())
		plans[i] = plan
	}
	extension, err := componentcommon.RequireResolvedComponent(plans[0], "k8s-extension", "k8s-extension", "v2")
	Expect(err).NotTo(HaveOccurred())
	Expect(extension.Transport.Type).To(Equal(delivery.TransportOCI))
	Expect(extension.Transport.Digest).To(MatchRegexp("^sha256:[0-9a-f]{64}$"))

	ginkgo.By("[2.6-11] Recording both hosts' Helm binaries and moving aside only the first cluster's copy")
	checkHelm := "sha256sum " + helm + " && " + helm + " version --short"
	checkSecond := "stat -c '%i %z' " + helm + " && " + checkHelm
	firstBefore := runOCIHostCommand(ctx, firstHost, checkHelm)
	secondBefore := runOCIHostCommand(ctx, secondHost, checkSecond)
	backup := helm + "." + first.Name + ".bak"
	runOCIHostCommand(ctx, firstHost, "sudo -n test ! -e "+backup+" && sudo -n mv "+helm+" "+backup)
	defer runOCIHostCommand(context.Background(), firstHost, "if test -x "+helm+"; then sudo -n rm -f "+backup+"; else sudo -n mv "+backup+" "+helm+"; fi")
	runOCIHostCommand(ctx, firstHost, "test ! -e "+helm)

	ginkgo.By("[2.6-11] Submitting the candidate extension command and checking the exact pinned digest in its real Task")
	Expect(runOCICommand(ctx, "cluster", "extension", "--cluster-name", first.Name)).To(ContainSubstring("extension upgrade submitted"))
	op := waitForOCIOperation(ctx, client, first.UID, corev1.OperationUpgradeExtension, "", timeout)
	Expect(op.Spec.Steps).To(HaveLen(1))
	step := op.Spec.Steps[0]
	Expect(step.Targets).To(HaveLen(1))
	Expect(step.Targets[0].UID).To(Equal(agents[0].UID))
	tasks, err := client.ListOperationTasks(ctx, string(op.UID))
	Expect(err).NotTo(HaveOccurred())
	Expect(tasks.Items).To(HaveLen(1))
	task := tasks.Items[0]
	Expect(task.Spec.NodeRef.UID).To(Equal(agents[0].UID))
	Expect(task.Spec.StepID).To(Equal(step.ID))
	Expect(task.Status.Phase).To(Equal(operations.TaskSucceeded))
	var payload struct {
		Step corev1.Step `json:"step"`
	}
	Expect(json.Unmarshal(task.Spec.Payload.Raw, &payload)).To(Succeed())
	Expect(payload.Step.Name).To(Equal("installExtension"))
	Expect(payload.Step.Commands).To(HaveLen(1))
	var installer k8s.Extension
	Expect(json.Unmarshal(payload.Step.Commands[0].CustomCommand, &installer)).To(Succeed())
	Expect(installer.Version).To(Equal(extension.Version))
	Expect(installer.Arch).To(Equal(extension.Arch))
	Expect(installer.Transport).To(Equal(extension.Transport))
	Expect(installer.Contents).To(Equal(extension.Contents))
	waitForOCIClusterRunning(ctx, client, first.Name, first.KubernetesVersion, timeout)

	ginkgo.By("[2.6-11] Verifying the recovered executable and both persistent plans")
	Expect(runOCIHostCommand(ctx, firstHost, checkHelm)).To(Equal(firstBefore))
	Expect(runOCIHostCommand(ctx, secondHost, checkSecond)).To(Equal(secondBefore))
	for i, original := range clusters {
		list, err := client.DescribeCluster(ctx, original.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(list.Items).To(HaveLen(1))
		Expect(list.Items[0].UID).To(Equal(original.UID))
		plan, err := delivery.DecodeResolvedArtifactPlan(list.Items[0].Status.PackagePlan)
		Expect(err).NotTo(HaveOccurred())
		Expect(plan).To(Equal(plans[i]), "the extension reinstall must preserve the plan for %s", original.Name)
	}
	otherOps, err := client.ListOperations(ctx, kc.OperationListOptions{FieldSelector: "spec.targetRef.uid=" + string(second.UID)})
	Expect(err).NotTo(HaveOccurred())
	for _, other := range otherOps.Items {
		Expect(other.Spec.Action).NotTo(Equal(corev1.OperationUpgradeExtension), "the second cluster must not get an extension operation")
	}
	fmt.Fprintf(ginkgo.GinkgoWriter, "extensionOperationUID=%s targetClusterUID=%s comparisonClusterUID=%s digest=%s\n", op.UID, first.UID, second.UID, extension.Transport.Digest)
}
