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
	"github.com/kubeclipper/kubeclipper/pkg/utils/cmdutil"
)

// LoadImage decompress and load image
func LoadImage(ctx context.Context, dryRun bool, file, criType string) error {
	//_, err := cmdutil.RunCmdWithContext(ctx, dryRun, "gzip", "-df", file)
	//if err != nil {
	//	return err
	//}
	//
	//file = strings.ReplaceAll(file, ".gz", "")

	switch criType {
	case "containerd":
		// ctr --namespace k8s.io image import --all-platforms xxx/images.tar
		// Why need set `--all-platforms` flag?
		// This prevents unexpected errors due to the incorrect schema type declaration of the mirroring system that cannot be imported normally.
		_, err := cmdutil.RunCmdWithContext(ctx, dryRun, "nerdctl", "-n", "k8s.io", "load", "-i", file)
		if err != nil {
			return err
		}
	case "docker":
		// docker load -i xxx/images.tar
		_, err := cmdutil.RunCmdWithContext(ctx, dryRun, "docker", "load", "-i", file)
		if err != nil {
			return err
		}
	}

	_, err := cmdutil.RunCmdWithContext(ctx, dryRun, "rm", "-rf", file)

	return err
}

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
		Offline:            c.Offline(),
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
	return GetClusterCRIRegistriesForMode(ctx, c, c.Offline(), op)
}

// GetClusterCRIRegistriesForMode returns the CRI registry configuration for an image source mode.
func GetClusterCRIRegistriesForMode(ctx context.Context, c *v1.Cluster, offline bool, op cluster.Operator) ([]v1.RegistrySpec, error) {
	return resolveCRIRegistries(ctx, c, offline, op, false)
}

// ReconcileClusterCRIRegistries prunes deleted optional references on a writable
// cluster copy. Creation and explicit updates still require every registry.
func ReconcileClusterCRIRegistries(ctx context.Context, c *v1.Cluster, op cluster.Operator) ([]v1.RegistrySpec, error) {
	return resolveCRIRegistries(ctx, c, c.Offline(), op, true)
}

func resolveCRIRegistries(ctx context.Context, c *v1.Cluster, offline bool,
	op cluster.Operator, allowDeleted bool) ([]v1.RegistrySpec, error) {
	imageRegistry, err := ResolveImageRegistryForMode(ctx, offline, c.ImageRegistry, op)
	if err != nil {
		return nil, err
	}
	c.ResolvedImageRegistry = imageRegistry.Host
	registries := make([]v1.RegistrySpec, 0, len(c.ContainerRuntime.Registries)+1)
	if imageRegistry.Host != "" {
		registries = append(registries, imageRegistry)
	}
	var retained []v1.CRIRegistry
	explicitHosts := make(map[string]v1.RegistrySpec)
	for _, ref := range c.ContainerRuntime.Registries {
		if ref.RegistryRef == nil || strings.TrimSpace(*ref.RegistryRef) == "" {
			return nil, fmt.Errorf("container runtime registryRef must not be empty")
		}
		registry, err := op.GetRegistry(ctx, *ref.RegistryRef)
		if allowDeleted && apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("get cri registry %s: %w", *ref.RegistryRef, err)
		}
		if allowDeleted {
			retained = append(retained, ref)
		}
		spec, err := normalizeRegistrySpec(registry.RegistrySpec)
		if err != nil {
			return nil, fmt.Errorf("cri registry %s: %w", *ref.RegistryRef, err)
		}
		if existing, ok := explicitHosts[spec.Host]; ok {
			if !reflect.DeepEqual(existing, spec) {
				return nil, fmt.Errorf("cri registry %s: registry host %s has conflicting configuration", *ref.RegistryRef, spec.Host)
			}
			continue
		}
		explicitHosts[spec.Host] = spec
	}
	registries = mergeCRIRegistries(registries, explicitHosts)
	if allowDeleted && len(retained) != len(c.ContainerRuntime.Registries) {
		c.ContainerRuntime.Registries = retained
	}
	return registries, nil
}

func mergeCRIRegistries(registries []v1.RegistrySpec, explicitHosts map[string]v1.RegistrySpec) []v1.RegistrySpec {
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
	return registries
}

// ResolveClusterImageRegistry resolves only an explicitly selected registry.
// Component-specific defaults are applied later when the cluster steps render.
func ResolveClusterImageRegistry(ctx context.Context, c *v1.Cluster, op cluster.Operator) (v1.RegistrySpec, error) {
	return ResolveImageRegistryForMode(ctx, c.Offline(), c.ImageRegistry, op)
}

// ResolveImageRegistryForMode returns an empty registry when no registry resource
// is explicitly selected. Online components apply their own defaults, including
// the configured agent-side image repository mirror.
func ResolveImageRegistryForMode(ctx context.Context, _ bool, name string, op cluster.Operator) (v1.RegistrySpec, error) {
	if strings.TrimSpace(name) == "" {
		return v1.RegistrySpec{}, nil
	}
	return ResolveImageRegistry(ctx, name, op)
}

func ResolveImageRegistry(ctx context.Context, name string, op cluster.Operator) (v1.RegistrySpec, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return v1.RegistrySpec{Scheme: "https", Host: v1.DefaultImageRegistry}, nil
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
