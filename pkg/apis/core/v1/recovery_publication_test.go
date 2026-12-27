package v1

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/emicklei/go-restful"
	"github.com/golang/mock/gomock"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/client-go/tools/cache"

	agent "github.com/kubeclipper/kubeclipper/pkg/agent/operationv2"
	clusterlister "github.com/kubeclipper/kubeclipper/pkg/client/lister/core/v1"
	operationlister "github.com/kubeclipper/kubeclipper/pkg/client/lister/operations/v1alpha1"
	ctrl "github.com/kubeclipper/kubeclipper/pkg/controller-runtime"
	"github.com/kubeclipper/kubeclipper/pkg/controller/clustercontroller"
	operationcontroller "github.com/kubeclipper/kubeclipper/pkg/controller/operationv2"
	clustermock "github.com/kubeclipper/kubeclipper/pkg/models/cluster/mock"
	builder "github.com/kubeclipper/kubeclipper/pkg/operationv2"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	core "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/k8s"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	serverrequest "github.com/kubeclipper/kubeclipper/pkg/server/request"
)

func TestHARecoveryUIDConflictRestartAndConfirmation(t *testing.T) {
	c, terminal := pendingTerminalRecovery(t)
	clusterIndex, operationIndex := cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil), cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil)
	if err := clusterIndex.Add(c.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	if err := operationIndex.Add(terminal.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	store := &confirmationRecoveryStore{fakeOperationStore: fakeOperationStore{ops: map[string]*operations.Operation{terminal.Name: terminal}}}
	operator := clustermock.NewMockOperator(gomock.NewController(t))
	operator.EXPECT().GetClusterEx(gomock.Any(), c.Name, gomock.Any()).DoAndReturn(
		func(context.Context, string, string) (*core.Cluster, error) { return c.DeepCopy(), nil }).AnyTimes()
	business := &operationcontroller.BusinessReconciler{
		Operations: operationlister.NewOperationLister(operationIndex), Clusters: operator, Store: store,
	}
	operationRequest := ctrl.Request{NamespacedName: types.NamespacedName{Name: terminal.Name}}
	if result, err := business.Reconcile(t.Context(), operationRequest); err != nil || result.Requeue || result.RequeueAfter <= 0 {
		t.Fatalf("terminal Operation should wait for its publication UID, got %+v, %v", result, err)
	}
	newPublisher := func() *clustercontroller.ClusterReconciler {
		return &clustercontroller.ClusterReconciler{ClusterLister: clusterlister.NewClusterLister(clusterIndex),
			ClusterOperator: operator, ClusterWriter: operator, OperationStore: store}
	}
	clusterRequest := ctrl.Request{NamespacedName: types.NamespacedName{Name: c.Name}}
	assertRecoveryPublicationConflict(t, newPublisher(), operator, clusterRequest, c, terminal.UID)
	operator.EXPECT().UpdateCluster(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, next *core.Cluster) (*core.Cluster, error) {
		if next.ResourceVersion != c.ResourceVersion {
			return nil, apierrors.NewConflict(core.Resource("clusters"), c.Name, errors.New("stale test cluster version"))
		}
		c = next.DeepCopy()
		return c.DeepCopy(), nil
	}).AnyTimes()
	if _, err := newPublisher().Reconcile(t.Context(), clusterRequest); err != nil {
		t.Fatal(err)
	}
	h := newHandler(nil, operator, nil, store, nil, nil, nil)
	confirm := recoveryConfirmationRequest(h)
	confirm(t, terminal.UID, true, http.StatusConflict)
	if result, err := business.Reconcile(t.Context(), operationRequest); err != nil || result != (ctrl.Result{}) {
		t.Fatalf("projection after publisher restart returned %+v, %v", result, err)
	}
	assertRecoveryConfirmation(t, confirm, c, store, terminal.UID)
	current, err := operator.GetClusterEx(t.Context(), c.Name, "")
	if err != nil || current.Status.Phase != core.ClusterRunning || builder.RecoveryReserved(current) {
		t.Fatalf("confirmation failed to release the resolved recovery: %v", err)
	}
}

func assertRecoveryPublicationConflict(
	t *testing.T, publisher *clustercontroller.ClusterReconciler, operator *clustermock.MockOperator,
	request ctrl.Request, c *core.Cluster, uid types.UID,
) {
	t.Helper()
	operator.EXPECT().UpdateCluster(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, attempt *core.Cluster) (*core.Cluster, error) {
		if attempt.ResourceVersion != "1" || attempt.Annotations[builder.RecoveryPublishedAnnotation] != string(uid) {
			t.Fatal("the first write did not attempt to backfill the observed Operation UID")
		}
		c.ResourceVersion = "2"
		return nil, apierrors.NewConflict(core.Resource("clusters"), c.Name, errors.New("test version conflict"))
	})
	if _, err := publisher.Reconcile(t.Context(), request); !apierrors.IsConflict(err) {
		t.Fatalf("expected a publication write conflict, got %v", err)
	}
	if c.Annotations[builder.RecoveryPublishedAnnotation] != "" {
		t.Fatal("conflicting UID write unexpectedly changed the cluster")
	}
}

