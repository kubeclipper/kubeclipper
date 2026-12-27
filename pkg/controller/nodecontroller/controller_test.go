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

package nodecontroller

import (
	"context"
	"fmt"
	"maps"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	listerv1 "github.com/kubeclipper/kubeclipper/pkg/client/lister/core/v1"
	ctrl "github.com/kubeclipper/kubeclipper/pkg/controller-runtime"
	clustermock "github.com/kubeclipper/kubeclipper/pkg/models/cluster/mock"

	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
)

type missingClusterLister struct{}

func (missingClusterLister) List(_ labels.Selector) ([]*corev1.Cluster, error) {
	return nil, nil
}

type clusterLister struct{ cluster *corev1.Cluster }

func (l clusterLister) List(_ labels.Selector) ([]*corev1.Cluster, error) {
	return []*corev1.Cluster{l.cluster}, nil
}
func (l clusterLister) Get(_ string) (*corev1.Cluster, error) { return l.cluster, nil }
func (missingClusterLister) Get(name string) (*corev1.Cluster, error) {
	return nil, errors.NewNotFound(schema.GroupResource{Group: corev1.GroupName, Resource: "clusters"}, name)
}

type recordingNodeWriter struct{ updated *corev1.Node }

func (w *recordingNodeWriter) UpdateNode(_ context.Context, node *corev1.Node) (*corev1.Node, error) {
	w.updated = node.DeepCopy()
	return node, nil
}

func (*recordingNodeWriter) CreateNode(_ context.Context, _ *corev1.Node) (*corev1.Node, error) {
	panic("unexpected call")
}

func (*recordingNodeWriter) DeleteNode(context.Context, string) error {
	panic("unexpected call")
}

func TestSyncNodeRoleClearsOrphanedClusterOwnership(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
		common.LabelClusterName:    "deleted-cluster",
		common.LabelNodeRole:       string(common.NodeRoleWorker),
		common.LabelTopologyRegion: "default",
	}}}
	writer := &recordingNodeWriter{}
	r := &NodeReconciler{ClusterLister: missingClusterLister{}, NodeWriter: writer}

	if err := r.syncNodeRole(context.Background(), node); err != nil {
		t.Fatalf("syncNodeRole() error = %v", err)
	}
	if writer.updated == nil {
		t.Fatal("syncNodeRole() did not update the node")
	}
	if _, ok := writer.updated.Labels[common.LabelClusterName]; ok {
		t.Fatalf("cluster ownership label was not removed: %#v", writer.updated.Labels)
	}
	if _, ok := writer.updated.Labels[common.LabelNodeRole]; ok {
		t.Fatalf("node role label was not removed: %#v", writer.updated.Labels)
	}
	if writer.updated.Labels[common.LabelTopologyRegion] != "default" {
		t.Fatalf("unrelated labels were changed: %#v", writer.updated.Labels)
	}
}

func TestSyncNodeRoleClearsNodeRemovedFromCluster(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "removed-worker", Labels: map[string]string{
		common.LabelClusterName: "cluster-a",
		common.LabelNodeRole:    string(common.NodeRoleWorker),
	}}}
	writer := &recordingNodeWriter{}
	r := &NodeReconciler{
		ClusterLister: clusterLister{cluster: &corev1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster-a"}}},
		NodeWriter:    writer,
	}

	if err := r.syncNodeRole(context.Background(), node); err != nil {
		t.Fatalf("syncNodeRole() error = %v", err)
	}
	if writer.updated == nil {
		t.Fatal("syncNodeRole() did not update the node")
	}
	if _, ok := writer.updated.Labels[common.LabelClusterName]; ok {
		t.Fatalf("cluster ownership label was not removed: %#v", writer.updated.Labels)
	}
	if _, ok := writer.updated.Labels[common.LabelNodeRole]; ok {
		t.Fatalf("node role label was not removed: %#v", writer.updated.Labels)
	}
}

