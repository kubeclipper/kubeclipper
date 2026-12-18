/*
 *
 *  * Copyright 2021 KubeClipper Authors.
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

package utils

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/kubeclipper/kubeclipper/pkg/models/cluster"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/kubeclipper/kubeclipper/pkg/component"
	"github.com/kubeclipper/kubeclipper/pkg/logger"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
)

func RetryFunc(ctx context.Context, opts component.Options, intervalTime time.Duration, funcName string, fn func(ctx context.Context, opts component.Options) error) error {
	for {
		select {
		case <-ctx.Done():
			logger.Warnf("retry function '%s' timeout...", funcName)
			return ctx.Err()
		case <-time.After(intervalTime):
			err := fn(ctx, opts)
			if err == nil {
				return nil
			}
			logger.Warnf("function '%s' running error: %s. about to enter retry", funcName, err.Error())
		}
	}
}

func UnwrapNodeList(nl component.NodeList) (nodes []v1.StepNode) {
	for _, v := range nl {
		nodes = append(nodes, v1.StepNode{
			ID:       v.ID,
			IPv4:     v.IPv4,
			NodeIPv4: v.NodeIPv4,
			Hostname: v.Hostname,
		})
	}
	return nodes
}

func BuildStepNode(nodes []*v1.Node) (stepNodes []v1.StepNode) {
	for _, node := range nodes {
		stepNodes = append(stepNodes, v1.StepNode{
			ID:       node.Name,
			IPv4:     node.Status.Ipv4DefaultIP,
			NodeIPv4: node.Status.NodeIpv4DefaultIP,
			Hostname: node.Status.NodeInfo.Hostname,
		})
	}
	return stepNodes
}

// NamespacedKey returns ${namespace}/${name} string(namespaced key) of a Kubernetes object.
func NamespacedKey(namespace, name string) string {
	return fmt.Sprintf("%s/%s", namespace, name)
}

func BuildKubeClientset(kubeconfigPath string) (*kubernetes.Clientset, error) {
	kubeCfg, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("failed to build kubeconfig: %v", err)
	}
	return kubernetes.NewForConfig(kubeCfg)
}

func NewMetadata(c *v1.Cluster) *component.ExtraMetadata {
	imageRegistry := c.ResolvedImageRegistry
	if imageRegistry == "" {
		imageRegistry = c.ImageRegistry
	}
	return &component.ExtraMetadata{
		ClusterName:        c.Name,
		ClusterStatus:      c.Status.Phase,
		ImageRegistry:      imageRegistry,
		CRI:                c.ContainerRuntime.Type,
		KubeVersion:        c.KubernetesVersion,
		KubeletDataDir:     c.Kubelet.RootDir,
		ControlPlaneStatus: c.Status.ControlPlaneHealth,
		CNI:                c.CNI.Type,
		CNINamespace:       c.CNI.Namespace,
	}
}

func GetClusterCRIRegistries(c *v1.Cluster, op cluster.Operator) ([]v1.RegistrySpec, error) {
	return GetClusterCRIRegistriesWithContext(context.Background(), c, op)
}

func GetClusterCRIRegistriesWithContext(ctx context.Context, c *v1.Cluster, op cluster.Operator) ([]v1.RegistrySpec, error) {
	return resolveClusterCRIRegistries(ctx, c, op, false)
}

// ReconcileClusterCRIRegistries removes deleted optional Registry references
// from the supplied cluster copy and returns the desired node configuration.
func ReconcileClusterCRIRegistries(ctx context.Context, c *v1.Cluster, op cluster.Operator) ([]v1.RegistrySpec, error) {
	return resolveClusterCRIRegistries(ctx, c, op, true)
}

func resolveClusterCRIRegistries(ctx context.Context, c *v1.Cluster, op cluster.Operator, pruneDeleted bool) ([]v1.RegistrySpec, error) {
	imageRegistry, err := ResolveImageRegistry(ctx, c.ImageRegistry, op)
	if err != nil {
		return nil, err
	}
	c.ResolvedImageRegistry = imageRegistry.ImageRepository()
	registries := make([]v1.RegistrySpec, 0, len(c.ContainerRuntime.Registries)+1)
	if imageRegistry.Host != "" {
		imageRegistry.RepositoryPrefix = ""
		registries = append(registries, imageRegistry)
	}
	explicitHosts := make(map[string]v1.RegistrySpec)
	var retained []v1.CRIRegistry
	for _, ref := range c.ContainerRuntime.Registries {
		if ref.RegistryRef == nil || strings.TrimSpace(*ref.RegistryRef) == "" {
			return nil, fmt.Errorf("container runtime registryRef must not be empty")
		}
		registry, err := op.GetRegistry(ctx, *ref.RegistryRef)
		if pruneDeleted && apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("get cri registry %s: %w", *ref.RegistryRef, err)
		}
		spec, err := normalizeRegistrySpec(registry.RegistrySpec)
		if err != nil {
			return nil, fmt.Errorf("cri registry %s: %w", *ref.RegistryRef, err)
		}
		spec.RepositoryPrefix = ""
		retained = append(retained, ref)
		if existing, ok := explicitHosts[spec.Host]; ok {
			if !reflect.DeepEqual(existing, spec) {
				return nil, fmt.Errorf("cri registry %s: registry host %s has conflicting configuration", *ref.RegistryRef, spec.Host)
			}
			continue
		}
		explicitHosts[spec.Host] = spec
	}
	explicitHostOrder := make([]string, 0, len(explicitHosts))
	for explicitHost := range explicitHosts {
		explicitHostOrder = append(explicitHostOrder, explicitHost)
	}
	sort.Strings(explicitHostOrder)
	for _, host := range explicitHostOrder {
		registries = replaceRegistryByHost(registries, explicitHosts[host])
	}
	sort.Slice(registries, func(i, j int) bool {
		return registries[i].Host < registries[j].Host
	})
	if pruneDeleted && len(retained) != len(c.ContainerRuntime.Registries) {
		c.ContainerRuntime.Registries = retained
	}
	return registries, nil
}

// ResolveClusterImageRegistry resolves the cluster's saved image registry.
func ResolveClusterImageRegistry(ctx context.Context, c *v1.Cluster, op cluster.Operator) (v1.RegistrySpec, error) {
	return ResolveImageRegistry(ctx, c.ImageRegistry, op)
}

func ResolveImageRegistry(ctx context.Context, name string, op cluster.Operator) (v1.RegistrySpec, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return v1.RegistrySpec{}, fmt.Errorf("imageRegistry must reference a Registry object")
	}
	registry, err := op.GetRegistry(ctx, name)
	if err != nil {
		return v1.RegistrySpec{}, fmt.Errorf("get image registry %s: %w", name, err)
	}
	spec, err := normalizeRegistrySpec(registry.RegistrySpec)
	if err != nil {
		return v1.RegistrySpec{}, fmt.Errorf("image registry %s: %w", name, err)
	}
	return spec, nil
}

func normalizeRegistrySpec(item v1.RegistrySpec) (v1.RegistrySpec, error) {
	item.Scheme = strings.ToLower(strings.TrimSpace(item.Scheme))
	item.Host = strings.TrimSuffix(strings.TrimSpace(item.Host), "/")
	if item.Scheme == "" {
		item.Scheme = "https"
	}
	if item.Host == "" {
		return v1.RegistrySpec{}, fmt.Errorf("registry host must not be empty")
	}
	if strings.Contains(item.Host, "://") || strings.Contains(item.Host, "/") {
		return v1.RegistrySpec{}, fmt.Errorf("registry host %q must not include a scheme or path", item.Host)
	}
	if err := item.ValidateImageRepository(); err != nil {
		return v1.RegistrySpec{}, err
	}
	return item, nil
}

func replaceRegistryByHost(registries []v1.RegistrySpec, item v1.RegistrySpec) []v1.RegistrySpec {
	result := registries[:0]
	for i := range registries {
		if registries[i].Host != item.Host {
			result = append(result, registries[i])
		}
	}
	return append(result, item)
}

func RegistriesEqual(a, b []v1.RegistrySpec) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !reflect.DeepEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

// RegistryTargetHash identifies the configuration sent to a component operation.
func RegistryTargetHash(registries []v1.RegistrySpec) (string, error) {
	data, err := json.Marshal(registries)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}
