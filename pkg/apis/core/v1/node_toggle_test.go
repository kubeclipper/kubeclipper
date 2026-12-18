package v1

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/emicklei/go-restful"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	clustermock "github.com/kubeclipper/kubeclipper/pkg/models/cluster/mock"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
)

func TestToggleNodeRetriesStatusUpdateConflict(t *testing.T) {
	for _, action := range []string{"disable", "enable"} {
		t.Run(action, func(t *testing.T) {
			operator := clustermock.NewMockOperator(gomock.NewController(t))
			h := &handler{clusterOperator: operator}
			service := new(restful.WebService).Path("/").Produces(restful.MIME_JSON)
			service.Route(service.PATCH("/nodes/{name}/disable").To(h.DisableNode))
			service.Route(service.PATCH("/nodes/{name}/enable").To(h.EnableNode))
			container := restful.NewContainer()
			container.Add(service)
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "agent", UID: "agent-uid", ResourceVersion: "41",
			}}
			if action == "enable" {
				node.Labels = map[string]string{common.LabelNodeDisable: "true"}
			}
			fresh := node.DeepCopy()
			fresh.ResourceVersion = "42"
			fresh.Status.Ipv4DefaultIP = "192.0.2.42"
			reads, writes := 0, 0
			operator.EXPECT().GetNodeEx(gomock.Any(), node.Name, gomock.Any()).DoAndReturn(func(_ context.Context, _, _ string) (*corev1.Node, error) {
				reads++
				if reads == 1 {
					return node.DeepCopy(), nil
				}
				return fresh.DeepCopy(), nil
			}).AnyTimes()
			operator.EXPECT().UpdateNode(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, updated *corev1.Node) (*corev1.Node, error) {
				writes++
				if writes == 1 {
					return nil, apierrors.NewConflict(schema.GroupResource{Resource: "nodes"}, node.Name, errors.New("Agent status updated"))
				}
				require.Equal(t, fresh.ResourceVersion, updated.ResourceVersion)
				return updated, nil
			}).AnyTimes()

			response := httptest.NewRecorder()
			container.ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/nodes/agent/"+action, nil))

			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			require.Equal(t, 2, reads)
			require.Equal(t, 2, writes)
			var updated corev1.Node
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &updated))
			require.Equal(t, node.UID, updated.UID)
			require.Equal(t, fresh.Status, updated.Status)
			_, disabled := updated.Labels[common.LabelNodeDisable]
			require.Equal(t, action == "disable", disabled)
		})
	}
}
