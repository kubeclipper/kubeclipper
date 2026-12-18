// Copyright 2026 KubeClipper Authors.
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/fetcher"
	deliveryregistry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
	"github.com/kubeclipper/kubeclipper/pkg/simple/downloader"
)

// The qualification runner invokes this binary in a fresh loopback-only namespace.
func TestOfflineReleaseRestore(t *testing.T) {
	dir := os.Getenv("KC_TEST_OFFLINE_DIR")
	if dir == "" {
		t.Skip("requires trusted release bundles and an isolated network namespace")
	}
	lock, cli := os.Getenv("KC_TEST_RELEASE_LOCK"), os.Getenv("KC_TEST_KCCTL")
	require.NotEmpty(t, lock)
	require.NotEmpty(t, cli)
	t.Setenv(downloader.CacheDirEnv, t.TempDir())
	archive := func(pattern string) string {
		paths, err := filepath.Glob(filepath.Join(dir, pattern))
		require.NoError(t, err)
		require.Len(t, paths, 1)
		return paths[0]
	}
	o := RegistryOptions{BundlePath: archive("registry-*.tar.gz"), Arch: runtime.GOARCH, lockPath: lock}
	binary, cleanup, err := o.obtainRegistryBinary()
	require.NoError(t, err)
	defer cleanup()
	require.Equal(t, "registry", filepath.Base(binary))
	require.NoError(t, os.Chmod(binary, 0700))
	const addr = "127.0.0.1:5000"
	path := filepath.Join(t.TempDir(), "registry.yaml")
	config := fmt.Sprintf("version: 0.1\nstorage:\n  filesystem:\n    rootdirectory: %s\nhttp:\n  addr: %s\n", t.TempDir(), addr)
	require.NoError(t, os.WriteFile(path, []byte(config), 0600))
	server := exec.CommandContext(t.Context(), binary, "serve", path)
	server.Stderr = os.Stderr
	require.NoError(t, server.Start())
	defer func() {
		_ = server.Process.Kill()
		_ = server.Wait()
	}()
	require.Eventually(t, func() bool {
		resp, err := http.Get("http://" + addr + "/v2/")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 30*time.Second, 250*time.Millisecond)

	const target = addr + "/kc"
	release := archive("kubeclipper-offline-*.tar.gz")
	for _, args := range [][]string{{"registry", "import"}, {"registry", "verify", "--deep"}} {
		args = append(args, "--bundle", release, "--release-lock", lock, "--target", target, "--target-scheme", "http", "--arch", "all")
		cmd := exec.CommandContext(t.Context(), cli, args...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		require.NoError(t, cmd.Run())
	}
	m, err := releasemanifest.BootstrapManifest(t.Context(), "", target, lock)
	require.NoError(t, err)
	cfg := &deliveryregistry.Config{Registry: target, Scheme: "http"}
	inv, err := m.LockedInventory(t.Context(), cfg, "", []string{apis.PackageRepository("bootstrap", "kubeclipper")})
	require.NoError(t, err)
	require.Len(t, inv.Spec.Packages, 2)
	for _, p := range inv.Spec.Packages {
		c := apis.ResolvedComponent{Kind: p.Kind, Name: p.Name, Version: p.Version, Transport: p.Transport}
		for _, file := range p.Contents {
			if file.Name == "kubeclipper-agent" {
				c.Contents = append(c.Contents, file)
			}
		}
		require.Len(t, c.Contents, 1)
		result, err := fetcher.NewOCIArtifactFetcherWithConfig(false, cfg).Fetch(t.Context(), &apis.ResolvedArtifactPlan{
			OS: p.OS, Arch: p.Arch, Components: []apis.ResolvedComponent{c},
		})
		require.NoError(t, err)
		require.FileExists(t, result.Components[0].Files["kubeclipper-agent"])
		require.NoError(t, result.Release())
	}
}
