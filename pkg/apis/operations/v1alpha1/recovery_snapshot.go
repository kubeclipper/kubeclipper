package v1alpha1

import (
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/emicklei/go-restful"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	recovery "github.com/kubeclipper/kubeclipper/pkg/operationv2"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	core "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/k8s"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	bs "github.com/kubeclipper/kubeclipper/pkg/simple/backupstore"
)

func (h *handler) getRecoverySnapshot(req *restful.Request, resp *restful.Response) {
	store, plan, err := h.authorizeRecoverySnapshot(req)
	if err != nil {
		writeError(resp, err)
		return
	}

	resp.Header().Set("Content-Type", "application/octet-stream")
	resp.Header().Set("Cache-Control", "no-store")
	resp.Header().Set("Trailer", operations.RecoverySnapshotCompleteHeader)
	snapshot := &recoverySnapshotWriter{writer: resp.ResponseWriter, remaining: plan.Recovery.BackupFileSize}
	if err := store.Download(req.Request.Context(), plan.Recovery.BackupFileName, snapshot); err != nil || snapshot.remaining != 0 {
		if !snapshot.started {
			resp.ResponseWriter.Header().Del("Trailer")
			resp.Header().Set("Content-Type", "application/json")
			writeError(resp, apierrors.NewServiceUnavailable("recovery snapshot could not be read"))
		}
		return
	}
	resp.Header().Set(operations.RecoverySnapshotCompleteHeader, "yes")
}

type recoverySnapshotWriter struct {
	writer    io.Writer
	remaining int64
	started   bool
}

func (w *recoverySnapshotWriter) Write(data []byte) (int, error) {
	if int64(len(data)) > w.remaining {
		return 0, fmt.Errorf("recovery snapshot exceeds admitted length")
	}
	n, err := w.writer.Write(data)
	w.started = w.started || n > 0
	w.remaining -= int64(n)
	return n, err
}

func (h *handler) authorizeRecoverySnapshot(req *restful.Request) (*bs.ObjectStore, *k8s.HARecoveryPlan, error) {
	op, task, err := h.activeRecoveryTask(req)
	if err != nil {
		return nil, nil, err
	}
	ctx := req.Request.Context()
	denied := denyRecoverySnapshot(task.Name)
	plan, err := snapshotTaskPlan(op, task)
	if err != nil {
		return nil, nil, denied
	}
	c, err := h.clusterReader.GetClusterEx(ctx, op.Spec.TargetRef.Name, "")
	if err != nil || c.UID != op.Spec.TargetRef.UID {
		return nil, nil, denied
	}
	reserved, _, err := recovery.FrozenRecovery(c)
	if err != nil || !recovery.MatchesFrozenRecovery(reserved, op) || c.Annotations[recovery.RecoveryPublishedAnnotation] != string(op.UID) ||
		c.Annotations[recovery.RecoveryHoldAnnotation] != "" ||
		recovery.ValidateRecoveryTopology(ctx, c, plan, h.clusterReader) != nil {
		return nil, nil, denied
	}
	return h.openRecoverySnapshot(req, op, plan)
}

func denyRecoverySnapshot(task string) error {
	return apierrors.NewForbidden(operations.Resource(operations.ResourceTasks), task,
		fmt.Errorf("no active recovery snapshot authorization"))
}

func (h *handler) activeRecoveryTask(req *restful.Request) (*operations.Operation, *operations.OperationTask, error) {
	taskName := req.PathParameter("name")
	denied := denyRecoverySnapshot(taskName)
	agent, ok := agentIDFromRequest(req)
	if !ok {
		return nil, nil, denied
	}
	ctx := req.Request.Context()
	task, err := h.store.GetTask(ctx, taskName, "")
	if err != nil || task.Spec.NodeRef.Name != agent || task.Status.Phase != operations.TaskRunning ||
		task.Spec.Attempt != 0 || task.Spec.RetryGeneration != 0 || !time.Now().Before(task.Spec.Deadline.Time) {
		return nil, nil, denied
	}
	op, err := h.store.GetOperation(ctx, task.Spec.OperationRef.Name, "")
	if err != nil || op.UID != task.Spec.OperationRef.UID || op.Status.Phase != operations.OperationRunning ||
		op.Spec.DesiredState != operations.OperationDesiredStateActive || op.Spec.RetryGeneration != 0 {
		return nil, nil, denied
	}
	return op, task, nil
}

func snapshotTaskPlan(op *operations.Operation, task *operations.OperationTask) (*k8s.HARecoveryPlan, error) {
	plan, err := recovery.RecoveryPlan(op)
	if err != nil || plan == nil || plan.Recovery.StoreType != bs.S3Storage {
		return nil, fmt.Errorf("task has no object-store recovery plan")
	}
	for i := range op.Spec.Steps[:2] {
		step := &op.Spec.Steps[i]
		if step.ID == task.Spec.StepID && slices.Contains(step.Targets, task.Spec.NodeRef) {
			return plan, nil
		}
	}
	return nil, fmt.Errorf("task is not an authorized snapshot source step")
}

func (h *handler) openRecoverySnapshot(
	req *restful.Request, op *operations.Operation, plan *k8s.HARecoveryPlan,
) (*bs.ObjectStore, *k8s.HARecoveryPlan, error) {
	unavailable := apierrors.NewServiceUnavailable("the admitted recovery backup is unavailable")
	ctx := req.Request.Context()
	b, err := h.clusterReader.GetBackup(ctx, op.Spec.TargetRef.Name, plan.BackupName)
	if err != nil || string(b.UID) != plan.BackupUID || b.Labels[common.LabelOperationName] != op.Name ||
		(b.Status.ClusterBackupStatus != core.ClusterBackupAvailable && b.Status.ClusterBackupStatus != core.ClusterBackupRestoring) ||
		b.Status.FileName != plan.Recovery.BackupFileName || b.Status.BackupFileSize != plan.Recovery.BackupFileSize ||
		b.Status.BackupFileMD5 != plan.Recovery.BackupFileMD5 {
		return nil, nil, unavailable
	}
	point, err := h.clusterReader.GetBackupPoint(ctx, b.BackupPointName, "")
	if err != nil || string(point.UID) != plan.BackupPointUID || point.StorageType != bs.S3Storage || point.S3Config == nil {
		return nil, nil, unavailable
	}
	source := &bs.ObjectStore{Bucket: point.S3Config.Bucket, Endpoint: point.S3Config.Endpoint,
		AccessKeyID: point.S3Config.AccessKeyID, AccessKeySecret: point.S3Config.AccessKeySecret}
	store, err := source.OpenForDownload()
	if err != nil {
		return nil, nil, unavailable
	}
	return store, plan, nil
}
