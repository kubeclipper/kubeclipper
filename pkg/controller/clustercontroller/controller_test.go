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
	"errors"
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

func TestRegistrySyncWaitsForSuccessfulRetry(t *testing.T) {
	ctx := context.Background()
	c := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "test", UID: "cluster-uid"}, KubernetesVersion: "v1.37.0"}
	gone := "gone"
	c.ContainerRuntime.Type = v1.CRIContainerd
	c.ContainerRuntime.Registries = []v1.CRIRegistry{{RegistryRef: &gone}}
	c.Status.Phase = v1.ClusterRunning
	c.Status.Registries = []v1.RegistrySpec{{Host: "gone.example.com", Scheme: "https"}}
	operator := clustermock.NewMockOperator(gomock.NewController(t))
	operator.EXPECT().GetRegistry(gomock.Any(), gone).Return(nil, apierrors.NewNotFound(schema.GroupResource{Resource: "registries"}, gone)).AnyTimes()
	operator.EXPECT().UpdateCluster(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, next *v1.Cluster) (*v1.Cluster, error) {
		return next.DeepCopy(), nil
	}).Times(2)
	idx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, name := range []string{"worker-a", "worker-b"} {
		node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), Labels: map[string]string{common.LabelClusterName: c.Name}}}
		if err := idx.Add(node); err != nil {
			t.Fatal(err)
		}
		operator.EXPECT().GetNodeEx(gomock.Any(), name, "").Return(node, nil).Times(2)
	}
	store := &registryStore{}
	r := &ClusterReconciler{ClusterOperator: operator, ClusterWriter: operator, NodeLister: listerv1.NewNodeLister(idx), OperationStore: store}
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
	for _, phase := range []operations.OperationPhase{operations.OperationRunning, operations.OperationFailed, operations.OperationRunning} {
		store.op.Status.Phase = phase
		syncRegistries()
		if len(c.Status.Registries) != 1 || len(c.ContainerRuntime.Registries) != 1 || c.Status.RegistryOperation != id {
			t.Fatalf("lost applied state during %s", phase)
		}
	}
	store.op.Status.Phase = operations.OperationSucceeded
	syncRegistries()
	syncRegistries()
	if len(c.Status.Registries) != 0 || len(c.ContainerRuntime.Registries) != 0 || c.Status.RegistryOperation != "" || store.attempts != 2 {
		t.Fatal("successful retry did not finalize exactly once")
	}
}
