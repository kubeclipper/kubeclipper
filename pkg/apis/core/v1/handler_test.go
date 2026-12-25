/*
 *
 *  * Copyright 2021 KubeClipper Authors.
 *  *
 *  * Licensed under the Apache License, Version 2.0 (the "License");
 *  * you may not use this file except in compliance with the License.
 *  * You may obtain a copy of the License at
 *  *
 *  *     http://www.apache.org/licenses/LICENSE-2.0
 *  *
 *  * Unless required by applicable law or agreed to in writing, software
 *  * distributed under the License is distributed on an "AS IS" BASIS,
 *  * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *  * See the License for the specific language governing permissions and
 *  * limitations under the License.
 *
 */

package v1

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/emicklei/go-restful"
	"github.com/golang/mock/gomock"
	kubev1 "k8s.io/api/core/v1"
	apimachineryErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"

	"github.com/kubeclipper/kubeclipper/pkg/client/clientrest"
	"github.com/kubeclipper/kubeclipper/pkg/models"
	clusterstore "github.com/kubeclipper/kubeclipper/pkg/models/cluster"
	mock "github.com/kubeclipper/kubeclipper/pkg/models/cluster/mock"
	operationv2store "github.com/kubeclipper/kubeclipper/pkg/models/operationv2"
	"github.com/kubeclipper/kubeclipper/pkg/query"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/utils/strutil"
)

func TestUpdateBackupChangesOnlyDescription(t *testing.T) {
	original := &v1.Backup{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "snapshot",
			UID:             "snapshot-uid",
			ResourceVersion: "42",
			Annotations: map[string]string{
				common.AnnotationDescription: "before",
				"test.example/keep":          "value",
			},
		},
		BackupPointName: "storage",
		ClusterNodes:    map[string]string{"node": "master"},
		Status: v1.BackupStatus{
			ClusterBackupStatus: v1.ClusterBackupAvailable,
			KubernetesVersion:   "v1.36.4",
			FileName:            "snapshot.db",
			BackupFileSize:      1024,
			BackupFileMD5:       "d41d8cd98f00b204e9800998ecf8427e",
		},
	}
	want := original.DeepCopy()
	want.Annotations[common.AnnotationDescription] = "after"

	operator := mock.NewMockOperator(gomock.NewController(t))
	gomock.InOrder(
		operator.EXPECT().GetBackupEx(gomock.Any(), "cluster", original.Name).Return(original.DeepCopy(), nil),
		operator.EXPECT().UpdateBackup(gomock.Any(), gomock.Eq(want)).Return(want, nil),
	)
	handler := newHandler(nil, operator, nil, nil, nil, nil, nil)
	container := restful.NewContainer()
	ws := new(restful.WebService)
	ws.Path("/").Consumes(restful.MIME_JSON).Produces(restful.MIME_JSON)
	ws.Route(ws.PUT("/clusters/{cluster}/backups/{backup}").To(handler.UpdateBackup))
	container.Add(ws)

	requestBody := want.DeepCopy()
	requestBody.Name = "unrelated"
	requestBody.BackupPointName = "different-storage"
	requestBody.ClusterNodes = nil
	requestBody.Status = v1.BackupStatus{ClusterBackupStatus: v1.ClusterBackupError}
	requestBody.Annotations["test.example/keep"] = "different"
	body, err := json.Marshal(requestBody)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPut, "/clusters/cluster/backups/snapshot", strings.NewReader(string(body)))
	request.Header.Set("Content-Type", restful.MIME_JSON)
	request.Header.Set("Accept", restful.MIME_JSON)
	response := httptest.NewRecorder()
	container.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("update backup status = %d, body = %s", response.Code, response.Body)
	}
	var actual v1.Backup
	if err := json.Unmarshal(response.Body.Bytes(), &actual); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(&actual, want) {
		t.Fatalf("updated backup = %+v, want %+v", actual, *want)
	}
}

