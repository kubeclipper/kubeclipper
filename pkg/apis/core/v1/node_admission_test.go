package v1

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/emicklei/go-restful"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/kubeclipper/kubeclipper/pkg/clusteroperation"
	"github.com/kubeclipper/kubeclipper/pkg/component"
	delivery "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/models/cluster"
	mock "github.com/kubeclipper/kubeclipper/pkg/models/cluster/mock"
	operationbuilder "github.com/kubeclipper/kubeclipper/pkg/operationv2"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/generic"
)

type nodeChangeAction struct {
	name, path, operation string
	role                  common.NodeRole
	target                string
	masters, workers      []string
}

type nodeChangeCase struct {
	name, timeout string
	ids           []string
	errorText     string
}

func TestNodeChangeAdmission(t *testing.T) {
	// The operation builder probes for a reachable API port before computing
	// steps. A TCP listener on loopback suffices; no Kubernetes server is used.
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.52:6443")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, listener.Close()) })

	for _, action := range []nodeChangeAction{
		{"add", "/nodes", "add", common.NodeRoleWorker, "new", []string{"m1", "m2", "m3"}, []string{"w", "new"}},
		{"remove", "/nodes", "remove", common.NodeRoleWorker, "w", []string{"m1", "m2", "m3"}, []string{}},
		{"promote", "/nodes/convert", "", common.NodeRoleMaster, "w", []string{"m1", "m2", "m3", "w"}, []string{}},
		{"demote", "/nodes/convert", "", common.NodeRoleWorker, "m2", []string{"m1", "m3"}, []string{"w", "m2"}},
	} {
		t.Run(action.name, func(t *testing.T) {
			for _, tc := range nodeChangeCases(action.name, action.target) {
				for _, dryRun := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/dryRun=%t", tc.name, dryRun), func(t *testing.T) {
						checkNodeChangeAdmission(t, &action, tc, dryRun)
					})
				}
			}
		})
	}
}

func nodeChangeCases(action, target string) []nodeChangeCase {
	// Mixed lists prove validation precedes the existing member filter.
	filtered := "absent"
	if action == "add" {
		filtered = "w"
	}
	tests := []nodeChangeCase{
		{"duplicate", "", []string{target, target}, "duplicate node"},
		{"duplicate-filtered", "", []string{target, filtered, filtered}, "duplicate node"},
		{"empty-ID", "", []string{target, ""}, "empty node ID"},
		{"existing-filter", "", []string{target, filtered}, ""},
	}
	for _, spelling := range operationTimeoutSpellings() {
		tests = append(tests, nodeChangeCase{spelling.name, spelling.raw, []string{target}, ""})
	}
	for _, raw := range []string{"0", "59", "86401", "oops", "9223372036854775808"} {
		tests = append(tests, nodeChangeCase{"timeout-" + raw, raw, []string{target}, "invalid operation timeout"})
	}
	emptyError := "zero node"
	if action == "add" {
		emptyError = "already in use"
		tests = append(tests, nodeChangeCase{"heterogeneous", "", []string{"arm"}, "does not match cluster package plan architecture"})
	}
	if action == "remove" {
		emptyError = "already removed"
	}
	tests = append(tests, nodeChangeCase{name: "empty-list", errorText: emptyError})
	if action == "demote" {
		tests = append(tests, nodeChangeCase{"last-control-plane", "", []string{"m1", "m2", "m3"}, "at least one master must remain"})
	}
	return tests
}

