// Copyright 2026 KubeClipper Authors.
// Licensed under the Apache License, Version 2.0.

package releasemanifest

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/stretchr/testify/require"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/indexer"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/publisher"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/simple/downloader"
)

func TestFormatTrialHelm(t *testing.T) {
	if os.Getenv("KC_FORMAT_TRIALS") != "1" {
		t.Skip("set KC_FORMAT_TRIALS=1 with Helm 3 on PATH")
	}
	for _, version := range []string{"3.31.5", "3.31.5+build.7"} {
		t.Run(version, func(t *testing.T) {
			checkHelmRoundTrip(t, version)
		})
	}
}

func checkHelmRoundTrip(t *testing.T, version string) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(downloader.CacheDirEnv, t.TempDir())
	helm := func(args ...string) string {
		cmd := exec.CommandContext(t.Context(), "helm", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return string(out)
	}
	const chart = "tigera-operator"
	const repo = apis.ChartRepositoryPrefix + "/" + chart
	target := repo + ":" + strings.Replace(version, "+", "_", 1)
	for file, data := range map[string]string{
		"Chart.yaml":                       "apiVersion: v2\nname: " + chart + "\nversion: " + version + "\ndependencies:\n- name: helper\n  version: 1.0.0\n",
		"charts/helper/Chart.yaml":         "apiVersion: v2\nname: helper\nversion: 1.0.0\n",
		"charts/helper/templates/pod.yaml": "apiVersion: v1\nkind: Pod\nmetadata:\n  name: demo\nspec:\n  containers:\n  - name: demo\n    image: {{ .Values.global.image }}\n",
	} {
		path := filepath.Join(dir, chart, file)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		require.NoError(t, os.WriteFile(path, []byte(data), 0600))
	}
	helm("package", chart)
	source := httptest.NewServer(quietRegistry())
	defer source.Close()
	host := strings.TrimPrefix(source.URL, "http://")
	req := publisher.HelmChartPublishRequest{
		ChartPath: filepath.Join(dir, chart+"-"+version+".tgz"), Name: chart, Registry: host,
		RepositoryPrefix: apis.ChartRepositoryPrefix, RegistryConfig: &registry.Config{Registry: host, Scheme: "http"},
	}
	published, err := publisher.PublishHelmChart(req)
	require.NoError(t, err)
	require.Equal(t, host+"/"+repo, published.Ref)
	require.Equal(t, version, published.Version)
	render := func(path string) string {
		return helm("template", "offline", path, "--set", "global.image=mirror.local/project/demo:1")
	}
	before := render(req.ChartPath)
	require.Contains(t, before, "image: mirror.local/project/demo:1")
	meta := req
	meta.Name = "other"
	_, err = publisher.PublishHelmChart(meta)
	require.Error(t, err)
	require.Contains(t, err.Error(), "does not match")
	desc, err := crane.Head(host+"/"+target, crane.Insecure)
	require.NoError(t, err)
	require.Equal(t, published.Digest, desc.Digest.String())

	m, opts, stop := bundleSourceFixture(t)
	img, err := crane.Pull(published.Ref+"@"+published.Digest, crane.Insecure)
	require.NoError(t, err)
	ref := OfficialSourcePrefix + "/" + target
	require.NoError(t, crane.Push(img, ref, opts...))
	source.Close()
	m.Artifacts = append(m.Artifacts, Artifact{Type: ArtifactTypeChart, Source: ref, Target: target,
		Digest: published.Digest, Component: Component{Kind: "cni", Name: "calico", Version: version}})
	m.Metadata.LockRequired = true
	lock, err := m.Qualify(opts)
	require.NoError(t, err)
	data, err := json.Marshal(lock)
	require.NoError(t, err)
	require.NoError(t, m.BindLock(data))
	files, err := Export(t.Context(), m, ExportOptions{Output: t.TempDir(), SourceOptions: opts})
	require.NoError(t, err)
	stop()
	b, err := OpenBundle(t.Context(), files.Bundle)
	require.NoError(t, err)
	defer b.Close()
	mirror := httptest.NewServer(quietRegistry())
	defer mirror.Close()
	prefix := strings.TrimPrefix(mirror.URL, "http://") + "/offline"
	cfg := &registry.Config{Registry: prefix, Scheme: "http"}
	_, err = Sync(t.Context(), b.Manifest, &SyncOptions{Registry: prefix, Config: cfg, Bundle: b,
		SourceOptions: []crane.Option{crane.WithTransport(forbiddenSourceTransport{t})}})
	require.NoError(t, err)
	remapped, err := b.Manifest.WithRegistry(prefix)
	require.NoError(t, err)
	locked, err := remapped.LockedInventory(t.Context(), cfg, "", []string{repo})
	require.NoError(t, err)
	discovered, err := indexer.NewRegistryPackageInventoryIndexerWithConfig(cfg).IndexRepositories(t.Context(), prefix, []string{repo})
	require.NoError(t, err)
	for _, inv := range []*apis.PackageInventory{locked, discovered} {
		require.Len(t, inv.Spec.Packages, 2)
		var arches []string
		for _, entry := range inv.Spec.Packages {
			arches = append(arches, entry.Arch)
			require.Equal(t, version, entry.Version)
			require.Equal(t, prefix+"/"+target, entry.Transport.Ref)
			require.Equal(t, published.Digest, entry.Transport.Digest)
			require.Equal(t, apis.TransportHelmOCI, entry.Contents[0].Transport.Type)
		}
		require.ElementsMatch(t, []string{ArchAMD64, ArchARM64}, arches)
	}
	dest := t.TempDir()
	helm("pull", "oci://"+prefix+"/"+repo, "--version", version, "--plain-http", "--destination", dest)
	path := filepath.Join(dest, filepath.Base(req.ChartPath))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	want, err := os.ReadFile(req.ChartPath)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, before, render(path))
}
