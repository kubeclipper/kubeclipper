package operationv2

import (
	"context"
	"testing"

	"github.com/golang/mock/gomock"

	mock "github.com/kubeclipper/kubeclipper/pkg/models/cluster/mock"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
)

func TestStaleUpgradeCannotDispatch(t *testing.T) {
	s := newFakeStore()
	op := testOperation("old", "old-id", testNow, oneStep("install", 0, "master"))
	op.Spec.Action = v1.OperationUpgradeCluster
	s.addOperation(op)
	clusters := mock.NewMockOperator(gomock.NewController(t))
	clusters.EXPECT().GetClusterEx(gomock.Any(), "cluster", "").Return(&v1.Cluster{Status: v1.ClusterStatus{Phase: v1.ClusterUpgrading, Upgrade: &v1.UpgradeStatus{OperationName: "new"}}}, nil)
	r := OperationReconciler{Store: s, Clusters: clusters}
	if _, err := r.Reconcile(context.Background(), requestFor(op.Name)); err != nil {
		t.Fatal(err)
	}
	if len(s.tasks) != 0 || len(s.locks) != 0 || s.operation(op.Name).Status.Phase != operations.OperationFailed {
		t.Fatal("stale owner retained execution rights")
	}
}
