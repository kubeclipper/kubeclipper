/*
 * Copyright 2026 KubeClipper Authors.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *     http://www.apache.org/licenses/LICENSE-2.0
 */

package releasemanifest

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	registryserver "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/fetcher"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/publisher"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/simple/downloader"
)

func TestLockedRelease(t *testing.T) {
	m, src, shutdown := bundleSourceFixture(t)
	m.Metadata.LockRequired = true
	opts := ExportOptions{Output: t.TempDir(), SourceOptions: src}
	_, err := Export(t.Context(), m, opts)
	require.Error(t, err)
	lock, err := m.Qualify(src)
	require.NoError(t, err)
	require.Len(t, lock.Artifacts, 3)
	require.Len(t, lock.Artifacts[2].Platforms, 2)
	data, err := yaml.Marshal(lock)
	require.NoError(t, err)
	for _, change := range []func(*ReleaseLock){
		func(l *ReleaseLock) { l.Release = "v2.0.99" },
		func(l *ReleaseLock) { l.InventorySHA256 = "bad" },
		func(l *ReleaseLock) { l.Artifacts[0].Platforms = l.Artifacts[0].Platforms[:1] },
		func(l *ReleaseLock) { l.Artifacts[0].Platforms[1] = l.Artifacts[0].Platforms[0] },
		func(l *ReleaseLock) { l.Artifacts[0].RootDigest = "bad" },
		func(l *ReleaseLock) { l.Artifacts[0] = l.Artifacts[1] },
	} {
		var l ReleaseLock
		require.NoError(t, yaml.Unmarshal(data, &l))
		change(&l)
		corrupt, err := yaml.Marshal(l)
		require.NoError(t, err)
		require.Error(t, m.BindLock(corrupt))
	}
	require.NoError(t, m.BindLock(data))
	result, err := Export(t.Context(), m, opts)
	require.NoError(t, err)
	require.NoError(t, crane.Push(empty.Image, m.Artifacts[0].Source, src...))
	opts.Output = filepath.Join(t.TempDir(), "changed")
	_, err = Export(t.Context(), m, opts)
	require.Error(t, err)
	require.Contains(t, err.Error(), "expected=")
	shutdown()
	for _, archive := range []string{result.Bundle, result.RegistryBundle} {
		b, err := OpenBundle(t.Context(), archive)
		require.NoError(t, err)
		defer b.Close()
		_, err = b.RegistryImage(ArchARM64)
		require.NoError(t, err)
		if b.Manifest != nil {
			target := httptest.NewServer(registryserver.New())
			defer target.Close()
			prefix := strings.TrimPrefix(target.URL, "http://") + "/offline"
			options := &SyncOptions{Registry: prefix, Config: &registry.Config{Registry: prefix, Scheme: "http"}, Bundle: b, SourceOptions: []crane.Option{crane.WithTransport(forbiddenSourceTransport{t})}}
			for _, arch := range []string{ArchAll, ArchAMD64, ArchARM64} {
				options.Arch = arch
				result, err := Sync(t.Context(), b.Manifest, options)
				require.NoError(t, err)
				if arch == ArchAll {
					require.Equal(t, 3, result.Copied)
				} else {
					require.Equal(t, 3, result.Skipped)
				}
			}
		}
	}
}

func publishCompressionFixture(t *testing.T, cfg *registry.Config, revision string) *Manifest {
	t.Helper()
	return publishCoreFixture(t, cfg, revision, "")
}

