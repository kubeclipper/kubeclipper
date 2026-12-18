/*
 *
 *  * Copyright 2024 KubeClipper Authors.
 *  *
 *  * Licensed under the Apache License, Version 2.0 (the "License");
 *  * you may not use this file except in compliance with the License.
 *  * You may obtain a copy of the License at
 *  *
 *  *     http://www.apache.org/licenses/LICENSE-2.0
 *
 *  * Unless required by applicable law or agreed to in writing, software
 *  * distributed under the License is distributed on an "AS IS" BASIS,
 *  * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *  * See the License for the specific language governing permissions and
 *  * limitations under the License.
 *
 */

package indexer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/google/go-containerregistry/pkg/crane"
	containerv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/types"

	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/packageimage"
	deliveryregistry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/logger"
)

// repositoryNotFound reports whether the registry answered that the
// repository itself does not exist (distribution NAME_UNKNOWN). This is a
// normal state for registries that are populated incrementally or synced
// partially, so callers index it as an empty repository instead of failing
// the whole inventory.
func repositoryNotFound(err error) bool {
	var terr *transport.Error
	if !errors.As(err, &terr) {
		return false
	}
	if terr.StatusCode == http.StatusNotFound {
		return true
	}
	for _, diagnostic := range terr.Errors {
		if diagnostic.Code == transport.NameUnknownErrorCode {
			return true
		}
	}
	return false
}

type RegistryClient interface {
	Catalog(ctx context.Context, registry string) ([]string, error)
	ListTags(ctx context.Context, registry, repository string) ([]string, error)
	Resolve(ctx context.Context, ref string) ([]RegistryPackageArtifact, error)
}

type RegistryPackageArtifact struct {
	Digest   string
	Platform *containerv1.Platform
	Image    containerv1.Image
}

type RegistryPackageInventoryIndexer struct {
	Client   RegistryClient
	CacheTTL time.Duration

	mu              sync.Mutex
	cache           map[string]cachedInventory
	repositoryReads singleflight.Group
}

func NewRegistryPackageInventoryIndexer(client RegistryClient) *RegistryPackageInventoryIndexer {
	if client == nil {
		client = craneRegistryClient{}
	}
	return &RegistryPackageInventoryIndexer{
		Client:   client,
		CacheTTL: 5 * time.Minute,
		cache:    make(map[string]cachedInventory),
	}
}

func NewRegistryPackageInventoryIndexerWithConfig(config *deliveryregistry.Config) *RegistryPackageInventoryIndexer {
	return NewRegistryPackageInventoryIndexer(craneRegistryClient{Config: config})
}

func (i *RegistryPackageInventoryIndexer) Index(ctx context.Context, registry string) (*deliveryapis.PackageInventory, error) {
	return i.Get(ctx, registry)
}

