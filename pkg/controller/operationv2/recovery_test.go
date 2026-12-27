package operationv2

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	agent "github.com/kubeclipper/kubeclipper/pkg/agent/operationv2"
	"github.com/kubeclipper/kubeclipper/pkg/models/cluster"
	builder "github.com/kubeclipper/kubeclipper/pkg/operationv2"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	core "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/k8s"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
)

type recoveryTestClusters struct {
	cluster.Operator
	current *core.Cluster
	nodes   map[string]*core.Node
}

func (f *recoveryTestClusters) GetClusterEx(context.Context, string, string) (*core.Cluster, error) {
	return f.current.DeepCopy(), nil
}

func (f *recoveryTestClusters) UpdateCluster(_ context.Context, c *core.Cluster) (*core.Cluster, error) {
	f.current = c.DeepCopy()
	return c.DeepCopy(), nil
}

func (f *recoveryTestClusters) GetNodeEx(_ context.Context, name, _ string) (*core.Node, error) {
	return f.nodes[name].DeepCopy(), nil
}

type recoveryEngineFixture struct {
	cluster    *recoveryTestClusters
	store      *fakeStore
	reconciler *OperationReconciler
	op         *operations.Operation
	proof      map[string]string
}

func newRecoveryEngineFixture(t *testing.T) *recoveryEngineFixture {
	t.Helper()
	op := runningOperation("recover")
	op.Spec.Action = core.OperationRecoverCluster
	const recoveryID = "74a60621-f7fc-4eca-8252-02eb6596aeac"
	op.Labels = map[string]string{common.LabelRecoveryName: recoveryID}
	c := &core.Cluster{ObjectMeta: metav1.ObjectMeta{Name: op.Spec.TargetRef.Name, UID: op.Spec.TargetRef.UID}}
	plan := &k8s.HARecoveryPlan{
		ID: recoveryID, ClusterUID: string(c.UID), BackupUID: "backup-uid", BackupName: "backup",
		BackupPointUID: "point-uid",
		Recovery:       k8s.Recovery{StoreType: "fs", BackupFileSize: 32, BackupFileMD5: strings.Repeat("a", 32)},
	}
	nodes := make(map[string]*core.Node)
	var targets []operations.NodeReference
	for i := 1; i <= 3; i++ {
		name, ip := fmt.Sprintf("node-%d", i), fmt.Sprintf("192.0.2.%d", i)
		region := map[string]string{common.LabelTopologyRegion: "test"}
		c.Masters = append(c.Masters, core.WorkerNode{ID: name, Labels: region})
		node := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), Labels: map[string]string{
			common.LabelClusterName: c.Name, common.LabelNodeRole: k8s.NodeRoleMaster, common.LabelTopologyRegion: "test",
		}}}
		node.Status.Ipv4DefaultIP, node.Status.NodeInfo.Hostname = ip, name
		nodes[name] = node
		targets = append(targets, operations.NodeReference{Name: name, UID: node.UID, IP: ip})
		plan.Masters = append(plan.Masters, k8s.RecoveryMaster{ID: name, UID: string(node.UID), Hostname: name, IP: ip, Region: "test"})
		plan.Recovery.NodeNameList = append(plan.Recovery.NodeNameList, name)
		plan.Recovery.NodeIPList = append(plan.Recovery.NodeIPList, ip)
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	op.Spec.Steps = recoveryTestSteps(t, raw, targets)
	if freezeErr := builder.FreezeRecoveryPlan(c, op); freezeErr != nil {
		t.Fatal(freezeErr)
	}
	c.Annotations[builder.RecoveryPublishedAnnotation] = string(op.UID)
	apply := &recoveryTestClusters{current: c, nodes: nodes}
	store := newFakeStore()
	store.addOperation(op)
	store.addOwnedLock(op)
	reconciler := &OperationReconciler{Store: store, Clusters: apply, RecoveryNodes: apply, Now: func() time.Time { return testNow }}
	proof, err := json.Marshal(k8s.RecoveryProof{ID: recoveryID, Size: 32, SHA256: strings.Repeat("a", 64)})
	if err != nil {
		t.Fatal(err)
	}
	return &recoveryEngineFixture{cluster: apply, store: store, reconciler: reconciler, op: op, proof: map[string]string{"response": string(proof)}}
}

