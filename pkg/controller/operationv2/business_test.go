/*
 * Copyright 2021 KubeClipper Authors.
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

package operationv2

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/google/go-cmp/cmp"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	operationslister "github.com/kubeclipper/kubeclipper/pkg/client/lister/operations/v1alpha1"
	ctrl "github.com/kubeclipper/kubeclipper/pkg/controller-runtime"
	clustermock "github.com/kubeclipper/kubeclipper/pkg/models/cluster/mock"
	operationbuilder "github.com/kubeclipper/kubeclipper/pkg/operationv2"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
)

func TestBusinessReconcileIgnoresMissingTargetForTerminalOperation(t *testing.T) {
	operation := &operations.Operation{
		ObjectMeta: metav1.ObjectMeta{Name: "create-cluster"},
		Spec: operations.OperationSpec{
			Action:    corev1.OperationCreateCluster,
			TargetRef: operations.ObjectReference{Name: "deleted-cluster"},
		},
		Status: operations.OperationStatus{Phase: operations.OperationFailed},
	}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := indexer.Add(operation); err != nil {
		t.Fatal(err)
	}

	controller := gomock.NewController(t)
	clusters := clustermock.NewMockOperator(controller)
	clusters.EXPECT().GetClusterEx(gomock.Any(), "deleted-cluster", "").Return(nil,
		apierrors.NewNotFound(corev1.Resource("cluster"), "deleted-cluster"))
	reconciler := &BusinessReconciler{
		Operations: operationslister.NewOperationLister(indexer),
		Clusters:   clusters,
	}

	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: operation.Name}}); err != nil {
		t.Fatalf("reconcile terminal operation with deleted target: %v", err)
	}
}

func TestBusinessReconcileDeleteClusterForgetsOnlyDestroyedDNSTarget(t *testing.T) {
	const (
		clusterName = "cluster-a"
		oldUID      = types.UID("old-a")
		newUID      = types.UID("new-a")
	)
	for _, tt := range []struct {
		name string
		uid  types.UID
	}{
		{name: "normal uninstall completion", uid: oldUID},
		{name: "callback after cluster removal"},
		{name: "callback after same-name replacement", uid: newUID},
	} {
		t.Run(tt.name, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("uninstall completion contacted the target cluster: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer api.Close()

			op := &operations.Operation{
				ObjectMeta: metav1.ObjectMeta{Name: "delete-cluster"},
				Spec: operations.OperationSpec{
					Action:    corev1.OperationDeleteCluster,
					TargetRef: operations.ObjectReference{Name: clusterName, UID: oldUID},
				},
				Status: operations.OperationStatus{Phase: operations.OperationSucceeded},
			}
			index := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if err := index.Add(op); err != nil {
				t.Fatal(err)
			}
			b := corev1.DNSTarget{ClusterUID: "b", ClusterName: "cluster-b", Phase: "Applied", DesiredRevision: 2, AppliedRevision: 2, ConfigMapUID: "b-coredns"}
			want := &corev1.Domain{
				ObjectMeta: metav1.ObjectMeta{Name: "example.test", UID: "domain-uid"},
				Spec: corev1.DomainSpec{
					Description: "keep this domain",
					Records: map[string]corev1.Record{
						"api": {RR: "api", ParseRecord: []corev1.ParseRecord{{Type: "A", IP: "192.0.2.10"}, {Type: "AAAA", IP: "2001:db8::10"}}},
					},
					ClusterUIDs: []string{b.ClusterUID},
					Intent:      4,
				},
				Status: corev1.DomainStatus{Count: 1, SyncTargets: []corev1.DNSTarget{b}},
			}
			if tt.uid == newUID {
				want.Spec.ClusterUIDs = append(want.Spec.ClusterUIDs, string(newUID))
				want.Status.SyncTargets = append(want.Status.SyncTargets, corev1.DNSTarget{
					ClusterUID: string(newUID), ClusterName: clusterName, Phase: "Applied", DesiredRevision: 3, AppliedRevision: 3,
				})
			}
			original := want.DeepCopy()
			original.Spec.Intent--
			original.Spec.ClusterUIDs = append([]string{string(oldUID)}, original.Spec.ClusterUIDs...)
			original.Status.SyncTargets = append([]corev1.DNSTarget{{ClusterUID: string(oldUID), ClusterName: clusterName, Phase: "Applied"}}, original.Status.SyncTargets...)

			clusters := clustermock.NewMockOperator(gomock.NewController(t))
			get := clusters.EXPECT().GetClusterEx(gomock.Any(), clusterName, "")
			if tt.uid == "" {
				get.Return(nil, apierrors.NewNotFound(corev1.Resource("cluster"), clusterName))
			} else {
				get.Return(&corev1.Cluster{
					ObjectMeta: metav1.ObjectMeta{Name: clusterName, UID: tt.uid},
					KubeConfig: []byte(fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: target
  cluster: {server: %s}
contexts:
- name: target
  context: {cluster: target}
current-context: target
`, api.URL)),
				}, nil)
			}
			list := clusters.EXPECT().ListDomains(gomock.Any(), gomock.Any()).
				Return(&corev1.DomainList{Items: []corev1.Domain{*original}}, nil)
			update := clusters.EXPECT().UpdateDomain(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, got *corev1.Domain) (*corev1.Domain, error) {
					if diff := cmp.Diff(want, got); diff != "" {
						t.Errorf("DNS domain after uninstall (-want +got):\n%s", diff)
					}
					return got, nil
				})
			gomock.InOrder(get, list, update)
			if tt.uid == oldUID {
				clusters.EXPECT().DeleteCluster(gomock.Any(), clusterName, oldUID).After(update).Return(nil)
			}
			reconciler := &BusinessReconciler{Operations: operationslister.NewOperationLister(index), Clusters: clusters}
			if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: op.Name}}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestFailedClusterPhaseForNodeOperationsKeepsClusterRunning(t *testing.T) {
	tests := []struct {
		action string
	}{
		{action: corev1.OperationAddNodes},
		{action: corev1.OperationRemoveNodes},
		// R7: a failed backup or certificate rotation must not wedge the
		// cluster in UpdateFailed either.
		{action: corev1.OperationBackupCluster},
		{action: corev1.OperationUpdateCertification},
	}
	for _, tt := range tests {
		t.Run(tt.action, func(t *testing.T) {
			if got := failedClusterPhase(tt.action); got != corev1.ClusterRunning {
				t.Fatalf("failedClusterPhase(%q) = %q, want %q", tt.action, got, corev1.ClusterRunning)
			}
		})
	}
}

func TestBusinessReconcileRetriesClusterUpdateConflict(t *testing.T) {
	const clusterUID = types.UID("cluster-uid")
	operation := &operations.Operation{
		ObjectMeta: metav1.ObjectMeta{Name: "add-nodes"},
		Spec: operations.OperationSpec{
			Action: corev1.OperationAddNodes,
			TargetRef: operations.ObjectReference{
				Name: "cluster-a",
				UID:  clusterUID,
			},
		},
		Status: operations.OperationStatus{Phase: operations.OperationTimedOut},
	}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := indexer.Add(operation); err != nil {
		t.Fatal(err)
	}

	clusterObject := &corev1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-a", UID: clusterUID},
		Status:     corev1.ClusterStatus{Phase: corev1.ClusterUpdateFailed},
	}
	controller := gomock.NewController(t)
	clusters := clustermock.NewMockOperator(controller)
	clusters.EXPECT().GetClusterEx(gomock.Any(), "cluster-a", "").Return(clusterObject, nil).Times(3)
	clusters.EXPECT().UpdateCluster(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, c *corev1.Cluster) (*corev1.Cluster, error) {
			if c.Status.Phase != corev1.ClusterRunning {
				t.Fatalf("first update phase=%s, want Running", c.Status.Phase)
			}
			return nil, apierrors.NewConflict(corev1.Resource("cluster"), c.Name, fmt.Errorf("stale object"))
		},
	).Times(1)
	clusters.EXPECT().UpdateCluster(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, c *corev1.Cluster) (*corev1.Cluster, error) {
			if c.Status.Phase != corev1.ClusterRunning {
				t.Fatalf("retry update phase=%s, want Running", c.Status.Phase)
			}
			return c, nil
		},
	).Times(1)

	reconciler := &BusinessReconciler{
		Operations: operationslister.NewOperationLister(indexer),
		Clusters:   clusters,
	}
	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: operation.Name}}); err != nil {
		t.Fatalf("reconcile conflict: %v", err)
	}
}

func TestBusinessReconcileDoesNotReplayHistoricalState(t *testing.T) {
	for _, action := range []string{corev1.OperationUpgradeCluster, "R46Validation"} {
		t.Run(action, func(t *testing.T) {
			old := &operations.Operation{ObjectMeta: metav1.ObjectMeta{Name: "old", UID: "old", CreationTimestamp: metav1.NewTime(time.Unix(1, 0))}, Spec: operations.OperationSpec{Action: action, TargetRef: operations.ObjectReference{UID: "cluster"}}, Status: operations.OperationStatus{Phase: operations.OperationFailed}}
			latest := &operations.Operation{ObjectMeta: metav1.ObjectMeta{Name: "latest", UID: "latest", CreationTimestamp: metav1.NewTime(time.Unix(2, 0))}, Spec: operations.OperationSpec{Action: corev1.OperationRemoveNodes, TargetRef: operations.ObjectReference{UID: "cluster"}}, Status: operations.OperationStatus{Phase: operations.OperationSucceeded}}
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if err := indexer.Add(old); err != nil {
				t.Fatal(err)
			}
			if err := indexer.Add(latest); err != nil {
				t.Fatal(err)
			}
			clusters := clustermock.NewMockOperator(gomock.NewController(t))
			r := &BusinessReconciler{Operations: operationslister.NewOperationLister(indexer), Clusters: clusters}
			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: old.Name}}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestBusinessReconcileRejectsMissingUpgradeVersion(t *testing.T) {
	op := &operations.Operation{ObjectMeta: metav1.ObjectMeta{Name: "upgrade"}, Spec: operations.OperationSpec{Action: corev1.OperationUpgradeCluster}, Status: operations.OperationStatus{Phase: operations.OperationSucceeded}}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := indexer.Add(op); err != nil {
		t.Fatal(err)
	}
	r := &BusinessReconciler{Operations: operationslister.NewOperationLister(indexer), Clusters: clustermock.NewMockOperator(gomock.NewController(t))}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: op.Name}}); err == nil {
		t.Fatal("missing upgrade version must fail before writing cluster")
	}
}

func TestBusinessReconcileIgnoresUnownedUpgrade(t *testing.T) {
	const plan = `{"kubernetesVersion":"v1.37.0"}`
	op := &operations.Operation{ObjectMeta: metav1.ObjectMeta{Name: "upgrade", UID: "upgrade", Annotations: map[string]string{common.AnnotationUpgradePackagePlan: plan}, CreationTimestamp: metav1.NewTime(time.Unix(1, 0)), Labels: map[string]string{common.LabelUpgradeVersion: "v1.37.0"}}, Spec: operations.OperationSpec{Action: corev1.OperationUpgradeCluster, TargetRef: operations.ObjectReference{Name: "cluster", UID: "cluster"}}, Status: operations.OperationStatus{Phase: operations.OperationSucceeded}}
	newer := &operations.Operation{ObjectMeta: metav1.ObjectMeta{Name: "newer", UID: "newer", CreationTimestamp: metav1.NewTime(time.Unix(2, 0))}, Spec: operations.OperationSpec{Action: corev1.OperationDeleteCluster, TargetRef: operations.ObjectReference{UID: "cluster"}}, Status: operations.OperationStatus{Phase: operations.OperationRunning}}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, item := range []*operations.Operation{op, newer} {
		if err := indexer.Add(item); err != nil {
			t.Fatal(err)
		}
	}
	c := &corev1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", UID: "cluster"}, Status: corev1.ClusterStatus{Phase: corev1.ClusterTerminating}}
	clusters := clustermock.NewMockOperator(gomock.NewController(t))
	clusters.EXPECT().GetClusterEx(gomock.Any(), "cluster", "").Return(c, nil).AnyTimes()
	r := &BusinessReconciler{Operations: operationslister.NewOperationLister(indexer), Clusters: clusters}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: op.Name}}); err != nil {
		t.Fatal(err)
	}
}

func TestAdmittedBackupTerminalProjectionOnlyTouchesItsReservation(t *testing.T) {
	for _, phase := range []operations.OperationPhase{operations.OperationSucceeded, operations.OperationFailed, operations.OperationTimedOut, operations.OperationCancelled} {
		for _, state := range []string{"owned", "new-backup", "new-action", "already-finished"} {
			t.Run(string(phase)+"/"+state, func(t *testing.T) {
				op := &operations.Operation{ObjectMeta: metav1.ObjectMeta{Name: "backup-op", Annotations: map[string]string{operationbuilder.BackupOwnerAnnotation: "backup-uid"}}, Spec: operations.OperationSpec{Action: corev1.OperationBackupCluster, TargetRef: operations.ObjectReference{Name: "cluster", UID: "cluster-uid"}}, Status: operations.OperationStatus{Phase: phase}}
				c := &corev1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", UID: "cluster-uid", Annotations: map[string]string{operationbuilder.BackupOwnerAnnotation: "backup-uid"}}, Status: corev1.ClusterStatus{Phase: corev1.ClusterBackingUp}}
				switch state {
				case "new-backup":
					c.Annotations[operationbuilder.BackupOwnerAnnotation] = "new-backup-uid"
				case "new-action":
					c.Status.Phase = corev1.ClusterUpdating
				case "already-finished":
					c.Status.Phase = corev1.ClusterRunning
				}
				clusters := clustermock.NewMockOperator(gomock.NewController(t))
				clusters.EXPECT().GetClusterEx(gomock.Any(), "cluster", "").Return(c, nil).AnyTimes()
				if state == "owned" {
					clusters.EXPECT().UpdateCluster(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, next *corev1.Cluster) (*corev1.Cluster, error) {
						if next.Status.Phase != corev1.ClusterRunning {
							t.Fatalf("terminal backup did not restore Running: %s", next.Status.Phase)
						}
						return next, nil
					})
				}
				r := &BusinessReconciler{Clusters: clusters}
				if err := r.updateCluster(context.Background(), op, corev1.ClusterRunning, true); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestHistoricalCreateCannotOverwriteUnpublishedBackupReservation(t *testing.T) {
	old := &operations.Operation{ObjectMeta: metav1.ObjectMeta{Name: "old-create", UID: "old-create", CreationTimestamp: metav1.NewTime(time.Unix(1, 0))}, Spec: operations.OperationSpec{Action: corev1.OperationCreateCluster, TargetRef: operations.ObjectReference{Name: "cluster", UID: "cluster-uid"}}, Status: operations.OperationStatus{Phase: operations.OperationSucceeded}}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := indexer.Add(old); err != nil {
		t.Fatal(err)
	}
	c := &corev1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", UID: "cluster-uid", Annotations: map[string]string{operationbuilder.BackupOwnerAnnotation: "new-durable-backup-uid"}}, Status: corev1.ClusterStatus{Phase: corev1.ClusterBackingUp}}
	clusters := clustermock.NewMockOperator(gomock.NewController(t))
	clusters.EXPECT().GetClusterEx(gomock.Any(), "cluster", "").DoAndReturn(func(context.Context, string, string) (*corev1.Cluster, error) { return c.DeepCopy(), nil }).AnyTimes()
	clusters.EXPECT().UpdateCluster(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, next *corev1.Cluster) (*corev1.Cluster, error) {
		c = next.DeepCopy()
		return c.DeepCopy(), nil
	}).AnyTimes()
	r := &BusinessReconciler{Operations: operationslister.NewOperationLister(indexer), Clusters: clusters}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: old.Name}}); err != nil {
		t.Fatal(err)
	}
	if c.Status.Phase != corev1.ClusterBackingUp {
		t.Fatalf("historical create overwrote a new durable backup reservation: phase=%s owner=%s", c.Status.Phase, c.Annotations[operationbuilder.BackupOwnerAnnotation])
	}
}

func TestBackupReservationGuardRechecksAfterConflict(t *testing.T) {
	old := &operations.Operation{ObjectMeta: metav1.ObjectMeta{Name: "old-create"}, Spec: operations.OperationSpec{Action: corev1.OperationCreateCluster, TargetRef: operations.ObjectReference{Name: "cluster", UID: "cluster-uid"}}}
	c := &corev1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", UID: "cluster-uid"}, Status: corev1.ClusterStatus{Phase: corev1.ClusterUpdating}}
	clusters := clustermock.NewMockOperator(gomock.NewController(t))
	clusters.EXPECT().GetClusterEx(gomock.Any(), "cluster", "").DoAndReturn(func(context.Context, string, string) (*corev1.Cluster, error) { return c.DeepCopy(), nil }).Times(2)
	clusters.EXPECT().UpdateCluster(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, *corev1.Cluster) (*corev1.Cluster, error) {
		c.Status.Phase = corev1.ClusterBackingUp
		c.Annotations = map[string]string{operationbuilder.BackupOwnerAnnotation: "new-backup-uid"}
		return nil, apierrors.NewConflict(corev1.Resource("clusters"), c.Name, fmt.Errorf("new backup reserved concurrently"))
	}).Times(1)
	if err := (&BusinessReconciler{Clusters: clusters}).updateCluster(context.Background(), old, corev1.ClusterRunning, true); err != nil {
		t.Fatal(err)
	}
	if c.Status.Phase != corev1.ClusterBackingUp {
		t.Fatal("retry overwrote backup reservation")
	}
}
