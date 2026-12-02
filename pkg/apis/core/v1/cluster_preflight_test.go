package v1

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/emicklei/go-restful"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mockcluster "github.com/kubeclipper/kubeclipper/pkg/models/cluster/mock"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
)

type preflightRoundTripper func(*http.Request) (*http.Response, error)

func (f preflightRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestCreateClusterEnforcesPreflightBeforePersisting(t *testing.T) {
	for _, tc := range []struct {
		name   string
		path   string
		status corev1.PreflightStatus
		want   int
		writes bool
	}{
		{"preview only", "/clusters/preflight", corev1.PreflightPassed, http.StatusOK, false},
		{"new warnings", "/clusters", corev1.PreflightWarning, http.StatusUnprocessableEntity, false},
		{"confirmed warning", "/clusters?acceptPreflightWarnings=true", corev1.PreflightWarning, http.StatusInternalServerError, true},
		{"port conflict cannot be overridden", "/clusters?acceptPreflightWarnings=true", corev1.PreflightFailed, http.StatusUnprocessableEntity, false},
		{"unverified cannot be overridden", "/clusters?acceptPreflightWarnings=true", corev1.PreflightUnverified, http.StatusUnprocessableEntity, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			operator := mockcluster.NewMockOperator(gomock.NewController(t))
			c := c1.DeepCopy()
			c.Masters, c.Workers, c.ImageRegistry = c.Masters[:1], nil, ""
			c.Annotations = map[string]string{common.AnnotationOnlyInstallKubernetesComp: ""}
			c.ContainerRuntime = corev1.ContainerRuntime{Type: corev1.CRIContainerd, Version: "2.2.4", DataRootDir: "/data/containerd"}
			c.KubernetesVersion = "v1.37.0"
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: c.Masters[0].ID}, Status: corev1.NodeStatus{Ipv4DefaultIP: "192.0.2.10", AgentLogPort: 18080}}
			operator.EXPECT().GetNodeEx(gomock.Any(), node.Name, "0").Return(node, nil).Times(2)
			operator.EXPECT().GetClusterEx(gomock.Any(), c.Name, "0").Return(nil, apierrors.NewNotFound(corev1.Resource("clusters"), c.Name))
			operator.EXPECT().ListNodes(gomock.Any(), gomock.Any()).Return(&corev1.NodeList{Items: []corev1.Node{*node}}, nil)
			if tc.writes {
				operator.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).Return(nil, errors.New("reached cluster write"))
			}
			h := &handler{
				clusterOperator: operator,
				preflightClient: &http.Client{Transport: preflightRoundTripper(func(req *http.Request) (*http.Response, error) {
					if req.URL.Host != "192.0.2.10:18080" || req.URL.Path != corev1.AgentClusterPreflightPath {
						t.Error("unexpected agent endpoint", req.URL)
					}
					var input corev1.NodePreflightRequest
					if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
						return nil, err
					}
					if !input.ControlPlane || input.ContainerdVersion == nil || *input.ContainerdVersion != "2.2.4" {
						t.Error("unexpected probe input", input)
					}
					ports := corev1.PreflightCheck{Name: "ports", Status: corev1.PreflightPassed}
					glibc := corev1.PreflightCheck{Name: "glibc", Status: tc.status}
					if tc.status == corev1.PreflightFailed {
						ports.Status = corev1.PreflightFailed
						ports.Reason = "TCP ports already in use: 6443"
						glibc.Status = corev1.PreflightPassed
					}
					checks := []corev1.PreflightCheck{
						{Name: "cpu", Status: corev1.PreflightPassed},
						{Name: "memory", Status: corev1.PreflightPassed},
						ports,
						glibc,
					}
					for _, path := range input.DataPaths {
						checks = append(checks, corev1.PreflightCheck{Name: "disk", Path: path, Status: corev1.PreflightPassed})
					}
					payload, err := json.Marshal(checks)
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(payload))}, err
				})},
			}
			container := restful.NewContainer()
			container.Add(SetupWebService(h))
			payload, err := json.Marshal(c)
			require.NoError(t, err)
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/core.kubeclipper.io/v1"+tc.path, bytes.NewReader(payload))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			container.ServeHTTP(response, request)
			require.Equal(t, tc.want, response.Code, response.Body.String())
			if tc.writes {
				require.Contains(t, response.Body.String(), "reached cluster write")
			} else {
				require.Contains(t, response.Body.String(), node.Status.Ipv4DefaultIP)
			}
			if tc.status == corev1.PreflightFailed {
				require.Contains(t, response.Body.String(), "TCP ports already in use: 6443")
			}
		})
	}
}
