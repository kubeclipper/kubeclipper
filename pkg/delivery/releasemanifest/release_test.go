/*
 * Copyright 2026 KubeClipper Authors.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *     http://www.apache.org/licenses/LICENSE-2.0
 */

package releasemanifest

import (
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/stretchr/testify/require"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/fetcher"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/indexer"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/publisher"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/simple/downloader"
)

func publishCompressionFixture(t *testing.T, cfg *registry.Config, revision string) *Manifest {
	t.Helper()
	return publishCoreFixture(t, cfg, revision, "")
}

func publishCoreFixture(t *testing.T, cfg *registry.Config, revision, tag string) *Manifest {
	t.Helper()
	const version = "v2.0.13"
	m := &Manifest{APIVersion: APIVersion, Kind: Kind, Metadata: Metadata{Name: "test", Version: version},
		Registry: cfg.Registry}
	pub := publisher.NewOCIArtifactPublisher()
	for _, name := range []string{"kubeclipper", "registry"} {
		target := apis.PackageRepository("bootstrap", name) + ":" + version
		m.Artifacts = append(m.Artifacts, Artifact{Type: ArtifactTypePackage, Target: target,
			Component: Component{"bootstrap", name, version}, Platforms: []string{PlatformAMD64, PlatformARM64}})
		for _, arch := range []string{ArchAMD64, ArchARM64} {
			dir := t.TempDir()
			path := filepath.Join(dir, version, arch)
			require.NoError(t, os.MkdirAll(path, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(path, name), []byte(name+"-"+arch), 0600))
			req := publisher.PublishRequest{PackagePath: damagedBundleArchive(t, dir), Kind: "bootstrap", Name: name,
				Version: version, Arch: arch, Registry: cfg.Registry, RegistryConfig: cfg, SourceRevision: revision}
			if name == "kubeclipper" {
				req.StagingTag = tag
			}
			_, err := pub.Publish(req)
			require.NoError(t, err)
		}
	}
	return m
}

func TestSyncReplacesSameVersion(t *testing.T) {
	server := httptest.NewServer(quietRegistry())
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	src := &registry.Config{Registry: host + "/source", Scheme: "http"}
	dst := &registry.Config{Registry: host + "/mirror", Scheme: "http"}
	opts, err := src.CraneOptions(t.Context())
	require.NoError(t, err)
	syncOpts := &SyncOptions{Registry: dst.Registry, Config: dst, Arch: ArchAll, SourceOptions: opts}
	verifyOpts := VerifyOptions{Config: dst, Arch: ArchAll, Deep: true}
	for _, revision := range []string{"first", "second"} {
		m := publishCompressionFixture(t, src, revision)
		result, err := Sync(t.Context(), m, syncOpts)
		require.NoError(t, err)
		require.Equal(t, SyncResult{Copied: 2}, result)
		report, err := Verify(t.Context(), m, verifyOpts)
		require.NoError(t, err)
		require.True(t, report.OK(), "%+v", report.Items)
		result, err = Sync(t.Context(), m, syncOpts)
		require.NoError(t, err)
		require.Equal(t, SyncResult{Skipped: 2}, result)

	}
}

