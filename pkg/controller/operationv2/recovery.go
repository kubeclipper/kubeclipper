package operationv2

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"

	builder "github.com/kubeclipper/kubeclipper/pkg/operationv2"
	core "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/k8s"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
)

var errRecoveryPublicationPending = errors.New("HA recovery publication pending")

func (r *OperationReconciler) guardRecoveryDispatch(
	ctx context.Context, op *operations.Operation, step *operations.OperationStep, tasks []operations.OperationTask,
) (bool, error) {
	if builder.UnsafeLegacyRecovery(op) {
		return false, recoveryDispatchError("legacy multi-master recovery must be replanned")
	}
	plan, err := builder.RecoveryPlan(op)
	if err != nil {
		return false, &invalidExecutionFactsError{cause: err}
	}
	if plan == nil && r.RecoveryNodes == nil {
		return false, nil
	}
	if r.Clusters == nil {
		if plan != nil {
			return false, recoveryDispatchError("HA recovery cluster store unavailable")
		}
		return false, nil
	}
	c, err := r.Clusters.GetClusterEx(ctx, op.Spec.TargetRef.Name, "")
	if apierrors.IsNotFound(err) && plan == nil {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if plan == nil {
		if builder.RecoveryReserved(c) {
			return false, recoveryDispatchError("cluster is reserved for HA recovery")
		}
		return false, nil
	}
	return r.guardHARecovery(ctx, c, op, step, plan, tasks)
}

func (r *OperationReconciler) guardHARecovery(
	ctx context.Context, c *core.Cluster, op *operations.Operation, step *operations.OperationStep,
	plan *k8s.HARecoveryPlan, tasks []operations.OperationTask,
) (bool, error) {
	reserved, _, err := builder.FrozenRecovery(c)
	if err != nil || !builder.MatchesFrozenRecovery(reserved, op) {
		return false, recoveryDispatchError("operation no longer owns its HA recovery reservation")
	}
	publishedUID := c.Annotations[builder.RecoveryPublishedAnnotation]
	if publishedUID == "" {
		// Publication and the durable owner UID are separate writes.
		return false, errRecoveryPublicationPending
	}
	if publishedUID != string(op.UID) || r.RecoveryNodes == nil {
		return false, recoveryDispatchError("HA recovery publication identity changed")
	}
	if err := builder.ValidateRecoveryTopology(ctx, c, plan, r.RecoveryNodes); err != nil {
		return false, &invalidExecutionFactsError{cause: err}
	}
	return r.guardRecoveryStage(ctx, c, op, step, plan, tasks)
}

func (r *OperationReconciler) guardRecoveryStage(
	ctx context.Context, c *core.Cluster, op *operations.Operation, step *operations.OperationStep,
	plan *k8s.HARecoveryPlan, tasks []operations.OperationTask,
) (bool, error) {
	hold := c.Annotations[builder.RecoveryHoldAnnotation]
	switch step.ID {
	case op.Spec.Steps[0].ID, op.Spec.Steps[1].ID:
		if hold != "" {
			return false, recoveryDispatchError("HA recovery already entered cutover")
		}
	case op.Spec.Steps[2].ID:
		if err := validateRecoveryReceipts(op, plan, tasks, 2); err != nil {
			return false, &invalidExecutionFactsError{cause: err}
		}
		if hold == "" {
			next := c.DeepCopy()
			next.Annotations[builder.RecoveryHoldAnnotation] = string(op.UID)
			_, err := r.Clusters.UpdateCluster(ctx, next)
			return err == nil, err
		}
		if hold != string(op.UID) {
			return false, recoveryDispatchError("HA recovery cutover hold belongs to another operation")
		}
	default:
		if hold != string(op.UID) {
			return false, recoveryDispatchError("HA recovery cutover hold was lost")
		}
		through := 3
		if step.ID != op.Spec.Steps[3].ID {
			through = 4
		}
		if err := validateRecoveryReceipts(op, plan, tasks, through); err != nil {
			return false, &invalidExecutionFactsError{cause: err}
		}
	}
	return false, nil
}

func validateRecoveryReceipts(op *operations.Operation, plan *k8s.HARecoveryPlan, tasks []operations.OperationTask, through int) error {
	var expected k8s.RecoveryProof
	for i := range op.Spec.Steps[:through] {
		step := &op.Spec.Steps[i]
		for _, node := range step.Targets {
			proof, err := recoveryReceipt(op, step, node, plan, tasks)
			if err != nil {
				return err
			}
			if expected.ID == "" {
				expected = proof
			}
			if expected != proof {
				return fmt.Errorf("HA recovery receipts disagree on snapshot content")
			}
		}
	}
	return nil
}

func recoveryReceipt(
	op *operations.Operation, step *operations.OperationStep, node operations.NodeReference, plan *k8s.HARecoveryPlan,
	tasks []operations.OperationTask,
) (k8s.RecoveryProof, error) {
	for i := range tasks {
		task := &tasks[i]
		if task.Spec.StepID != step.ID || task.Spec.NodeRef != node {
			continue
		}
		if task.Spec.OperationRef.UID != op.UID || task.Spec.RetryGeneration != 0 || task.Spec.Attempt != 0 ||
			task.Status.Phase != operations.TaskSucceeded || task.Status.Result == nil {
			break
		}
		return plan.ParseProof([]byte(task.Status.Result.Outputs["response"]))
	}
	return k8s.RecoveryProof{}, fmt.Errorf("missing current HA recovery receipt for %s", node.Name)
}

func recoveryDispatchError(message string) error {
	return &invalidExecutionFactsError{cause: fmt.Errorf("%s", message)}
}

func (r *BusinessReconciler) projectHARecovery(ctx context.Context, op *operations.Operation) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		c, err := r.Clusters.GetClusterEx(ctx, op.Spec.TargetRef.Name, "")
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if c.UID != op.Spec.TargetRef.UID || c.Annotations[builder.RecoveryPublishedAnnotation] != string(op.UID) {
			return nil
		}
		next := c.DeepCopy()
		if op.Status.Phase == operations.OperationSucceeded {
			next.Status.Phase = core.ClusterRunning
			delete(next.Annotations, builder.RecoveryHoldAnnotation)
			delete(next.Annotations, builder.RecoveryPlanAnnotation)
			delete(next.Annotations, builder.RecoveryPublishedAnnotation)
		} else {
			next.Status.Phase = core.ClusterRestoreFailed
			// Losing a running executor or acknowledgement can leave a local
			// action in flight. Keep the durable reservation in those cases.
			if next.Annotations[builder.RecoveryHoldAnnotation] == "" && r.recoveryPreparationQuiescent(ctx, op) {
				delete(next.Annotations, builder.RecoveryPlanAnnotation)
				delete(next.Annotations, builder.RecoveryPublishedAnnotation)
			}
			if next.Status.Phase == c.Status.Phase &&
				next.Annotations[builder.RecoveryPlanAnnotation] == c.Annotations[builder.RecoveryPlanAnnotation] {
				return nil
			}
		}
		_, err = r.Clusters.UpdateCluster(ctx, next)
		return err
	})
}

func (r *BusinessReconciler) recoveryPreparationQuiescent(ctx context.Context, op *operations.Operation) bool {
	if op.Status.Phase != operations.OperationFailed {
		return false
	}
	store, ok := r.Store.(interface {
		ListTasksByOperationUID(context.Context, types.UID, string) (*operations.OperationTaskList, error)
	})
	if !ok {
		return false
	}
	tasks, err := store.ListTasksByOperationUID(ctx, op.UID, "")
	if err != nil {
		return false
	}
	for i := range tasks.Items {
		task := &tasks.Items[i]
		switch task.Status.Phase {
		case operations.TaskSucceeded, operations.TaskFailed:
		case operations.TaskCancelled:
			if task.Status.StartedAt != nil {
				return false
			}
		default:
			return false
		}
	}
	return true
}
