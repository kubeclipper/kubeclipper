package clustercontroller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/golang/mock/gomock"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	mock "github.com/kubeclipper/kubeclipper/pkg/models/cluster/mock"
	store "github.com/kubeclipper/kubeclipper/pkg/models/operationv2"
	builder "github.com/kubeclipper/kubeclipper/pkg/operationv2"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	ops "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
)

type upgradeStore struct {
	store.Store
	op      *ops.Operation
	creates int
}

func (s *upgradeStore) GetOperation(_ context.Context, name, _ string) (*ops.Operation, error) {
	if s.op == nil {
		return nil, apierrors.NewNotFound(ops.Resource("operations"), name)
	}
	return s.op.DeepCopy(), nil
}
func (s *upgradeStore) CreateOperation(_ context.Context, op *ops.Operation) (*ops.Operation, error) {
	s.creates++
	s.op = op.DeepCopy()
	s.op.UID = "op-uid"
	return nil, fmt.Errorf("committed operation response lost")
}
func (s *upgradeStore) ListTasksByOperationUID(context.Context, types.UID, string) (*ops.OperationTaskList, error) {
	return &ops.OperationTaskList{}, nil
}

func (s *upgradeStore) UpdateOperationControl(_ context.Context, name string, uid types.UID, rv string, mutate func(*ops.OperationSpec) error) (*ops.Operation, error) {
	if s.op.Name != name || s.op.UID != uid || s.op.ResourceVersion != rv {
		return nil, fmt.Errorf("wrong retry preconditions")
	}
	if err := mutate(&s.op.Spec); err != nil {
		return nil, err
	}
	return s.op.DeepCopy(), nil
}