func TestDescribeBackupPoint(t *testing.T) {
	notFound := apimachineryErrors.NewNotFound(v1.Resource("backuppoints"), "fixture")
	point := &v1.BackupPoint{
		ObjectMeta:  metav1.ObjectMeta{Name: "fixture", ResourceVersion: "42"},
		StorageType: "FS",
		Description: "backup point fixture",
		FsConfig:    &v1.FsConfig{BackupRootDir: "/backup"},
	}
	tests := []struct {
		name    string
		version string
		point   *v1.BackupPoint
		err     error
		status  int
	}{
		{name: "missing", err: notFound, status: http.StatusNotFound},
		{name: "wrapped missing", version: "17", err: fmt.Errorf("lookup: %w", notFound), status: http.StatusNotFound},
		{name: "existing", point: point, status: http.StatusOK},
		{name: "existing explicit version", version: "42", point: point, status: http.StatusOK},
		{name: "storage failure", err: errors.New("storage unavailable"), status: http.StatusInternalServerError},
		{name: "timeout", err: context.DeadlineExceeded, status: http.StatusInternalServerError},
		{name: "untyped not found", err: errors.New("storage endpoint not found"), status: http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			operator := mock.NewMockOperator(ctrl)
			version := tt.version
			if version == "" {
				version = "0"
			}
			operator.EXPECT().GetBackupPointEx(gomock.Any(), "fixture", version).Return(tt.point, tt.err)
			container := restful.NewContainer()
			container.Add(SetupWebService(newHandler(nil, operator, nil, nil, nil, nil, nil)))
			path := "/api/core.kubeclipper.io/v1/backuppoints/fixture"
			if tt.version != "" {
				path += "?resourceVersion=" + tt.version
			}
			request := httptest.NewRequest(http.MethodGet, path, nil)
			request.Header.Set("Accept", "application/json")
			response := httptest.NewRecorder()
			container.ServeHTTP(response, request)
			if response.Code != tt.status {
				t.Fatalf("status = %d, want %d; body: %s", response.Code, tt.status, response.Body.String())
			}
			if tt.err == nil {
				var got v1.BackupPoint
				if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(&got, tt.point) {
					t.Fatalf("object = %#v, want %#v", &got, tt.point)
				}
				return
			}
			var got struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
				Reason  string `json:"reason"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			message := "Internal server error"
			if tt.status == http.StatusNotFound {
				message = "Object not found"
			}
			if got.Code != tt.status || got.Message != message || got.Reason != tt.err.Error() {
				t.Fatalf("unexpected error response: %+v", got)
			}
		})
	}
}

func TestDescribeCronBackup(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		status int
	}{
		{"missing", apimachineryErrors.NewNotFound(v1.Resource("cronbackups"), "fixture"), http.StatusNotFound},
		{"wrapped missing", fmt.Errorf("lookup: %w", apimachineryErrors.NewNotFound(v1.Resource("cronbackups"), "fixture")), http.StatusNotFound},
		{"storage failure", errors.New("storage unavailable"), http.StatusInternalServerError},
		{"untyped not found", errors.New("storage endpoint not found"), http.StatusInternalServerError},
		{"existing", nil, http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			operator := mock.NewMockOperator(gomock.NewController(t))
			cron := &v1.CronBackup{ObjectMeta: metav1.ObjectMeta{Name: "fixture"}}
			operator.EXPECT().GetCronBackupEx(gomock.Any(), "fixture", "0").Return(cron, tt.err)
			container := restful.NewContainer()
			container.Add(SetupWebService(newHandler(nil, operator, nil, nil, nil, nil, nil)))
			response := httptest.NewRecorder()
			container.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/core.kubeclipper.io/v1/cronbackups/fixture", nil))
			if response.Code != tt.status {
				t.Fatalf("status = %d, want %d; body: %s", response.Code, tt.status, response.Body.String())
			}
		})
	}
}

func TestPluginRejectsInvalidTimeoutBeforeMutation(t *testing.T) {
	for _, timeout := range []string{"abc", "0", "-1", "45", "86401", "9223372036854775807"} {
		t.Run(timeout, func(t *testing.T) {
			operator := mock.NewMockOperator(gomock.NewController(t))
			container := restful.NewContainer()
			container.Add(SetupWebService(newHandler(nil, operator, nil, nil, nil, nil, nil)))
			request := httptest.NewRequest(http.MethodPatch, "/api/core.kubeclipper.io/v1/clusters/demo/plugins?timeout="+timeout, strings.NewReader(`{}`))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			container.ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body: %s", response.Code, response.Body.String())
			}
		})
	}
}

func TestPluginAcceptsValidTimeout(t *testing.T) {
	for _, timeout := range []string{"", "60", "86400"} {
		t.Run(timeout, func(t *testing.T) {
			operator := mock.NewMockOperator(gomock.NewController(t))
			operator.EXPECT().GetClusterEx(gomock.Any(), "demo", "").Return(nil, apimachineryErrors.NewNotFound(v1.Resource("clusters"), "demo"))
			container := restful.NewContainer()
			container.Add(SetupWebService(newHandler(nil, operator, nil, nil, nil, nil, nil)))
			request := httptest.NewRequest(http.MethodPatch, "/api/core.kubeclipper.io/v1/clusters/demo/plugins?timeout="+timeout, strings.NewReader(`{}`))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			container.ServeHTTP(response, request)
			if response.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404; body: %s", response.Code, response.Body.String())
			}
		})
	}
}

func TestDescribeBackupPointDeclaresNotFound(t *testing.T) {
	for _, route := range SetupWebService(newHandler(nil, nil, nil, nil, nil, nil, nil)).Routes() {
		if route.Method == http.MethodGet && route.Path == "/api/core.kubeclipper.io/v1/backuppoints/{name}" {
			if _, ok := route.ResponseErrors[http.StatusNotFound]; !ok {
				t.Fatal("backup point GET does not declare its 404 response")
			}
			return
		}
	}
	t.Fatal("backup point GET route not found")
}

func TestTemplateMissingEndpointsReturnNotFound(t *testing.T) {
	notFound := apimachineryErrors.NewNotFound(v1.Resource("templates"), "missing")
	tests := []struct {
		name   string
		method string
		path   string
		body   string
		setup  func(*mock.MockOperator)
		route  func(*restful.WebService, *handler)
	}{
		{
			name:   "get",
			method: http.MethodGet,
			path:   "/templates/missing",
			setup: func(operator *mock.MockOperator) {
				operator.EXPECT().GetTemplateEx(gomock.Any(), "missing", "0").Return(nil, notFound)
			},
			route: func(ws *restful.WebService, h *handler) {
				ws.Route(ws.GET("/templates/{name}").To(h.DescribeTemplate))
			},
		},
		{
			name:   "update",
			method: http.MethodPut,
			path:   "/templates/missing",
			body:   `{"metadata":{"name":"missing"}}`,
			setup: func(operator *mock.MockOperator) {
				operator.EXPECT().UpdateTemplate(gomock.Any(), gomock.Any()).Return(nil, notFound)
			},
			route: func(ws *restful.WebService, h *handler) {
				ws.Route(ws.PUT("/templates/{name}").To(h.UpdateTemplate))
			},
		},
		{
			name:   "delete",
			method: http.MethodDelete,
			path:   "/templates/missing",
			setup: func(operator *mock.MockOperator) {
				// the reference guard lists clusters before deleting (R29)
				operator.EXPECT().ListClusters(gomock.Any(), gomock.Any()).Return(&v1.ClusterList{}, nil)
				operator.EXPECT().DeleteTemplate(gomock.Any(), "missing").Return(notFound)
			},
			route: func(ws *restful.WebService, h *handler) {
				ws.Route(ws.DELETE("/templates/{name}").To(h.DeleteTemplate))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			operator := mock.NewMockOperator(ctrl)
			tt.setup(operator)
			container := restful.NewContainer()
			ws := new(restful.WebService)
			ws.Path("/").Consumes(restful.MIME_JSON).Produces(restful.MIME_JSON)
			tt.route(ws, newHandler(nil, operator, nil, nil, nil, nil, nil))
			container.Add(ws)
			request := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Accept", "application/json")
			response := httptest.NewRecorder()
			container.ServeHTTP(response, request)
			if response.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want %d; body: %s", response.Code, http.StatusNotFound, response.Body.String())
			}
		})
	}
}

func TestPreCheckCloudProviderRejectsInvalidKubeconfig(t *testing.T) {
	ctrl := gomock.NewController(t)
	operator := mock.NewMockOperator(ctrl)
	operator.EXPECT().GetCluster(gomock.Any(), "external-fixture").Return(nil,
		apimachineryErrors.NewNotFound(v1.Resource("clusters"), "external-fixture"))
	operator.EXPECT().ListCloudProviders(gomock.Any(), gomock.Any()).Return(&v1.CloudProviderList{}, nil)

	container := restful.NewContainer()
	ws := new(restful.WebService)
	ws.Path("/").Consumes(restful.MIME_JSON).Produces(restful.MIME_JSON)
	ws.Route(ws.POST("/cloudproviders/precheck").To(newHandler(nil, operator, nil, nil, nil, nil, nil).PreCheckCloudProvider))
	container.Add(ws)

	body := `{"metadata":{"name":"fixture"},"type":"kubeadm","config":{"clusterName":"external-fixture","kubeConfig":"!"}}`
	request := httptest.NewRequest(http.MethodPost, "/cloudproviders/precheck", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response := httptest.NewRecorder()
	container.ServeHTTP(response, request)

	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body: %s", response.Code, http.StatusBadRequest, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), "kubeconfig decode failed") {
		t.Fatalf("response body = %q, want kubeconfig decode error", response.Body.String())
	}
}

func TestPreCheckCloudProviderRejectsUnsupportedType(t *testing.T) {
	ctrl := gomock.NewController(t)
	operator := mock.NewMockOperator(ctrl)
	container := restful.NewContainer()
	ws := new(restful.WebService)
	ws.Path("/").Consumes(restful.MIME_JSON).Produces(restful.MIME_JSON)
	ws.Route(ws.POST("/cloudproviders/precheck").To(newHandler(nil, operator, nil, nil, nil, nil, nil).PreCheckCloudProvider))
	container.Add(ws)

	body := `{"metadata":{"name":"fixture"},"type":"unsupported"}`
	request := httptest.NewRequest(http.MethodPost, "/cloudproviders/precheck", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response := httptest.NewRecorder()
	container.ServeHTTP(response, request)

	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body: %s", response.Code, http.StatusBadRequest, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), "not support") {
		t.Fatalf("response body = %q, want unsupported provider error", response.Body.String())
	}
}

// fakeOperationStore serves the deletion-operation lookups of activeDeletionOp
// from an in-memory map; missing names surface as real NotFound errors.
type fakeOperationStore struct {
	operationv2store.Store
	ops map[string]*operations.Operation
}

func (f *fakeOperationStore) GetOperation(ctx context.Context, name, resourceVersion string) (*operations.Operation, error) {
	if o, ok := f.ops[name]; ok {
		return o, nil
	}
	return nil, apimachineryErrors.NewNotFound(
		schema.GroupResource{Group: "operations.kubeclipper.io", Resource: "operations"}, name)
}

// A repeated delete request must reuse the committed cleanup task instead of
// creating duplicate side effects: a running operation is returned, while a
// terminal-failed or missing one falls through to a fresh retry attempt.
func TestActiveDeletionOp(t *testing.T) {
	running := &operations.Operation{}
	running.Name = "del-op"
	running.Status.Phase = operations.OperationRunning
	failed := &operations.Operation{}
	failed.Name = "del-op"
	failed.Status.Phase = operations.OperationFailed
	backupWithLabel := func() *v1.Backup {
		b := &v1.Backup{}
		b.Name = "backup-1"
		b.Labels = map[string]string{common.LabelDeleteOperationName: "del-op"}
		return b
	}

	// no committed deletion task
	h := newHandler(nil, nil, nil, &fakeOperationStore{ops: map[string]*operations.Operation{}}, nil, nil, nil)
	if h.activeDeletionOp(context.Background(), &v1.Backup{}) != nil {
		t.Fatalf("activeDeletionOp = non-nil, want nil without label")
	}

	// still running → reuse the same task
	h = newHandler(nil, nil, nil, &fakeOperationStore{ops: map[string]*operations.Operation{"del-op": running}}, nil, nil, nil)
	if h.activeDeletionOp(context.Background(), backupWithLabel()) == nil {
		t.Fatalf("activeDeletionOp = nil, want the running operation")
	}

	// terminal-failed → retry path
	h = newHandler(nil, nil, nil, &fakeOperationStore{ops: map[string]*operations.Operation{"del-op": failed}}, nil, nil, nil)
	if h.activeDeletionOp(context.Background(), backupWithLabel()) != nil {
		t.Fatalf("activeDeletionOp = non-nil, want nil for a failed operation")
	}

	// operation gone → retry path
	h = newHandler(nil, nil, nil, &fakeOperationStore{ops: map[string]*operations.Operation{}}, nil, nil, nil)
	if h.activeDeletionOp(context.Background(), backupWithLabel()) != nil {
		t.Fatalf("activeDeletionOp = non-nil, want nil for a missing operation")
	}
}

// Deleting a backup moves it into the deleting state with the cleanup
// operation recorded, and — the orphaned-file fix — keeps the record itself.
func TestCommitBackupDeletion(t *testing.T) {
	ctrl := gomock.NewController(t)
	m := mock.NewMockOperator(ctrl)
	h := newHandler(nil, m, nil, nil, nil, nil, nil)

	var saved *v1.Backup
	m.EXPECT().UpdateBackup(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, b *v1.Backup) (*v1.Backup, error) {
			saved = b
			return b, nil
		})

	b := &v1.Backup{}
	b.Name = "backup-1"
	b.Status.ClusterBackupStatus = v1.ClusterBackupAvailable
	if err := h.commitBackupDeletion(context.Background(), b, "del-op"); err != nil {
		t.Fatalf("commitBackupDeletion: %v", err)
	}
	if b.Status.ClusterBackupStatus != v1.ClusterBackupDeleting {
		t.Fatalf("status = %q, want deleting", b.Status.ClusterBackupStatus)
	}
	if b.Labels[common.LabelDeleteOperationName] != "del-op" {
		t.Fatalf("delete operation label = %q, want del-op", b.Labels[common.LabelDeleteOperationName])
	}
	if saved == nil || saved.Name != "backup-1" {
		t.Fatalf("UpdateBackup was not called with the backup")
	}
}

func newBackupHandler(t *testing.T, backups []v1.Backup) (*handler, *mock.MockOperator) {
	t.Helper()
	ctrl := gomock.NewController(t)
	m := mock.NewMockOperator(ctrl)
	list := &v1.BackupList{Items: backups}
	m.EXPECT().ListBackups(gomock.Any(), gomock.Any()).Return(list, nil).AnyTimes()
	h := newHandler(nil, m, nil, nil, nil, nil, nil)
	return h, m
}

// newCheckHandler wires a handler whose operator reports the given nodes;
// GetClusterEx always answers "not found" so the duplicate-name gate passes.
func newCheckHandler(t *testing.T, nodes []v1.Node) (*handler, *mock.MockOperator) {
	t.Helper()
	ctrl := gomock.NewController(t)
	m := mock.NewMockOperator(ctrl)
	m.EXPECT().GetClusterEx(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	m.EXPECT().ListNodes(gomock.Any(), gomock.Any()).Return(&v1.NodeList{Items: nodes}, nil).AnyTimes()
	h := newHandler(nil, m, nil, nil, nil, nil, nil)
	return h, m
}

// Regression for the R7 finding: the describe endpoint previously passed
// resourceVersion into GetBackupEx as the backup name, so every existing
// backup was reported as NotFound.
func TestFindBackupExisting(t *testing.T) {
	backups := []v1.Backup{}
	b1 := v1.Backup{}
	b1.Name = "cluster-a-manual-1"
	backups = append(backups, b1)
	b2 := v1.Backup{}
	b2.Name = "cluster-b-cron-2"
	backups = append(backups, b2)

	h, _ := newBackupHandler(t, backups)

	got, err := h.findBackup(context.Background(), "cluster-b-cron-2")
	if err != nil {
		t.Fatalf("findBackup existing backup failed: %v", err)
	}
	if got.Name != "cluster-b-cron-2" {
		t.Fatalf("got backup %q, want cluster-b-cron-2", got.Name)
	}
}

func TestFindBackupNotFound(t *testing.T) {
	backups := []v1.Backup{}
	b1 := v1.Backup{}
	b1.Name = "cluster-a-manual-1"
	backups = append(backups, b1)

	h, _ := newBackupHandler(t, backups)

	_, err := h.findBackup(context.Background(), "no-such-backup")
	if err == nil {
		t.Fatalf("expected NotFound for missing backup")
	}
	if !apimachineryErrors.IsNotFound(err) {
		t.Fatalf("error = %v, want NotFound", err)
	}
}

// Regression test for R7 N9: the default watch timeout must be in seconds,
// not nanoseconds — a nanosecond-scale timer fires before the watch loop
// starts and closes the stream immediately.
func TestDefaultWatchTimeout(t *testing.T) {
	if got := defaultWatchTimeout(&query.Query{}); got < query.MinTimeoutSeconds*time.Second {
		t.Fatalf("default watch timeout %v is below MinTimeoutSeconds", got)
	}
	seconds := int64(42)
	if got := defaultWatchTimeout(&query.Query{TimeoutSeconds: &seconds}); got != 42*time.Second {
		t.Fatalf("explicit TimeoutSeconds not honored: got %v, want 42s", got)
	}
}

// createClusterCheck fixture: the cluster passes the dual-stack/overlap
// gates unless pods/svcs say otherwise, and claims exactly the given nodes.
func checkClusterFixture(pods, svcs []string, nodeIDs ...string) *v1.Cluster {
	c := &v1.Cluster{}
	c.Name = "r9-check"
	c.ImageRegistry = "kc-package-registry"
	c.ContainerRuntime.Type = v1.CRIContainerd
	c.Networking.Pods.CIDRBlocks = pods
	c.Networking.Services.CIDRBlocks = svcs
	for _, id := range nodeIDs {
		c.Masters = append(c.Masters, v1.WorkerNode{ID: id})
	}
	return c
}

func checkNodeFixture(name, ip string) v1.Node {
	n := v1.Node{}
	n.Name = name
	n.Status.NodeIpv4DefaultIP = ip
	return n
}

func TestCreateClusterCheckRejectsRepeatedNodeRoles(t *testing.T) {
	for _, role := range []string{"master", "worker", "both"} {
		t.Run(role, func(t *testing.T) {
			h, _ := newCheckHandler(t, nil)
			c := checkClusterFixture([]string{"172.27.0.0/16"}, []string{"10.98.0.0/16"}, "node-a")
			switch role {
			case "master":
				c.Masters = append(c.Masters, v1.WorkerNode{ID: "node-a"})
			case "worker":
				c.Workers = v1.WorkerNodeList{{ID: "node-b"}, {ID: "node-b"}}
			case "both":
				c.Workers = v1.WorkerNodeList{{ID: "node-a"}}
			}
			if err := h.createClusterCheck(context.Background(), c); err == nil || !strings.Contains(err.Error(), "duplicate node") {
				t.Fatalf("expected duplicate node rejection, got %v", err)
			}
		})
	}
}

func TestClusterCreateRejectsInvalidRequestsBeforeWriting(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		change     func(*v1.Cluster)
	}{
		{"no control plane", "cluster must have one master node", func(c *v1.Cluster) {
			c.Workers, c.Masters = c.Masters, nil
		}},
		{"repeated node", "duplicate node", func(c *v1.Cluster) {
			c.Workers = c.Masters
		}},
		{"occupied node", "some nodes in used or disabled", func(c *v1.Cluster) {
			c.Masters = v1.WorkerNodeList{{ID: "node-b"}}
		}},
		{"different regions", ErrNodesRegionDifferent.Error(), func(c *v1.Cluster) {
			c.Workers = v1.WorkerNodeList{{ID: "node-b"}}
		}},
		{"invalid Pod subnet", "invalid cluster networking", func(c *v1.Cluster) {
			c.Networking.Pods.CIDRBlocks = []string{"10.0.0.0/33"}
		}},
		{"overlapping networks", "overlaps", func(c *v1.Cluster) {
			c.Networking.Pods.CIDRBlocks = []string{"10.96.1.0/24"}
		}},
		{"node network collision", "conflicts with node node-a", func(c *v1.Cluster) {
			c.Networking.Pods.CIDRBlocks = []string{"192.168.4.0/24"}
		}},
		{"retired Docker CRI", "Docker CRI is not supported", func(c *v1.Cluster) {
			c.ContainerRuntime.Type = "docker"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			free := checkNodeFixture("node-a", "192.168.4.11")
			free.Labels = map[string]string{common.LabelTopologyRegion: "east"}
			busy := checkNodeFixture("node-b", "192.168.5.11")
			busy.Labels = map[string]string{common.LabelTopologyRegion: "west", common.LabelNodeRole: "worker"}
			h, operator := newCheckHandler(t, []v1.Node{free})
			registry := &v1.Registry{RegistrySpec: v1.RegistrySpec{Host: "registry.example.invalid", Scheme: "https"}}
			operator.EXPECT().GetRegistry(gomock.Any(), "kc-package-registry").Return(registry, nil).AnyTimes()
			operator.EXPECT().GetNodeEx(gomock.Any(), free.Name, "0").Return(&free, nil).AnyTimes()
			operator.EXPECT().GetNodeEx(gomock.Any(), busy.Name, "0").Return(&busy, nil).AnyTimes()
			// The checked handler has no storage expectations for creating the cluster or its Operation.
			cluster := checkClusterFixture([]string{"172.25.0.0/16"}, []string{"10.96.0.0/12"}, free.Name)
			cluster.KubernetesVersion = "v1.36.4"
			tc.change(cluster)
			body, err := json.Marshal(cluster)
			if err != nil {
				t.Fatal(err)
			}
			ws := new(restful.WebService).Consumes(restful.MIME_JSON).Produces(restful.MIME_JSON)
			ws.Route(ws.POST("/clusters").To(h.CreateClusters))
			container := restful.NewContainer()
			container.Add(ws)
			req := httptest.NewRequest(http.MethodPost, "/clusters", bytes.NewReader(body))
			req.Header.Set("Content-Type", restful.MIME_JSON)
			res := httptest.NewRecorder()
			container.ServeHTTP(res, req)
			if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), tc.want) {
				t.Fatalf("create returned %d with %s, want HTTP 400 containing %q", res.Code, res.Body, tc.want)
			}
		})
	}
}

func TestCreateClusterCheckOverlapRejectedBeforeStore(t *testing.T) {
	h, _ := newCheckHandler(t, nil)
	// no store expectations: any GetClusterEx/ListNodes call fails the test
	c := checkClusterFixture([]string{"10.96.0.0/16"}, []string{"10.96.0.0/12"}, "node-1")
	err := h.createClusterCheck(context.Background(), c)
	if err == nil || !strings.Contains(err.Error(), "overlaps") {
		t.Fatalf("expected overlap rejection, got %v", err)
	}
}

func TestCreateClusterCheckHostConflict(t *testing.T) {
	nodes := []v1.Node{
		checkNodeFixture("node-1", "172.16.131.208"),
		checkNodeFixture("node-2", "172.16.131.146"),
	}
	h, _ := newCheckHandler(t, nodes)
	c := checkClusterFixture([]string{"172.16.131.0/24"}, []string{"10.96.0.0/12"}, "node-1", "node-2")
	err := h.createClusterCheck(context.Background(), c)
	if err == nil || !strings.Contains(err.Error(), "pod subnet 172.16.131.0/24 conflicts with node node-1 address 172.16.131.208") {
		t.Fatalf("expected host conflict rejection, got %v", err)
	}

	// same check on the service list
	c2 := checkClusterFixture([]string{"172.20.0.0/16"}, []string{"172.16.131.144/28"}, "node-1", "node-2")
	err = h.createClusterCheck(context.Background(), c2)
	if err == nil || !strings.Contains(err.Error(), "service subnet 172.16.131.144/28 conflicts with node node-2 address 172.16.131.146") {
		t.Fatalf("expected service host conflict rejection, got %v", err)
	}
}

func TestCreateClusterCheckPasses(t *testing.T) {
	nodes := []v1.Node{
		checkNodeFixture("node-1", "172.16.131.208"),
		checkNodeFixture("node-2", "172.16.131.146"),
	}
	h, _ := newCheckHandler(t, nodes)
	c := checkClusterFixture(
		[]string{"172.20.0.0/16", "fd00:172:20::/64"},
		[]string{"10.96.0.0/12", "fd00:10:96::/64"},
		"node-1", "node-2")
	if err := h.createClusterCheck(context.Background(), c); err != nil {
		t.Fatalf("expected dual-stack creation to pass, got %v", err)
	}
}

func TestCreateClusterCheckSkipsIPLessNodes(t *testing.T) {
	nodes := []v1.Node{
		checkNodeFixture("node-1", ""), // no discovered address yet
		checkNodeFixture("node-2", "172.16.131.146"),
	}
	h, _ := newCheckHandler(t, nodes)
	c := checkClusterFixture([]string{"172.20.0.0/16"}, []string{"10.96.0.0/12"}, "node-1", "node-2")
	if err := h.createClusterCheck(context.Background(), c); err != nil {
		t.Fatalf("expected clean subnets to pass, got %v", err)
	}
}

// Regression for R17: an offline cluster whose payload omits imageRegistry used
// to be accepted and die ~18 minutes into kubeadm init pulling from
// registry.k8s.io; it must be rejected before any object is created.
func TestCreateClusterCheckRequiresImageRegistry(t *testing.T) {
	h, _ := newCheckHandler(t, nil)
	c := checkClusterFixture([]string{"172.20.0.0/16"}, []string{"10.96.0.0/12"}, "node-1")
	c.ImageRegistry = ""
	err := h.createClusterCheck(context.Background(), c)
	if err == nil || !strings.Contains(err.Error(), "imageRegistry") {
		t.Fatalf("expected imageRegistry rejection, got %v", err)
	}

	c.ImageRegistry = "kc-package-registry"
	h, _ = newCheckHandler(t, []v1.Node{checkNodeFixture("node-1", "172.16.131.208")})
	if err := h.createClusterCheck(context.Background(), c); err != nil {
		t.Fatalf("expected cluster with imageRegistry to pass, got %v", err)
	}
}

// The Docker CRI entry was removed; a payload that still asks for docker must
// be rejected with a readable 400 here, not fail later at operation build.
func TestCreateClusterCheckRejectsDockerCRI(t *testing.T) {
	h, _ := newCheckHandler(t, nil)
	c := checkClusterFixture([]string{"172.20.0.0/16"}, []string{"10.96.0.0/12"}, "node-1")
	c.ContainerRuntime.Type = "docker"
	err := h.createClusterCheck(context.Background(), c)
	if err == nil || !strings.Contains(err.Error(), "Docker CRI is not supported") {
		t.Fatalf("expected docker CRI rejection, got %v", err)
	}

	// any other unknown type is rejected too
	c.ContainerRuntime.Type = "cri-o"
	err = h.createClusterCheck(context.Background(), c)
	if err == nil || !strings.Contains(err.Error(), "unsupported cri type") {
		t.Fatalf("expected unknown CRI rejection, got %v", err)
	}
}

// A cluster that records its source template in kubeclipper.io/templateRef
// blocks the template's deletion; the create path rejects a templateRef that
// does not exist. Both guards close 4-09 (R29).
func TestDeleteTemplateProtectedByClusterReference(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	operator := mock.NewMockOperator(ctrl)
	referencing := &v1.Cluster{}
	referencing.Name = "from-template"
	referencing.Annotations = map[string]string{common.AnnotationTemplateRef: "tpl-1"}
	operator.EXPECT().ListClusters(gomock.Any(), gomock.Any()).Return(&v1.ClusterList{Items: []v1.Cluster{*referencing}}, nil)
	// DeleteTemplate must not be reached; the mock fails the test otherwise.

	h := newHandler(nil, operator, nil, nil, nil, nil, nil)
	request := httptest.NewRequest(http.MethodDelete, "/templates/tpl-1", nil)
	request.Header.Set("Accept", "application/json")
	recorder := httptest.NewRecorder()
	resp := restful.NewResponse(recorder)
	resp.SetRequestAccepts("application/json") // go-restful writes 406 otherwise
	req := restful.NewRequest(request)
	req.PathParameters()["name"] = "tpl-1"
	h.DeleteTemplate(req, resp)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("deleting a referenced template = HTTP %d, want 400 (body %s)", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "from-template") {
		t.Fatalf("error does not name the referencing cluster: %s", recorder.Body.String())
	}
}

func TestDeleteTemplateAllowedWithoutReference(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	operator := mock.NewMockOperator(ctrl)
	operator.EXPECT().ListClusters(gomock.Any(), gomock.Any()).Return(&v1.ClusterList{}, nil)
	operator.EXPECT().DeleteTemplate(gomock.Any(), "tpl-2").Return(nil)

	h := newHandler(nil, operator, nil, nil, nil, nil, nil)
	request := httptest.NewRequest(http.MethodDelete, "/templates/tpl-2", nil)
	request.Header.Set("Accept", "application/json")
	recorder := httptest.NewRecorder()
	req := restful.NewRequest(request)
	req.PathParameters()["name"] = "tpl-2"
	h.DeleteTemplate(req, restful.NewResponse(recorder))

	if recorder.Code != http.StatusOK {
		t.Fatalf("deleting an unreferenced template = HTTP %d, want 200", recorder.Code)
	}
}

func TestCreateClusterCheckRejectsUnknownTemplateRef(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	operator := mock.NewMockOperator(ctrl)
	operator.EXPECT().GetTemplate(gomock.Any(), "tpl-404").Return(nil,
		apimachineryErrors.NewNotFound(v1.Resource("templates"), "tpl-404"))

	h := newHandler(nil, operator, nil, nil, nil, nil, nil)
	c := &v1.Cluster{}
	c.Name = "cluster-from-template"
	c.Annotations = map[string]string{common.AnnotationTemplateRef: "tpl-404"}
	err := h.createClusterCheck(context.Background(), c)
	if err == nil || !strings.Contains(err.Error(), "tpl-404") {
		t.Fatalf("createClusterCheck() error = %v, want the missing template named", err)
	}
}

func TestUpgradeClusterRejectsSameVersionAndDowngradeThroughAPI(t *testing.T) {
	tests := []struct {
		name        string
		target      string
		want        string
		current     string
		masters     int
		workers     int
		maintenance bool
	}{
		{name: "single node needs consent", masters: 1, target: "v1.37.0", want: "singleNodeMaintenance=true"},
		{name: "multiple nodes reject maintenance", masters: 1, workers: 1, maintenance: true, target: "v1.37.0", want: "only valid for a single-node cluster"},
		{name: "old source", current: "v1.35.8", target: "v1.36.4", want: "starting from v1.36.4"},
		{name: "same version", target: "v1.36.4", want: "already at version"},
		{name: "downgrade", target: "v1.35.8", want: "cannot downgrade"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			operator := mock.NewMockOperator(ctrl)
			clu := &v1.Cluster{}
			clu.Name = "cluster"
			clu.Masters = make(v1.WorkerNodeList, tt.masters)
			clu.Workers = make(v1.WorkerNodeList, tt.workers)
			clu.KubernetesVersion = "v1.36.4"
			if tt.current != "" {
				clu.KubernetesVersion = tt.current
			}
			operator.EXPECT().GetClusterEx(gomock.Any(), "cluster", "").Return(clu, nil)

			container := restful.NewContainer()
			ws := new(restful.WebService)
			ws.Path("/").Consumes(restful.MIME_JSON).Produces(restful.MIME_JSON)
			ws.Route(ws.POST("/clusters/{name}/upgrade").To(newHandler(nil, operator, nil, nil, nil, nil, nil).UpgradeCluster))
			container.Add(ws)

			body := fmt.Sprintf(`{"version":%q,"singleNodeMaintenance":%t}`, tt.target, tt.maintenance)
			request := httptest.NewRequest(http.MethodPost, "/clusters/cluster/upgrade?dryRun=true", strings.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Accept", "application/json")
			response := httptest.NewRecorder()
			container.ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), tt.want) {
				t.Fatalf("upgrade API response = HTTP %d %s, want 400 containing %q", response.Code, response.Body.String(), tt.want)
			}
		})
	}
}

func TestClusterMetadataPreservesRegistryPrefix(t *testing.T) {
	ctrl := gomock.NewController(t)
	op := mock.NewMockOperator(ctrl)
	op.EXPECT().GetRegistry(gomock.Any(), "default").Return(&v1.Registry{RegistrySpec: v1.RegistrySpec{Host: "registry.example.com:5251", RepositoryPrefix: "qualified/team", Scheme: "https"}}, nil)
	h := &handler{clusterOperator: op}
	c := &v1.Cluster{ImageRegistry: "default"}
	meta, err := h.getClusterMetadata(context.Background(), c, false)
	if err != nil {
		t.Fatal(err)
	}
	if meta.ImageRegistry != "registry.example.com:5251/qualified/team" || c.CNI.ImageRegistry != meta.ImageRegistry {
		t.Fatalf("metadata or CNI prefix lost: %s %s", meta.ImageRegistry, c.CNI.ImageRegistry)
	}
}

func TestClusterTerminalRejectsUnreadyPods(t *testing.T) {
	pods := kubev1.PodList{
		Items: []kubev1.Pod{{
			ObjectMeta: metav1.ObjectMeta{Name: "kc-kubectl-pending"},
			Status:     kubev1.PodStatus{Phase: kubev1.PodPending},
		}},
	}
	kubeAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/namespaces/kube-system/pods" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if encodeErr := json.NewEncoder(w).Encode(pods); encodeErr != nil {
			t.Error(encodeErr)
		}
	}))
	defer kubeAPI.Close()

	kubeconfig := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: cluster
  cluster:
    server: %s
contexts:
- name: context
  context:
    cluster: cluster
    user: test
current-context: context
users:
- name: test
  user: {}
`, kubeAPI.URL)
	operator := mock.NewMockOperator(gomock.NewController(t))
	operator.EXPECT().GetCluster(gomock.Any(), "cluster").Return(&v1.Cluster{KubeConfig: []byte(kubeconfig)}, nil)
	container := restful.NewContainer()
	ws := new(restful.WebService)
	ws.Produces(restful.MIME_JSON)
	ws.Route(ws.GET("/clusters/{name}/terminal").To((&handler{clusterOperator: operator}).SSHToPod))
	container.Add(ws)

	response := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/clusters/cluster/terminal", http.NoBody)
	container.ServeHTTP(response, req)
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "terminal pod is not ready") {
		t.Fatalf("terminal response = %d %s", response.Code, response.Body)
	}
}

