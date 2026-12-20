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

package common

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	containerregistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/stretchr/testify/require"

	"github.com/kubeclipper/kubeclipper/pkg/component"
	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/indexer"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/publisher"
	deliveryregistry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	rm "github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
	"github.com/kubeclipper/kubeclipper/pkg/simple/downloader"
)

func TestFormatTrialAgentHelm(t *testing.T) {
	for _, tc := range []struct{ version, tag string }{
		{"3.31.5", "3.31.5"},
		{"3.31.5+build.7", "3.31.5_build.7"},
	} {
		t.Run(tc.version, func(t *testing.T) {
			checkAgentHelm(t, tc.version, tc.tag)
		})
	}
}

func checkAgentHelm(t *testing.T, version, tag string) {
	t.Helper()
	t.Setenv(downloader.CacheDirEnv, t.TempDir())
	server := httptest.NewServer(containerregistry.New())
	defer server.Close()
	config := &deliveryregistry.Config{Registry: strings.TrimPrefix(server.URL, "http://") + "/offline", Scheme: deliveryregistry.SchemeHTTP}
	configPath := filepath.Join(t.TempDir(), "registry.json")
	require.NoError(t, deliveryregistry.Write(configPath, config))
	t.Setenv(deliveryregistry.ConfigPathEnv, configPath)
	chart := chartPackageArchive(t, "tigera-operator/Chart.yaml", []byte("apiVersion: v2\nname: tigera-operator\nversion: "+version+"\n"))
	path := filepath.Join(t.TempDir(), "chart.tgz")
	require.NoError(t, os.WriteFile(path, chart, 0600))
	src := httptest.NewServer(containerregistry.New())
	defer src.Close()
	source := &deliveryregistry.Config{Registry: strings.TrimPrefix(src.URL, "http://"), Scheme: deliveryregistry.SchemeHTTP}
	published, err := publisher.PublishHelmChart(publisher.HelmChartPublishRequest{
		ChartPath: path, Registry: source.Registry, RepositoryPrefix: deliveryapis.ChartRepositoryPrefix, RegistryConfig: source,
	})
	require.NoError(t, err)
	release := exportHelmRelease(t, source, version, tag)
	src.Close()
	_, err = rm.Sync(t.Context(), release.Manifest, &rm.SyncOptions{Registry: config.Registry, Config: config, Bundle: release})
	require.NoError(t, err)
	inv, err := indexer.NewRegistryPackageInventoryIndexerWithConfig(config).IndexRepositories(
		t.Context(), config.Registry, []string{deliveryapis.ChartRepositoryPrefix + "/tigera-operator"})
	require.NoError(t, err)
	require.Len(t, inv.Spec.Packages, 2)
	for _, entry := range inv.Spec.Packages {
		require.Equal(t, version, entry.Version)
		require.Equal(t, published.Digest, entry.Contents[0].Transport.Digest)
		step := Chart{Kind: entry.Kind, PkgName: entry.Name, Version: entry.Version, Arch: entry.Arch,
			Transport: entry.Transport, Contents: entry.Contents}
		archive, release, err := step.acquireChart(t.Context(), component.Options{})
		require.NoError(t, err)
		got, err := os.ReadFile(archive)
		require.NoError(t, release())
		require.NoError(t, err)
		require.Equal(t, chart, got)
	}
	content := inv.Spec.Packages[0].Contents[0]
	byTag := filepath.Join(t.TempDir(), "by-tag.tgz")
	require.NoError(t, pullHelmOCIChartArchive(t.Context(), content.Transport.Ref, version, "", byTag))
	got, err := os.ReadFile(byTag)
	require.NoError(t, err)
	require.Equal(t, chart, got)
}