func (i *RegistryPackageInventoryIndexer) Get(ctx context.Context, registry string) (*deliveryapis.PackageInventory, error) {
	if registry == "" {
		return nil, fmt.Errorf("registry is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cached, ok := i.loadCache(registry); ok {
		return cached, nil
	}
	return i.Refresh(ctx, registry)
}

func (i *RegistryPackageInventoryIndexer) Refresh(ctx context.Context, registry string) (*deliveryapis.PackageInventory, error) {
	if registry == "" {
		return nil, fmt.Errorf("registry is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	inventory, err := i.index(ctx, registry)
	if err != nil {
		return nil, err
	}
	i.storeCache(registry, inventory)
	return inventory, nil
}

// IndexPackageRepositories indexes known package repositories without requiring
// registry-wide catalog access. Project-scoped Registry credentials commonly
// permit pull and tag listing while denying GET /v2/_catalog.
func (i *RegistryPackageInventoryIndexer) IndexPackageRepositories(ctx context.Context, registry string, logicalRepositories []string) (*deliveryapis.PackageInventory, error) {
	for _, repository := range logicalRepositories {
		if !deliveryapis.IsPackageRepository(strings.Trim(repository, "/")) {
			return nil, fmt.Errorf("repository %q does not use the %s prefix", repository, deliveryapis.PackageRepositoryPrefix)
		}
	}
	return i.IndexRepositories(ctx, registry, logicalRepositories)
}

// IndexRepositories indexes known package and Helm chart repositories without
// requiring registry-wide catalog access.
func (i *RegistryPackageInventoryIndexer) IndexRepositories(ctx context.Context, registry string, logicalRepositories []string) (*deliveryapis.PackageInventory, error) {
	return i.repositoryInventory(ctx, registry, logicalRepositories, false)
}

// RefreshRepositories bypasses the TTL after newly published packages are missing.
func (i *RegistryPackageInventoryIndexer) RefreshRepositories(ctx context.Context, registry string, repositories []string) (*deliveryapis.PackageInventory, error) {
	return i.repositoryInventory(ctx, registry, repositories, true)
}

func (i *RegistryPackageInventoryIndexer) repositoryInventory(ctx context.Context, registry string, repositories []string, refresh bool) (*deliveryapis.PackageInventory, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	normalized := make([]string, 0, len(repositories))
	seen := make(map[string]bool, len(repositories))
	for _, repository := range repositories {
		repository = strings.Trim(repository, "/")
		if !seen[repository] {
			normalized = append(normalized, repository)
			seen[repository] = true
		}
	}
	sort.Strings(normalized)
	encoded, _ := json.Marshal(normalized)
	key := registry + "\x00" + string(encoded)
	if !refresh {
		if inventory, ok := i.loadCache(key); ok {
			return inventory, nil
		}
	}
	flightKey := key
	if refresh {
		flightKey += "\x00refresh"
	}
	pending := i.repositoryReads.DoChan(flightKey, func() (any, error) {
		if !refresh {
			if inventory, ok := i.loadCache(key); ok {
				return inventory, nil
			}
		}
		inventory, err := i.indexRepositories(ctx, registry, normalized)
		if err == nil {
			err = ctx.Err()
		}
		if err == nil {
			i.storeCache(key, inventory)
		}
		return inventory, err
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-pending:
		if result.Err != nil {
			return nil, result.Err
		}
		return result.Val.(*deliveryapis.PackageInventory), nil
	}
}

func (i *RegistryPackageInventoryIndexer) indexRepositories(ctx context.Context, registry string, logicalRepositories []string) (*deliveryapis.PackageInventory, error) {
	if registry == "" {
		return nil, fmt.Errorf("registry is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	inventory := deliveryapis.NewPackageInventory("registry")
	inventory.Spec.Registry = registry
	_, prefix := deliveryregistry.SplitPrefix(registry)
	seen := make(map[string]struct{}, len(logicalRepositories))
	for _, logicalRepository := range logicalRepositories {
		logicalRepository = strings.Trim(logicalRepository, "/")
		if _, ok := seen[logicalRepository]; ok {
			continue
		}
		seen[logicalRepository] = struct{}{}
		repository := path.Join(prefix, logicalRepository)
		if deliveryapis.IsPackageRepository(logicalRepository) {
			if err := i.indexPackageRepository(ctx, inventory, registry, repository); err != nil {
				return nil, err
			}
			continue
		}
		if component, ok := deliveryapis.ResolveHelmChartComponent(logicalRepository); ok {
			if err := i.indexHelmChartRepository(ctx, inventory, registry, repository, component); err != nil {
				return nil, err
			}
			continue
		}
		return nil, fmt.Errorf("repository %q is not a supported package or Helm chart repository", logicalRepository)
	}
	if err := inventory.Validate(); err != nil {
		return nil, err
	}
	return inventory, nil
}

func (i *RegistryPackageInventoryIndexer) index(ctx context.Context, registry string) (*deliveryapis.PackageInventory, error) {
	repositories, err := i.Client.Catalog(ctx, registry)
	if err != nil {
		return nil, err
	}
	inventory := deliveryapis.NewPackageInventory("registry")
	inventory.Spec.Registry = registry
	for _, repository := range repositories {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		logicalRepository, ok := scopedRepository(registry, repository)
		if !ok {
			continue
		}
		if deliveryapis.IsPackageRepository(logicalRepository) {
			if err = i.indexPackageRepository(ctx, inventory, registry, repository); err != nil {
				return nil, err
			}
			continue
		}
		if component, ok := deliveryapis.ResolveHelmChartComponent(logicalRepository); ok {
			if err = i.indexHelmChartRepository(ctx, inventory, registry, repository, component); err != nil {
				return nil, err
			}
		}
	}
	if err = inventory.Validate(); err != nil {
		return nil, err
	}
	return inventory, nil
}

func scopedRepository(registry, repository string) (string, bool) {
	_, prefix := deliveryregistry.SplitPrefix(registry)
	repository = strings.Trim(repository, "/")
	if prefix == "" {
		return repository, true
	}
	logical, ok := strings.CutPrefix(repository, prefix+"/")
	return logical, ok
}

func (i *RegistryPackageInventoryIndexer) indexPackageRepository(ctx context.Context, inventory *deliveryapis.PackageInventory, registry, repository string) error {
	logicalRepository, ok := scopedRepository(registry, repository)
	if !ok {
		return fmt.Errorf("repository %s is outside package registry prefix %s", repository, registry)
	}
	tags, err := i.Client.ListTags(ctx, registry, repository)
	if err != nil {
		if repositoryNotFound(err) {
			logger.Warnf("package repository %s not found in %s, indexing as empty", repository, registry)
			return nil
		}
		return err
	}
	for _, tag := range tags {
		if err = ctx.Err(); err != nil {
			return err
		}
		ref := packageRef(registry, repository, tag)
		artifacts, err := i.Client.Resolve(ctx, ref)
		if err != nil {
			logger.Warnf("skip invalid OCI package tag %s: resolve failed: %v", ref, err)
			continue
		}
		for _, artifact := range artifacts {
			manifest, err := ReadPackageManifest(artifact.Image)
			if err != nil {
				logger.Warnf("skip invalid OCI package image %s@%s: read package manifest failed: %v", ref, artifact.Digest, err)
				continue
			}
			if err = validateArtifactPlatform(artifact.Platform, manifest.Platform); err != nil {
				logger.Warnf("skip invalid OCI package image %s@%s: validate package platform failed: %v", ref, artifact.Digest, err)
				continue
			}
			entry, err := deliveryapis.DerivePackageEntryFromManifest(deliveryapis.PackageRef{
				Registry:   registry,
				Repository: logicalRepository,
				Tag:        tag,
				Digest:     artifact.Digest,
			}, manifest)
			if err != nil {
				logger.Warnf("skip invalid OCI package image %s@%s: derive package entry failed: %v", ref, artifact.Digest, err)
				continue
			}
			inventory.Spec.Packages = append(inventory.Spec.Packages, entry)
		}
	}
	return nil
}

func (i *RegistryPackageInventoryIndexer) indexHelmChartRepository(ctx context.Context, inventory *deliveryapis.PackageInventory, registry, repository string, component deliveryapis.HelmChartComponent) error {
	logicalRepository, ok := scopedRepository(registry, repository)
	if !ok {
		return fmt.Errorf("repository %s is outside package registry prefix %s", repository, registry)
	}
	tags, err := i.Client.ListTags(ctx, registry, repository)
	if err != nil {
		if repositoryNotFound(err) {
			logger.Warnf("helm chart repository %s not found in %s, indexing as empty", repository, registry)
			return nil
		}
		return err
	}
	for _, tag := range tags {
		if err = ctx.Err(); err != nil {
			return err
		}
		ref := packageRef(registry, repository, tag)
		artifacts, err := i.Client.Resolve(ctx, ref)
		if err != nil {
			logger.Warnf("skip invalid Helm OCI chart tag %s: resolve failed: %v", ref, err)
			continue
		}
		for _, artifact := range artifacts {
			entries, err := deliveryapis.DerivePackageEntriesFromHelmChart(deliveryapis.PackageRef{
				Registry:   registry,
				Repository: logicalRepository,
				Tag:        tag,
				Digest:     artifact.Digest,
			}, component, []string{"amd64", "arm64"})
			if err != nil {
				logger.Warnf("skip invalid Helm OCI chart %s@%s: derive package entries failed: %v", ref, artifact.Digest, err)
				continue
			}
			inventory.Spec.Packages = append(inventory.Spec.Packages, entries...)
		}
	}
	return nil
}

type cachedInventory struct {
	inventory *deliveryapis.PackageInventory
	cachedAt  time.Time
}

func (i *RegistryPackageInventoryIndexer) loadCache(registry string) (*deliveryapis.PackageInventory, bool) {
	if i == nil || i.CacheTTL <= 0 {
		return nil, false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.cache == nil {
		return nil, false
	}
	cached, ok := i.cache[registry]
	if !ok {
		return nil, false
	}
	if time.Since(cached.cachedAt) > i.CacheTTL {
		delete(i.cache, registry)
		return nil, false
	}
	return cached.inventory, true
}

func (i *RegistryPackageInventoryIndexer) storeCache(registry string, inventory *deliveryapis.PackageInventory) {
	if i == nil || i.CacheTTL <= 0 || inventory == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.cache == nil {
		i.cache = make(map[string]cachedInventory)
	}
	i.cache[registry] = cachedInventory{
		inventory: inventory,
		cachedAt:  time.Now(),
	}
}

func ReadPackageManifest(img containerv1.Image) (deliveryapis.PackageManifest, error) {
	pkg, err := packageimage.Read(img)
	return pkg.PackageManifest, err
}

func packageRef(registry, repository, tag string) string {
	return fmt.Sprintf("%s/%s:%s", registryHost(registry), strings.Trim(repository, "/"), tag)
}

func registryHost(registry string) string {
	host, _ := deliveryregistry.SplitPrefix(registry)
	return host
}

type craneRegistryClient struct {
	Config *deliveryregistry.Config
}

func (c craneRegistryClient) options(ctx context.Context, registry string) ([]crane.Option, error) {
	config := c.Config
	if config == nil {
		var err error
		config, err = deliveryregistry.Resolve(registry)
		if err != nil {
			return nil, err
		}
	}
	if err := config.ValidateRegistry(registry); err != nil {
		return nil, err
	}
	return config.CraneOptions(ctx)
}

func (c craneRegistryClient) Catalog(ctx context.Context, registry string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	opts, err := c.options(ctx, registry)
	if err != nil {
		return nil, err
	}
	host, _ := deliveryregistry.SplitPrefix(registry)
	return crane.Catalog(host, opts...)
}

func (c craneRegistryClient) ListTags(ctx context.Context, registry, repository string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	opts, err := c.options(ctx, registry)
	if err != nil {
		return nil, err
	}
	host, _ := deliveryregistry.SplitPrefix(registry)
	return crane.ListTags(fmt.Sprintf("%s/%s", host, strings.Trim(repository, "/")), opts...)
}

func (c craneRegistryClient) Resolve(ctx context.Context, ref string) ([]RegistryPackageArtifact, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	config := c.Config
	if config == nil {
		var err error
		config, err = deliveryregistry.ResolveReference(ref)
		if err != nil {
			return nil, err
		}
	}
	if err := config.ValidateReference(ref); err != nil {
		return nil, err
	}
	opts, err := config.CraneOptions(ctx)
	if err != nil {
		return nil, err
	}
	desc, err := crane.Get(ref, opts...)
	if err != nil {
		return nil, err
	}
	switch desc.MediaType {
	case types.OCIImageIndex, types.DockerManifestList:
		index, err := desc.ImageIndex()
		if err != nil {
			return nil, err
		}
		indexManifest, err := index.IndexManifest()
		if err != nil {
			return nil, err
		}
		artifacts := make([]RegistryPackageArtifact, 0, len(indexManifest.Manifests))
		seen := make(map[string]bool)
		for _, manifest := range indexManifest.Manifests {
			if err = ctx.Err(); err != nil {
				return nil, err
			}
			if manifest.Platform == nil || manifest.Platform.OS == "" || manifest.Platform.Architecture == "" {
				return nil, fmt.Errorf("package index has no platform for %s", manifest.Digest)
			}
			key := manifest.Platform.OS + "/" + manifest.Platform.Architecture
			if seen[key] {
				return nil, fmt.Errorf("duplicate package platform %s", key)
			}
			seen[key] = true
			image, err := index.Image(manifest.Digest)
			if err != nil {
				return nil, err
			}
			artifacts = append(artifacts, RegistryPackageArtifact{
				Digest:   manifest.Digest.String(),
				Platform: manifest.Platform,
				Image:    image,
			})
		}
		return artifacts, nil
	default:
		image, err := desc.Image()
		if err != nil {
			return nil, err
		}
		return []RegistryPackageArtifact{{
			Digest: desc.Digest.String(),
			Image:  image,
		}}, nil
	}
}

func validateArtifactPlatform(platform *containerv1.Platform, manifestPlatform deliveryapis.PackageManifestPlatform) error {
	if platform == nil {
		return nil
	}
	if manifestPlatform.OS != "" && platform.OS != manifestPlatform.OS {
		return fmt.Errorf("oci platform os %q does not match package manifest os %q", platform.OS, manifestPlatform.OS)
	}
	if platform.Architecture != manifestPlatform.Arch {
		return fmt.Errorf("oci platform arch %q does not match package manifest arch %q", platform.Architecture, manifestPlatform.Arch)
	}
	return nil
}