func TestRegistryValidateRejectsInvalidRepository(t *testing.T) {
	h := &handler{}
	for _, r := range []v1.RegistrySpec{{Scheme: "https", Host: "registry.example.com/path"}, {Scheme: "https", Host: "registry.example.com", RepositoryPrefix: "a//b"}, {Scheme: "https", Host: "registry.example.com", RepositoryPrefix: "a:tag"}} {
		if err := h.registryValidate(context.Background(), &v1.Registry{RegistrySpec: r}); err == nil {
			t.Fatal("invalid repository accepted")
		}
	}
	if err := h.registryValidate(context.Background(), &v1.Registry{RegistrySpec: v1.RegistrySpec{Scheme: "https", Host: "registry.example.com", RepositoryPrefix: "team"}}); err != nil {
		t.Fatal(err)
	}
}

func TestRegistryUpdateInvalidatesSeedDigestOnSpecChange(t *testing.T) {
	for _, tt := range []struct {
		name, password string
		wantDigest     bool
	}{{"unchanged masked password", "******", true}, {"password changed", "outside-password", false}} {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			op := mock.NewMockOperator(ctrl)
			old := &v1.Registry{RegistrySpec: v1.RegistrySpec{Host: "registry.example.com", Scheme: "https", RegistryAuth: &v1.RegistryAuth{Username: "user", Password: "seed-password"}}}
			old.Name = "kc-package-registry"
			old.Annotations = map[string]string{"kubeclipper.io/package-registry-config-digest": "seed-digest"}
			op.EXPECT().GetRegistryEx(gomock.Any(), old.Name, "0").Return(old, nil)
			wantStored := tt.password
			if wantStored == strutil.SensitiveData {
				wantStored = old.RegistryAuth.Password
			}
			var stored *v1.Registry
			op.EXPECT().UpdateRegistry(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, r *v1.Registry) (*v1.Registry, error) {
				digest := r.Annotations["kubeclipper.io/package-registry-config-digest"]
				if (digest != "") != tt.wantDigest {
					t.Errorf("stale seed digest retained after password change: %v", digest != "")
				}
				stored = r
				return r, nil
			})
			h := &handler{clusterOperator: op}
			ws := new(restful.WebService)
			ws.Consumes(restful.MIME_JSON).Produces(restful.MIME_JSON)
			ws.Route(ws.PUT("/registries/{name}").To(h.UpdateRegistry))
			container := restful.NewContainer()
			container.Add(ws)
			body := `{"metadata":{"name":"kc-package-registry","annotations":{"kubeclipper.io/package-registry-config-digest":"seed-digest"}},"host":"registry.example.com","scheme":"https","auth":{"username":"user","password":"` + tt.password + `"}}`
			req := httptest.NewRequestWithContext(context.Background(), http.MethodPut, "/registries/kc-package-registry", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			resp := httptest.NewRecorder()
			container.ServeHTTP(resp, req)
			if resp.Code != http.StatusOK {
				t.Fatalf("update status %d", resp.Code)
			}
			var visible v1.Registry
			if err := json.NewDecoder(resp.Body).Decode(&visible); err != nil {
				t.Fatal(err)
			}
			if visible.RegistryAuth == nil || visible.RegistryAuth.Password != strutil.SensitiveData {
				t.Fatal("update response must mask registry authentication")
			}
			if stored.RegistryAuth.Password != wantStored || old.RegistryAuth.Password != "seed-password" {
				t.Fatal("update changed the stored authentication unexpectedly")
			}
		})
	}
}