func recoveryTestSteps(t *testing.T, descriptor []byte, targets []operations.NodeReference) []operations.OperationStep {
	t.Helper()
	var steps []operations.OperationStep
	for i, identity := range []string{k8s.RecoveryDigestIdentity, k8s.RecoveryPrepareIdentity, k8s.RecoverySwitchIdentity, k8s.RecoveryVerifyIdentity} {
		raw, err := json.Marshal(agent.CommandStepPayload{Step: core.Step{Action: core.ActionInstall, Commands: []core.Command{{
			Type: core.CommandCustom, Identity: identity, CustomCommand: descriptor,
		}}}})
		if err != nil {
			t.Fatal(err)
		}
		step := operations.OperationStep{ID: fmt.Sprintf("recovery-%d", i), Targets: targets, Executor: agent.CommandStepExecutorName,
			Payload: runtime.RawExtension{Raw: raw}}
		if i == 0 {
			step.Targets = targets[:1]
		} else {
			step.Inputs = []operations.StepInput{{Field: "lastTaskReply", FromStepID: steps[i-1].ID, FromNodeUID: targets[0].UID, OutputKey: "response"}}
		}
		steps = append(steps, step)
	}
	return steps
}

func (f *recoveryEngineFixture) mark(t *testing.T, stage, node int, phase operations.TaskPhase, outputs map[string]string) {
	t.Helper()
	step := f.op.Spec.Steps[stage]
	name := TaskName(f.op.UID, 0, step.ID, step.Targets[node].UID, 0)
	if f.store.tasks[name] == nil {
		t.Fatalf("missing task stage=%d node=%d", stage, node)
	}
	f.store.setTaskTerminal(name, phase, outputs)
}

func (f *recoveryEngineFixture) driveToPrepare(t *testing.T) {
	t.Helper()
	reconcileOK(t, f.reconciler, f.op.Name)
	f.mark(t, 0, 0, operations.TaskSucceeded, f.proof)
	reconcileOK(t, f.reconciler, f.op.Name)
}

func (f *recoveryEngineFixture) assertNoCutover(t *testing.T) {
	t.Helper()
	tasks := f.store.taskSlice()
	for i := range tasks {
		task := &tasks[i]
		if task.Spec.StepID == f.op.Spec.Steps[2].ID {
			t.Fatal("cutover dispatched without unanimous preparation")
		}
	}
	if f.cluster.current.Annotations[builder.RecoveryHoldAnnotation] != "" {
		t.Fatal("unexpected cutover hold")
	}
}

func TestHARecoveryRequiresEveryPreparedMember(t *testing.T) {
	for _, test := range []string{"old agent", "missing proof", "mismatched proof", "changed topology", "canceled"} {
		t.Run(test, func(t *testing.T) {
			f := newRecoveryEngineFixture(t)
			f.driveToPrepare(t)
			f.mark(t, 1, 0, operations.TaskSucceeded, f.proof)
			f.mark(t, 1, 1, operations.TaskSucceeded, f.proof)
			reconcileOK(t, f.reconciler, f.op.Name)
			f.assertNoCutover(t)
			switch test {
			case "old agent":
				f.mark(t, 1, 2, operations.TaskFailed, nil)
			case "missing proof":
				f.mark(t, 1, 2, operations.TaskSucceeded, nil)
			case "mismatched proof":
				mismatch := strings.ReplaceAll(f.proof["response"], strings.Repeat("a", 64), strings.Repeat("b", 64))
				f.mark(t, 1, 2, operations.TaskSucceeded, map[string]string{"response": mismatch})
			case "changed topology":
				f.cluster.nodes["node-3"].UID = "different-node"
				f.mark(t, 1, 2, operations.TaskSucceeded, f.proof)
			case "canceled":
				f.store.operations[f.op.Name].Spec.DesiredState = operations.OperationDesiredStateCancelled
			}
			reconcileOK(t, f.reconciler, f.op.Name)
			f.assertNoCutover(t)
		})
	}
}

