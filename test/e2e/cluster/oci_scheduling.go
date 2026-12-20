package cluster

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	kubev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

func checkOCIMasterScheduling(ctx context.Context, _ *kc.Client, k8s *kubernetes.Clientset, _ *rest.Config, target *corev1.Cluster, nodes map[string]corev1.Node, probe ociWorkload, _ func(func())) {
	ginkgo.By("[2.1-14] Checking the control-plane taint and the scheduler's decision for a Pod without a toleration")
	const role = "node-role.kubernetes.io/control-plane"
	host := nodes[target.Masters[0].ID].Status.NodeInfo.Hostname
	node, err := k8s.CoreV1().Nodes().Get(ctx, host, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	Expect(slices.ContainsFunc(node.Spec.Taints, func(taint kubev1.Taint) bool {
		return taint.Key == role && taint.Effect == kubev1.TaintEffectNoSchedule
	})).To(BeTrue(), "the control-plane NoSchedule taint must be present")
	Expect(probe.readyPod(ctx, k8s, "probe-0").Spec.NodeName).To(Equal(host))

	pods := k8s.CoreV1().Pods(probe.namespace)
	ordinary, err := pods.Create(ctx, &kubev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "ordinary"},
		Spec: kubev1.PodSpec{
			NodeSelector: map[string]string{kubev1.LabelHostname: host},
			Containers:   []kubev1.Container{{Name: "probe", Image: os.Getenv("KC_E2E_PROBE_IMAGE")}},
		},
	}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())

	events := k8s.CoreV1().Events(probe.namespace)
	Eventually(func() error {
		current, err := pods.Get(ctx, ordinary.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		Expect(current.UID).To(Equal(ordinary.UID))
		Expect(current.Spec.NodeName).To(BeEmpty())
		result, err := events.List(ctx, metav1.ListOptions{FieldSelector: fields.OneTermEqualSelector("involvedObject.uid", string(ordinary.UID)).String()})
		if err != nil {
			return err
		}
		for _, event := range result.Items {
			if event.Reason == "FailedScheduling" && strings.Contains(event.Message, "untolerated taint") {
				return nil
			}
		}
		return fmt.Errorf("scheduler has not reported the untolerated taint for Pod %s", ordinary.Name)
	}, time.Minute, 2*time.Second).Should(Succeed())
}
