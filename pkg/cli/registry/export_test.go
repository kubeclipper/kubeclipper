/*
 * Copyright 2026 KubeClipper Authors.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *     http://www.apache.org/licenses/LICENSE-2.0
 */

package registry

import (
	"context"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	imagename "github.com/google/go-containerregistry/pkg/name"
	registryserver "github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/packageimage/imagetest"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/source"
)

func publishRouteFixture(t *testing.T, src string) (manifestPath, version string) {
	t.Helper()
	m := &releasemanifest.Manifest{
		APIVersion: releasemanifest.APIVersion, Kind: releasemanifest.Kind,
		Metadata: releasemanifest.Metadata{Name: "routes", Version: "v2.0.13"},
		Registry: src,
	}
	for _, name := range []string{"kubeclipper", "registry"} {
		target := apis.PackageRepository("bootstrap", name) + ":" + m.Metadata.Version
		a := releasemanifest.Artifact{Type: releasemanifest.ArtifactTypePackage, Target: target,
			Component: releasemanifest.Component{Kind: "bootstrap", Name: name, Version: m.Metadata.Version}}
		index := mutate.IndexMediaType(empty.Index, types.OCIImageIndex)
		for _, arch := range []string{"amd64", "arm64"} {
			image := imagetest.Bootstrap(t, name, m.Metadata.Version, arch, "test", []byte(name+"-"+arch))
			index = mutate.AppendManifests(index, mutate.IndexAddendum{Add: image,
				Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: arch}}})
			a.Platforms = append(a.Platforms, "linux/"+arch)
		}
		ref, err := imagename.ParseReference(a.Destination(src, ""), imagename.Insecure)
		require.NoError(t, err)
		require.NoError(t, remote.WriteIndex(ref, index))
		m.Artifacts = append(m.Artifacts, a)
	}
	data, err := yaml.Marshal(m)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "manifest.yaml")
	require.NoError(t, os.WriteFile(path, data, 0600))
	return path, m.Metadata.Version
}

func checkRegistryBootstrap(t *testing.T, bootstrap string) {
	t.Helper()
	for _, arch := range []string{"amd64", "arm64"} {
		o := &RegistryOptions{BundlePath: bootstrap, Arch: arch}
		path, cleanup, err := o.obtainRegistryBinary()
		require.NoError(t, err)
		require.Equal(t, "registry", filepath.Base(path))
		got, err := os.ReadFile(path)
		cleanup()
		require.NoError(t, err)
		require.Equal(t, "registry-"+arch, string(got))
	}
}

func TestRegistryRoutes(t *testing.T) {
	t.Setenv("KCZONE", "cn")
	t.Setenv("KC_DOWNLOAD_URL", "invalid")
	start := func() (string, func()) {
		server := httptest.NewServer(registryserver.New())
		t.Cleanup(server.Close)
		return strings.TrimPrefix(server.URL, "http://") + "/kc", server.Close
	}
	var output strings.Builder
	run := func(args ...string) error {
		output.Reset()
		cmd := NewCmdRegistry(options.IOStreams{Out: &output, ErrOut: io.Discard})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs(args)
		return cmd.Execute()
	}
	src, stopSource := start()
	manifest, version := publishRouteFixture(t, src)
	export := func(source string) string {
		dir := t.TempDir()
		require.NoError(t, run("export", "--manifest", manifest, "--output", dir,
			"--package-registry", source, "--source-scheme", "http"))
		return dir
	}
	direct := export(src)
	local, stopLocal := start()
	require.NoError(t, run("sync", "--manifest", manifest,
		"--package-registry", src, "--source-scheme", "http", "--target", local, "--target-scheme", "http"))
	stopSource()
	mirrored := export(local)
	stopLocal()
	for _, dir := range []string{direct, mirrored} {
		bootstrap := filepath.Join(dir, "registry-"+version+".tar.gz")
		bundle := filepath.Join(dir, "kubeclipper-offline-"+version+".tar.gz")
		checkRegistryBootstrap(t, bootstrap)
		dst, stop := start()
		err := run("import", "--target", dst)
		require.Error(t, err)
		require.Contains(t, err.Error(), "registry sync")
		require.Error(t, run("sync", "--bundle", bundle, "--target", dst))
		require.Error(t, run("import", "--manifest", manifest, "--target", dst))
		err = run("import", "--bundle", bootstrap, "--target", dst)
		require.Error(t, err)
		require.Contains(t, err.Error(), "bootstrap")
		args := []string{"--bundle", bundle, "--target", dst, "--target-scheme", "http"}
		require.NoError(t, run(append([]string{"import", "--dry-run"}, args...)...))
		require.Contains(t, output.String(), "would copy bundle:package-kubeclipper:"+version+" -> "+dst+"/package-kubeclipper:"+version)
		require.NotContains(t, output.String(), src)
		require.NoError(t, run(append([]string{"import"}, args...)...))
		require.NoError(t, run(append([]string{"import"}, args...)...))
		require.NoError(t, run(append([]string{"verify", "--deep"}, args...)...))
		stop()
	}
}