func TestRegistryReadResponsesMaskAuthentication(t *testing.T) {
	const fixture = "test-storage-value"
	registries := &v1.RegistryList{Items: []v1.Registry{{
		ObjectMeta: metav1.ObjectMeta{Name: "fixture", ResourceVersion: "42"},
		RegistrySpec: v1.RegistrySpec{
			RegistryAuth: &v1.RegistryAuth{Username: "fixture", Password: fixture},
		},
	}}}
	registry := &registries.Items[0]
	operator := mock.NewMockOperator(gomock.NewController(t))
	operator.EXPECT().ListRegistries(gomock.Any(), gomock.Any()).Return(registries, nil)
	operator.EXPECT().ListRegistriesEx(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, q *query.Query) (*models.PageableResponse, error) {
		result := &models.PageableResponse{}
		for _, item := range clusterstore.RegistryFuzzyFilter(registries, q) {
			result.Items = append(result.Items, item)
		}
		return result, nil
	})
	stream := watch.NewRaceFreeFake()
	stream.Modify(registry)
	stream.Stop()
	operator.EXPECT().WatchRegistries(gomock.Any(), gomock.Any()).Return(stream, nil)
	container := restful.NewContainer()
	container.Add(SetupWebService(newHandler(nil, operator, nil, nil, nil, nil, nil)))

	for _, tc := range []struct {
		name  string
		query string
		raw   bool
	}{
		{name: "page"},
		{name: "raw list", raw: true},
		{name: "watch", query: "?watch=true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/core.kubeclipper.io/v1/registries"+tc.query, http.NoBody)
			req.Header.Set("Accept", "application/json")
			if tc.raw {
				req.Header.Set(clientrest.QueryTypeHeader, clientrest.InformerQuery)
			}
			resp := httptest.NewRecorder()
			container.ServeHTTP(resp, req)
			if resp.Code != http.StatusOK || !bytes.Contains(resp.Body.Bytes(), []byte(strutil.SensitiveData)) || bytes.Contains(resp.Body.Bytes(), []byte(fixture)) {
				t.Fatalf("registry %s must return masked authentication (HTTP %d)", tc.name, resp.Code)
			}
			if registry.RegistryAuth.Password != fixture {
				t.Fatal("displaying registry authentication changed storage")
			}
		})
	}
}

