/*
 *
 *  * Copyright 2026 KubeClipper Authors.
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
	"strings"
	"sync"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"

	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/pkg/constatns"
	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	deliveryindexer "github.com/kubeclipper/kubeclipper/pkg/delivery/indexer"
	modelscore "github.com/kubeclipper/kubeclipper/pkg/models/core"
	"github.com/kubeclipper/kubeclipper/pkg/models/platform"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
)

var defaultRegistryPackageInventoryIndexer = deliveryindexer.NewRegistryPackageInventoryIndexer(nil)

type RegistryPackageInventoryIndexer interface {
	Index(ctx context.Context, registry string) (*deliveryapis.PackageInventory, error)
}

type RefreshingRegistryPackageInventoryIndexer interface {
	RegistryPackageInventoryIndexer
	Refresh(ctx context.Context, registry string) (*deliveryapis.PackageInventory, error)
}

type RepositoryRegistryPackageInventoryIndexer interface {
	RegistryPackageInventoryIndexer
	IndexRepositories(ctx context.Context, registry string, repositories []string) (*deliveryapis.PackageInventory, error)
}

type RefreshingRepositoryRegistryPackageInventoryIndexer interface {
	RepositoryRegistryPackageInventoryIndexer
	RefreshRepositories(context.Context, string, []string) (*deliveryapis.PackageInventory, error)
}

var embeddedRelease = sync.OnceValues(func() (*releasemanifest.Manifest, error) { return releasemanifest.Load("") })

type indexedInventoryStore struct {
	registry string
	indexer  RegistryPackageInventoryIndexer
	policy   deliveryapis.PolicyStore
}

func (s indexedInventoryStore) Get(ctx context.Context) (*deliveryapis.PackageInventory, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if inventory, handled, err := s.indexPolicyRepositories(ctx, false); handled {
		return inventory, err
	}
	inventory, err := s.indexer.Index(ctx, s.registry)
	if err == nil {
		return inventory, nil
	}
	return nil, err
}

func (s indexedInventoryStore) Refresh(ctx context.Context) (*deliveryapis.PackageInventory, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if inventory, handled, err := s.indexPolicyRepositories(ctx, true); handled {
		return inventory, err
	}
	if refresher, ok := s.indexer.(RefreshingRegistryPackageInventoryIndexer); ok {
		return refresher.Refresh(ctx, s.registry)
	}
	return s.Get(ctx)
}

func (s indexedInventoryStore) indexPolicyRepositories(ctx context.Context, refresh bool) (*deliveryapis.PackageInventory, bool, error) {
	release, err := embeddedRelease()
	if err != nil {
		return nil, true, err
	}
	if release.Metadata.LockRequired {
		local, err := release.WithRegistry(s.registry)
		if err != nil {
			return nil, true, err
		}
		if err = local.LoadLock(ctx, local.ServerLockPath(), releasemanifest.Downloader{}, false); err != nil {
			return nil, true, err
		}
		cfg, err := registry.Resolve(s.registry)
		if err != nil {
			return nil, true, err
		}
		policy, err := s.policy.Get(ctx)
		if err != nil {
			return nil, true, err
		}
		inventory, err := local.LockedInventory(ctx, cfg, "", deliveryapis.SupportPolicyRepositories(policy))
		return inventory, true, err
	}
	repositoryIndexer, ok := s.indexer.(RepositoryRegistryPackageInventoryIndexer)
	if !ok || s.policy == nil {
		return nil, false, nil
	}
	policy, err := s.policy.Get(ctx)
	if err != nil {
		return nil, true, err
	}
	repositories := deliveryapis.SupportPolicyRepositories(policy)
	if refresher, ok := s.indexer.(RefreshingRepositoryRegistryPackageInventoryIndexer); refresh && ok {
		inventory, err := refresher.RefreshRepositories(ctx, s.registry, repositories)
		return inventory, true, err
	}
	inventory, err := repositoryIndexer.IndexRepositories(ctx, s.registry, repositories)
	return inventory, true, err
}

type deliverySource struct {
	inventoryStore deliveryapis.InventoryStore
	policyStore    deliveryapis.PolicyStore
	registry       string
}

type DeliverySource struct {
	InventoryStore deliveryapis.InventoryStore
	PolicyStore    deliveryapis.PolicyStore
	Registry       string
}

func resolveDeliverySource(ctx context.Context, platformOperator platform.Operator, coreOperator modelscore.Operator, cluster *corev1.Cluster, indexer RegistryPackageInventoryIndexer) (deliverySource, error) {
	source := deliverySource{policyStore: newConfigMapPolicyStore(coreOperator)}
	if registry := resolveDeployConfigPackageRegistry(ctx, coreOperator); registry != "" {
		if indexer == nil {
			indexer = defaultRegistryPackageInventoryIndexer
		}
		source.registry = registry
		source.inventoryStore = indexedInventoryStore{
			registry: registry,
			indexer:  indexer,
			policy:   source.policyStore,
		}
	}
	return source, nil
}

func ResolveDeliverySourceForConfig(ctx context.Context, platformOperator platform.Operator, coreOperator modelscore.Operator, indexer RegistryPackageInventoryIndexer) (DeliverySource, error) {
	source, err := resolveDeliverySource(ctx, platformOperator, coreOperator, nil, indexer)
	if err != nil {
		return DeliverySource{}, err
	}
	return DeliverySource{
		InventoryStore: source.inventoryStore,
		PolicyStore:    source.policyStore,
		Registry:       source.registry,
	}, nil
}

func resolveDeployConfigPackageRegistry(ctx context.Context, coreOperator modelscore.Operator) string {
	if coreOperator == nil {
		return ""
	}
	cm, err := coreOperator.GetConfigMap(ctx, constatns.DeployConfigConfigMapName)
	if err != nil || cm == nil || cm.Data == nil {
		return ""
	}
	data := strings.TrimSpace(cm.Data[constatns.DeployConfigConfigMapKey])
	if data == "" {
		return ""
	}
	var deployConfig struct {
		PackageRegistry string `json:"packageRegistry" yaml:"packageRegistry"`
	}
	if err = yaml.Unmarshal([]byte(data), &deployConfig); err != nil {
		return ""
	}
	return strings.TrimSpace(deployConfig.PackageRegistry)
}