func publishCoreFixture(t *testing.T, cfg *registry.Config, revision, tag string) *Manifest {
	t.Helper()
	const version = "v2.0.13"
	m := &Manifest{APIVersion: APIVersion, Kind: Kind, Metadata: Metadata{Name: "test", Version: version, LockRequired: true},
		Registries: Registries{Package: cfg.Registry, Image: cfg.Registry}}
	pub := publisher.NewOCIArtifactPublisher()
	for _, name := range []string{"kubeclipper", "registry"} {
		target := apis.PackageRepository("bootstrap", name) + ":" + version
		m.Artifacts = append(m.Artifacts, Artifact{Type: ArtifactTypePackage, Target: target, Source: cfg.Registry + "/" + target,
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

func TestLockedSyncReplacesSameVersion(t *testing.T) {
	server := httptest.NewServer(quietRegistry())
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	src := &registry.Config{Registry: host + "/source", Scheme: "http"}
	dst := &registry.Config{Registry: host + "/mirror", Scheme: "http"}
	opts, err := src.CraneOptions(t.Context())
	require.NoError(t, err)
	syncOpts := &SyncOptions{Registry: dst.Registry, Config: dst, Arch: ArchAll, SourceOptions: opts}
	verifyOpts := VerifyOptions{Config: dst, Arch: ArchAll, Deep: true}
	var previous *Manifest
	for _, revision := range []string{"first", "second"} {
		m := publishCompressionFixture(t, src, revision)
		if previous != nil {
			// A moved source tag must still fail validation against the old lock.
			result, err := Sync(t.Context(), previous, syncOpts)
			require.Error(t, err)
			require.Zero(t, result.Copied)
		}
		lock, err := m.Qualify(opts)
		require.NoError(t, err)
		data, err := yaml.Marshal(lock)
		require.NoError(t, err)
		require.NoError(t, m.BindLock(data))
		result, err := Sync(t.Context(), m, syncOpts)
		require.NoError(t, err)
		require.Equal(t, SyncResult{Copied: 2}, result)
		report, err := Verify(t.Context(), m, verifyOpts)
		require.NoError(t, err)
		require.True(t, report.OK(), "%+v", report.Items)
		result, err = Sync(t.Context(), m, syncOpts)
		require.NoError(t, err)
		require.Equal(t, SyncResult{Skipped: 2}, result)
		if previous != nil {
			report, err = Verify(t.Context(), previous, verifyOpts)
			require.NoError(t, err)
			require.False(t, report.OK())
		}
		previous = m
	}
}

func TestLockedPackageCompression(t *testing.T) {
	const repo = "package-v2-bootstrap-kubeclipper"
	magicBytes := []byte{0x1f, 0x8b, 0x08}
	t.Setenv(downloader.CacheDirEnv, t.TempDir())
	src := httptest.NewServer(quietRegistry())
	defer src.Close()
	host := strings.TrimPrefix(src.URL, "http://")
	cfg := &registry.Config{Registry: host, Scheme: "http"}
	m := publishCompressionFixture(t, cfg, "fixture")
	opts, err := cfg.CraneOptions(t.Context())
	require.NoError(t, err)
	lock, err := m.Qualify(opts)
	require.NoError(t, err)
	data, err := yaml.Marshal(lock)
	require.NoError(t, err)
	require.NoError(t, m.BindLock(data))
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
	local, err := b.Manifest.WithRegistry(mirror.Registry)
	require.NoError(t, err)
	inv, err := local.LockedInventory(t.Context(), mirror, "", []string{repo})
	require.NoError(t, err)
	require.Len(t, inv.Spec.Packages, 2)
	client := fetcher.NewOCIArtifactFetcherWithConfig(false, mirror)
	for _, p := range inv.Spec.Packages {
		require.Contains(t, lock.Artifacts[0].Platforms, LockedPlatform{"linux/" + p.Arch, p.Transport.Digest})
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

func TestLockedInventoryMirror(t *testing.T) {
	server := httptest.NewServer(registryserver.New())
	defer server.Close()
	source := strings.TrimPrefix(server.URL, "http://") + "/qualification"
	cfg := &registry.Config{Registry: source, Scheme: "http"}
	const version = "v2.0.13"
	const repo = "package-v2-bootstrap-kubeclipper"
	const target = repo + ":" + version
	m := &Manifest{APIVersion: APIVersion, Kind: Kind, Metadata: Metadata{Name: "release", Version: version, LockRequired: true}, Registries: Registries{Package: source, Image: source}, Artifacts: []Artifact{{Type: ArtifactTypePackage, Target: target, Source: source + "/" + target, Component: Component{"bootstrap", "kubeclipper", version}, Platforms: []string{PlatformAMD64, PlatformARM64}}}}
	for _, arch := range []string{ArchAMD64, ArchARM64} {
		dir := t.TempDir()
		path := filepath.Join(dir, version, arch)
		require.NoError(t, os.MkdirAll(path, 0700))
		require.NoError(t, os.WriteFile(filepath.Join(path, "kubeclipper-server"), []byte(arch), 0600))
		_, err := publisher.NewOCIArtifactPublisher().Publish(publisher.PublishRequest{PackagePath: damagedBundleArchive(t, dir), Kind: "bootstrap", Name: "kubeclipper", Version: version, Arch: arch, Registry: source, RegistryConfig: cfg, SourceRevision: "candidate"})
		require.NoError(t, err)
	}
	opts, err := cfg.CraneOptions(t.Context())
	require.NoError(t, err)
	l, err := m.Qualify(opts)
	require.NoError(t, err)
	data, err := yaml.Marshal(l)
	require.NoError(t, err)
	require.Equal(t, "candidate", l.Artifacts[0].SourceRevision)
	requests := 0
	assets := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		switch r.URL.Path {
		case "/v2.0.13/release-lock-v2.0.13.yaml":
			_, _ = w.Write(data)
		case "/v2.0.13/release-lock-v2.0.13.yaml.sha256":
			_, _ = fmt.Fprintf(w, "%x", sha256.Sum256(data))
		default:
			http.NotFound(w, r)
		}
	}))
	defer assets.Close()
	d := Downloader{BaseURL: assets.URL}
	require.Error(t, m.LoadLock(t.Context(), "", d, false))
	require.Equal(t, 0, requests)
	require.NoError(t, m.LoadLock(t.Context(), "", d, true))
	require.Equal(t, 2, requests)
	require.NoError(t, m.StageLock(func(local, remote string) error {
		require.Contains(t, remote, version)
		got, err := os.ReadFile(local)
		require.Equal(t, data, got)
		return err
	}))
	for _, arch := range []string{ArchAll, ArchAMD64, ArchARM64} {
		mirror := strings.TrimPrefix(server.URL, "http://") + "/" + arch
		config := &registry.Config{Registry: mirror, Scheme: "http"}
		_, err = Sync(t.Context(), m, &SyncOptions{Registry: mirror, Config: config, SourceOptions: opts, Arch: arch})
		require.NoError(t, err)
		local, err := m.WithRegistry(mirror)
		require.NoError(t, err)
		inventory, err := local.LockedInventory(t.Context(), config, "", []string{repo})
		require.NoError(t, err)
		expected := 1
		if arch == ArchAll {
			expected = 2
		}
		require.Len(t, inventory.Spec.Packages, expected)
		for _, pkg := range inventory.Spec.Packages {
			require.Contains(t, pkg.Transport.Ref, mirror+"/"+repo)
			require.Contains(t, l.Artifacts[0].Platforms, LockedPlatform{"linux/" + pkg.Arch, pkg.Transport.Digest})
		}
		if arch == ArchAMD64 {
			_, err = local.LockedInventory(t.Context(), config, ArchARM64, []string{repo})
			require.Error(t, err)
		}
		require.NoError(t, crane.Push(empty.Image, mirror+"/"+target, crane.Insecure))
		_, err = local.LockedInventory(t.Context(), config, "", []string{repo})
		require.Error(t, err)
	}
}

func TestBundleRejectsRechecksummedLockMismatch(t *testing.T) {
	m, opts, stop := bundleSourceFixture(t)
	m.Metadata.LockRequired = true
	l, err := m.Qualify(opts)
	require.NoError(t, err)
	data, err := yaml.Marshal(l)
	require.NoError(t, err)
	require.NoError(t, m.BindLock(data))
	result, err := Export(t.Context(), m, ExportOptions{SourceOptions: opts, Output: t.TempDir()})
	require.NoError(t, err)
	stop()
	for _, archive := range []string{result.Bundle, result.RegistryBundle} {
		b, err := OpenBundle(t.Context(), archive)
		require.NoError(t, err)
		defer b.Close()
		dir := string(b.path)
		for _, a := range l.Artifacts {
			a.Platforms[0].Digest = a.Platforms[1].Digest
		}
		bad, err := yaml.Marshal(l)
		require.NoError(t, err)
		path := filepath.Join(dir, LockFile)
		require.NoError(t, os.WriteFile(path, bad, 0600))
		require.NoError(t, writeBundleChecksums(dir))
		_, err = OpenBundle(t.Context(), damagedBundleArchive(t, dir))
		require.Error(t, err)
		require.NoError(t, os.Remove(path))
		require.NoError(t, writeBundleChecksums(dir))
		_, err = OpenBundle(t.Context(), damagedBundleArchive(t, dir))
		require.Error(t, err)
	}
}

func TestLockedSyncValidatesWholeReleaseBeforeWriting(t *testing.T) {
	m, opts, _ := bundleSourceFixture(t)
	m.Metadata.LockRequired = true
	l, err := m.Qualify(opts)
	require.NoError(t, err)
	l.Artifacts[2].Platforms[0].Digest = l.Artifacts[2].Platforms[1].Digest
	data, err := yaml.Marshal(l)
	require.NoError(t, err)
	require.NoError(t, m.BindLock(data))
	server := httptest.NewServer(registryserver.New())
	defer server.Close()
	location := strings.TrimPrefix(server.URL, "http://") + "/mirror"
	cfg := &registry.Config{Registry: location, Scheme: "http"}
	result, err := Sync(t.Context(), m, &SyncOptions{Registry: location, Config: cfg, SourceOptions: opts, Jobs: 4})
	require.Error(t, err)
	require.Equal(t, 0, result.Copied)
}

func TestBundleRequiresMatchingRegistryLock(t *testing.T) {
	m, src, _ := bundleSourceFixture(t)
	opts := ExportOptions{Output: t.TempDir(), SourceOptions: src}
	result, err := Export(t.Context(), m, opts)
	require.NoError(t, err)
	require.NoError(t, os.Remove(result.Bundle))
	m.Metadata.LockRequired = true
	l, err := m.Qualify(src)
	require.NoError(t, err)
	data, err := yaml.Marshal(l)
	require.NoError(t, err)
	require.NoError(t, m.BindLock(data))
	_, err = Export(t.Context(), m, opts)
	require.Error(t, err)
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
	repo := src.Registry + "/package-v2-bootstrap-kubeclipper"
	m := publishCoreFixture(t, src, revision, tag)
	stable := repo + ":" + m.Metadata.Version
	_, err = crane.Digest(stable, opts...)
	require.Error(t, err)
	candidateCoreRef = repo + ":" + tag
	t.Cleanup(func() { candidateCoreRef = "" })
	lock, err := m.Qualify(opts)
	require.NoError(t, err)
	data, err := yaml.Marshal(lock)
	require.NoError(t, err)
	require.NoError(t, m.BindLock(data))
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
	path := filepath.Join(t.TempDir(), "release-lock.yaml")
	require.NoError(t, os.WriteFile(path, data, 0600))
	promote := func(sha string) error {
		// #nosec G204 -- fixed test script with separate arguments from a local registry fixture.
		cmd := exec.CommandContext(t.Context(), "bash", "../../../scripts/open-packaging/promote-core-tag.sh", src.Registry, path, m.Metadata.Version, sha)
		out, runErr := cmd.CombinedOutput()
		t.Log(string(out))
		return runErr
	}
	require.Error(t, promote(strings.Repeat("b", 40)))
	_, err = crane.Digest(stable, opts...)
	require.Error(t, err)
	require.NoError(t, promote(revision))
	candidateCoreRef = ""
	actual, err := crane.Digest(stable, opts...)
	require.NoError(t, err)
	require.Equal(t, digest, actual)
	released, err := m.Qualify(opts)
	require.NoError(t, err)
	require.Equal(t, lock, released)
}
