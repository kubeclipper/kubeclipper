package clustercontroller

import (
	"context"
	"fmt"
	"reflect"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	ctrl "github.com/kubeclipper/kubeclipper/pkg/controller-runtime"
	builder "github.com/kubeclipper/kubeclipper/pkg/operationv2"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
)

// A conflict returns to the work queue, where both objects are read afresh.
// The cluster watch also resumes reservations after a server restart.
func (r *ClusterReconciler) reconcileUpgrade(ctx context.Context, cached *v1.Cluster) (ctrl.Result, error) {
	current, err := r.ClusterOperator.GetClusterEx(ctx, cached.Name, "")
	if err != nil {
		return ctrl.Result{}, err
	}
	if current.UID != cached.UID || current.Status.Upgrade == nil || !current.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	c := current.DeepCopy()
	err = r.advanceUpgrade(ctx, c)
	if err != nil {
		c.Status.Upgrade.LastError = err.Error()
	}
	if !reflect.DeepEqual(current.Status, c.Status) {
		if _, updateErr := r.ClusterOperator.UpdateCluster(ctx, c); updateErr != nil {
			return ctrl.Result{}, updateErr
		}
	}
	if err != nil {
		return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}
	return ctrl.Result{}, nil
}

func (r *ClusterReconciler) advanceUpgrade(ctx context.Context, c *v1.Cluster) error {
	u := c.Status.Upgrade
	if u.Stage == "Failed" {
		return nil
	}
	if c.Status.Phase != v1.ClusterUpgrading && !(u.Stage == "Recovering" && c.Status.Phase == v1.ClusterUpgradeFailed) {
		return fmt.Errorf("upgrade phase no longer owns cluster")
	}
	op, err := r.OperationStore.GetOperation(ctx, u.OperationName, "")
	if apierrors.IsNotFound(err) && u.Stage == "Reserved" && u.OperationUID == "" {
		snapshot := c.DeepCopy()
		inputs, readErr := builder.ReadUpgradeInputs(ctx, snapshot, r.ClusterOperator)
		if readErr != nil {
			return readErr
		}
		candidate, buildErr := inputs.Build(ctx, snapshot, u)
		if buildErr != nil {
			return buildErr
		}
		op, err = r.OperationStore.CreateOperation(ctx, candidate)
		if err != nil {
			readCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			op, err = r.OperationStore.GetOperation(readCtx, u.OperationName, "")
		}
	}
	if err != nil {
		return err
	}
	if !builder.MatchesUpgrade(c, op) || op.UID == "" {
		return fmt.Errorf("operation identity or plan mismatch for %s; inspect reservation", u.OperationName)
	}
	if u.Stage == "Reserved" {
		if op.Spec.RetryGeneration != 0 || (op.Status.Phase != operations.OperationPending && op.Status.Phase != operations.OperationCancelled) {
			return fmt.Errorf("unexpected published operation state")
		}
		u.OperationUID = string(op.UID)
		u.Stage = "Running"
		u.LastError = ""
		return nil
	}
	if u.Stage == "RetryReserved" && u.RetryGeneration == op.Spec.RetryGeneration+1 && op.Status.Phase.IsTerminal() {
		op, err = r.OperationStore.UpdateOperationControl(ctx, op.Name, op.UID, op.ResourceVersion, func(spec *operations.OperationSpec) error {
			spec.RetryGeneration = u.RetryGeneration
			spec.DesiredState = operations.OperationDesiredStateActive
			return nil
		})
		if err != nil {
			return err
		}
	}
	if op.Spec.RetryGeneration != u.RetryGeneration {
		return fmt.Errorf("upgrade retry generation mismatch")
	}
	if u.Stage == "RetryReserved" {
		u.Stage = "Running"
		u.LastError = ""
		return nil
	}
	if !op.Status.Phase.IsTerminal() || op.Status.ObservedRetryGeneration != u.RetryGeneration {
		return nil
	}
	tasks, err := r.OperationStore.ListTasksByOperationUID(ctx, op.UID, "")
	if err != nil {
		return err
	}
	uncertain := false
	for _, t := range tasks.Items {
		if !t.Status.Phase.IsTerminal() {
			return fmt.Errorf("waiting for task %s to stop", t.Name)
		}
		if t.Spec.RetryGeneration == u.RetryGeneration && t.Status.Phase == operations.TaskTimedOut && (t.Status.Result == nil || t.Status.Result.Message == "") {
			uncertain = true
		}
	}
	success := op.Status.Phase == operations.OperationSucceeded
	if !success {
		c.Status.Phase = v1.ClusterUpgradeFailed
		u.Stage = "Recovering"
	}
	if err = builder.RecoverUpgrade(ctx, c, success, uncertain); err != nil {
		return err
	}
	if success {
		c.KubernetesVersion = u.TargetVersion
		c.Status.PackagePlan = u.TargetPlan.DeepCopy()
		c.Status.Phase = v1.ClusterRunning
		c.Status.Upgrade = nil
	} else {
		u.Stage = "Failed"
		u.LastError = op.Status.Message
		if op.Status.Phase == operations.OperationCancelled && builder.UpgradeUnchanged(u) {
			c.Status.Phase = v1.ClusterRunning
			c.Status.Upgrade = nil
		}
	}
	return nil
}
