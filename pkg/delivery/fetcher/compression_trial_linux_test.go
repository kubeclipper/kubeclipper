// Copyright 2026 KubeClipper Authors.
// Licensed under the Apache License, Version 2.0.

package fetcher

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/publisher"
	deliveryregistry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/simple/downloader"
)

func trialCPU(t *testing.T) time.Duration {
	t.Helper()
	var r syscall.Rusage
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &r))
	return time.Duration(r.Utime.Nano() + r.Stime.Nano())
}

func TestFormatTrialReleaseCompression(t *testing.T) {
	dir := os.Getenv("KC_TRIAL_PACKAGES")
	if os.Getenv("KC_FORMAT_TRIALS") != "1" || dir == "" {
		t.Skip("set KC_FORMAT_TRIALS=1 and KC_TRIAL_PACKAGES to the bootstrap archive directory")
	}
	const version = "v2.0.13"
	for _, arch := range []string{"amd64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			srv := httptest.NewServer(registry.New())
			defer srv.Close()
			host := strings.TrimPrefix(srv.URL, "http://")
			cfg := &deliveryregistry.Config{Registry: host, Scheme: "http"}
			p, err := publisher.NewOCIArtifactPublisher().Publish(publisher.PublishRequest{
				PackagePath: filepath.Join(dir, "kubeclipper-"+version+"-"+arch+".tar.gz"),
				Kind:        "bootstrap", Name: "kubeclipper", Version: version, Arch: arch,
				Registry: cfg.Registry, RegistryConfig: cfg, SourceRevision: "compression-trial",
			})
			require.NoError(t, err)
			require.Len(t, p.Contents, 3)
			img, err := crane.Pull(p.Transport.Ref, crane.Insecure, crane.WithPlatform(&v1.Platform{OS: "linux", Architecture: arch}))
			require.NoError(t, err)
			c := apis.ResolvedComponent{Kind: "bootstrap", Name: "kubeclipper", Version: version, Arch: arch, Transport: p.Transport, Contents: p.Contents}
			measureCompression(t, NewOCIArtifactFetcherWithConfig(false, cfg), img, c)
		})
	}
}

func measureCompression(t *testing.T, f *OCIArtifactFetcher, img v1.Image, c apis.ResolvedComponent) {
	t.Helper()
	m, err := img.Manifest()
	require.NoError(t, err)
	require.Len(t, m.Layers, len(c.Contents))
	var size int64
	for _, layer := range m.Layers {
		require.Equal(t, types.OCILayer, layer.MediaType)
		size += layer.Size
	}
	t.Setenv(downloader.CacheDirEnv, t.TempDir())
	cpu, start := trialCPU(t), time.Now()
	result, err := f.Fetch(t.Context(), &apis.ResolvedArtifactPlan{OS: "linux", Arch: c.Arch, Components: []apis.ResolvedComponent{c}})
	require.NoError(t, err)
	t.Logf("%s gzip bytes=%d cold_us=%d cold_cpu_us=%d", c.Arch, size,
		time.Since(start).Microseconds(), (trialCPU(t) - cpu).Microseconds())
	defer func() { require.NoError(t, result.Release()) }()
	for _, file := range c.Contents {
		got, err := os.ReadFile(result.Components[0].Files[file.Name])
		require.NoError(t, err)
		require.Equal(t, file.Digest, digest.FromBytes(got).String())
	}
}