func TestUpgradePublicationAndProjectionReplay(t *testing.T) {
	ctx := context.Background()
	clusters := mock.NewMockOperator(gomock.NewController(t))
	reg := v1.RegistrySpec{Host: "private.example", Scheme: "https"}
	clusters.EXPECT().GetRegistry(gomock.Any(), "images").Return(&v1.Registry{RegistrySpec: reg}, nil).AnyTimes()
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "master", UID: "node-id"}}
	node.Status.NodeInfo.Hostname = "master"
	node.Status.NodeInfo.Arch = "amd64"
	node.Status.Ipv4DefaultIP = "10.0.0.2"
	clusters.EXPECT().GetNodeEx(gomock.Any(), "master", "").Return(node, nil).AnyTimes()
	c := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "demo", UID: "cluster-id"}, ImageRegistry: "images", KubernetesVersion: "v1.36.4", Masters: v1.WorkerNodeList{{ID: "master"}}}
	c.Status.Registries = []v1.RegistrySpec{reg}
	c.Status.PackagePlan = &runtime.RawExtension{Raw: []byte(`{"kubernetesVersion":"v1.36.4"}`)}
	c.Status.Phase = v1.ClusterUpgrading
	u := &v1.UpgradeStatus{Stage: "Reserved", OperationName: "upgrade", SourceVersion: c.KubernetesVersion, TargetVersion: "v1.37.0", Format: builder.UpgradeFormat, Timeout: "3600", SingleNodeMaintenance: true, TargetPlan: &runtime.RawExtension{Raw: []byte(`{"kubernetesVersion":"v1.37.0","arch":"amd64","components":[{"name":"k8s","kind":"k8s","slot":"k8s","version":"v1.37.0","arch":"amd64","transport":{"type":"oci","ref":"private.example/k8s:v1.37.0","digest":"sha256:abc"}}]}`)}}
	c.Status.Upgrade = u
	inputs, err := builder.ReadUpgradeInputs(ctx, c, clusters)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = inputs.Build(ctx, c, u); err != nil {
		t.Fatal(err)
	}
	s := &upgradeStore{}
	for i := 0; i < 2; i++ {
		r := ClusterReconciler{ClusterOperator: clusters, OperationStore: s}
		copy := c.DeepCopy()
		if err = r.advanceUpgrade(ctx, copy); err != nil {
			t.Fatal(err)
		}
		if copy.Status.Upgrade.OperationUID != "op-uid" || s.creates != 1 {
			t.Fatal("publication failed to converge")
		}
		if i == 1 {
			c = copy
		}
	}
	r := ClusterReconciler{ClusterOperator: clusters, OperationStore: s}
	s.op.Status.Phase = ops.OperationSucceeded
	s.op.Status.ObservedRetryGeneration = 1
	if err = r.advanceUpgrade(ctx, c); err != nil || c.KubernetesVersion != u.SourceVersion {
		t.Fatal("projected wrong generation")
	}
	// Simulate a crash between the Cluster retry CAS and Operation control write.
	s.op.Status.Phase = ops.OperationFailed
	c.Status.Upgrade.Stage = "RetryReserved"
	c.Status.Upgrade.RetryGeneration = 1
	s.op.Status.ObservedRetryGeneration = 0
	if err = r.advanceUpgrade(ctx, c); err != nil || s.op.Spec.RetryGeneration != 1 || c.Status.Upgrade.Stage != "Running" {
		t.Fatalf("retry did not resume: %v", err)
	}
	if err = r.advanceUpgrade(ctx, c); err != nil || s.op.Spec.RetryGeneration != 1 || c.Status.Phase != v1.ClusterUpgrading {
		t.Fatal("old failure affected new retry")
	}
	s.op.Status.Phase = ops.OperationSucceeded
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/api/v1/nodes/master":
			fmt.Fprint(w, `{"metadata":{"name":"master","uid":"node"},"status":{"nodeInfo":{"kubeletVersion":"v1.37.0"},"conditions":[{"type":"Ready","status":"True"}]}}`)
		case "/api/v1/namespaces/kube-system/pods/kube-apiserver-master":
			fmt.Fprint(w, `{"spec":{"nodeName":"master"},"status":{"containerStatuses":[{"name":"kube-apiserver","image":"registry.local/kube-apiserver:v1.37.0","ready":true}]}}`)
		default:
			http.NotFound(w, req)
		}
	}))
	defer srv.Close()
	c.KubeConfig = []byte(fmt.Sprintf(`{"apiVersion":"v1","kind":"Config","current-context":"demo","contexts":[{"name":"demo","context":{"cluster":"demo","user":"test"}}],"clusters":[{"name":"demo","cluster":{"server":%q}}],"users":[{"name":"test","user":{}}]}`, srv.URL))
	sourcePlan := string(c.Status.PackagePlan.Raw)
	if err = r.advanceUpgrade(ctx, c); err != nil || c.Status.Upgrade == nil || c.KubernetesVersion != u.SourceVersion || string(c.Status.PackagePlan.Raw) != sourcePlan {
		t.Fatalf("late success from generation zero affected retry: %v", err)
	}
	s.op.Status.ObservedRetryGeneration = 1
	c.ResourceVersion = "1"
	cached := c.DeepCopy()
	clusters.EXPECT().GetClusterEx(ctx, c.Name, "").DoAndReturn(func(context.Context, string, string) (*v1.Cluster, error) {
		return c.DeepCopy(), nil
	}).Times(3)
	clusters.EXPECT().UpdateCluster(ctx, gomock.Any()).DoAndReturn(func(_ context.Context, next *v1.Cluster) (*v1.Cluster, error) {
		if next.ResourceVersion != c.ResourceVersion {
			t.Fatal("projection used stale cluster version")
		}
		if c.ResourceVersion == "1" {
			c.ResourceVersion = "2"
			return nil, apierrors.NewConflict(v1.Resource("clusters"), c.Name, fmt.Errorf("status refresh"))
		}
		c = next.DeepCopy()
		return nil, context.DeadlineExceeded
	}).Times(2)
	if _, err = r.reconcileUpgrade(ctx, cached); !apierrors.IsConflict(err) {
		t.Fatalf("expected status conflict, got %v", err)
	}
	if _, err = r.reconcileUpgrade(ctx, cached); err != context.DeadlineExceeded {
		t.Fatalf("expected lost commit response, got %v", err)
	}
	restarted := ClusterReconciler{ClusterOperator: clusters, OperationStore: s}
	if _, err = restarted.reconcileUpgrade(ctx, cached); err != nil || s.creates != 1 {
		t.Fatalf("replay after commit: creates=%d err=%v", s.creates, err)
	}
	if c.Status.Upgrade != nil || c.Status.Phase != v1.ClusterRunning || c.KubernetesVersion != u.TargetVersion || !json.Valid(c.Status.PackagePlan.Raw) || string(c.Status.PackagePlan.Raw) != string(u.TargetPlan.Raw) {
		t.Fatal("missing atomic upgrade projection")
	}
}