func checkNodeChangeAdmission(t *testing.T, action *nodeChangeAction, tc nodeChangeCase, dryRun bool) {
	t.Helper()
	operator := mock.NewMockOperator(gomock.NewController(t))
	const version, runtimeVersion = "v1.36.4", "2.2.4"
	plan, err := delivery.EncodeResolvedArtifactPlan(&delivery.ResolvedArtifactPlan{
		KubernetesVersion: version, Arch: "amd64",
		Components: []delivery.ResolvedComponent{
			{Kind: "k8s", Name: "k8s", Version: version, Arch: "amd64"},
			{Kind: "cri", Name: "containerd", Version: runtimeVersion, Arch: "amd64"},
			{Kind: "k8s-extension", Name: "k8s-extension", Version: "v1", Arch: "amd64"},
		},
	})
	require.NoError(t, err)
	initial := &corev1.Cluster{
		ObjectMeta:        metav1.ObjectMeta{Name: "target", UID: "target-uid", ResourceVersion: "1"},
		Masters:           corev1.WorkerNodeList{{ID: "m1"}, {ID: "m2"}, {ID: "m3"}},
		Workers:           corev1.WorkerNodeList{{ID: "w"}},
		KubernetesVersion: version,
		ImageRegistry:     "images",
		ContainerRuntime:  corev1.ContainerRuntime{Type: corev1.CRIContainerd, Version: runtimeVersion},
		Networking:        corev1.Networking{IPFamily: corev1.IPFamilyIPv4},
		Status:            corev1.ClusterStatus{Phase: corev1.ClusterRunning, PackagePlan: plan},
	}
	stored := initial.DeepCopy()
	operator.EXPECT().GetClusterEx(gomock.Any(), "target", "0").DoAndReturn(
		func(context.Context, string, string) (*corev1.Cluster, error) { return stored.DeepCopy(), nil },
	).AnyTimes()
	nodeWrites, clusterWrites := 0, 0
	operator.EXPECT().GetRegistry(gomock.Any(), "images").Return(&corev1.Registry{
		RegistrySpec: corev1.RegistrySpec{Host: "example.invalid", Scheme: "https"},
	}, nil).AnyTimes()
	operator.EXPECT().GetNodeEx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, id, _ string) (*corev1.Node, error) {
			if id == "" {
				return nil, apierrors.NewNotFound(corev1.Resource("nodes"), id)
			}
			arch := "amd64"
			if id == "arm" {
				arch = "arm64"
			}
			return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: id, UID: types.UID(id)},
				Status: corev1.NodeStatus{
					Ipv4DefaultIP: admissionNodeIP(id), NodeIpv4DefaultIP: admissionNodeIP(id),
					NodeInfo: corev1.NodeSystemInfo{Arch: arch, Hostname: id},
				}}, nil
		},
	).AnyTimes()
	operator.EXPECT().GetNode(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, id string) (*corev1.Node, error) {
			return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: id}}, nil
		},
	).AnyTimes()
	nodeAnnotations := map[string]map[string]string{}
	operator.EXPECT().UpdateNode(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, node *corev1.Node) (*corev1.Node, error) {
			nodeWrites++
			nodeAnnotations[node.Name] = node.Annotations
			return node, nil
		},
	).AnyTimes()
	operator.EXPECT().UpdateCluster(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, c *corev1.Cluster) (*corev1.Cluster, error) {
			clusterWrites++
			stored = c.DeepCopy()
			return c, nil
		},
	).AnyTimes()
	ops := &backupTestOperations{}
	h := &handler{clusterOperator: operator, operationV2Store: ops, genericConfig: &generic.ServerRunOptions{}}
	res := requestNodeChange(t, h, action, tc, dryRun)
	assert.Zero(t, ops.creates, "node changes are published asynchronously")
	if tc.errorText != "" || dryRun {
		assert.Zero(t, nodeWrites)
		assert.Empty(t, nodeAnnotations)
		assert.Zero(t, clusterWrites)
		assert.Equal(t, initial, stored, "stored Cluster including PendingOperations")
	}
	if tc.errorText != "" {
		assert.Equal(t, http.StatusBadRequest, res.Code)
		if res.Code == http.StatusBadRequest {
			assert.Contains(t, res.Body.String(), tc.errorText)
		}
		return
	}
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	var result corev1.Cluster
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &result))
	assert.ElementsMatch(t, action.masters, result.Masters.GetNodeIDs())
	assert.ElementsMatch(t, action.workers, result.Workers.GetNodeIDs())
	if !dryRun {
		assert.Equal(t, 1, clusterWrites)
		if action.operation != "" {
			assert.Equal(t, 1, nodeWrites)
			assert.Equal(t, "true", nodeAnnotations[action.target][common.AnnotationOriginNode])
		} else {
			assert.Zero(t, nodeWrites)
		}
		require.Len(t, stored.PendingOperations, 1)
		wantTimeout := corev1.DefaultOperationTimeoutSecs
		if tc.timeout != "" {
			seconds, err := strconv.Atoi(tc.timeout)
			require.NoError(t, err)
			wantTimeout = strconv.Itoa(seconds)
		}
		assert.Equal(t, wantTimeout, stored.PendingOperations[0].Timeout)
		pending := stored.PendingOperations[0]
		require.Equal(t, initial.ResourceVersion, pending.ClusterResourceVersion)
		assertNodeChangePlan(t, operator, initial, &pending, wantTimeout)
	}
}