func assertRecoveryConfirmation(t *testing.T, confirm func(*testing.T, types.UID, bool, int), c *core.Cluster,
	store *confirmationRecoveryStore, uid types.UID,
) {
	t.Helper()
	if c.Status.Phase != core.ClusterRestoreFailed || !builder.RecoveryReserved(c) ||
		c.Annotations[builder.RecoveryPublishedAnnotation] != string(uid) {
		t.Fatal("terminal projection did not retain the reservation for manual confirmation")
	}
	confirm(t, uid, false, http.StatusForbidden)
	confirm(t, "another-operation", true, http.StatusConflict)
	store.active = true
	confirm(t, uid, true, http.StatusConflict)
	store.active = false
	confirm(t, uid, true, http.StatusOK)
}

func recoveryConfirmationRequest(h *handler) func(*testing.T, types.UID, bool, int) {
	container := restful.NewContainer()
	ws := new(restful.WebService)
	ws.Path("/").Produces(restful.MIME_JSON)
	ws.Route(ws.PATCH("/clusters/{name}/status").To(h.ResetClusterStatus))
	container.Add(ws)
	return func(t *testing.T, uid types.UID, privileged bool, want int) {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPatch,
			"/clusters/cluster/status?confirmHARecovery="+string(uid), http.NoBody)
		if privileged {
			req = req.WithContext(serverrequest.WithUser(req.Context(), &user.DefaultInfo{Groups: []string{user.SystemPrivilegedGroup}}))
		}
		resp := httptest.NewRecorder()
		container.ServeHTTP(resp, req)
		if resp.Code != want {
			t.Fatalf("confirmation returned %d, want %d: %s", resp.Code, want, resp.Body.String())
		}
	}
}

type confirmationRecoveryStore struct {
	fakeOperationStore
	active bool
}

func (s *confirmationRecoveryStore) ListTasksByOperationUID(context.Context, types.UID, string) (*operations.OperationTaskList, error) {
	tasks := &operations.OperationTaskList{}
	if s.active {
		tasks.Items = []operations.OperationTask{{Status: operations.OperationTaskStatus{Phase: operations.TaskRunning}}}
	}
	return tasks, nil
}

func pendingTerminalRecovery(t *testing.T) (*core.Cluster, *operations.Operation) {
	t.Helper()
	c := &core.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", UID: "cluster-uid", ResourceVersion: "1"}}
	plan := k8s.HARecoveryPlan{
		ID: "74a60621-f7fc-4eca-8252-02eb6596aeac", ClusterUID: string(c.UID), BackupUID: "backup-uid",
		BackupName: "backup", BackupPointUID: "point-uid",
		Recovery: k8s.Recovery{StoreType: "fs", BackupFileSize: 32, BackupFileMD5: strings.Repeat("a", 32),
			NodeNameList: []string{"first", "second"}, NodeIPList: []string{"192.0.2.1", "192.0.2.2"}},
		Masters: []k8s.RecoveryMaster{
			{ID: "first", UID: "first-uid", Hostname: "first", IP: "192.0.2.1", Region: "test"},
			{ID: "second", UID: "second-uid", Hostname: "second", IP: "192.0.2.2", Region: "test"},
		},
	}
	op := &operations.Operation{ObjectMeta: metav1.ObjectMeta{Name: "recover", Labels: map[string]string{common.LabelRecoveryName: plan.ID}},
		Spec: operations.OperationSpec{TargetRef: operations.ObjectReference{Kind: "Cluster", Name: c.Name, UID: c.UID},
			Action: core.OperationRecoverCluster, DesiredState: operations.OperationDesiredStateActive,
			Timeout: metav1.Duration{Duration: time.Hour}}}
	op.Spec.Steps = recoveryPublicationSteps(t, &plan)
	if err := builder.FreezeRecoveryPlan(c, op); err != nil {
		t.Fatal(err)
	}
	op.UID = "recover-uid"
	op.Status.Phase = operations.OperationTimedOut
	return c, op
}

func recoveryPublicationSteps(t *testing.T, plan *k8s.HARecoveryPlan) []operations.OperationStep {
	t.Helper()
	descriptor, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	var targets []operations.NodeReference
	for _, member := range plan.Masters {
		targets = append(targets, operations.NodeReference{Name: member.ID, UID: types.UID(member.UID), IP: member.IP})
	}
	var steps []operations.OperationStep
	for i, identity := range []string{k8s.RecoveryDigestIdentity, k8s.RecoveryPrepareIdentity, k8s.RecoverySwitchIdentity, k8s.RecoveryVerifyIdentity} {
		payload, err := json.Marshal(agent.CommandStepPayload{Step: core.Step{Action: core.ActionInstall, Commands: []core.Command{{
			Type: core.CommandCustom, Identity: identity, CustomCommand: descriptor,
		}}}})
		if err != nil {
			t.Fatal(err)
		}
		step := operations.OperationStep{ID: identity, Executor: agent.CommandStepExecutorName, Targets: targets,
			Payload: runtime.RawExtension{Raw: payload}}
		if i == 0 {
			step.Targets = targets[:1]
		}
		steps = append(steps, step)
	}
	return steps
}
