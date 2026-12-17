/*
 * Copyright 2026 KubeClipper Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package clustercontroller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/golang/mock/gomock"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	listerv1 "github.com/kubeclipper/kubeclipper/pkg/client/lister/core/v1"
	clustermock "github.com/kubeclipper/kubeclipper/pkg/models/cluster/mock"
	operationv2store "github.com/kubeclipper/kubeclipper/pkg/models/operationv2"
	operationv2builder "github.com/kubeclipper/kubeclipper/pkg/operationv2"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/cri"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
)

type recordingOperationStore struct {
	operationv2store.Store
	cleanupErr   error
	cleanupUID   types.UID
	cleanupCalls int
}

func (s *recordingOperationStore) CleanupByTargetUID(_ context.Context, targetUID types.UID) error {
	s.cleanupCalls++
	s.cleanupUID = targetUID
	return s.cleanupErr
}

func TestFindOperationCluster(t *testing.T) {
	requests := findOperationCluster(&operations.Operation{Spec: operations.OperationSpec{
		TargetRef: operations.ObjectReference{Kind: "Cluster", Name: "cluster-a"},
	}})
	if len(requests) != 1 || requests[0].Name != "cluster-a" {
		t.Fatalf("findOperationCluster() = %#v, want cluster-a", requests)
	}
	if requests := findOperationCluster(&operations.Operation{Spec: operations.OperationSpec{
		TargetRef: operations.ObjectReference{Kind: "Node", Name: "node-a"},
	}}); len(requests) != 0 {
		t.Fatalf("findOperationCluster() = %#v, want no requests", requests)
	}
}

func TestKubeConfigTokenFromTasks(t *testing.T) {
	tasks := []operations.OperationTask{
		{
			Spec:   operations.OperationTaskSpec{StepID: "another-step"},
			Status: operations.OperationTaskStatus{Phase: operations.TaskSucceeded},
		},
		{
			Spec: operations.OperationTaskSpec{StepID: "capture-cluster-access"},
			Status: operations.OperationTaskStatus{
				Phase:  operations.TaskSucceeded,
				Result: &operations.TaskResult{Outputs: map[string]string{"response": " cluster-token\n"}},
			},
		},
	}
	token, err := kubeConfigTokenFromTasks(tasks)
	if err != nil {
		t.Fatal(err)
	}
	if token != "cluster-token" {
		t.Fatalf("token = %q, want cluster-token", token)
	}
	if _, err := kubeConfigTokenFromTasks(nil); err == nil {
		t.Fatal("missing task output must fail")
	}
}

func TestKubeConfigSyncOperationName(t *testing.T) {
	uid := types.UID("f1a8e6a3-9b05-40a7-9ddc-f5580c33fe88")
	if got, want := kubeConfigSyncOperationName(uid, nil), "sync-kubeconfig-f1a8e6a3-9b05-40a7-9ddc-f5580c33fe88"; got != want {
		t.Fatalf("empty kubeconfig operation name = %q, want %q", got, want)
	}
	first := kubeConfigSyncOperationName(uid, []byte("old-kubeconfig"))
	second := kubeConfigSyncOperationName(uid, []byte("old-kubeconfig"))
	if first != second {
		t.Fatalf("operation name must be stable: %q != %q", first, second)
	}
	if first == kubeConfigSyncOperationName(uid, []byte("new-kubeconfig")) {
		t.Fatal("operation name must change when the stored kubeconfig changes")
	}
}

func TestFinalizeClusterCleansOperationHistoryBeforeReleasingFinalizer(t *testing.T) {
	clusterObject := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{
		Name:       "cluster-a",
		UID:        "cluster-uid",
		Finalizers: []string{v1.ClusterFinalizer},
	}}

	t.Run("cleans history before releasing finalizer", func(t *testing.T) {
		controller := gomock.NewController(t)
		store := &recordingOperationStore{}
		cronBackups := clustermock.NewMockCronBackupWriter(controller)
		clusterWriter := clustermock.NewMockClusterWriter(controller)
		cronBackups.EXPECT().DeleteCronBackupCollection(gomock.Any(), gomock.Any()).DoAndReturn(
			func(context.Context, any) error {
				if store.cleanupCalls != 1 {
					t.Fatalf("cleanup calls = %d before cron backup cleanup, want 1", store.cleanupCalls)
				}
				return nil
			},
		)
		clusterWriter.EXPECT().UpdateCluster(gomock.Any(), clusterObject).DoAndReturn(
			func(context.Context, *v1.Cluster) (*v1.Cluster, error) {
				if store.cleanupCalls != 1 {
					t.Fatalf("cleanup calls = %d before finalizer removal, want 1", store.cleanupCalls)
				}
				for _, finalizer := range clusterObject.Finalizers {
					if finalizer == v1.ClusterFinalizer {
						t.Fatal("cluster finalizer was not removed")
					}
				}
				return clusterObject, nil
			},
		)

		reconciler := &ClusterReconciler{
			OperationStore:   store,
			CronBackupWriter: cronBackups,
			ClusterWriter:    clusterWriter,
		}
		if err := reconciler.finalizeCluster(context.Background(), clusterObject); err != nil {
			t.Fatalf("finalize cluster: %v", err)
		}
		if store.cleanupUID != clusterObject.UID {
			t.Fatalf("cleanup UID = %q, want %q", store.cleanupUID, clusterObject.UID)
		}
	})

	t.Run("keeps finalizer when history cleanup fails", func(t *testing.T) {
		cluster := clusterObject.DeepCopy()
		cluster.Finalizers = []string{v1.ClusterFinalizer}
		store := &recordingOperationStore{cleanupErr: errors.New("operation still active")}
		reconciler := &ClusterReconciler{OperationStore: store}
		if err := reconciler.finalizeCluster(context.Background(), cluster); err == nil {
			t.Fatal("finalize cluster succeeded while operation cleanup failed")
		}
		if store.cleanupCalls != 1 {
			t.Fatalf("cleanup calls = %d, want 1", store.cleanupCalls)
		}
		if len(cluster.Finalizers) != 1 || cluster.Finalizers[0] != v1.ClusterFinalizer {
			t.Fatalf("finalizers = %v, want cluster finalizer retained", cluster.Finalizers)
		}
	})
}

func TestCRIRegistryUpdateOperation(t *testing.T) {
	for _, runtime := range []string{v1.CRIContainerd, v1.CRIDocker} {
		t.Run(runtime, func(t *testing.T) {
			c := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "test", UID: "cluster-uid"}, KubernetesVersion: "v1.37.0"}
			c.ContainerRuntime.Type = runtime
			node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "node-uid"}}
			nodes := clustermock.NewMockNodeReader(gomock.NewController(t))
			nodes.EXPECT().GetNodeEx(gomock.Any(), node.Name, "").Return(node, nil)
			step, err := CRIRegistryUpdateStep(c, []v1.RegistrySpec{{Scheme: "https", Host: "registry.example.com"}}, []*v1.Node{node})
			if err != nil {
				t.Fatal(err)
			}
			if runtime == v1.CRIContainerd && step.Commands[0].Identity != cri.ManagedRegistryConfigureIdentity {
				t.Fatal("legacy agents could execute a managed update")
			}
			plan := &v1.Operation{ObjectMeta: metav1.ObjectMeta{Name: "registry-update"}, Steps: []v1.Step{*step}}
			if _, err := operationv2builder.FromCoreOperation(context.Background(), plan, c, nodes); err != nil {
				t.Fatal(err)
			}
		})
	}
}

type registryStore struct {
	operationv2store.Store
	op       *operations.Operation
	attempts int
	newer    *operations.Operation
}

func (s *registryStore) GetOperation(_ context.Context, name, _ string) (*operations.Operation, error) {
	if s.op == nil || s.op.Name != name {
		return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "operations"}, name)
	}
	return s.op, nil
}

func (s *registryStore) CreateOperation(_ context.Context, op *operations.Operation) (*operations.Operation, error) {
	s.attempts++
	if s.attempts == 1 {
		return nil, errors.New("store unavailable")
	}
	s.op = op
	return op, nil
}

func (s *registryStore) ListOperations(context.Context, types.UID, string) (*operations.OperationList, error) {
	history := &operations.OperationList{Items: []operations.Operation{*s.op}}
	if s.newer != nil {
		history.Items = append(history.Items, *s.newer)
	}
	return history, nil
}

func TestRegistrySyncWaitsForSuccessfulRetry(t *testing.T) {
	t.Run("retry latest", func(t *testing.T) { testRegistryRetry(t, false) })
	t.Run("superseded failure", func(t *testing.T) { testRegistryRetry(t, true) })
}

func registryFixture(t *testing.T, name string, attempts int) (*ClusterReconciler, *v1.Cluster, *registryStore, *clustermock.MockOperator) {
	t.Helper()
	c := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "test", UID: "cluster-uid"}, KubernetesVersion: "v1.37.0"}

	c.ContainerRuntime.Type = v1.CRIContainerd
	c.ContainerRuntime.Registries = []v1.CRIRegistry{{RegistryRef: &name}}
	c.Status.Phase = v1.ClusterRunning
	operator := clustermock.NewMockOperator(gomock.NewController(t))
	operator.EXPECT().UpdateCluster(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, next *v1.Cluster) (*v1.Cluster, error) {
		return next.DeepCopy(), nil
	}).Times(attempts)
	idx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, name := range []string{"worker-a", "worker-b"} {
		node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), Labels: map[string]string{common.LabelClusterName: c.Name}}}
		if err := idx.Add(node); err != nil {
			t.Fatal(err)
		}
		operator.EXPECT().GetNodeEx(gomock.Any(), name, "").Return(node, nil).Times(attempts)
	}
	store := &registryStore{}
	r := &ClusterReconciler{ClusterOperator: operator, ClusterWriter: operator, NodeLister: listerv1.NewNodeLister(idx), OperationStore: store}
	return r, c, store, operator
}

func testRegistryRetry(t *testing.T, superseded bool) {
	attempts := 2
	if superseded {
		attempts++
	}
	ctx := context.Background()
	gone := "gone"
	r, c, store, operator := registryFixture(t, gone, attempts)
	c.Status.Registries = []v1.RegistrySpec{{Host: "gone.example.com", Scheme: "https"}}
	operator.EXPECT().GetRegistry(gomock.Any(), gone).Return(nil, apierrors.NewNotFound(schema.GroupResource{Resource: "registries"}, gone)).AnyTimes()
	if err := r.updateCRIRegistries(ctx, c); err == nil {
		t.Fatal("expected dispatch error")
	}
	id := c.Status.RegistryOperation
	syncRegistries := func() {
		t.Helper()
		if err := r.updateCRIRegistries(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	syncRegistries()
	if id == "" || store.op.Name != id {
		t.Fatal("dispatch did not reuse reserved ID")
	}
	for _, phase := range []operations.OperationPhase{operations.OperationRunning, operations.OperationFailed} {
		store.op.Status.Phase = phase
		syncRegistries()
		if len(c.Status.Registries) != 1 || len(c.ContainerRuntime.Registries) != 1 || c.Status.RegistryOperation != id {
			t.Fatalf("lost applied state during %s", phase)
		}
	}
	if superseded {
		checkSupersededSync(t, store, id, syncRegistries)
	}
	store.op.Status.Phase = operations.OperationSucceeded
	syncRegistries()
	syncRegistries()
	if len(c.Status.Registries) != 0 || len(c.ContainerRuntime.Registries) != 0 || c.Status.RegistryOperation != "" || store.attempts != attempts {
		t.Fatal("successful retry did not finalize exactly once")
	}
}

func TestWithdrawUndispatchedRegistry(t *testing.T) {
	name := "manual"
	r, c, store, operator := registryFixture(t, name, 2)
	operator.EXPECT().GetRegistry(gomock.Any(), name).Return(&v1.Registry{RegistrySpec: v1.RegistrySpec{Host: "manual.example"}}, nil)
	if err := r.updateCRIRegistries(t.Context(), c); err == nil {
		t.Fatal("expected dispatch error")
	}
	c.ContainerRuntime.Registries = nil
	if err := r.updateCRIRegistries(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	var payload struct{ Step v1.Step }
	if err := json.Unmarshal(store.op.Spec.Steps[0].Payload.Raw, &payload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(payload.Step.Commands[0].CustomCommand), "manual.example") {
		t.Fatal("unapplied host became managed")
	}
}

func checkSupersededSync(t *testing.T, store *registryStore, id string, syncRegistries func()) {
	t.Helper()
	store.newer = &operations.Operation{ObjectMeta: metav1.ObjectMeta{UID: "newer", CreationTimestamp: metav1.Now()}}
	store.newer.Status.Phase = operations.OperationRunning
	syncRegistries()
	if store.op.Name != id {
		t.Fatal("redispatched before queue drained")
	}
	store.newer.Status.Phase = operations.OperationSucceeded
	syncRegistries()
	if store.op.Name == id {
		t.Fatal("failed operation is no longer retryable")
	}
}
