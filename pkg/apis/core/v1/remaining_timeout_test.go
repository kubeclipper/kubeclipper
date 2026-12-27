package v1

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emicklei/go-restful"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	operationbuilder "github.com/kubeclipper/kubeclipper/pkg/operationv2"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/generic"
)

type timeoutRoute struct {
	name, method, suffix, body, action string
	phase                              corev1.ClusterPhase
}

const nfsAddon = `{"name":"nfs-csi","version":"v1","config":{"namespace":"kube-system","serverAddr":"192.0.2.30",` +
	`"sharedPath":"/data","scName":"test-nfs","reclaimPolicy":"Delete"}}`

func TestRemainingOperationTimeoutAdmission(t *testing.T) {
	for _, route := range []timeoutRoute{
		{"delete", http.MethodDelete, "", "", corev1.OperationDeleteCluster, corev1.ClusterTerminating},
		{"plugin-install", http.MethodPatch, "/plugins", `{"addons":[` + nfsAddon + `]}`,
			corev1.OperationInstallComponents, corev1.ClusterUpdating},
		{"plugin-uninstall", http.MethodPatch, "/plugins", `{"uninstall":true,"addons":[{"name":"nfs-csi","version":"v1"}]}`,
			corev1.OperationUninstallComponents, corev1.ClusterUpdating},
		{"certification", http.MethodPost, "/certification", "", corev1.OperationUpdateCertification, corev1.ClusterUpdating},
	} {
		t.Run(route.name, func(t *testing.T) {
			spellings := operationTimeoutSpellings()
			for _, raw := range []string{"0", "59", "86401", "oops", "-60", "60s", "9223372036854775808"} {
				spellings = append(spellings, timeoutSpelling{name: "invalid-" + raw, raw: raw})
			}
			for _, spelling := range spellings {
				for _, dryRun := range []bool{true, false} {
					t.Run(fmt.Sprintf("%s/dryRun=%t", spelling.name, dryRun), func(t *testing.T) {
						checkRemainingOperationTimeout(t, &route, spelling, dryRun)
					})
				}
			}
		})
	}
}

func checkRemainingOperationTimeout(t *testing.T, route *timeoutRoute, spelling timeoutSpelling, dryRun bool) {
	t.Helper()
	initial := deleteClusterFixture(corev1.ClusterRunning)
	initial.ImageRegistry = "images"
	initial.Status.Registries = []corev1.RegistrySpec{timeoutFixtureRegistry}
	if route.action == corev1.OperationUninstallComponents {
		require.NoError(t, json.Unmarshal([]byte("["+nfsAddon+"]"), &initial.Addons))
	}
	operator := &timeoutFixtureOperator{deleteClusterOperator{current: initial.DeepCopy()}}
	ops := &timeoutFixtureOperations{newPreflightOperationStore(t)}
	h := newHandler(&generic.ServerRunOptions{}, operator, nil, ops, nil, nil, nil)
	api := restful.NewContainer()
	api.Add(SetupWebService(h))

	path := fmt.Sprintf("/api/core.kubeclipper.io/v1/clusters/demo%s?dryRun=%t", route.suffix, dryRun)
	if spelling.raw != "" {
		path += "&timeout=" + url.QueryEscape(spelling.raw)
	}
	req := httptest.NewRequestWithContext(t.Context(), route.method, path, strings.NewReader(route.body))
	if route.body != "" {
		req.Header.Set("Content-Type", restful.MIME_JSON)
	}
	res := httptest.NewRecorder()
	api.ServeHTTP(res, req)
	assert.Zero(t, operator.deleteCalls)
	invalid := spelling.canonical == ""
	if dryRun || invalid {
		assert.Zero(t, operator.updateCalls)
		assert.Equal(t, initial, operator.current)
		assert.Zero(t, ops.attempts)
		assert.Zero(t, ops.backend.created)
	}
	if invalid {
		assert.Equal(t, http.StatusBadRequest, res.Code, res.Body.String())
		assert.Contains(t, res.Body.String(), "invalid operation timeout")
		return
	}

	assert.Equal(t, http.StatusOK, res.Code, res.Body.String())
	if dryRun {
		return
	}
	assert.Equal(t, 1, operator.updateCalls)
	assert.Equal(t, route.phase, operator.current.Status.Phase)
	if operationbuilder.IsComponentAction(route.action) {
		require.Zero(t, ops.attempts, "components are published after the request")
		require.NotEmpty(t, operator.current.Annotations[operationbuilder.ComponentPlanAnnotation])
		require.NoError(t, operationbuilder.PublishComponentPlan(t.Context(), operator.current, ops))
	}
	require.Equal(t, 1, ops.backend.created)
	require.NotNil(t, ops.last)
	assert.Equal(t, route.action, ops.last.Spec.Action)
	assert.Equal(t, spelling.canonical, ops.last.Labels[common.LabelTimeoutSeconds])
	seconds, err := strconv.Atoi(spelling.canonical)
	require.NoError(t, err)
	assert.Equal(t, time.Duration(seconds)*time.Second, ops.last.Spec.Timeout.Duration)
}

var timeoutFixtureRegistry = corev1.RegistrySpec{Host: "registry.example.invalid", Scheme: "https"}

type timeoutFixtureOperator struct{ deleteClusterOperator }

func (o *timeoutFixtureOperator) GetCluster(ctx context.Context, name string) (*corev1.Cluster, error) {
	return o.GetClusterEx(ctx, name, "")
}

func (*timeoutFixtureOperator) GetRegistry(context.Context, string) (*corev1.Registry, error) {
	return &corev1.Registry{RegistrySpec: timeoutFixtureRegistry}, nil
}

type timeoutFixtureOperations struct{ *preflightOperationStore }

func (*timeoutFixtureOperations) GetOperation(_ context.Context, name, _ string) (*operations.Operation, error) {
	return nil, apierrors.NewNotFound(operations.Resource(operations.ResourceOperations), name)
}

func (*timeoutFixtureOperations) ListOperations(context.Context, types.UID, string) (*operations.OperationList, error) {
	return &operations.OperationList{}, nil
}
