package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/util/uuid"

	apierror "github.com/kubeclipper/kubeclipper/pkg/errors"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/test/framework"
	"github.com/kubeclipper/kubeclipper/test/framework/cluster"
)

var _ = ginkgo.Describe("[OCI-ClusterTemplate] [Serial]", func() {
	f := framework.NewDefaultFramework("oci-cluster-template")

	ginkgo.It("[4-09] preserves template provenance on a live cluster and protects the referenced template", func() {
		timeout := framework.NewTimeoutContextWithDefaults()
		ctx, done := context.WithTimeout(context.Background(), timeout.ClusterInstall+2*timeout.ClusterDelete)
		defer done()
		version, err := f.Client.Version(ctx)
		Expect(err).NotTo(HaveOccurred())
		revision := os.Getenv("KC_E2E_BACKEND_REVISION")
		Expect(revision).To(MatchRegexp("^[0-9a-f]{40}$"))
		Expect(version.GitCommit).To(Equal(revision))
		masters := strings.Fields(os.Getenv("KC_E2E_MASTERS"))
		Expect(masters).To(HaveLen(1), "assign one isolated Agent")
		Expect(os.Getenv("KC_E2E_WORKERS")).To(BeEmpty(), "run this case on AIO")
		kubernetesVersion := os.Getenv("KC_E2E_KUBERNETES_VERSION")
		Expect(kubernetesVersion).NotTo(BeEmpty())
		nodes, err := f.Client.DescribeNode(ctx, masters[0])
		Expect(err).NotTo(HaveOccurred())
		Expect(nodes.Items).To(HaveLen(1))
		agent := nodes.Items[0]
		Expect(agent.Labels[common.LabelClusterName]).To(BeEmpty(), "Agent must be unassigned")
		Expect(agent.Labels[common.LabelNodeRole]).To(BeEmpty(), "Agent must be unassigned")

		name := "oci-template-" + string(uuid.NewUUID())[:8]
		initial := initCluster()
		initial.Name = name
		initial.Description = "original template"
		initial.KubernetesVersion = kubernetesVersion
		meta, err := f.Client.GetComponentMeta(ctx, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(setSupportedClusterVersion(initial, meta)).To(Succeed())
		initial.ImageRegistry = os.Getenv("KC_E2E_IMAGE_REGISTRY")
		Expect(initial.ImageRegistry).NotTo(BeEmpty())
		initial.Masters = corev1.WorkerNodeList{{ID: masters[0]}}
		spec, err := initClusterTemplate(initial, name, name)
		Expect(err).NotTo(HaveOccurred())

		_, err = f.Client.DescribeCluster(ctx, name)
		Expect(apierror.IsNotFound(err)).To(BeTrue())
		_, err = f.Client.DescribeTemplate(ctx, name)
		Expect(apierror.IsNotFound(err)).To(BeTrue())
		defer func() {
			cleanup, cancel := context.WithTimeout(context.Background(), timeout.ClusterInstall+timeout.ClusterDelete)
			defer cancel()
			clusterErr := cleanupOCICluster(cleanup, f.Client, name, timeout.ClusterInstall+timeout.ClusterDelete)
			templateErr := f.Client.DeleteTemplate(cleanup, name)
			Expect(clusterErr).NotTo(HaveOccurred())
			if !apierror.IsNotFound(templateErr) {
				Expect(templateErr).NotTo(HaveOccurred())
			}
		}()

		create := initial.DeepCopy()
		create.Annotations[common.AnnotationTemplateRef] = name
		payload, err := json.Marshal(create)
		Expect(err).NotTo(HaveOccurred())
		endpoint := f.Client.Scheme() + "://" + f.Client.Host() + "/api/core.kubeclipper.io/v1/clusters"
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		Expect(err).NotTo(HaveOccurred())
		request.Header.Set("Authorization", "Bearer "+f.Client.Token())
		request.Header.Set("Content-Type", "application/json")
		response, err := f.Client.HTTPClient().Do(request)
		Expect(err).NotTo(HaveOccurred())
		body, readErr := io.ReadAll(response.Body)
		Expect(response.Body.Close()).To(Succeed())
		Expect(readErr).NotTo(HaveOccurred())
		Expect(response.StatusCode).To(Equal(http.StatusBadRequest))
		Expect(string(body)).To(ContainSubstring("cluster template"))
		_, err = f.Client.DescribeCluster(ctx, name)
		Expect(apierror.IsNotFound(err)).To(BeTrue())

		operations, err := f.Client.ListOperations(ctx, kc.OperationListOptions{LabelSelector: common.LabelClusterName + "=" + name})
		Expect(err).NotTo(HaveOccurred())
		Expect(operations.Items).To(BeEmpty())

		templates, err := f.Client.CreateTemplate(ctx, spec)
		Expect(err).NotTo(HaveOccurred())
		Expect(templates.Items).To(HaveLen(1))
		template := templates.Items[0]
		Expect(template.Name).To(Equal(name))
		Expect(template.UID).NotTo(BeEmpty())
		Expect(json.Unmarshal(template.Config.Raw, create)).To(Succeed())
		create.Annotations[common.AnnotationTemplateRef] = template.Name
		clusters, err := f.Client.CreateCluster(ctx, create)
		Expect(err).NotTo(HaveOccurred())
		Expect(clusters.Items).To(HaveLen(1))
		target := clusters.Items[0]
		Expect(target.UID).NotTo(BeEmpty())
		waitForOCIOperation(ctx, f.Client, target.UID, corev1.OperationCreateCluster, "", timeout.ClusterInstall)
		waitForOCIClusterRunning(ctx, f.Client, target.Name, create.KubernetesVersion, timeout.ClusterInstallShort)

		edited := create.DeepCopy()
		edited.Description = "changed template"
		template.Config.Raw, err = json.Marshal(edited)
		Expect(err).NotTo(HaveOccurred())
		updated, err := f.Client.UpdateTemplate(ctx, &template)
		Expect(err).NotTo(HaveOccurred())
		Expect(updated.Items).To(HaveLen(1))
		Expect(updated.Items[0].UID).To(Equal(template.UID))
		Expect(updated.Items[0].Config.Raw).To(MatchJSON(template.Config.Raw))
		persisted, err := f.Client.DescribeCluster(ctx, name)
		Expect(err).NotTo(HaveOccurred())
		Expect(persisted.Items).To(HaveLen(1))
		Expect(persisted.Items[0].UID).To(Equal(target.UID))
		Expect(persisted.Items[0].Annotations).To(HaveKeyWithValue(common.AnnotationTemplateRef, template.Name))
		Expect(persisted.Items[0].Description).To(Equal(initial.Description))

		err = f.Client.DeleteTemplate(ctx, template.Name)
		Expect(apierror.CodeForError(err)).To(Equal(int32(http.StatusBadRequest)))
		Expect(err.Error()).To(ContainSubstring(name))
		stillPresent, err := f.Client.DescribeTemplate(ctx, template.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(stillPresent.Items).To(HaveLen(1))
		Expect(stillPresent.Items[0].UID).To(Equal(template.UID))

		deletion := deleteOCICluster(ctx, f.Client, &target, timeout.ClusterDelete, nil)
		Expect(deletion.Spec.TargetRef.UID).To(Equal(target.UID))
		Expect(cluster.WaitForClusterNotFound(f.Client, target.Name, timeout.ClusterDelete)).To(Succeed())
		Expect(f.Client.DeleteTemplate(ctx, template.Name)).To(Succeed())
		const deletionTimeout = 5 * time.Second
		const deletionPoll = 100 * time.Millisecond
		Eventually(func() bool {
			_, err := f.Client.DescribeTemplate(ctx, template.Name)
			return apierror.IsNotFound(err)
		}, deletionTimeout, deletionPoll).Should(BeTrue())
	})
})
