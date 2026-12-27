/*
 * Copyright 2026 KubeClipper Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package operationv2

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"
	"unicode/utf8"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"

	"github.com/kubeclipper/kubeclipper/pkg/controller-runtime/reconcile"
	operationbuilder "github.com/kubeclipper/kubeclipper/pkg/operationv2"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
)

const (
	defaultWaitRequeue = 5 * time.Second
	conflictRequeue    = 200 * time.Millisecond
)

var errComponentRetryReservation = errors.New("component retry reservation rejected")

// OperationReconciler is deliberately level driven. Every call derives the
// next action from durable Operation, Task, and Lock objects and performs at
// most one class of mutation before returning.
type OperationReconciler struct {
	Store         Store
	RecoveryNodes operationbuilder.NodeReader
	Now           func() time.Time
	Clusters      interface {
		GetClusterEx(context.Context, string, string) (*corev1.Cluster, error)
		UpdateCluster(context.Context, *corev1.Cluster) (*corev1.Cluster, error)
	}
}

// Store is the narrow persistence contract needed by the reconciler. The
// concrete operationv2.Store also serves HTTP handlers, but the controller is
// intentionally unaware of those extra methods.
type Store interface {
	GetOperation(context.Context, string, string) (*operations.Operation, error)
	ListOperations(context.Context, types.UID, string) (*operations.OperationList, error)
	UpdateOperationStatus(context.Context, string, types.UID, string, *operations.OperationStatus) (*operations.Operation, error)
	GetTask(context.Context, string, string) (*operations.OperationTask, error)
	CreateTask(context.Context, *operations.OperationTask) (*operations.OperationTask, error)
	ListTasksByOperationUID(context.Context, types.UID, string) (*operations.OperationTaskList, error)
	CancelPendingTask(context.Context, string, types.UID, string, operations.TaskResultReason) (*operations.OperationTask, error)
	TimeoutRunningTask(context.Context, string, types.UID, string) (*operations.OperationTask, error)
	AcquireLock(context.Context, *operations.ExecutionLock) (*operations.ExecutionLock, bool, error)
	GetLock(context.Context, string, string) (*operations.ExecutionLock, error)
	ReleaseLock(context.Context, string, types.UID, types.UID) error
}

func (r *OperationReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	if r.Store == nil {
		return reconcile.Result{}, fmt.Errorf("operation v2 store is required")
	}
	op, tasks, err := r.loadOperation(ctx, req.Name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, err
	}
	return r.reconcileOperation(ctx, op, tasks)
}

func (r *OperationReconciler) loadOperation(
	ctx context.Context,
	name string,
) (*operations.Operation, []operations.OperationTask, error) {
	op, err := r.Store.GetOperation(ctx, name, "")
	if err != nil {
		return nil, nil, err
	}
	taskList, err := r.Store.ListTasksByOperationUID(ctx, op.UID, "")
	if err != nil {
		return nil, nil, err
	}
	return op, taskList.Items, nil
}

func (r *OperationReconciler) reconcileOperation(
	ctx context.Context,
	op *operations.Operation,
	tasks []operations.OperationTask,
) (reconcile.Result, error) {
	retryRequested := op.Spec.RetryGeneration > op.Status.ObservedRetryGeneration
	if retryRequested && op.Spec.Action == corev1.OperationRecoverCluster {
		plan, planErr := operationbuilder.RecoveryPlan(op)
		if plan != nil || planErr != nil || operationbuilder.UnsafeLegacyRecovery(op) {
			return r.skipRetry(ctx, op)
		}
	}
	if op.Status.Phase.IsTerminal() && !retryRequested {
		return r.releaseTerminalLock(ctx, op, tasks)
	}
	targetOperations, err := r.Store.ListOperations(ctx, op.Spec.TargetRef.UID, "")
	if err != nil {
		return reconcile.Result{}, err
	}
	if retryRequested && !IsLatestOperation(op, targetOperations.Items) {
		reserved, reserveErr := r.componentRetryReserved(ctx, op)
		if reserveErr != nil {
			return reconcile.Result{}, reserveErr
		}
		if !reserved {
			return r.skipRetry(ctx, op)
		}
	}
	// Only operations that have not started yet wait for their turn. A running
	// operation already holds the target lock, and gating it here would starve
	// its own cancellation, deadline and finish paths: it can then never reach
	// a terminal phase, never release the lock, and permanently block the
	// earlier operation it is waiting for.
	if op.Status.Phase == operations.OperationPending && !isEarliestRunnable(op, targetOperations.Items) {
		// A status write advances resourceVersion. A same-second waiter
		// can then sort ahead of the holder, but must not block it.
		lock, lockErr := r.Store.GetLock(ctx, LockName(op.Spec.TargetRef.Kind, op.Spec.TargetRef.UID), "")
		if lockErr != nil && !apierrors.IsNotFound(lockErr) {
			return reconcile.Result{}, lockErr
		}
		if lockErr != nil || lock == nil || !lockBelongsToOperation(lock, op) {
			return reconcile.Result{RequeueAfter: defaultWaitRequeue}, nil
		}
	}
	if operationCanceledBeforeStart(op, tasks) {
		return r.finish(
			ctx,
			op,
			nil,
			operations.OperationCancelled,
			operations.OperationReasonCancelledByRequest,
			"operation canceled before execution",
		)
	}

	lock, owned, err := r.acquireLock(ctx, op)
	if err != nil {
		return reconcile.Result{}, err
	}
	if !owned {
		return reconcile.Result{RequeueAfter: defaultWaitRequeue}, nil
	}
	if op.Spec.Action == corev1.OperationUpgradeCluster {
		if r.Clusters == nil {
			return reconcile.Result{}, fmt.Errorf("cluster store required for upgrade")
		}
		c, readErr := r.Clusters.GetClusterEx(ctx, op.Spec.TargetRef.Name, "")
		if readErr != nil && !apierrors.IsNotFound(readErr) {
			return reconcile.Result{}, readErr
		}
		if readErr != nil || !operationbuilder.MatchesUpgrade(c, op) || c.Status.Phase != corev1.ClusterUpgrading || c.Status.Upgrade.RetryGeneration != op.Spec.RetryGeneration {
			return r.failInvalidFacts(ctx, op, lock, tasks, fmt.Errorf("upgrade reservation lost"))
		}
		if c.Status.Upgrade.Stage != "Running" || c.Status.Upgrade.OperationUID == "" {
			return reconcile.Result{RequeueAfter: conflictRequeue}, nil
		}
		if retryRequested && hasActiveTask(taskPointers(tasks)) {
			return reconcile.Result{RequeueAfter: defaultWaitRequeue}, nil
		}
	}
	component := operationbuilder.IsComponentAction(op.Spec.Action) &&
		op.Annotations[operationbuilder.ComponentOwnerAnnotation] == string(op.Spec.TargetRef.UID)
	if component && !retryRequested && op.Status.Phase == operations.OperationPending {
		if r.Clusters == nil {
			return reconcile.Result{}, fmt.Errorf("cluster store is required for component execution")
		}
		clusterObject, readErr := r.Clusters.GetClusterEx(ctx, op.Spec.TargetRef.Name, "")
		if readErr != nil {
			return reconcile.Result{}, readErr
		}
		expectedOwner := operationbuilder.ComponentOwner(op.Name, op.Spec.RetryGeneration)
		if clusterObject.UID != op.Spec.TargetRef.UID || !clusterObject.DeletionTimestamp.IsZero() ||
			clusterObject.Status.Phase != corev1.ClusterUpdating ||
			clusterObject.Annotations[operationbuilder.ComponentOwnerAnnotation] != expectedOwner {
			return r.finish(ctx, op, lock, operations.OperationFailed, operations.OperationReasonInvalidExecutionFacts,
				"component operation no longer owns the Cluster update")
		}
	}
	if retryRequested {
		latest, latestErr := r.retryStillLatest(ctx, op, lock)
		if latestErr != nil {
			return reconcile.Result{}, latestErr
		}
		if !latest {
			return r.skipRetry(ctx, op)
		}
		if component {
			if err := r.reserveComponentRetry(ctx, op); err != nil {
				if errors.Is(err, errComponentRetryReservation) {
					if releaseErr := r.Store.ReleaseLock(ctx, lock.Name, lock.UID, op.UID); releaseErr != nil {
						return reconcile.Result{}, releaseErr
					}
					status := op.Status
					status.ObservedRetryGeneration = op.Spec.RetryGeneration
					status.Message = fmt.Sprintf("retry rejected: %v; original result: %s", err, op.Status.Message)
					if len(status.Message) > operations.MaxMessageSize {
						status.Message = status.Message[:operations.MaxMessageSize]
						for !utf8.ValidString(status.Message) {
							status.Message = status.Message[:len(status.Message)-1]
						}
					}
					_, updateErr := r.Store.UpdateOperationStatus(ctx, op.Name, op.UID, op.ResourceVersion, &status)
					return resultForConflict(updateErr)
				}
				return reconcile.Result{}, err
			}
		}
	}
	return r.reconcileLockedOperation(ctx, op, lock, tasks, retryRequested)
}

// A retry that already reserved this generation has started, even if the
// following Operation status write was interrupted. A later queued operation
// must not make that durable reservation orphaned.
func (r *OperationReconciler) componentRetryReserved(ctx context.Context, op *operations.Operation) (bool, error) {
	if !operationbuilder.IsComponentAction(op.Spec.Action) ||
		op.Annotations[operationbuilder.ComponentOwnerAnnotation] != string(op.Spec.TargetRef.UID) {
		return false, nil
	}
	if r.Clusters == nil {
		return false, fmt.Errorf("cluster store is required for component retry")
	}
	clusterObject, err := r.Clusters.GetClusterEx(ctx, op.Spec.TargetRef.Name, "")
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return clusterObject.UID == op.Spec.TargetRef.UID && clusterObject.DeletionTimestamp.IsZero() &&
		clusterObject.Status.Phase == corev1.ClusterUpdating &&
		clusterObject.Annotations[operationbuilder.ComponentOwnerAnnotation] ==
			operationbuilder.ComponentOwner(op.Name, op.Spec.RetryGeneration), nil
}

func (r *OperationReconciler) reserveComponentRetry(ctx context.Context, op *operations.Operation) error {
	if r.Clusters == nil {
		return fmt.Errorf("cluster store is required for component retry")
	}
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		clusterObject, err := r.Clusters.GetClusterEx(ctx, op.Spec.TargetRef.Name, "")
		if err != nil {
			return err
		}
		if clusterObject.UID != op.Spec.TargetRef.UID || !clusterObject.DeletionTimestamp.IsZero() {
			return fmt.Errorf("%w: target Cluster identity changed", errComponentRetryReservation)
		}
		owner := clusterObject.Annotations[operationbuilder.ComponentOwnerAnnotation]
		newOwner := operationbuilder.ComponentOwner(op.Name, op.Spec.RetryGeneration)
		if clusterObject.Status.Phase == corev1.ClusterUpdating && owner == newOwner {
			return nil
		}
		previousOwner := operationbuilder.ComponentOwner(op.Name, op.Status.ObservedRetryGeneration)
		failedUnowned := clusterObject.Status.Phase == corev1.ClusterUpdateFailed && owner == ""
		updatingPrevious := clusterObject.Status.Phase == corev1.ClusterUpdating && owner == previousOwner
		if !failedUnowned && !updatingPrevious {
			return fmt.Errorf("%w: Cluster %q is %s or has another owner",
				errComponentRetryReservation, clusterObject.Name, clusterObject.Status.Phase)
		}
		clusterObject = clusterObject.DeepCopy()
		if clusterObject.Annotations == nil {
			clusterObject.Annotations = map[string]string{}
		}
		clusterObject.Annotations[operationbuilder.ComponentOwnerAnnotation] = newOwner
		delete(clusterObject.Annotations, operationbuilder.ComponentPlanAnnotation)
		clusterObject.Status.Phase = corev1.ClusterUpdating
		_, err = r.Clusters.UpdateCluster(ctx, clusterObject)
		return err
	})
}

func operationCanceledBeforeStart(op *operations.Operation, tasks []operations.OperationTask) bool {
	return op.Status.Phase == operations.OperationPending &&
		op.Spec.DesiredState == operations.OperationDesiredStateCancelled && len(tasks) == 0
}

func (r *OperationReconciler) retryStillLatest(
	ctx context.Context,
	op *operations.Operation,
	lock *operations.ExecutionLock,
) (bool, error) {
	latest, err := r.Store.ListOperations(ctx, op.Spec.TargetRef.UID, "")
	if err != nil {
		return false, err
	}
	if IsLatestOperation(op, latest.Items) {
		return true, nil
	}
	reserved, reserveErr := r.componentRetryReserved(ctx, op)
	if reserveErr != nil {
		return false, reserveErr
	}
	if reserved {
		return true, nil
	}
	if err := r.Store.ReleaseLock(ctx, lock.Name, lock.UID, op.UID); err != nil {
		return false, err
	}
	return false, nil
}

func (r *OperationReconciler) reconcileLockedOperation(
	ctx context.Context,
	op *operations.Operation,
	lock *operations.ExecutionLock,
	tasks []operations.OperationTask,
	retryRequested bool,
) (reconcile.Result, error) {
	if retryRequested {
		// A retry opens a new execution generation without rewriting any old
		// Task. Persist Pending first; the next reconcile acquires/adopts the
		// same lock and starts the new deadline. This also makes the otherwise
		// terminal phase transition explicit and recoverable.
		status := operations.OperationStatus{
			Phase:                   operations.OperationPending,
			ObservedRetryGeneration: op.Spec.RetryGeneration,
		}
		_, err := r.Store.UpdateOperationStatus(ctx, op.Name, op.UID, op.ResourceVersion, &status)
		return resultForConflict(err)
	}
	if op.Status.Phase == operations.OperationPending {
		startedAt := r.now()
		status := operations.OperationStatus{
			Phase:                   operations.OperationRunning,
			ObservedRetryGeneration: op.Spec.RetryGeneration,
			StartedAt:               timePointer(startedAt),
			Deadline:                timePointer(startedAt.Add(op.Spec.Timeout.Duration)),
		}
		_, err := r.Store.UpdateOperationStatus(ctx, op.Name, op.UID, op.ResourceVersion, &status)
		return resultForConflict(err)
	}
	if op.Status.Phase != operations.OperationRunning {
		return reconcile.Result{}, fmt.Errorf("operation %q has non-runnable phase %q", op.Name, op.Status.Phase)
	}
	if op.Status.Deadline == nil {
		return r.failInvalidFacts(ctx, op, lock, tasks, fmt.Errorf("running operation has no deadline"))
	}
	if deadlineExpired(op, r.now()) {
		return r.reconcileDeadline(ctx, op, lock, tasks, r.now())
	}
	return r.reconcileRunningOperation(ctx, op, lock, tasks)
}

func (r *OperationReconciler) reconcileRunningOperation(
	ctx context.Context,
	op *operations.Operation,
	lock *operations.ExecutionLock,
	tasks []operations.OperationTask,
) (reconcile.Result, error) {
	facts, complete, factsErr := validateAndCurrentStep(op, tasks)
	if factsErr != nil {
		return r.failInvalidFacts(ctx, op, lock, tasks, factsErr)
	}
	if complete {
		return r.finish(ctx, op, lock, operations.OperationSucceeded, "", "")
	}

	if op.Spec.DesiredState == operations.OperationDesiredStateCancelled {
		return r.reconcileCancellation(ctx, op, lock, tasks)
	}

	if latestFailure(facts) {
		changed, cancelErr := r.cancelPending(ctx, facts.Tasks, operations.TaskReasonSiblingFailed)
		if cancelErr != nil {
			return resultForConflict(cancelErr)
		}
		if changed {
			return reconcile.Result{Requeue: true}, nil
		}
	}

	pending, running := activeTaskPointers(facts.Tasks)
	if len(pending)+len(running) != 0 {
		return reconcile.Result{RequeueAfter: untilDeadline(op, r.now())}, nil
	}
	created, eligible, err := r.createAttempts(ctx, op, facts, tasks)
	if err != nil {
		var invalidFacts *invalidExecutionFactsError
		if errors.As(err, &invalidFacts) {
			return r.failInvalidFacts(ctx, op, lock, tasks, invalidFacts)
		}
		return reconcile.Result{}, err
	}
	if created {
		return reconcile.Result{Requeue: true}, nil
	}
	if !eligible {
		return r.finish(ctx, op, lock, operations.OperationFailed, operations.OperationReasonStepFailed,
			fmt.Sprintf("step %q exhausted its retry limit", facts.Step.ID))
	}
	return reconcile.Result{RequeueAfter: defaultWaitRequeue}, nil
}

func (r *OperationReconciler) skipRetry(ctx context.Context, op *operations.Operation) (reconcile.Result, error) {
	status := op.Status
	status.ObservedRetryGeneration = op.Spec.RetryGeneration
	_, err := r.Store.UpdateOperationStatus(ctx, op.Name, op.UID, op.ResourceVersion, &status)
	return resultForConflict(err)
}

func (r *OperationReconciler) acquireLock(ctx context.Context, op *operations.Operation) (*operations.ExecutionLock, bool, error) {
	name := LockName(op.Spec.TargetRef.Kind, op.Spec.TargetRef.UID)
	wanted := &operations.ExecutionLock{
		TypeMeta:   metav1.TypeMeta{APIVersion: operations.SchemeGroupVersion.String(), Kind: operations.KindExecutionLock},
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: operations.ExecutionLockSpec{
			TargetRef: op.Spec.TargetRef,
			HolderRef: operations.ObjectReference{Kind: operations.KindOperation, Name: op.Name, UID: op.UID},
		},
	}
	// Two attempts: the first may surface a stale holder that gets evicted,
	// the second performs (or loses) the real acquisition.
	for attempt := 0; attempt < 2; attempt++ {
		lock, created, err := r.Store.AcquireLock(ctx, wanted)
		if err != nil {
			return nil, false, err
		}
		if created || lockBelongsToOperation(lock, op) {
			return lock, true, nil
		}
		// A holder whose operation is terminal — or that no longer exists —
		// can never release the lock itself: terminal operations do not
		// reconcile again, and Pending waiters cannot take over on their own
		// (cancel/retry are rejected for Pending). Without eviction every
		// later operation on the target stays Pending forever (R21 deadlock).
		if !r.lockHolderIsStale(ctx, lock) {
			return lock, false, nil
		}
		if err := r.Store.ReleaseLock(ctx, lock.Name, lock.UID, lock.Spec.HolderRef.UID); err != nil {
			return nil, false, err
		}
	}
	return nil, false, nil
}

// lockHolderIsStale reports whether the current lock holder can never release
// the lock by itself: its operation is terminal or has vanished (a newer
// operation reused the name, the UID no longer matches).
func (r *OperationReconciler) lockHolderIsStale(ctx context.Context, lock *operations.ExecutionLock) bool {
	holder := lock.Spec.HolderRef
	if holder.Name == "" {
		return true
	}
	holderOp, err := r.Store.GetOperation(ctx, holder.Name, "")
	if err != nil {
		return apierrors.IsNotFound(err)
	}
	return holderOp.UID != holder.UID || holderOp.Status.Phase.IsTerminal()
}

func lockBelongsToOperation(lock *operations.ExecutionLock, op *operations.Operation) bool {
	return lock.Spec.HolderRef.Name == op.Name && lock.Spec.HolderRef.UID == op.UID &&
		apiequality.Semantic.DeepEqual(lock.Spec.TargetRef, op.Spec.TargetRef)
}

func (r *OperationReconciler) releaseTerminalLock(
	ctx context.Context,
	op *operations.Operation,
	tasks []operations.OperationTask,
) (reconcile.Result, error) {
	pending, running := activeTasks(tasks)
	if len(pending)+len(running) != 0 {
		return reconcile.Result{}, fmt.Errorf("terminal operation %q still has active tasks", op.Name)
	}
	name := LockName(op.Spec.TargetRef.Kind, op.Spec.TargetRef.UID)
	lock, err := r.Store.GetLock(ctx, name, "")
	if err != nil {
		if apierrors.IsNotFound(err) {
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, err
	}
	if lock.Spec.HolderRef.UID != op.UID {
		return reconcile.Result{}, nil
	}
	return reconcile.Result{}, r.Store.ReleaseLock(ctx, lock.Name, lock.UID, op.UID)
}

func (r *OperationReconciler) reconcileCancellation(
	ctx context.Context,
	op *operations.Operation,
	lock *operations.ExecutionLock,
	tasks []operations.OperationTask,
) (reconcile.Result, error) {
	changed, err := r.cancelPending(ctx, taskPointers(tasks), operations.TaskReasonOperationCancelled)
	if err != nil {
		return resultForConflict(err)
	}
	if changed {
		return reconcile.Result{Requeue: true}, nil
	}
	_, running := activeTasks(tasks)
	if len(running) != 0 {
		// Bounded cancellation: a running task whose executor ignores
		// cancellation (e.g. a health-check retry loop) would otherwise pin
		// the operation until the full deadline — often 90 minutes — and
		// keeps the ExecutionLock hostage the whole time (R7). Pull the
		// deadline in to the termination grace so reconcileDeadline
		// terminates the running tasks and converges shortly.
		grace := r.now().Add(operations.ServerTerminationGrace)
		if op.Status.Deadline == nil || op.Status.Deadline.After(grace) {
			status := op.Status
			status.Deadline = timePointer(grace)
			if _, err := r.Store.UpdateOperationStatus(ctx, op.Name, op.UID, op.ResourceVersion, &status); err != nil {
				return resultForConflict(err)
			}
			return reconcile.Result{Requeue: true}, nil
		}
		return reconcile.Result{RequeueAfter: untilDeadline(op, r.now())}, nil
	}
	facts, complete, err := validateAndCurrentStep(op, tasks)
	if err != nil {
		return r.failInvalidFacts(ctx, op, lock, tasks, err)
	}
	_ = facts
	if complete {
		return r.finish(ctx, op, lock, operations.OperationSucceeded, "", "")
	}
	return r.finish(
		ctx,
		op,
		lock,
		operations.OperationCancelled,
		operations.OperationReasonCancelledByRequest,
		"operation canceled; running tasks finished",
	)
}

func (r *OperationReconciler) reconcileDeadline(
	ctx context.Context,
	op *operations.Operation,
	lock *operations.ExecutionLock,
	tasks []operations.OperationTask,
	now time.Time,
) (reconcile.Result, error) {
	changed, err := r.cancelPending(ctx, taskPointers(tasks), operations.TaskReasonOperationDeadlineExceededBeforeStart)
	if err != nil {
		return resultForConflict(err)
	}
	if changed {
		return reconcile.Result{Requeue: true}, nil
	}
	_, running := activeTasks(tasks)
	graceEnd := op.Status.Deadline.Add(operations.ServerTerminationGrace)
	if len(running) != 0 && now.Before(graceEnd) {
		return reconcile.Result{RequeueAfter: boundedWait(graceEnd.Sub(now))}, nil
	}
	if len(running) != 0 {
		for _, task := range running {
			if _, timeoutErr := r.Store.TimeoutRunningTask(ctx, task.Name, task.UID, task.ResourceVersion); timeoutErr != nil {
				return resultForConflict(timeoutErr)
			}
		}
		return reconcile.Result{Requeue: true}, nil
	}
	facts, complete, err := validateAndCurrentStep(op, tasks)
	if err != nil {
		return r.failInvalidFacts(ctx, op, lock, tasks, err)
	}
	_ = facts
	if complete {
		return r.finish(ctx, op, lock, operations.OperationSucceeded, "", "")
	}
	if op.Spec.DesiredState == operations.OperationDesiredStateCancelled {
		return r.finish(ctx, op, lock, operations.OperationCancelled, operations.OperationReasonCancelledByRequest, "operation canceled")
	}
	return r.finish(ctx, op, lock, operations.OperationTimedOut, operations.OperationReasonDeadlineExceeded, "operation deadline exceeded")
}

func (r *OperationReconciler) cancelPending(
	ctx context.Context,
	tasks []*operations.OperationTask,
	reason operations.TaskResultReason,
) (bool, error) {
	changed := false
	for _, task := range tasks {
		if task.Status.Phase != operations.TaskPending {
			continue
		}
		if _, err := r.Store.CancelPendingTask(ctx, task.Name, task.UID, task.ResourceVersion, reason); err != nil {
			return changed, err
		}
		changed = true
	}
	return changed, nil
}

func (r *OperationReconciler) createAttempts(
	ctx context.Context,
	op *operations.Operation,
	facts *stepFacts,
	allTasks []operations.OperationTask,
) (created, allEligible bool, err error) {
	type candidate struct {
		node    operations.NodeReference
		attempt int32
	}
	candidates := make([]candidate, 0, len(facts.Incomplete))
	for _, node := range facts.Incomplete {
		attempt, eligible := nextAttempt(facts.Step, facts.ByNode[node.UID], op.Spec.RetryGeneration)
		if !eligible {
			return false, false, nil
		}
		candidates = append(candidates, candidate{node: node, attempt: attempt})
	}
	if op.Spec.Action == corev1.OperationUpgradeCluster {
		current, readErr := r.Clusters.GetClusterEx(ctx, op.Spec.TargetRef.Name, "")
		if readErr != nil {
			return false, false, readErr
		}
		if !operationbuilder.MatchesUpgrade(current, op) || current.Status.Phase != corev1.ClusterUpgrading || current.Status.Upgrade.Stage != "Running" || current.Status.Upgrade.RetryGeneration != op.Spec.RetryGeneration {
			return false, false, &invalidExecutionFactsError{cause: fmt.Errorf("upgrade no longer owns cluster")}
		}
		candidate := current.DeepCopy()
		prepareErr := operationbuilder.PrepareUpgradeStep(ctx, candidate, facts.Step)
		if prepareErr != nil {
			candidate.Status.Upgrade.LastError = prepareErr.Error()
		}
		if !reflect.DeepEqual(candidate.Status.Upgrade, current.Status.Upgrade) {
			if _, err = r.Clusters.UpdateCluster(ctx, candidate); err != nil {
				return false, false, err
			}
			if prepareErr == nil {
				return true, true, nil
			}
		}
		if prepareErr != nil {
			return false, false, &invalidExecutionFactsError{cause: prepareErr}
		}
	}
	if changed, guardErr := r.guardRecoveryDispatch(ctx, op, facts.Step, allTasks); changed || guardErr != nil {
		if errors.Is(guardErr, errRecoveryPublicationPending) {
			return false, true, nil
		}
		return changed, true, guardErr
	}
	payload, err := materializePayload(facts.Step, op.Spec.Steps, allTasks)
	if err != nil {
		return false, false, &invalidExecutionFactsError{cause: err}
	}
	if op.Status.Deadline == nil {
		return false, false, &invalidExecutionFactsError{cause: fmt.Errorf("operation %q has no deadline", op.Name)}
	}
	for _, item := range candidates {
		task := &operations.OperationTask{
			TypeMeta:   metav1.TypeMeta{APIVersion: operations.SchemeGroupVersion.String(), Kind: operations.KindOperationTask},
			ObjectMeta: metav1.ObjectMeta{Name: TaskName(op.UID, op.Spec.RetryGeneration, facts.Step.ID, item.node.UID, item.attempt)},
			Spec: operations.OperationTaskSpec{
				OperationRef:    operations.ObjectReference{Kind: operations.KindOperation, Name: op.Name, UID: op.UID},
				StepID:          facts.Step.ID,
				NodeRef:         item.node,
				RetryGeneration: op.Spec.RetryGeneration,
				Attempt:         item.attempt,
				Executor:        facts.Step.Executor,
				Payload:         payload,
				Deadline:        *op.Status.Deadline.DeepCopy(),
			},
		}
		if _, createErr := r.Store.CreateTask(ctx, task); createErr != nil {
			if !apierrors.IsAlreadyExists(createErr) {
				return created, true, createErr
			}
			existing, getErr := r.Store.GetTask(ctx, task.Name, "")
			if getErr != nil {
				return created, true, getErr
			}
			if !taskSpecEqual(&existing.Spec, &task.Spec) {
				return created, true, &invalidExecutionFactsError{
					cause: fmt.Errorf("deterministic task %q already exists with different spec", task.Name),
				}
			}
			continue
		}
		created = true
	}
	return created, true, nil
}

type invalidExecutionFactsError struct {
	cause error
}

func (e *invalidExecutionFactsError) Error() string { return e.cause.Error() }
func (e *invalidExecutionFactsError) Unwrap() error { return e.cause }

func (r *OperationReconciler) failInvalidFacts(
	ctx context.Context,
	op *operations.Operation,
	lock *operations.ExecutionLock,
	tasks []operations.OperationTask,
	cause error,
) (reconcile.Result, error) {
	pending, running := activeTasks(tasks)
	if len(running) != 0 {
		return reconcile.Result{RequeueAfter: defaultWaitRequeue}, fmt.Errorf("invalid execution facts while tasks are running: %w", cause)
	}
	if len(pending) != 0 {
		changed, err := r.cancelPending(ctx, pending, operations.TaskReasonSiblingFailed)
		if err != nil {
			return resultForConflict(err)
		}
		if changed {
			return reconcile.Result{Requeue: true}, nil
		}
	}
	return r.finish(ctx, op, lock, operations.OperationFailed, operations.OperationReasonInvalidExecutionFacts, cause.Error())
}

func (r *OperationReconciler) finish(
	ctx context.Context,
	op *operations.Operation,
	lock *operations.ExecutionLock,
	phase operations.OperationPhase,
	reason operations.OperationReason,
	message string,
) (reconcile.Result, error) {
	// Re-list immediately before the irreversible Operation transition. Active
	// Task status can race a prior list, while terminal Task facts cannot change.
	tasks, err := r.Store.ListTasksByOperationUID(ctx, op.UID, "")
	if err != nil {
		return reconcile.Result{}, err
	}
	pending, running := activeTasks(tasks.Items)
	if len(pending)+len(running) != 0 {
		return reconcile.Result{RequeueAfter: defaultWaitRequeue}, nil
	}
	if phase == operations.OperationSucceeded {
		_, complete, factsErr := validateAndCurrentStep(op, tasks.Items)
		if factsErr != nil {
			return reconcile.Result{}, factsErr
		}
		if !complete {
			return reconcile.Result{}, fmt.Errorf("refusing to mark incomplete operation %q succeeded", op.Name)
		}
	}
	if phase == operations.OperationSucceeded && op.Spec.Action == corev1.OperationUpgradeCluster {
		c, readErr := r.Clusters.GetClusterEx(ctx, op.Spec.TargetRef.Name, "")
		if readErr != nil {
			return reconcile.Result{}, readErr
		}
		if !operationbuilder.MatchesUpgrade(c, op) || c.Status.Phase != corev1.ClusterUpgrading || c.Status.Upgrade.Stage != "Running" || c.Status.Upgrade.RetryGeneration != op.Spec.RetryGeneration {
			phase, reason, message = operations.OperationFailed, operations.OperationReasonInvalidExecutionFacts, "upgrade no longer owns cluster"
		} else {
			candidate := c.DeepCopy()
			if recoveryErr := operationbuilder.RecoverUpgrade(ctx, candidate, true, false); recoveryErr != nil {
				phase, reason, message = operations.OperationFailed, operations.OperationReasonStepFailed, "upgrade verification or node recovery failed; inspect cluster upgrade status"
			}
			if !reflect.DeepEqual(c.Status.Upgrade, candidate.Status.Upgrade) {
				if _, err = r.Clusters.UpdateCluster(ctx, candidate); err != nil {
					return resultForConflict(err)
				}
			}
		}
	}
	status := op.Status
	status.Phase = phase
	status.Reason = reason
	status.Message = message
	status.ObservedRetryGeneration = op.Spec.RetryGeneration
	status.FinishedAt = timePointer(r.now())
	updated, err := r.Store.UpdateOperationStatus(ctx, op.Name, op.UID, op.ResourceVersion, &status)
	if err != nil {
		return resultForConflict(err)
	}
	if lock != nil {
		if err := r.Store.ReleaseLock(ctx, lock.Name, lock.UID, updated.UID); err != nil {
			return reconcile.Result{}, err
		}
	}
	return reconcile.Result{}, nil
}

func (r *OperationReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func activeTaskPointers(tasks []*operations.OperationTask) (pending, running []*operations.OperationTask) {
	for _, task := range tasks {
		switch task.Status.Phase {
		case operations.TaskPending:
			pending = append(pending, task)
		case operations.TaskRunning:
			running = append(running, task)
		}
	}
	return pending, running
}

func taskPointers(tasks []operations.OperationTask) []*operations.OperationTask {
	result := make([]*operations.OperationTask, 0, len(tasks))
	for index := range tasks {
		result = append(result, &tasks[index])
	}
	return result
}

func timePointer(value time.Time) *metav1.Time {
	result := metav1.NewTime(value)
	return &result
}

func untilDeadline(op *operations.Operation, now time.Time) time.Duration {
	if op.Status.Deadline == nil {
		return defaultWaitRequeue
	}
	return boundedWait(op.Status.Deadline.Sub(now))
}

func boundedWait(wait time.Duration) time.Duration {
	if wait <= 0 {
		return conflictRequeue
	}
	if wait > defaultWaitRequeue {
		return defaultWaitRequeue
	}
	return wait
}

func resultForConflict(err error) (reconcile.Result, error) {
	if err == nil {
		return reconcile.Result{Requeue: true}, nil
	}
	if apierrors.IsConflict(err) {
		return reconcile.Result{RequeueAfter: conflictRequeue}, nil
	}
	return reconcile.Result{}, err
}