func exportHelmRelease(t *testing.T, source *deliveryregistry.Config, version, tag string) *rm.Bundle {
	t.Helper()
	const release = "v2.0.11"
	target := deliveryapis.ChartRepositoryPrefix + "/tigera-operator:" + tag
	m := &rm.Manifest{APIVersion: rm.APIVersion, Kind: rm.Kind, Metadata: rm.Metadata{Name: "test", Version: release, LockRequired: true},
		Registries: rm.Registries{Package: source.Registry, Image: source.Registry},
		Artifacts: []rm.Artifact{
			{Type: rm.ArtifactTypeChart, Target: target, Source: source.Registry + "/" + target,
				Component: rm.Component{Kind: "cni", Name: "calico", Version: version}},
		}}
	for _, name := range []string{"kubeclipper", "registry"} {
		pkg := chartPackageArchive(t, name+"/"+release+"/amd64/"+name, []byte("fixture"))
		path := filepath.Join(t.TempDir(), name+".tar.gz")
		require.NoError(t, os.WriteFile(path, pkg, 0600))
		_, err := publisher.NewOCIArtifactPublisher().Publish(publisher.PublishRequest{
			PackagePath: path, Kind: "bootstrap", Name: name, Version: release,
			Arch: "amd64", Registry: source.Registry, ContentProfile: deliveryapis.ContentProfileBinary,
			SourceRevision: "fixture", RegistryConfig: source,
		})
		require.NoError(t, err)
		ref := deliveryapis.PackageRepository("bootstrap", name) + ":" + release
		m.Artifacts = append(m.Artifacts, rm.Artifact{
			Type: rm.ArtifactTypePackage, Target: ref, Source: source.Registry + "/" + ref, Platforms: []string{"linux/amd64"},
			Component: rm.Component{Kind: "bootstrap", Name: name, Version: release},
		})
	}
	opts, err := source.CraneOptions(t.Context())
	require.NoError(t, err)
	lock, err := m.Qualify(opts)
	require.NoError(t, err)
	data, err := json.Marshal(lock)
	require.NoError(t, err)
	require.NoError(t, m.BindLock(data))
	exported, err := rm.Export(t.Context(), m, rm.ExportOptions{Output: t.TempDir(), SourceOptions: opts})
	require.NoError(t, err)
	bundle, err := rm.OpenBundle(t.Context(), exported.Bundle)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, bundle.Close()) })
	return bundle
}

func TestChartPackagePublishDiscoverAndAcquire(t *testing.T) {
	t.Setenv(downloader.CacheDirEnv, t.TempDir())
	server := httptest.NewServer(containerregistry.New())
	defer server.Close()
	config := &deliveryregistry.Config{Registry: strings.TrimPrefix(server.URL, "http://"), Scheme: deliveryregistry.SchemeHTTP}
	configPath := filepath.Join(t.TempDir(), "registry.json")
	if err := deliveryregistry.Write(configPath, config); err != nil {
		t.Fatal(err)
	}
	t.Setenv(deliveryregistry.ConfigPathEnv, configPath)
	chart := chartPackageArchive(t, "tigera-operator/Chart.yaml", []byte("apiVersion: v2\nname: tigera-operator\nversion: v3.31.5\n"))
	pkg := chartPackageArchive(t, "calico/v3.31.5/"+runtime.GOARCH+"/charts.tgz", chart)
	packagePath := filepath.Join(t.TempDir(), "calico.tar.gz")
	if err := os.WriteFile(packagePath, pkg, 0600); err != nil {
		t.Fatal(err)
	}
	_, err := publisher.NewOCIArtifactPublisher().Publish(publisher.PublishRequest{
		PackagePath: packagePath, Kind: "cni", Name: "calico", Version: "v3.31.5",
		Arch: runtime.GOARCH, Registry: config.Registry, ContentProfile: deliveryapis.ContentProfileAddon,
		SourceRevision: "chart-package-test", RegistryConfig: config,
	})
	if err != nil {
		t.Fatal(err)
	}
	policy := deliveryapis.NewSupportPolicy("chart-package")
	policy.Spec.Policies = []deliveryapis.KubernetesSupportPolicy{{ComponentSlots: []deliveryapis.ComponentSlotRule{
		{Options: []deliveryapis.ComponentOption{{Kind: "cni", Name: "calico"}}},
	}}}
	inventory, err := indexer.NewRegistryPackageInventoryIndexerWithConfig(config).IndexRepositories(
		t.Context(), config.Registry, deliveryapis.SupportPolicyRepositories(policy))
	if err != nil {
		t.Fatal(err)
	}
	if len(inventory.Spec.Packages) != 1 {
		t.Fatalf("expected one discovered chart package, got %+v", inventory.Spec.Packages)
	}
	entry := inventory.Spec.Packages[0]
	if len(entry.Contents) != 1 || entry.Contents[0].Transport.Type != "" {
		t.Fatalf("expected chart inside the package, got %+v", entry.Contents)
	}
	step := &Chart{Kind: entry.Kind, PkgName: entry.Name, Version: entry.Version, Arch: runtime.GOARCH,
		Transport: entry.Transport, Contents: entry.Contents}
	chartPath, release, err := step.acquireChart(t.Context(), component.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	data, err := os.ReadFile(chartPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, chart) {
		t.Fatal("package extraction changed the Helm chart archive")
	}
}

func chartPackageArchive(t *testing.T, name string, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