func TestInvalidRuntimeSourceRejectedBeforeAccess(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.NotFound(w, r)
	}))
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	for _, args := range [][]string{
		{"sync", "--dry-run", "--target", host + "/mirror"},
		{"sync", "--target", host + "/mirror"},
		{"export", "--output", t.TempDir()},
	} {
		var output strings.Builder
		cmd := NewCmdRegistry(options.IOStreams{Out: &output, ErrOut: io.Discard})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs(append(args, "--package-registry", host+"/kc", "--source-scheme", "http",
			"--image-registry", host+"/bad path"))
		err := cmd.Execute()
		require.Error(t, err, args)
		require.Contains(t, err.Error(), "--image-registry")
		require.Contains(t, err.Error(), "bad path")
		require.Empty(t, output.String())
		require.Zero(t, requests.Load())
	}
}

func TestSourceSelectionAndPrivateCA(t *testing.T) {
	o := &ImportOptions{ManifestPath: filepath.Join(t.TempDir(), "manifest.yaml")}
	require.NoError(t, os.WriteFile(o.ManifestPath, []byte(importTestManifest), 0600))
	for zone, prefix := range map[string]string{"cn": source.CNPackageRegistry, "global": source.GlobalPackageRegistry} {
		t.Setenv("KCZONE", zone)
		m, err := o.loadSource()
		require.NoError(t, err)
		require.Equal(t, prefix, m.Registry)
		require.Equal(t, prefix+"/"+m.Artifacts[0].Target, m.Artifacts[0].Destination(m.Registry, ""))
	}
	srv := httptest.NewTLSServer(registryserver.New())
	defer srv.Close()
	o.PackageRegistry = strings.TrimPrefix(srv.URL, "https://") + "/kc"
	o.SourceFiles.CAFile = filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(o.SourceFiles.CAFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0600))
	m, err := o.loadSource()
	require.NoError(t, err)
	opts, err := o.sourceCraneOptions(t.Context(), m)
	require.NoError(t, err)
	ref := m.Artifacts[0].Destination(m.Registry, "")
	require.Equal(t, o.PackageRegistry+"/"+m.Artifacts[0].Target, ref)
	require.NoError(t, crane.Push(empty.Image, ref, opts...))
	_, err = crane.Head(ref, opts...)
	require.NoError(t, err)
	o.SourceUser, o.SourcePassword = "robot", "test"
	o.ImageRegistry = "different.example.com/runtime"
	_, err = o.sourceCraneOptions(t.Context(), m)
	require.Error(t, err)
}

func TestRegistryExportDirectoryAndCredentials(t *testing.T) {
	for _, cmd := range []*cobra.Command{
		NewCmdRegistryExport(NewRegistryOptions(options.IOStreams{})),
		NewCmdRegistrySync(NewRegistryOptions(options.IOStreams{})),
	} {
		require.NotNil(t, cmd.Flags().Lookup("source-password"))
		require.NotNil(t, cmd.Flags().Lookup("package-registry"))
		require.Nil(t, cmd.Flags().Lookup("source-password-file"))
	}
	cmd := NewCmdRegistryExport(NewRegistryOptions(options.IOStreams{}))
	output, err := cmd.Flags().GetString("output")
	require.NoError(t, err)
	require.Equal(t, "./offline", output)
}

func TestSourceRegistryInlinePassword(t *testing.T) {
	const username, password = "source-user", "literal/token with spaces"
	manifest, err := empty.Image.RawManifest()
	require.NoError(t, err)
	mediaType, err := empty.Image.MediaType()
	require.NoError(t, err)
	var authenticated atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != username || pass != password {
			w.Header().Set("WWW-Authenticate", `Basic realm="source-registry"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		authenticated.Store(true)
		if r.URL.Path == "/v2/" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", string(mediaType))
		if _, writeErr := w.Write(manifest); writeErr != nil {
			t.Error(writeErr)
		}
	}))
	defer server.Close()
	opts, err := sourceRegistryOptions(t.Context(), username, password)
	require.NoError(t, err)
	_, err = crane.Get(strings.TrimPrefix(server.URL, "http://")+"/image:latest", opts...)
	require.NoError(t, err)
	require.True(t, authenticated.Load())
}

func TestSourceRegistryCredentialsMustBePaired(t *testing.T) {
	_, err := sourceRegistryOptions(context.Background(), "user", "")
	require.Error(t, err)
	_, err = sourceRegistryOptions(context.Background(), "", "password")
	require.Error(t, err)
	_, err = sourceRegistryOptions(context.Background(), "", "")
	require.NoError(t, err)
}