func requestNodeChange(t *testing.T, h *handler, action *nodeChangeAction, tc nodeChangeCase, dryRun bool) *httptest.ResponseRecorder {
	t.Helper()
	api := restful.NewContainer()
	api.Add(SetupWebService(h))
	nodes := make(corev1.WorkerNodeList, 0, len(tc.ids))
	for _, id := range tc.ids {
		nodes = append(nodes, corev1.WorkerNode{ID: id})
	}
	body, err := json.Marshal(map[string]any{"nodes": nodes, "role": action.role, "operation": action.operation})
	require.NoError(t, err)
	path := fmt.Sprintf("/api/core.kubeclipper.io/v1/clusters/target%s?dryRun=%t", action.path, dryRun)
	if tc.timeout != "" {
		path += "&timeout=" + url.QueryEscape(tc.timeout)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", restful.MIME_JSON)
	res := httptest.NewRecorder()
	api.ServeHTTP(res, req)
	return res
}

func admissionNodeIP(id string) string {
	return map[string]string{"m1": "127.0.0.52", "m2": "127.0.0.53", "w": "127.0.0.54", "new": "127.0.0.55", "m3": "127.0.0.56"}[id]
}

func assertNodeChangePlan(t *testing.T, operator cluster.Operator, snapshot *corev1.Cluster, pending *corev1.PendingOperation, wantTimeout string) {
	t.Helper()
	extra := &component.ExtraMetadata{
		OperationID: pending.OperationID, ClusterName: snapshot.Name, KubeVersion: snapshot.KubernetesVersion,
		CRI: snapshot.ContainerRuntime.Type, ImageRegistry: "example.invalid",
	}
	for _, node := range snapshot.Masters {
		ip := admissionNodeIP(node.ID)
		extra.Masters = append(extra.Masters, component.Node{ID: node.ID, IPv4: ip, NodeIPv4: ip, Hostname: node.ID})
	}
	for _, node := range snapshot.Workers {
		ip := admissionNodeIP(node.ID)
		extra.Workers = append(extra.Workers, component.Node{ID: node.ID, IPv4: ip, NodeIPv4: ip, Hostname: node.ID})
	}
	plan, err := clusteroperation.BuildOperationAdapter(snapshot.DeepCopy(), *pending, extra, nil, operator)
	require.NoError(t, err)
	writer := newPreflightOperationStore(t)
	op, err := operationbuilder.CreateFromCore(t.Context(), writer, operator, snapshot, plan)
	require.NoError(t, err, "publication through the real Operation registry")
	require.Equal(t, 1, writer.backend.created)
	assert.Equal(t, wantTimeout, op.Labels[common.LabelTimeoutSeconds])
	seconds, err := strconv.Atoi(wantTimeout)
	require.NoError(t, err)
	assert.Equal(t, time.Duration(seconds)*time.Second, op.Spec.Timeout.Duration)
}
