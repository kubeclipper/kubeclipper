/*
 *
 *  * Copyright 2024 KubeClipper Authors.
 *  *
 *  * Licensed under the Apache License, Version 2.0 (the "License");
 *  * you may not use this file except in compliance with the License.
 *  * You may obtain a copy of the License at
 *  *
 *  *     http://www.apache.org/licenses/LICENSE-2.0
 *  *
 *  * Unless required by applicable law or agreed to in writing, software
 *  * distributed under the License is distributed on an "AS IS" BASIS,
 *  * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *  * See the License for the specific language governing permissions and
 *  * limitations under the License.
 *
 */

package v1

import (
	"context"
	"fmt"

	"k8s.io/component-base/version"

	"github.com/kubeclipper/kubeclipper/pkg/component"
	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/fetcher"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
)

func (h *handler) withResolvedArtifactPlan(ctx context.Context, extra *component.ExtraMetadata, cluster *v1.Cluster, action v1.StepAction) (context.Context, error) {
	if (action != v1.ActionInstall && action != v1.ActionUpgrade) || extra == nil || cluster == nil {
		return ctx, nil
	}
	source, err := resolveDeliverySource(ctx, h.platformOperator, h.coreOperator, cluster, h.deliveryIndexer)
	if err != nil {
		return nil, err
	}
	if source.inventoryStore == nil || source.policyStore == nil {
		return nil, fmt.Errorf("OCI package registry is not configured")
	}
	arch, ok := singleTargetArch(extra)
	if !ok {
		return nil, fmt.Errorf("OCI delivery requires a single target architecture")
	}
	kubernetesVersion := cluster.KubernetesVersion
	if action == v1.ActionUpgrade && extra.KubeVersion != "" {
		kubernetesVersion = extra.KubeVersion
	}
	req := deliveryapis.ResolveRequest{
		KubernetesVersion:  kubernetesVersion,
		OS:                 deliveryapis.DefaultPackageOS,
		Arch:               arch,
		KubeClipperVersion: version.Get().GitVersion,
		Components:         resolveComponentChoices(cluster),
	}
	var plan *deliveryapis.ResolvedArtifactPlan
	if action == v1.ActionUpgrade {
		installed, decodeErr := deliveryapis.DecodeResolvedArtifactPlan(cluster.Status.PackagePlan)
		if decodeErr != nil || installed == nil || installed.KubernetesVersion != cluster.KubernetesVersion {
			return nil, fmt.Errorf("installed plan does not match Kubernetes %s", cluster.KubernetesVersion)
		}
		inv, readErr := source.inventoryStore.Get(ctx)
		if readErr != nil {
			return nil, readErr
		}
		policy, readErr := source.policyStore.Get(ctx)
		if readErr != nil {
			return nil, readErr
		}
		plan, err = deliveryapis.BuildUpgradePlan(installed, inv, policy, req)
		if err != nil {
			return nil, err
		}
		for _, c := range plan.Components {
			if c.Slot == "k8s" {
				continue
			}
			if checkErr := fetcher.CheckPinnedPackage(ctx, c.Transport); checkErr != nil {
				return nil, fmt.Errorf("installed %s package %s is unavailable: %w", c.Slot, c.Transport.Digest, checkErr)
			}
		}
		return component.WithResolvedArtifactPlan(ctx, plan), nil
	} else {
		plan, err = deliveryapis.ResolveArtifactsFromStores(ctx, source.inventoryStore, source.policyStore, req)
	}
	if err != nil {
		return nil, err
	}
	if err := completeClusterComponentVersions(cluster, plan); err != nil {
		return nil, err
	}
	rawPlan, err := deliveryapis.EncodeResolvedArtifactPlan(plan)
	if err != nil {
		return nil, err
	}
	// Keep the exact package selection used to build this operation with the
	// cluster.  Later operations (notably AddNodes) must reuse this snapshot
	// instead of resolving against a moving inventory or a different node
	// architecture.
	cluster.Status.PackagePlan = rawPlan
	return component.WithResolvedArtifactPlan(ctx, plan), nil
}

// Step builders and later uninstall operations use the persisted Cluster
// versions. When the resolver selected defaults, persist those exact versions.
func completeClusterComponentVersions(cluster *v1.Cluster, plan *deliveryapis.ResolvedArtifactPlan) error {
	for _, component := range []struct {
		slot, name string
		version    *string
	}{
		{"cri", cluster.ContainerRuntime.Type, &cluster.ContainerRuntime.Version},
		{"cni", cluster.CNI.Type, &cluster.CNI.Version},
	} {
		if component.name == "" || *component.version != "" {
			continue
		}
		for _, selected := range plan.Components {
			if selected.Slot == component.slot && selected.Name == component.name {
				*component.version = selected.Version
				break
			}
		}
		if *component.version == "" {
			return &deliveryapis.ResolverError{
				Code:    deliveryapis.ErrUnsupportedComponentChoice,
				Message: fmt.Sprintf("no default version for %s %q in the resolved plan", component.slot, component.name),
			}
		}
	}
	return nil
}

func singleTargetArch(extra *component.ExtraMetadata) (string, bool) {
	arch := ""
	for _, node := range extra.GetAllNodes() {
		if node.Arch == "" {
			return "", false
		}
		if arch == "" {
			arch = node.Arch
			continue
		}
		if arch != node.Arch {
			return "", false
		}
	}
	return arch, arch != ""
}

func resolveComponentChoices(cluster *v1.Cluster) map[string]deliveryapis.ComponentChoice {
	components := map[string]deliveryapis.ComponentChoice{}
	if cluster.ContainerRuntime.Type != "" && cluster.ContainerRuntime.Version != "" {
		components["cri"] = deliveryapis.ComponentChoice{Name: cluster.ContainerRuntime.Type, Version: cluster.ContainerRuntime.Version}
	}
	if cluster.CNI.Type != "" && cluster.CNI.Version != "" {
		components["cni"] = deliveryapis.ComponentChoice{Name: cluster.CNI.Type, Version: cluster.CNI.Version}
	}
	if len(components) == 0 {
		return nil
	}
	return components
}