func TestNodeRoleSyncUsesPrivateCopy(t *testing.T) {
	for _, action := range []string{"orphan", "removed", "promoted", "demoted", "no-labels"} {
		for _, mode := range []string{"retry", "concurrent-read"} {
			t.Run(action+"/"+mode, func(t *testing.T) {
				node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", ResourceVersion: "1", Labels: map[string]string{
					common.LabelClusterName: "cluster-a",
					common.LabelNodeRole:    string(common.NodeRoleWorker),
					"unrelated":             "original",
				}}}
				clu := &corev1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster-a"}}
				var expectedRole common.NodeRole
				switch action {
				case "promoted":
					clu.Masters = corev1.WorkerNodeList{{ID: node.Name}}
					expectedRole = common.NodeRoleMaster
				case "demoted":
					node.Labels[common.LabelNodeRole] = string(common.NodeRoleMaster)
					clu.Workers = corev1.WorkerNodeList{{ID: node.Name}}
					expectedRole = common.NodeRoleWorker
				case "no-labels":
					node.Labels = nil
				}
				original := node.DeepCopy()
				index := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
				require.NoError(t, index.Add(node))
				writer := clustermock.NewMockNodeWriter(gomock.NewController(t))
				r := &NodeReconciler{NodeLister: listerv1.NewNodeLister(index), ClusterLister: clusterLister{cluster: clu}, NodeWriter: writer}
				if action == "orphan" {
					r.ClusterLister = missingClusterLister{}
				}
				reconcile := func() error {
					_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node.Name}})
					return err
				}
				if mode == "concurrent-read" {
					ready := make(chan struct{})
					done := make(chan struct{})
					go func() {
						defer close(done)
						got, err := r.NodeLister.Get(node.Name)
						close(ready)
						if !assert.NoError(t, err) {
							return
						}
						for range 256 {
							assert.Equal(t, original.Labels[common.LabelNodeRole], got.Labels[common.LabelNodeRole])
							assert.Equal(t, original.Labels[common.LabelClusterName], got.Labels[common.LabelClusterName])
						}
					}()
					<-ready
					defer func() { <-done }()
				}
				if node.Labels == nil {
					require.NoError(t, reconcile())
					require.NoError(t, reconcile())
					assert.Nil(t, node.Labels)
					return
				}

				conflict := errors.NewConflict(corev1.Resource("nodes"), node.Name, fmt.Errorf("stale version"))
				writer.EXPECT().UpdateNode(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, got *corev1.Node) (*corev1.Node, error) {
					assert.NotSame(t, node, got)
					return nil, conflict
				})
				require.ErrorIs(t, reconcile(), conflict)
				assert.Equal(t, original, node, "a failed write must leave the shared object untouched")
				fresh := original.DeepCopy()
				fresh.ResourceVersion = "2"
				fresh.Labels["unrelated"] = "fresh"
				require.NoError(t, index.Update(fresh))

				var updated *corev1.Node
				writer.EXPECT().UpdateNode(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, got *corev1.Node) (*corev1.Node, error) {
					assert.NotSame(t, fresh, got)
					assert.Equal(t, "2", got.ResourceVersion)
					want := map[string]string{"unrelated": "fresh"}
					if expectedRole != "" {
						want[common.LabelClusterName] = clu.Name
						want[common.LabelNodeRole] = string(expectedRole)
					}
					assert.Equal(t, want, got.Labels)
					updated = got
					return got, nil
				})
				require.NoError(t, reconcile())
				wantLabels := maps.Clone(original.Labels)
				wantLabels["unrelated"] = "fresh"
				assert.Equal(t, wantLabels, fresh.Labels, "even a successful write leaves the shared pointer untouched")
				require.NotNil(t, updated)
				require.NoError(t, index.Update(updated))
				require.NoError(t, reconcile(), "once the informer observes the update, repeat is a no-op")
			})
		}
	}
}
