package clustercontroller

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	ctrl "github.com/kubeclipper/kubeclipper/pkg/controller-runtime"
	builder "github.com/kubeclipper/kubeclipper/pkg/operationv2"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	core "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/k8s"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
)

func (r *ClusterReconciler) reconcileHARecovery(ctx context.Context, observed *core.Cluster) (ctrl.Result, error) {
	c, err := r.ClusterOperator.GetClusterEx(ctx, observed.Name, "")
	if err != nil {
		return ctrl.Result{}, err
	}
	if c.UID != observed.UID || c.Annotations[builder.RecoveryPublishedAnnotation] != "" {
		return ctrl.Result{}, nil
	}
	op, plan, err := builder.FrozenRecovery(c)
	if err != nil || op == nil {
		return ctrl.Result{}, err
	}
	published, err := r.OperationStore.GetOperation(ctx, op.Name, "")
	if apierrors.IsNotFound(err) {
		published, err = r.publishHARecovery(ctx, c, op, plan)
		if err == nil && published == nil {
			return ctrl.Result{}, nil
		}
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if !builder.MatchesFrozenRecovery(op, published) {
		return ctrl.Result{}, fmt.Errorf("existing operation conflicts with frozen HA recovery reservation")
	}
	c = c.DeepCopy()
	c.Annotations[builder.RecoveryPublishedAnnotation] = string(published.UID)
	_, err = r.ClusterWriter.UpdateCluster(ctx, c)
	return ctrl.Result{}, err
}

func (r *ClusterReconciler) publishHARecovery(
	ctx context.Context, c *core.Cluster, op *operations.Operation, plan *k8s.HARecoveryPlan,
) (*operations.Operation, error) {
	b, err := r.ClusterOperator.GetBackup(ctx, c.Name, plan.BackupName)
	if apierrors.IsNotFound(err) || err == nil && !pendingRecoveryBackupMatches(b, plan) {
		return nil, r.failUnpublishedRecovery(ctx, c)
	}
	if err != nil {
		return nil, err
	}
	if b.Labels[common.LabelOperationName] != op.Name {
		b = b.DeepCopy()
		b.Labels[common.LabelOperationName] = op.Name
		if _, updateErr := r.ClusterOperator.UpdateBackup(ctx, b); updateErr != nil {
			return nil, updateErr
		}
	}
	published, err := r.OperationStore.CreateOperation(ctx, op)
	if apierrors.IsAlreadyExists(err) {
		return r.OperationStore.GetOperation(ctx, op.Name, "")
	}
	return published, err
}

func pendingRecoveryBackupMatches(b *core.Backup, plan *k8s.HARecoveryPlan) bool {
	return b != nil && string(b.UID) == plan.BackupUID && b.Status.ClusterBackupStatus == core.ClusterBackupAvailable &&
		b.Status.FileName == plan.Recovery.BackupFileName && b.Status.BackupFileSize == plan.Recovery.BackupFileSize &&
		b.Status.BackupFileMD5 == plan.Recovery.BackupFileMD5
}

func (r *ClusterReconciler) failUnpublishedRecovery(ctx context.Context, c *core.Cluster) error {
	next := c.DeepCopy()
	next.Status.Phase = core.ClusterRestoreFailed
	delete(next.Annotations, builder.RecoveryPlanAnnotation)
	_, err := r.ClusterWriter.UpdateCluster(ctx, next)
	return err
}
