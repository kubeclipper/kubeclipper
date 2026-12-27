package v1alpha1

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/emicklei/go-restful"
	"github.com/golang/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	userapi "k8s.io/apiserver/pkg/authentication/user"

	"github.com/kubeclipper/kubeclipper/pkg/agent/operationv2"
	clustermock "github.com/kubeclipper/kubeclipper/pkg/models/cluster/mock"
	model "github.com/kubeclipper/kubeclipper/pkg/models/operationv2"
	builder "github.com/kubeclipper/kubeclipper/pkg/operationv2"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	core "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/k8s"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	serverrequest "github.com/kubeclipper/kubeclipper/pkg/server/request"
)

type recoveryAuthStore struct {
	model.Store
	task *operations.OperationTask
	op   *operations.Operation
}

func (s recoveryAuthStore) GetTask(_ context.Context, _, _ string) (*operations.OperationTask, error) {
	return s.task.DeepCopy(), nil
}

func (s recoveryAuthStore) GetOperation(context.Context, string, string) (*operations.Operation, error) {
	return s.op.DeepCopy(), nil
}

func TestRecoverySnapshotRejectsUnownedOrInactiveTasks(t *testing.T) {
	for _, name := range []string{"another agent", "non-agent", "pending", "old generation"} {
		t.Run(name, func(t *testing.T) {
			task := &operations.OperationTask{
				ObjectMeta: metav1.ObjectMeta{Name: "restore-task"},
				Spec: operations.OperationTaskSpec{
					NodeRef:  operations.NodeReference{Name: "master"},
					Deadline: metav1.NewTime(time.Now().Add(time.Minute)),
				},
				Status: operations.OperationTaskStatus{Phase: operations.TaskRunning},
			}
			actor := &userapi.DefaultInfo{Name: agentUsernamePrefix + "master", Groups: []string{agentGroup}}
			switch name {
			case "another agent":
				actor.Name = agentUsernamePrefix + "worker"
			case "non-agent":
				actor.Groups = nil
			case "pending":
				task.Status.Phase = operations.TaskPending
			case "old generation":
				task.Spec.RetryGeneration = 1
			}
			container := restful.NewContainer()
			container.Add(SetupWebService(&handler{store: recoveryAuthStore{task: task}}))
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
				"/api/operations.kubeclipper.io/v1alpha1/operationtasks/restore-task/recovery-snapshot", http.NoBody)
			req = req.WithContext(serverrequest.WithUser(req.Context(), actor))
			res := httptest.NewRecorder()
			container.ServeHTTP(res, req)
			if res.Code != http.StatusForbidden {
				t.Fatalf("snapshot request returned %d: %s", res.Code, res.Body.String())
			}
		})
	}
}

func TestRecoverySnapshotStreamsAdmittedSource(t *testing.T) {
	const content = "snapshot"
	store, c := snapshotAdmissionFixture(t)
	pointServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Query().Has("location") {
			if _, err := io.WriteString(w, "<LocationConstraint>us-east-1</LocationConstraint>"); err != nil {
				t.Error(err)
			}
			return
		}
		w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
		w.Header().Set("ETag", `"test-etag"`)
		if _, err := io.WriteString(w, content); err != nil {
			t.Error(err)
		}
	}))
	defer pointServer.Close()
	cluster := clustermock.NewMockOperatorReader(gomock.NewController(t))
	cluster.EXPECT().GetClusterEx(gomock.Any(), c.Name, "").Return(c, nil)
	for i, name := range []string{"master", "peer"} {
		ip := []string{"192.0.2.1", "192.0.2.2"}[i]
		node := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: store.op.Spec.Steps[1].Targets[i].UID,
			Labels: map[string]string{common.LabelClusterName: c.Name, common.LabelNodeRole: k8s.NodeRoleMaster, common.LabelTopologyRegion: "test"}}}
		node.Status.Ipv4DefaultIP, node.Status.NodeInfo.Hostname = ip, name
		cluster.EXPECT().GetNodeEx(gomock.Any(), name, "").Return(node, nil)
	}
	backup := &core.Backup{ObjectMeta: metav1.ObjectMeta{Name: "backup", UID: "backup-uid",
		Labels: map[string]string{common.LabelOperationName: store.op.Name}}, BackupPointName: "point",
		Status: core.BackupStatus{ClusterBackupStatus: core.ClusterBackupRestoring,
			FileName: "snap", BackupFileSize: int64(len(content)), BackupFileMD5: strings.Repeat("a", 32)}}
	cluster.EXPECT().GetBackup(gomock.Any(), c.Name, backup.Name).Return(backup, nil)
	point := &core.BackupPoint{ObjectMeta: metav1.ObjectMeta{Name: "point", UID: "point-uid"}, StorageType: "s3",
		S3Config: &core.S3Config{Bucket: "snapshots", Endpoint: strings.TrimPrefix(pointServer.URL, "http://")}}
	cluster.EXPECT().GetBackupPoint(gomock.Any(), point.Name, "").Return(point, nil)

	container := restful.NewContainer()
	container.Add(SetupWebService(&handler{store: store, clusterReader: cluster}))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/operations.kubeclipper.io/v1alpha1/operationtasks/restore-task/recovery-snapshot", http.NoBody)
	req.Header.Set("Accept", "application/octet-stream, application/json")
	req = req.WithContext(serverrequest.WithUser(req.Context(),
		&userapi.DefaultInfo{Name: agentUsernamePrefix + "master", Groups: []string{agentGroup}}))
	res := httptest.NewRecorder()
	container.ServeHTTP(res, req)
	response := res.Result()
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || res.Body.String() != content ||
		response.Trailer.Get(operations.RecoverySnapshotCompleteHeader) != "yes" {
		t.Fatalf("snapshot response status=%d, body=%q, trailers=%v", response.StatusCode, res.Body.String(), response.Trailer)
	}
}

