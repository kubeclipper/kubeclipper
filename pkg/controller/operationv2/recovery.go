package operationv2

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"

	ctrl "github.com/kubeclipper/kubeclipper/pkg/controller-runtime"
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

func (r *BusinessReconciler) projectHARecovery(ctx context.Context, event *operations.Operation) (ctrl.Result, error) {
	var result ctrl.Result
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var err error
		result, err = r.projectCurrentHARecovery(ctx, event)
		return err
	})
	return result, err
}

func (r *BusinessReconciler) projectCurrentHARecovery(ctx context.Context, event *operations.Operation) (ctrl.Result, error) {
	c, err := r.Clusters.GetClusterEx(ctx, event.Spec.TargetRef.Name, "")
	if apierrors.IsNotFound(err) {
		return ctrl.Result{}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	frozen := recoveryProjectionOwner(c, event)
	if frozen == nil {
		return ctrl.Result{}, nil
	}
	op, err := r.currentRecoveryTerminal(ctx, frozen, event)
	if err != nil || op == nil {
		return ctrl.Result{}, err
	}
	if c.Annotations[builder.RecoveryPublishedAnnotation] == "" {
		if c.Status.Phase == core.ClusterRestoring {
			// The publisher owns this write. Schedule a projection check even
			// if the Operation never changes again.
			return ctrl.Result{RequeueAfter: defaultWaitRequeue}, nil
		}
		return ctrl.Result{}, nil
	}
	return ctrl.Result{}, r.updateHARecoveryPhase(ctx, c, op)
}

func recoveryProjectionOwner(c *core.Cluster, event *operations.Operation) *operations.Operation {
	if c.UID != event.Spec.TargetRef.UID || !c.DeletionTimestamp.IsZero() ||
		(c.Status.Phase != core.ClusterRestoring && c.Status.Phase != core.ClusterRestoreFailed) {
		return nil
	}
	published := c.Annotations[builder.RecoveryPublishedAnnotation]
	hold := c.Annotations[builder.RecoveryHoldAnnotation]
	if (published != "" && published != string(event.UID)) || (hold != "" && hold != published) {
		return nil
	}
	frozen, _, err := builder.FrozenRecovery(c)
	if err != nil || !builder.MatchesFrozenRecovery(frozen, event) || event.Status.ObservedRetryGeneration != 0 {
		return nil
	}
	return frozen
}

// An informer event can outlive its Operation, including before UID backfill.
func (r *BusinessReconciler) currentRecoveryTerminal(
	ctx context.Context, frozen, event *operations.Operation,
) (*operations.Operation, error) {
	op, err := r.Store.GetOperation(ctx, event.Name, "")
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !builder.MatchesFrozenRecovery(frozen, op) || op.UID != event.UID ||
		op.Status.ObservedRetryGeneration != 0 || !op.Status.Phase.IsTerminal() || op.Status.Phase != event.Status.Phase {
		return nil, nil
	}
	return op, nil
}

func (r *BusinessReconciler) updateHARecoveryPhase(ctx context.Context, c *core.Cluster, op *operations.Operation) error {
	next := c.DeepCopy()
	if op.Status.Phase == operations.OperationSucceeded {
		if c.Annotations[builder.RecoveryHoldAnnotation] != string(op.UID) {
			return nil
		}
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
	_, err := r.Clusters.UpdateCluster(ctx, next)
	return err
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
