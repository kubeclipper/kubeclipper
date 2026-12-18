package clusteroperation

import (
	"context"
	"fmt"

	"github.com/kubeclipper/kubeclipper/pkg/component/utils"
	"github.com/kubeclipper/kubeclipper/pkg/models/cluster"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/cri"
)

func GetCriStep(ctx context.Context, c *v1.Cluster, cluOp cluster.Operator, action v1.StepAction, nodes []v1.StepNode) ([]v1.Step, error) {
	var registries []v1.RegistrySpec
	if action != v1.ActionUninstall {
		var err error
		registries, err = utils.GetClusterCRIRegistriesWithContext(ctx, c, cluOp)
		if err != nil {
			return nil, err
		}
	}
	return BuildCriStep(ctx, c, registries, action, nodes)
}

// BuildCriStep uses the same registry snapshot as admission.
func BuildCriStep(ctx context.Context, c *v1.Cluster, registries []v1.RegistrySpec, action v1.StepAction, nodes []v1.StepNode) ([]v1.Step, error) {
	switch c.ContainerRuntime.Type {
	case v1.CRIContainerd:
		if action == v1.ActionUninstall {
			registries = nil
		}
		r := cri.ContainerdRunnable{}
		err := r.InitStep(ctx, c, nodes, registries)
		if err != nil {
			return nil, err
		}
		return r.GetActionSteps(action), nil
	}
	return nil, fmt.Errorf("%v type CRI is not supported", c.ContainerRuntime.Type)
}
