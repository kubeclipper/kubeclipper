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

package bootstrap

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/kubeclipper/kubeclipper/pkg/cli/config"
	"github.com/kubeclipper/kubeclipper/pkg/cli/logger"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	deliveryfetcher "github.com/kubeclipper/kubeclipper/pkg/delivery/fetcher"
	deliveryregistry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

const bootstrapKind = "bootstrap"

const (
	bootstrapPackageKubeClipper = "kubeclipper"
	bootstrapPackageEtcd        = "etcd"
)

type bootstrapAsset struct {
	PackageName    string
	Name           string
	RemotePath     string
	ConsoleArchive bool
}

var deployBootstrapAssets = []bootstrapAsset{
	{PackageName: bootstrapPackageKubeClipper, Name: "kubeclipper-server", RemotePath: "/usr/local/bin/kubeclipper-server"},
	{PackageName: bootstrapPackageKubeClipper, Name: "kubeclipper-agent", RemotePath: "/usr/local/bin/kubeclipper-agent"},
	{PackageName: bootstrapPackageEtcd, Name: "etcd", RemotePath: "/usr/local/bin/etcd"},
	{PackageName: bootstrapPackageEtcd, Name: "etcdctl", RemotePath: "/usr/local/bin/etcdctl"},
	{PackageName: bootstrapPackageEtcd, Name: "etcdutl", RemotePath: "/usr/local/bin/etcdutl"},
	{PackageName: "console", Name: "caddy", RemotePath: "/usr/local/bin/caddy"},
	{PackageName: "console", Name: "kc-console", ConsoleArchive: true},
	{PackageName: "registry", Name: "registry", RemotePath: "/usr/local/bin/registry"},
}

var joinBootstrapAssets = []bootstrapAsset{
	{PackageName: bootstrapPackageKubeClipper, Name: "kubeclipper-agent", RemotePath: "/usr/local/bin/kubeclipper-agent"},
}

type BootstrapInstallOptions struct {
	Registry       string
	Arch           string
	ServerVersion  string
	SSH            *sshutils.SSH
	Hosts          []string
	NeedAgent      bool
	RegistryConfig *deliveryregistry.Config
	RemoteTempDir  string
}

func RuntimeArch() string {
	return runtime.GOARCH
}

func InstallBootstrapAssetsFromRegistry(ctx context.Context, opts BootstrapInstallOptions) error {
	assets := deployBootstrapAssets
	if !opts.NeedAgent {
		assets = joinBootstrapAssets
	}
	if strings.TrimSpace(opts.Registry) == "" {
		return fmt.Errorf("--package-registry must be specified")
	}
	if opts.Arch == "" {
		opts.Arch = RuntimeArch()
	}
	if !opts.NeedAgent && strings.TrimSpace(opts.ServerVersion) == "" {
		return fmt.Errorf("server version is required to join an agent")
	}
	if len(opts.Hosts) == 0 {
		return fmt.Errorf("bootstrap install hosts are required")
	}
	logger.Infof("refresh bootstrap assets from OCI registry %s", opts.Registry)
	components, err := resolveBootstrapAssetComponents(ctx, opts.Registry, opts.RegistryConfig, assets, opts.Arch, opts.ServerVersion)
	if err != nil {
		return err
	}
	result, err := deliveryfetcher.NewOCIArtifactFetcherWithConfig(false, opts.RegistryConfig).Fetch(ctx, &deliveryapis.ResolvedArtifactPlan{
		OS:         deliveryapis.DefaultPackageOS,
		Arch:       opts.Arch,
		Components: components,
	})
	if err != nil {
		return fmt.Errorf("fetch bootstrap assets from registry %s: %w", opts.Registry, err)
	}
	defer result.Release()
	fetched := make(map[string]string, len(result.Components))
	for _, component := range result.Components {
		for contentName, path := range component.Files {
			if path != "" {
				fetched[bootstrapAssetKey(component.Name, contentName)] = path
			}
		}
	}
	for _, asset := range assets {
		localPath := fetched[bootstrapAssetKey(asset.packageName(), asset.Name)]
		if localPath == "" {
			return fmt.Errorf("fetched bootstrap asset %q has no binary payload", asset.Name)
		}
		if err := sendBootstrapAsset(opts.SSH, opts.Hosts, asset, localPath, opts.RemoteTempDir); err != nil {
			return err
		}
	}
	return nil
}

func resolveBootstrapAssetComponents(ctx context.Context, registry string, cfg *deliveryregistry.Config, assets []bootstrapAsset, arch, serverVersion string) ([]deliveryapis.ResolvedComponent, error) {
	manifest, err := releasemanifest.Load("")
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		cfg, err = deliveryregistry.Resolve(registry)
		if err != nil {
			return nil, err
		}
	}
	if err := cfg.ValidateRegistry(registry); err != nil {
		return nil, err
	}
	assetsByPackage := make(map[string][]bootstrapAsset)
	packageNames := make([]string, 0, len(assets))
	for _, asset := range assets {
		packageName := asset.packageName()
		if _, ok := assetsByPackage[packageName]; !ok {
			packageNames = append(packageNames, packageName)
		}
		assetsByPackage[packageName] = append(assetsByPackage[packageName], asset)
	}

	components := make([]deliveryapis.ResolvedComponent, 0, len(assetsByPackage))

	for _, packageName := range packageNames {
		packageAssets := assetsByPackage[packageName]
		artifact, err := bootstrapArtifact(manifest, packageName, arch, serverVersion)
		if err != nil {
			return nil, err
		}
		pkg, err := artifact.ResolvePackage(ctx, cfg, arch)
		if err != nil {
			return nil, err
		}
		if !hasBootstrapAssetContents(pkg.Contents, packageAssets) {
			return nil, fmt.Errorf("%s does not provide the required bootstrap assets for linux/%s", artifact.Target, arch)
		}
		components = append(components, deliveryapis.ResolvedComponent{
			Slot:      "bootstrap-" + packageName,
			Kind:      pkg.Kind,
			Name:      pkg.Name,
			Version:   pkg.Version,
			OS:        pkg.OS,
			Arch:      pkg.Arch,
			Required:  true,
			Transport: pkg.Transport,
			Contents:  selectedBootstrapContents(pkg.Contents, packageAssets),
		})
	}
	return components, nil
}

