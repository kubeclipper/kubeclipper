package v1alpha1

import (
	"context"
	"fmt"

	"github.com/kubeclipper/kubeclipper/pkg/models/cluster"
	builder "github.com/kubeclipper/kubeclipper/pkg/operationv2"
	core "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
)

func (h *handler) retryUpgrade(ctx context.Context, op *operations.Operation, pre operations.OperationControlRequest) (*operations.Operation, error) {
	store, ok := h.clusterReader.(cluster.Operator)
	if !ok {
		return nil, fmt.Errorf("upgrade requires writable cluster store")
	}
	c, err := store.GetClusterEx(ctx, op.Spec.TargetRef.Name, "")
	if err != nil {
		return nil, err
	}
	u := c.Status.Upgrade
	if !builder.MatchesUpgrade(c, op) || u.OperationUID != string(op.UID) {
		return nil, conflictOperation(op.Name, "upgrade reservation lost")
	}
	if u.RetryResourceVersion == pre.ResourceVersion && op.Spec.RetryGeneration == u.RetryGeneration {
		return op, nil
	}
	if pre.ResourceVersion != op.ResourceVersion {
		return nil, conflictOperation(op.Name, "resource version changed")
	}
	if u.Stage == "Failed" && c.Status.Phase == core.ClusterUpgradeFailed && u.RetryGeneration == op.Spec.RetryGeneration && u.RetryGeneration == op.Status.ObservedRetryGeneration {
		snapshot := c.DeepCopy()
		inputs, err := builder.ReadUpgradeInputs(ctx, snapshot, store)
		if err != nil {
			return nil, err
		}
		if _, err = inputs.Build(ctx, snapshot, u); err != nil {
			return nil, conflictOperation(op.Name, err.Error())
		}
		u.RetryGeneration++
		u.RetryResourceVersion = pre.ResourceVersion
		u.Stage = "RetryReserved"
		c.Status.Phase = core.ClusterUpgrading
		if _, err = store.UpdateCluster(ctx, c); err != nil {
			fresh, readErr := store.GetClusterEx(ctx, c.Name, "")
			if readErr != nil || !builder.MatchesUpgrade(fresh, op) || fresh.Status.Upgrade.RetryResourceVersion != pre.ResourceVersion {
				return nil, err
			}
		}
	} else if u.Stage != "RetryReserved" || u.RetryResourceVersion != pre.ResourceVersion || u.RetryGeneration != op.Spec.RetryGeneration+1 {
		return nil, conflictOperation(op.Name, "complete upgrade recovery before retry")
	}
	updated, err := h.store.UpdateOperationControl(ctx, op.Name, op.UID, pre.ResourceVersion, func(spec *operations.OperationSpec) error {
		spec.RetryGeneration = u.RetryGeneration
		spec.DesiredState = operations.OperationDesiredStateActive
		return nil
	})
	if err != nil {
		current, readErr := h.store.GetOperation(ctx, op.Name, "")
		if readErr == nil && current.UID == op.UID && current.Spec.RetryGeneration == u.RetryGeneration {
			return current, nil
		}
	}
	return updated, err
}