func TestHARecoveryRetainsHoldOnPartialSwitchAcrossRestart(t *testing.T) {
	f := newRecoveryEngineFixture(t)
	f.driveToPrepare(t)
	for node := range f.op.Spec.Steps[1].Targets {
		f.mark(t, 1, node, operations.TaskSucceeded, f.proof)
	}
	reconcileOK(t, f.reconciler, f.op.Name)
	if f.cluster.current.Annotations[builder.RecoveryHoldAnnotation] != string(f.op.UID) {
		t.Fatal("cutover hold was not durably reserved")
	}
	if len(f.store.taskSlice()) != 4 {
		t.Fatal("cutover tasks were created before the reservation was observed")
	}
	restarted := &OperationReconciler{Store: f.store, Clusters: f.cluster, RecoveryNodes: f.cluster, Now: func() time.Time { return testNow }}
	reconcileOK(t, restarted, f.op.Name)
	f.mark(t, 2, 0, operations.TaskSucceeded, f.proof)
	f.mark(t, 2, 1, operations.TaskSucceeded, f.proof)
	f.mark(t, 2, 2, operations.TaskFailed, nil)
	reconcileOK(t, restarted, f.op.Name)
	failed := f.store.operation(f.op.Name)
	if failed.Status.Phase != operations.OperationFailed {
		t.Fatalf("partial cutover state: %s", failed.Status.Phase)
	}
	project := &BusinessReconciler{Clusters: f.cluster, Store: f.store}
	if _, err := project.projectHARecovery(t.Context(), failed); err != nil {
		t.Fatal(err)
	}
	if f.cluster.current.Status.Phase != core.ClusterRestoreFailed ||
		f.cluster.current.Annotations[builder.RecoveryHoldAnnotation] != string(f.op.UID) {
		t.Fatal("partial cutover discarded its durable hold")
	}
	f.store.operations[f.op.Name].Spec.RetryGeneration++
	reconcileOK(t, restarted, f.op.Name)
	tasks := f.store.taskSlice()
	for i := range tasks {
		task := &tasks[i]
		if task.Spec.RetryGeneration != 0 || task.Spec.StepID == f.op.Spec.Steps[3].ID {
			t.Fatal("a partial cutover crossed generation or advanced to verification")
		}
	}
}

func TestHARecoveryAllMembersSwitchAndVerifyBeforeRelease(t *testing.T) {
	f := newRecoveryEngineFixture(t)
	f.driveToPrepare(t)
	for node := range f.op.Spec.Steps[1].Targets {
		f.mark(t, 1, node, operations.TaskSucceeded, f.proof)
	}
	reconcileOK(t, f.reconciler, f.op.Name) // Persist the cutover hold.
	reconcileOK(t, f.reconciler, f.op.Name) // Dispatch all cutover tasks.
	for node := range f.op.Spec.Steps[2].Targets {
		f.mark(t, 2, node, operations.TaskSucceeded, f.proof)
	}
	reconcileOK(t, f.reconciler, f.op.Name)
	for node := range f.op.Spec.Steps[3].Targets {
		f.mark(t, 3, node, operations.TaskSucceeded, f.proof)
	}
	reconcileOK(t, f.reconciler, f.op.Name)
	succeeded := f.store.operation(f.op.Name)
	if succeeded.Status.Phase != operations.OperationSucceeded {
		t.Fatalf("unexpected recovery phase: %s", succeeded.Status.Phase)
	}
	project := &BusinessReconciler{Clusters: f.cluster, Store: f.store}
	if _, err := project.projectHARecovery(t.Context(), succeeded); err != nil {
		t.Fatal(err)
	}
	if f.cluster.current.Status.Phase != core.ClusterRunning || builder.RecoveryReserved(f.cluster.current) {
		t.Fatal("successful verification did not release the recovery hold")
	}
}
