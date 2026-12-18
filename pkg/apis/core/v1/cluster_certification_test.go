package v1

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/emicklei/go-restful"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	clustermock "github.com/kubeclipper/kubeclipper/pkg/models/cluster/mock"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/generic"
)

func TestRenewImportedClusterWithoutImageRegistry(t *testing.T) {
	operator := clustermock.NewMockOperator(gomock.NewController(t))
	cluster := &corev1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "imported", UID: "imported-uid",
			Labels: map[string]string{common.LabelClusterProviderName: "imported"}},
		KubernetesVersion: "v1.36.4",
		Masters:           corev1.WorkerNodeList{{ID: "master"}},
		Status:            corev1.ClusterStatus{Phase: corev1.ClusterRunning},
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "master", UID: "master-uid"},
		Status:     corev1.NodeStatus{Ipv4DefaultIP: "192.0.2.10"},
	}
	operator.EXPECT().GetCluster(gomock.Any(), cluster.Name).Return(cluster, nil)

	store := &deleteOperationStore{}
	handler := newHandler(&generic.ServerRunOptions{}, operator, nil, store, nil, nil, nil)
	service := new(restful.WebService)
	service.Path("/").Produces(restful.MIME_JSON)
	service.Route(service.POST("/clusters/{name}/certification").To(handler.UpdateClusterCertification))
	container := restful.NewContainer()
	container.Add(service)
	operator.EXPECT().GetNodeEx(gomock.Any(), node.Name, "0").Return(node, nil).MaxTimes(1)
	operator.EXPECT().GetNodeEx(gomock.Any(), node.Name, "").Return(node, nil).MaxTimes(1)
	operator.EXPECT().UpdateCluster(gomock.Any(), gomock.Any()).Return(cluster, nil).MaxTimes(1)

	response := httptest.NewRecorder()
	container.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/clusters/imported/certification", nil))

	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Len(t, store.items, 1)
	operation := store.items[0]
	require.Equal(t, corev1.OperationUpdateCertification, operation.Spec.Action)
	require.Equal(t, cluster.UID, operation.Spec.TargetRef.UID)
	require.Len(t, operation.Spec.Steps, 2)
	for _, step := range operation.Spec.Steps {
		require.Len(t, step.Targets, 1)
		require.Equal(t, node.UID, step.Targets[0].UID)
	}
	require.Empty(t, cluster.ImageRegistry)
}
