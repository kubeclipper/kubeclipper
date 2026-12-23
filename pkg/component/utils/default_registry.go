package utils

import (
	"context"
	"strings"

	"github.com/kubeclipper/kubeclipper/pkg/constatns"
	"github.com/kubeclipper/kubeclipper/pkg/models/cluster"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
)

// CompleteClusterImageRegistry resolves the image repository and CRI snapshot together for a new cluster.
func CompleteClusterImageRegistry(ctx context.Context, c *v1.Cluster, registries cluster.Operator) error {
	name := strings.TrimSpace(c.ImageRegistry)
	if name == "" {
		name = constatns.DefaultImageRegistryName
	}
	c.ImageRegistry = name
	snapshot, err := GetClusterCRIRegistriesWithContext(ctx, c, registries)
	if err != nil {
		return err
	}
	c.Status.Registries = snapshot
	return nil
}
