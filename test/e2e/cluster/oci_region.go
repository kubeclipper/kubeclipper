package cluster

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	coreapi "github.com/kubeclipper/kubeclipper/pkg/apis/core/v1"
	apierror "github.com/kubeclipper/kubeclipper/pkg/errors"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

func checkOCIRegionAdmission(ctx context.Context, client *kc.Client, master, worker corev1.Node, name string, args []string) {
	ginkgo.By("[2.2-13] Comparing filtered Agent listings and rejecting a cross-Region Worker")
	foreignID := os.Getenv("KC_E2E_OTHER_REGION_NODE")
	Expect(foreignID).NotTo(BeEmpty(), "assign a spare Agent from another Region")
	Expect(foreignID).NotTo(BeElementOf(master.Name, worker.Name))
	result, err := client.DescribeNode(ctx, foreignID)
	Expect(err).NotTo(HaveOccurred())
	Expect(result.Items).To(HaveLen(1))
	foreign := result.Items[0]

	homeRegion := master.Labels[common.LabelTopologyRegion]
	foreignRegion := foreign.Labels[common.LabelTopologyRegion]
	Expect(homeRegion).NotTo(BeEmpty())
	Expect(worker.Labels).To(HaveKeyWithValue(common.LabelTopologyRegion, homeRegion))
	Expect(foreignRegion).NotTo(BeEmpty())
	Expect(foreignRegion).NotTo(Equal(homeRegion))

	for _, region := range []struct {
		name string
		want []corev1.Node
	}{{homeRegion, []corev1.Node{master, worker}}, {foreignRegion, []corev1.Node{foreign}}} {
		selector := labels.Set{common.LabelTopologyRegion: region.name}.String()
		list, err := client.ListNodes(ctx, kc.Queries{LabelSelector: selector})
		Expect(err).NotTo(HaveOccurred())
		for _, node := range list.Items {
			Expect(node.Labels).To(HaveKeyWithValue(common.LabelTopologyRegion, region.name))
		}
		for _, agent := range region.want {
			Expect(slices.ContainsFunc(list.Items, func(n corev1.Node) bool {
				return n.Name == agent.Name && n.UID == agent.UID
			})).To(BeTrue(), "filtered Region %s should include Agent %s", region.name, agent.Name)
		}
	}
	for _, agent := range []corev1.Node{master, worker, foreign} {
		Expect(agent.Labels[common.LabelNodeRole]).To(BeEmpty())
		Expect(agent.Labels[common.LabelClusterName]).To(BeEmpty())
		Expect(agent.Labels[common.LabelNodeDisable]).To(BeEmpty())
	}

	mixed := slices.Clone(args)
	mixed[slices.Index(mixed, "--worker")+1] = foreign.Name
	request, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	output, err := exec.CommandContext(request, "kcctl", mixed...).CombinedOutput()
	Expect(err).To(BeAssignableToTypeOf(&exec.ExitError{}))
	Expect(string(output)).To(ContainSubstring(coreapi.ErrNodesRegionDifferent.Error()))
	_, err = client.DescribeCluster(ctx, name)
	Expect(apierror.IsNotFound(err)).To(BeTrue())
	operations, err := client.ListOperations(ctx, kc.OperationListOptions{LabelSelector: common.LabelClusterName + "=" + name})
	Expect(err).NotTo(HaveOccurred())
	Expect(operations.Items).To(BeEmpty())
	for _, before := range []corev1.Node{master, worker, foreign} {
		after, err := client.DescribeNode(ctx, before.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(after.Items).To(HaveLen(1))
		Expect(after.Items[0].UID).To(Equal(before.UID))
		Expect(after.Items[0].Labels).To(Equal(before.Labels))
	}
}

func checkOCIClusterRegion(_ context.Context, _ *kc.Client, _ *kubernetes.Clientset, _ *rest.Config, target *corev1.Cluster, nodes map[string]corev1.Node, _ ociWorkload, _ func(func())) {
	ginkgo.By("[2.2-13] Checking the running cluster retained the Region of its assigned nodes")
	region := nodes[target.Masters[0].ID].Labels[common.LabelTopologyRegion]
	Expect(target.Labels).To(HaveKeyWithValue(common.LabelTopologyRegion, region))
	Expect(nodes[target.Workers[0].ID].Labels).To(HaveKeyWithValue(common.LabelTopologyRegion, region))
}