func TestOfflinePackageCompression(t *testing.T) {
	const repo = "package-kubeclipper"
	magicBytes := []byte{0x1f, 0x8b, 0x08}
	t.Setenv(downloader.CacheDirEnv, t.TempDir())
	src := httptest.NewServer(quietRegistry())
	defer src.Close()
	host := strings.TrimPrefix(src.URL, "http://")
	cfg := &registry.Config{Registry: host, Scheme: "http"}
	m := publishCompressionFixture(t, cfg, "fixture")
	opts, err := cfg.CraneOptions(t.Context())
	require.NoError(t, err)

	exported, err := Export(t.Context(), m, ExportOptions{Output: t.TempDir(), SourceOptions: opts})
	require.NoError(t, err)
	src.Close()
	b, err := OpenBundle(t.Context(), exported.Bundle)
	require.NoError(t, err)
	defer b.Close()
	dst := httptest.NewServer(quietRegistry())
	defer dst.Close()
	mirror := &registry.Config{Registry: strings.TrimPrefix(dst.URL, "http://") + "/offline", Scheme: "http"}
	_, err = Sync(t.Context(), b.Manifest, &SyncOptions{Registry: mirror.Registry, Config: mirror, Bundle: b})
	require.NoError(t, err)
	report, err := Verify(t.Context(), b.Manifest, VerifyOptions{Config: mirror, Bundle: b, Arch: ArchAll, Deep: true})
	require.NoError(t, err)
	require.True(t, report.OK(), "%+v", report.Items)
	inv, err := indexer.NewRegistryPackageInventoryIndexerWithConfig(mirror).IndexRepositories(t.Context(), mirror.Registry, []string{repo})
	require.NoError(t, err)
	require.Len(t, inv.Spec.Packages, 2)
	client := fetcher.NewOCIArtifactFetcherWithConfig(false, mirror)
	for _, p := range inv.Spec.Packages {
		img, err := crane.Pull(mirror.Registry+"/"+repo+"@"+p.Transport.Digest, crane.Insecure)
		require.NoError(t, err)
		manifest, err := img.Manifest()
		require.NoError(t, err)
		require.Len(t, manifest.Layers, 1)
		require.Equal(t, types.OCILayer, manifest.Layers[0].MediaType)
		layer, err := img.LayerByDigest(manifest.Layers[0].Digest)
		require.NoError(t, err)
		reader, err := layer.Compressed()
		require.NoError(t, err)
		magic := make([]byte, len(magicBytes))
		_, err = io.ReadFull(reader, magic)
		require.NoError(t, reader.Close())
		require.NoError(t, err)
		require.Equal(t, magicBytes, magic)
		c := apis.ResolvedComponent{Kind: p.Kind, Name: p.Name, Version: p.Version, Transport: p.Transport, Contents: p.Contents}
		result, err := client.Fetch(t.Context(), &apis.ResolvedArtifactPlan{OS: p.OS, Arch: p.Arch, Components: []apis.ResolvedComponent{c}})
		require.NoError(t, err)
		got, err := os.ReadFile(result.Components[0].Files[p.Name])
		require.NoError(t, result.Release())
		require.NoError(t, err)
		require.Equal(t, "kubeclipper-"+p.Arch, string(got))
	}
}

func TestCandidateCoreTag(t *testing.T) {
	server := httptest.NewServer(quietRegistry())
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	src := &registry.Config{Registry: host + "/source", Scheme: "http"}
	opts, err := src.CraneOptions(t.Context())
	require.NoError(t, err)
	revision := strings.Repeat("a", 40)
	tag := "candidate-" + revision
	repo := src.Registry + "/package-kubeclipper"
	m := publishCoreFixture(t, src, revision, tag)
	stable := repo + ":" + m.Metadata.Version
	_, err = crane.Digest(stable, opts...)
	require.Error(t, err)
	candidateCoreRef = repo + ":" + tag
	t.Cleanup(func() { candidateCoreRef = "" })
	require.Equal(t, candidateCoreRef, m.Artifacts[0].SourceRef(m.Registry, "", nil))
	require.Equal(t, "bundle:"+m.Artifacts[0].Target, m.Artifacts[0].SourceRef(m.Registry, "", &Bundle{}))

	dst := &registry.Config{Registry: host + "/mirror", Scheme: "http"}
	_, err = Sync(t.Context(), m, &SyncOptions{Registry: dst.Registry, Config: dst, Arch: ArchAll, SourceOptions: opts})
	require.NoError(t, err)
	digest, err := crane.Digest(candidateCoreRef, opts...)
	require.NoError(t, err)
	mirror, err := crane.Digest(dst.Registry+"/"+m.Artifacts[0].Target, opts...)
	require.NoError(t, err)
	require.Equal(t, digest, mirror)
	if _, err = exec.LookPath("crane"); err != nil {
		return
	}
	promote := func(sha string) error {
		// #nosec G204 -- fixed test script with separate arguments from a local registry fixture.
		cmd := exec.CommandContext(t.Context(), "bash", "../../../scripts/release/promote-core-tag.sh", src.Registry, m.Metadata.Version, sha)
		out, runErr := cmd.CombinedOutput()
		t.Log(string(out))
		return runErr
	}
	wrong := strings.Repeat("b", 40)
	require.NoError(t, crane.Tag(candidateCoreRef, "candidate-"+wrong, opts...))
	require.Error(t, promote(wrong))
	_, err = crane.Digest(stable, opts...)
	require.Error(t, err)
	require.NoError(t, promote(revision))
	candidateCoreRef = ""
	actual, err := crane.Digest(stable, opts...)
	require.NoError(t, err)
	require.Equal(t, digest, actual)
}