func TestUpgradeClusterRejectsRegistryOverride(t *testing.T) {
	container := restful.NewContainer()
	ws := new(restful.WebService)
	ws.Consumes(restful.MIME_JSON).Produces(restful.MIME_JSON)
	ws.Route(ws.POST("/clusters/{name}/upgrade").To((&handler{}).UpgradeCluster))
	container.Add(ws)
	req := httptest.NewRequest(http.MethodPost, "/clusters/cluster/upgrade?dryRun=true", strings.NewReader(`{"version":"v1.37.0","imageRegistry":"other"}`))
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	container.ServeHTTP(resp, req)
	if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), `unknown field`) {
		t.Fatalf("registry override response = %d %s", resp.Code, resp.Body.String())
	}
}

func TestUpdateClusterRejectsStaleResourceVersion(t *testing.T) {
	operator := mock.NewMockOperator(gomock.NewController(t))
	current := &v1.Cluster{}
	current.Name = "cluster"
	current.ResourceVersion = "2"
	operator.EXPECT().GetCluster(gomock.Any(), "cluster").Return(current, nil)

	container := restful.NewContainer()
	ws := new(restful.WebService)
	ws.Consumes(restful.MIME_JSON).Produces(restful.MIME_JSON)
	ws.Route(ws.PUT("/clusters/{name}").To((&handler{clusterOperator: operator}).UpdateClusters))
	container.Add(ws)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/clusters/cluster", strings.NewReader(
		`{"metadata":{"resourceVersion":"1","labels":{"kubeclipper.io/externalDomain":"api.example.com"}}}`))
	req.Header.Set("Content-Type", restful.MIME_JSON)
	response := httptest.NewRecorder()
	container.ServeHTTP(response, req)
	if response.Code != http.StatusConflict {
		t.Fatalf("stale cluster update returned %d, want %d", response.Code, http.StatusConflict)
	}
}

