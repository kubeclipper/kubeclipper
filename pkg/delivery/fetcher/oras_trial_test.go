// Copyright 2026 KubeClipper Authors.
// Licensed under the Apache License, Version 2.0.

package fetcher

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/opencontainers/go-digest"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	deliveryregistry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/simple/downloader"
)

func TestFormatTrialORAS(t *testing.T) {
	if os.Getenv("KC_FORMAT_TRIALS") != "1" {
		t.Skip("set KC_FORMAT_TRIALS=1 with ORAS on PATH")
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(downloader.CacheDirEnv, t.TempDir())
	srv := httptest.NewServer(registry.New())
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	repo := host + "/trial/bootstrap"
	oras := func(args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "oras", append(args, "--plain-http")...)
		cmd.Dir = dir
		data, err := cmd.Output()
		if exit, ok := err.(*exec.ExitError); ok {
			t.Fatalf("oras %v: %s", args, exit.Stderr)
		}
		require.NoError(t, err)
		return data
	}
	const artifact = "application/vnd.kubeclipper.bootstrap.v1"
	const config = "application/vnd.kubeclipper.bootstrap.config.v1+json"
	const layer = "application/octet-stream"
	files := []string{"kubeclipper-agent", "kubeclipper-server"}
	idx := oci.Index{MediaType: oci.MediaTypeImageIndex}
	idx.SchemaVersion = 2
	for _, arch := range []string{"amd64", "arm64"} {
		cfg := []byte(fmt.Sprintf(`{"os":"linux","architecture":%q}`, arch))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), cfg, 0600))
		for _, file := range files {
			require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte(file+"-"+arch), 0600))
		}
		ref := repo + ":" + arch
		oras("push", "--image-spec", "v1.1", "--artifact-type", artifact, "--config", "config.json:"+config, ref, files[0]+":"+layer, files[1]+":"+layer)
		raw := oras("manifest", "fetch", ref)
		var m oci.Manifest
		require.NoError(t, json.Unmarshal(raw, &m))
		require.Equal(t, artifact, m.ArtifactType)
		require.Equal(t, config, m.Config.MediaType)
		require.Equal(t, digest.FromBytes(cfg), m.Config.Digest)
		require.Len(t, m.Layers, 2)
		for i, desc := range m.Layers {
			require.Equal(t, layer, desc.MediaType)
			require.Equal(t, files[i], desc.Annotations[oci.AnnotationTitle])
		}
		idx.Manifests = append(idx.Manifests, oci.Descriptor{Digest: digest.FromBytes(raw), Size: int64(len(raw)), MediaType: m.MediaType,
			Platform: &oci.Platform{OS: "linux", Architecture: arch}})
	}
	data, err := json.Marshal(idx)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "index.json"), data, 0600))
	oras("manifest", "push", repo+":all", "index.json")
	f := NewOCIArtifactFetcherWithConfig(false, &deliveryregistry.Config{Registry: host, Scheme: "http"})
	for _, desc := range idx.Manifests {
		arch := desc.Platform.Architecture
		out := t.TempDir()
		oras("pull", "--platform", "linux/"+arch, "--output", out, repo+":all")
		for _, file := range files {
			got, err := os.ReadFile(filepath.Join(out, file))
			require.NoError(t, err)
			require.Equal(t, file+"-"+arch, string(got))
		}
		c := apis.ResolvedComponent{Kind: "bootstrap", Name: "kubeclipper", Version: "vtest",
			Transport: apis.TransportRef{Type: apis.TransportOCI, Ref: repo, Digest: desc.Digest.String()},
			Contents:  []apis.ArtifactContent{{Name: files[0], File: files[0], Digest: digest.FromBytes([]byte(files[0] + "-" + arch)).String()}}}
		_, err = f.Fetch(t.Context(), &apis.ResolvedArtifactPlan{OS: "linux", Arch: arch, Components: []apis.ResolvedComponent{c}})
		require.Error(t, err)
		require.Contains(t, err.Error(), "want one rootfs layer")
		t.Logf("%s: ORAS extracted both named files; snapshot reader: %v", arch, err)
	}
}
