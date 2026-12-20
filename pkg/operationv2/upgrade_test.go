package operationv2

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	"github.com/golang/mock/gomock"
	"k8s.io/apimachinery/pkg/runtime"

	agent "github.com/kubeclipper/kubeclipper/pkg/agent/operationv2"
	mock "github.com/kubeclipper/kubeclipper/pkg/models/cluster/mock"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"

	"testing"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
)

func TestMaintenanceRecovery(t *testing.T) {
	for _, tc := range []struct {
		name                                               string
		original, unhealthy, replaced, takeover, uncertain bool
	}{
		{name: "owned"}, {name: "already cordoned", original: true}, {name: "not ready", unhealthy: true}, {name: "replacement", replaced: true}, {name: "operator takeover", takeover: true}, {name: "unknown attempt", uncertain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			u := &v1.UpgradeStatus{OperationName: "upgrade", SourceVersion: "v1.36.4", TargetVersion: "v1.37.0"}
			n := &v1.UpgradeNodeStatus{Hostname: "worker", KubernetesUID: "uid", OriginallyUnschedulable: tc.original, MaintenanceOwner: "upgrade", Step: "DrainNode"}
			node := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "uid", Annotations: map[string]string{MaintenanceAnnotation: "upgrade"}}}
			node.Spec.Unschedulable = true
			node.Status.NodeInfo.KubeletVersion = u.SourceVersion
			if !tc.unhealthy {
				node.Status.Conditions = []core.NodeCondition{{Type: core.NodeReady, Status: core.ConditionTrue}}
			}
			if tc.replaced {
				node.UID = "new"
			}
			if tc.takeover || tc.original {
				delete(node.Annotations, MaintenanceAnnotation)
			}
			client := fake.NewSimpleClientset(node).CoreV1()
			err := recoverNode(ctx, client, u, n, false, tc.uncertain)
			if (tc.unhealthy || tc.replaced || tc.uncertain) && err == nil {
				t.Fatal("unsafe recovery reported success")
			}
			observed, _ := client.Nodes().Get(ctx, "worker", metav1.GetOptions{})
			if observed.Spec.Unschedulable != (tc.name != "owned") {
				t.Fatalf("unexpected scheduling state %v, err %v", observed.Spec.Unschedulable, err)
			}
			if tc.name == "owned" {
				if err != nil {
					t.Fatal(err)
				}
				if err = recoverNode(ctx, client, u, n, false, false); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestUpgradeRebuildAfterStorageRoundTrip(t *testing.T) {
	ctx := context.Background()
	store := mock.NewMockOperator(gomock.NewController(t))
	reg := v1.RegistrySpec{Host: "private.example", Scheme: "https", RepositoryPrefix: "private/images"}
	store.EXPECT().GetRegistry(gomock.Any(), "images").Return(&v1.Registry{RegistrySpec: reg}, nil).AnyTimes()
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "master", UID: "node-id"}}
	node.Status.NodeInfo.Hostname = "master"
	node.Status.NodeInfo.Arch = "amd64"
	node.Status.Ipv4DefaultIP = "10.0.0.2"
	store.EXPECT().GetNodeEx(gomock.Any(), "master", "").Return(node, nil).AnyTimes()
	c := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "demo", UID: "cluster-id"}, ImageRegistry: "images", KubernetesVersion: "v1.36.4", Masters: v1.WorkerNodeList{{ID: "master"}}}
	reg.RepositoryPrefix = ""
	c.Status.Registries = []v1.RegistrySpec{reg}
	c.Status.PackagePlan = &runtime.RawExtension{Raw: []byte(`{"kubernetesVersion":"v1.36.4"}`)}
	u := &v1.UpgradeStatus{OperationName: "upgrade", SourceVersion: c.KubernetesVersion, TargetVersion: "v1.37.0", Format: UpgradeFormat, Timeout: "3600", SingleNodeMaintenance: true, TargetPlan: &runtime.RawExtension{Raw: []byte(`{"kubernetesVersion":"v1.37.0", "arch":"amd64","components":[{"name":"k8s","kind":"k8s","slot":"k8s","version":"v1.37.0","arch":"amd64","transport":{"type":"oci","ref":"private.example/k8s:v1.37.0","digest":"sha256:abc"}}]}`)}}
	c.Status.Upgrade = u
	inputs, err := ReadUpgradeInputs(ctx, c, store)
	if err != nil {
		t.Fatal(err)
	}
	op, err := inputs.Build(ctx, c, u)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	restored := new(v1.Cluster)
	if err = json.Unmarshal(raw, restored); err != nil {
		t.Fatal(err)
	}
	inputs, err = ReadUpgradeInputs(ctx, restored, store)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := inputs.Build(ctx, restored, restored.Status.Upgrade)
	if err != nil {
		t.Fatal(err)
	}
	if !MatchesUpgrade(restored, op) || digest(op.Spec.Steps) != digest(replay.Spec.Steps) {
		t.Fatal("reservation mismatch after storage round trip")
	}
	var payload agent.CommandStepPayload
	if err = json.Unmarshal(replay.Spec.Steps[2].Payload.Raw, &payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(payload.Step.Commands[0].Template.Data), "private.example/private/images") {
		t.Fatal("lost private prefix")
	}
	restored.Status.Upgrade = nil
	restored.Status.Phase = v1.ClusterRunning
	restored.ResourceVersion = "1"
	storage := &admissionStorage{cluster: restored.DeepCopy(), clusterTimeout: true}
	var wg sync.WaitGroup
	names := make(chan string, 2)
	for _, id := range []string{"a", "b"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			local := restored.DeepCopy()
			in, readErr := ReadUpgradeInputs(ctx, local, store)
			if readErr != nil {
				t.Error(readErr)
				return
			}
			request := *u
			request.OperationName = id
			request.InputDigest = ""
			request.Nodes = nil
			if _, buildErr := in.Build(ctx, local, &request); buildErr != nil {
				t.Error(buildErr)
				return
			}
			winner, reserveErr := ReserveUpgrade(ctx, storage, local, in, &request)
			if reserveErr != nil {
				t.Error(reserveErr)
				return
			}
			names <- winner.OperationName
		}(id)
	}
	wg.Wait()
	close(names)
	if storage.writes != 1 || len(names) != 2 || <-names != <-names {
		t.Fatal("concurrent upgrades failed to converge")
	}
	restored.Status.Upgrade = u
	op.Annotations[common.AnnotationUpgradePackagePlan] = "{}"
	if MatchesUpgrade(restored, op) {
		t.Fatal("accepted mismatched plan")
	}
	node.UID = "replaced"
	if _, err = inputs.Build(ctx, restored, restored.Status.Upgrade); err == nil {
		t.Fatal("accepted replaced node")
	}
}