func snapshotAdmissionFixture(t *testing.T) (recoveryAuthStore, *core.Cluster) {
	t.Helper()
	plan := &k8s.HARecoveryPlan{
		ID: "74a60621-f7fc-4eca-8252-02eb6596aeac", ClusterUID: "cluster-uid", BackupUID: "backup-uid",
		BackupName: "backup", BackupPointUID: "point-uid",
		Masters: []k8s.RecoveryMaster{
			{ID: "master", UID: "node-a", Hostname: "master", IP: "192.0.2.1", Region: "test"},
			{ID: "peer", UID: "node-b", Hostname: "peer", IP: "192.0.2.2", Region: "test"},
		},
		Recovery: k8s.Recovery{StoreType: "s3", BackupFileName: "snap", BackupFileSize: 8, BackupFileMD5: strings.Repeat("a", 32),
			NodeNameList: []string{"master", "peer"}, NodeIPList: []string{"192.0.2.1", "192.0.2.2"}},
	}
	c := &core.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", UID: "cluster-uid"}, Masters: core.WorkerNodeList{
		{ID: "master", Labels: map[string]string{common.LabelTopologyRegion: "test"}},
		{ID: "peer", Labels: map[string]string{common.LabelTopologyRegion: "test"}},
	}}
	op := &operations.Operation{ObjectMeta: metav1.ObjectMeta{Name: "recover", UID: "operation-uid",
		Labels: map[string]string{common.LabelRecoveryName: plan.ID}},
		Spec: operations.OperationSpec{
			TargetRef: operations.ObjectReference{Kind: core.KindCluster, Name: c.Name, UID: c.UID},
			Action:    core.OperationRecoverCluster, DesiredState: operations.OperationDesiredStateActive,
			Timeout: metav1.Duration{Duration: time.Minute},
		},
		Status: operations.OperationStatus{Phase: operations.OperationRunning},
	}
	descriptor, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	op.Spec.Steps = snapshotTestSteps(t, descriptor)
	if err := builder.FreezeRecoveryPlan(c, op); err != nil {
		t.Fatal(err)
	}
	c.Annotations[builder.RecoveryPublishedAnnotation] = string(op.UID)
	task := &operations.OperationTask{ObjectMeta: metav1.ObjectMeta{Name: "restore-task"},
		Spec: operations.OperationTaskSpec{
			OperationRef: operations.ObjectReference{Kind: operations.KindOperation, Name: op.Name, UID: op.UID},
			StepID:       op.Spec.Steps[1].ID, NodeRef: op.Spec.Steps[1].Targets[0], Deadline: metav1.NewTime(time.Now().Add(time.Minute)),
		},
		Status: operations.OperationTaskStatus{Phase: operations.TaskRunning}}
	return recoveryAuthStore{op: op, task: task}, c
}

func snapshotTestSteps(t *testing.T, plan []byte) []operations.OperationStep {
	t.Helper()
	targets := []operations.NodeReference{{Name: "master", UID: "node-a", IP: "192.0.2.1"}, {Name: "peer", UID: "node-b", IP: "192.0.2.2"}}
	stages := []struct{ id, identity string }{
		{"digest", k8s.RecoveryDigestIdentity}, {"prepare", k8s.RecoveryPrepareIdentity},
		{"switch", k8s.RecoverySwitchIdentity}, {"verify", k8s.RecoveryVerifyIdentity},
	}
	var steps []operations.OperationStep
	for i, stage := range stages {
		target := targets
		if i == 0 {
			target = targets[:1]
		}
		data, err := json.Marshal(operationv2.CommandStepPayload{Step: core.Step{
			Action: core.ActionInstall, Commands: []core.Command{{Type: core.CommandCustom, Identity: stage.identity, CustomCommand: plan}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		steps = append(steps, operations.OperationStep{ID: stage.id, Targets: target, Executor: operationv2.CommandStepExecutorName,
			Payload: runtime.RawExtension{Raw: data}})
	}
	return steps
}