func TestUpdateClusterRegistryIsImmutable(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		for _, target := range []string{"saved", "other", ""} {
			t.Run(fmt.Sprintf("dryRun=%t/registry=%s", dryRun, target), func(t *testing.T) {
				ctrl := gomock.NewController(t)
				op := mock.NewMockOperator(ctrl)
				clu := &v1.Cluster{ImageRegistry: "saved"}
				clu.Name = "cluster"
				op.EXPECT().GetCluster(gomock.Any(), "cluster").Return(clu, nil)
				if target == "saved" && !dryRun {
					op.EXPECT().GetRegistry(gomock.Any(), "saved").Return(&v1.Registry{RegistrySpec: v1.RegistrySpec{Scheme: "https", Host: "registry.example.com"}}, nil)
					op.EXPECT().UpdateCluster(gomock.Any(), gomock.Any()).Return(clu, nil)
				}
				container := restful.NewContainer()
				ws := new(restful.WebService)
				ws.Consumes(restful.MIME_JSON).Produces(restful.MIME_JSON)
				ws.Route(ws.PUT("/clusters/{name}").To((&handler{clusterOperator: op}).UpdateClusters))
				container.Add(ws)
				body := fmt.Sprintf(`{"imageRegistry":%q}`, target)
				req := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/clusters/cluster?dryRun=%t", dryRun), strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				resp := httptest.NewRecorder()
				container.ServeHTTP(resp, req)
				want := http.StatusBadRequest
				if target == "saved" {
					want = http.StatusOK
				}
				if resp.Code != want {
					t.Fatalf("status = %d %s, want %d", resp.Code, resp.Body.String(), want)
				}
			})
		}
	}
}