func bootstrapArtifact(m *releasemanifest.Manifest, name, arch, serverVersion string) (*releasemanifest.Artifact, error) {
	var selected *releasemanifest.Artifact
	for i := range m.Artifacts {
		a := &m.Artifacts[i]
		if a.Type != releasemanifest.ArtifactTypePackage || a.Component.Kind != bootstrapKind || a.Component.Name != name || !slices.Contains(a.Platforms, "linux/"+arch) {
			continue
		}
		if selected != nil {
			return nil, fmt.Errorf("multiple bootstrap/%s tags for linux/%s", name, arch)
		}
		selected = a
	}
	if selected == nil {
		return nil, fmt.Errorf("release manifest is missing bootstrap/%s for linux/%s", name, arch)
	}
	if name == bootstrapPackageKubeClipper && serverVersion != "" && selected.Component.Version != strings.TrimSpace(serverVersion) {
		return nil, fmt.Errorf("release manifest bootstrap/kubeclipper tag %s does not match server version %s", selected.Component.Version, serverVersion)
	}
	return selected, nil
}

func hasBootstrapAssetContents(contents []deliveryapis.ArtifactContent, assets []bootstrapAsset) bool {
	contentSet := make(map[string]struct{}, len(contents))
	for _, content := range contents {
		contentSet[content.Name] = struct{}{}
	}
	for _, asset := range assets {
		if _, ok := contentSet[asset.Name]; !ok {
			return false
		}
	}
	return true
}

func sendBootstrapAsset(sshConfig *sshutils.SSH, hosts []string, asset bootstrapAsset, localPath, remoteTempDir string) error {
	if strings.TrimSpace(remoteTempDir) == "" {
		remoteTempDir = config.DefaultPkgPath
	}
	remoteFile := filepath.Join(remoteTempDir, filepath.Base(localPath))
	var hook string
	if asset.ConsoleArchive {
		hook = fmt.Sprintf("rm -rf %s && mkdir -p %s && tar -xf %s -C %s && test -d %s",
			filepath.Join(remoteTempDir, "kc", "kc-console"),
			filepath.Join(remoteTempDir, "kc"),
			remoteFile,
			filepath.Join(remoteTempDir, "kc"),
			filepath.Join(remoteTempDir, "kc", "kc-console"),
		)
	} else {
		hook = fmt.Sprintf("mkdir -p /usr/lib/systemd/system && install -m 0755 %s %s", remoteFile, asset.RemotePath)
	}
	if err := utils.SendPackageV2WithTempDir(sshConfig, localPath, hosts, remoteTempDir, nil, &hook, remoteTempDir); err != nil {
		return fmt.Errorf("send bootstrap asset %s: %w", asset.Name, err)
	}
	return nil
}

func (a bootstrapAsset) packageName() string {
	if strings.TrimSpace(a.PackageName) != "" {
		return a.PackageName
	}
	return a.Name
}

func bootstrapAssetKey(packageName, contentName string) string {
	return packageName + "/" + contentName
}

func selectedBootstrapContents(contents []deliveryapis.ArtifactContent, assets []bootstrapAsset) []deliveryapis.ArtifactContent {
	var result []deliveryapis.ArtifactContent
	for _, c := range contents {
		for _, a := range assets {
			if c.Name == a.Name {
				result = append(result, c)
				break
			}
		}
	}
	return result
}

// FetchRegistryBinary reuses bootstrap discovery, package selection and verified
// acquisition without requiring KubeClipper to have been installed first.
func FetchRegistryBinary(
	ctx context.Context, registry, arch string, cfg *deliveryregistry.Config,
) (binaryPath string, release func(), err error) {
	components, err := resolveBootstrapAssetComponents(ctx, registry, cfg, []bootstrapAsset{{PackageName: "registry", Name: "registry"}}, arch, "")
	if err != nil {
		return "", nil, err
	}
	result, err := deliveryfetcher.NewOCIArtifactFetcherWithConfig(false, cfg).Fetch(ctx, &deliveryapis.ResolvedArtifactPlan{
		OS: "linux", Arch: arch, Components: components,
	})
	if err != nil {
		return "", nil, err
	}
	cleanup := func() {
		if releaseErr := result.Release(); releaseErr != nil {
			logger.Warnf("release Registry package: %v", releaseErr)
		}
	}
	for i := range result.Components {
		if binary := result.Components[i].Files["registry"]; binary != "" {
			return binary, cleanup, nil
		}
	}
	cleanup()
	return "", nil, fmt.Errorf("registry package has no registry binary")
}