func TestOnlyRecoveredPreflightCanReset(t *testing.T) {
	u := &v1.UpgradeStatus{Stage: "Failed", SourceVersion: "v1.36.4", Nodes: []v1.UpgradeNodeStatus{{KubernetesUID: "a", Ready: true, Recovery: "Restored", KubeletVersion: "v1.36.4"}}}
	if !UpgradeUnchanged(u) {
		t.Fatal("blocked safe preflight reset")
	}
	n := &u.Nodes[0]
	for _, step := range []string{"InstallUpgradePackage", "UpgradeControlPlane", "RestartKubelet", "VerifyUpgrade"} {
		n.Step = step
		if UpgradeUnchanged(u) {
			t.Fatalf("reset allowed during %s", step)
		}
	}
	n.Step = "DrainNode"
	n.KubeletVersion = "v1.37.0"
	if UpgradeUnchanged(u) {
		t.Fatal("reset allowed with mixed versions")
	}
}

func TestFailedVerificationKeepsCordonUntilRetry(t *testing.T) {
	ctx := context.Background()
	u := &v1.UpgradeStatus{OperationName: "upgrade", SourceVersion: "v1.36.4", TargetVersion: "v1.37.0"}
	n := &v1.UpgradeNodeStatus{Hostname: "worker", KubernetesUID: "uid", MaintenanceOwner: u.OperationName, Step: "VerifyUpgrade"}
	node := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: n.Hostname, UID: "uid", Annotations: map[string]string{MaintenanceAnnotation: u.OperationName}}}
	node.Spec.Unschedulable = true
	node.Status.NodeInfo.KubeletVersion = u.TargetVersion
	node.Status.Conditions = []core.NodeCondition{{Type: core.NodeReady, Status: core.ConditionTrue}}
	client := fake.NewSimpleClientset(node).CoreV1()
	for _, success := range []bool{false, true} {
		if err := recoverNode(ctx, client, u, n, success, false); err != nil {
			t.Fatal(err)
		}
		got, err := client.Nodes().Get(ctx, n.Hostname, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		wantOwner := u.OperationName
		if success {
			wantOwner = ""
		}
		if got.Spec.Unschedulable != !success || got.Annotations[MaintenanceAnnotation] != wantOwner {
			t.Fatalf("success=%t: unschedulable=%t, owner=%q", success, got.Spec.Unschedulable, got.Annotations[MaintenanceAnnotation])
		}
	}
}
