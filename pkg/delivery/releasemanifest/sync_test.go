/*
 * Copyright 2026 KubeClipper Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 */

package releasemanifest

import (
	"archive/tar"
	"bytes"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	registryserver "github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/stretchr/testify/require"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/packageimage/imagetest"
	registryconfig "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
)

type rewriteTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func TestSyncRejectsNilInputs(t *testing.T) {
	if _, err := Sync(t.Context(), nil, &SyncOptions{}); err == nil || !strings.Contains(err.Error(), "manifest is required") {
		t.Fatalf("Sync(nil manifest) error = %v", err)
	}
	if _, err := Sync(t.Context(), &Manifest{}, nil); err == nil || !strings.Contains(err.Error(), "options are required") {
		t.Fatalf("Sync(nil options) error = %v", err)
	}
}

func (t rewriteTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	clone := request.Clone(request.Context())
	clone.URL.Scheme = t.target.Scheme
	clone.URL.Host = t.target.Host
	clone.Host = t.target.Host
	return t.base.RoundTrip(clone)
}

func TestSyncMultiArchAuthenticatedTarget(t *testing.T) { //nolint:gocyclo,funlen // One Registry fixture verifies the complete copy lifecycle.
	sourceServer := httptest.NewTLSServer(registryserver.New())
	defer sourceServer.Close()
	sourceURL, err := url.Parse(sourceServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	sourceTransport := rewriteTransport{target: sourceURL, base: sourceServer.Client().Transport}
	sourceOptions := []crane.Option{crane.WithAuth(authn.Anonymous), crane.WithTransport(sourceTransport)}

	amd64 := imagetest.Bootstrap(t, "kubeclipper", "v2.0.0", "amd64", "release-revision", []byte("amd64"))
	arm64 := imagetest.Bootstrap(t, "kubeclipper", "v2.0.0", "arm64", "release-revision", []byte("arm64"))
	amd64Digest, err := amd64.Digest()
	if err != nil {
		t.Fatal(err)
	}
	arm64Digest, err := arm64.Digest()
	if err != nil {
		t.Fatal(err)
	}
	index := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{Add: amd64, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}}},
		mutate.IndexAddendum{Add: arm64, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "arm64"}}},
	)
	indexDigest, err := index.Digest()
	if err != nil {
		t.Fatal(err)
	}
	source := OfficialSourcePrefix + "/package-kubeclipper:v2.0.0"
	sourceRef, err := name.ParseReference(source)
	if err != nil {
		t.Fatal(err)
	}
	if err = remote.WriteIndex(sourceRef, index, remote.WithAuth(authn.Anonymous), remote.WithTransport(sourceTransport)); err != nil {
		t.Fatalf("publish source index: %v", err)
	}
	runtimeSource := OfficialSourcePrefix + "/pause:3.10"
	runtimeRef, err := name.ParseReference(runtimeSource)
	if err != nil {
		t.Fatal(err)
	}
	if err = remote.WriteIndex(runtimeRef, index, remote.WithAuth(authn.Anonymous), remote.WithTransport(sourceTransport)); err != nil {
		t.Fatalf("publish runtime source index: %v", err)
	}

	targetHandler := registryserver.New()
	targetServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		username, password, ok := r.BasicAuth()
		if !ok || username != "robot" || password != "secret" {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		targetHandler.ServeHTTP(w, r)
	}))
	defer targetServer.Close()
	targetRegistry := strings.TrimPrefix(targetServer.URL, "https://") + "/project"
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: targetServer.Certificate().Raw})
	config := &registryconfig.Config{Registry: targetRegistry, Scheme: registryconfig.SchemeHTTPS, Username: "robot", Password: "secret", CA: string(ca)}

	manifest := &Manifest{
		APIVersion: APIVersion,
		Kind:       Kind,
		Metadata:   Metadata{Name: "kubeclipper-resources", Version: "v2.0.0", SourceRevision: "release-revision"},
		Registry:   OfficialSourcePrefix,
		Artifacts: []Artifact{{
			Type: "package-image", Component: Component{Kind: "bootstrap", Name: "kubeclipper", Version: "v2.0.0"},
			Target:    "package-kubeclipper:v2.0.0",
			Platforms: []string{"linux/amd64", "linux/arm64"}, SourceRevision: "release-revision",
		}, {
			Type: "runtime-image", Component: Component{Kind: "k8s", Name: "k8s", Version: "v1.36.1"},
			Target: "pause:3.10", Platforms: []string{PlatformAMD64, PlatformARM64},
		}},
	}

	for _, test := range []struct {
		name       string
		arch       string
		wantDigest string
	}{
		{name: "all", arch: "all", wantDigest: indexDigest.String()},
		{name: "amd64", arch: "amd64", wantDigest: amd64Digest.String()},
		{name: "arm64", arch: "arm64", wantDigest: arm64Digest.String()},
	} {
		t.Run(test.name, func(t *testing.T) {
			artifact := manifest.Artifacts[0]
			targetRegistry := targetRegistry + "/" + test.arch
			cfg := *config
			cfg.Registry = targetRegistry
			config := &cfg
			var output bytes.Buffer
			result, syncErr := Sync(t.Context(), manifest, &SyncOptions{
				Registry: targetRegistry, Arch: test.arch, Config: config, Out: &output, SourceOptions: sourceOptions,
			})
			if syncErr != nil {
				t.Fatalf("Sync() error = %v", syncErr)
			}
			if result.Copied != 2 || !strings.Contains(output.String(), "copy:") {
				t.Fatalf("Sync() result=%+v output=%q", result, output.String())
			}
			destinationOptions, optionErr := config.CraneOptions(t.Context())
			if optionErr != nil {
				t.Fatal(optionErr)
			}
			got, headErr := crane.Head(targetRegistry+"/"+artifact.Target, destinationOptions...)
			if headErr != nil || got.Digest.String() != test.wantDigest {
				t.Fatalf("target digest=%v err=%v, want %s", got, headErr, test.wantDigest)
			}
			runtimeGot, runtimeHeadErr := crane.Head(targetRegistry+"/"+manifest.Artifacts[1].Target, destinationOptions...)
			if runtimeHeadErr != nil || runtimeGot.Digest.String() != test.wantDigest {
				t.Fatalf("runtime target digest=%v err=%v, want %s", runtimeGot, runtimeHeadErr, test.wantDigest)
			}
			result, syncErr = Sync(t.Context(), manifest, &SyncOptions{
				Registry: targetRegistry, Arch: test.arch, Config: config, SourceOptions: sourceOptions,
			})
			if syncErr != nil || result.Skipped != 2 {
				t.Fatalf("second Sync() result=%+v error=%v", result, syncErr)
			}
		})
	}

	conflictManifest := *manifest
	conflictArtifact := manifest.Artifacts[0]
	conflictManifest.Artifacts = []Artifact{conflictArtifact}
	destinationOptions, optionErr := config.CraneOptions(t.Context())
	if optionErr != nil {
		t.Fatal(optionErr)
	}
	if err = crane.Push(empty.Image, targetRegistry+"/"+conflictArtifact.Target, destinationOptions...); err != nil {
		t.Fatalf("push conflict image: %v", err)
	}
	result, err := Sync(t.Context(), &conflictManifest, &SyncOptions{
		Registry: targetRegistry, Arch: "all", Config: config, SourceOptions: sourceOptions,
	})
	if err != nil || result.Copied != 1 {
		t.Fatalf("Sync() replace result=%+v err=%v", result, err)
	}
	got, err := crane.Digest(targetRegistry+"/"+conflictArtifact.Target, destinationOptions...)
	if err != nil || got != indexDigest.String() {
		t.Fatalf("updated digest=%s want=%s err=%v", got, indexDigest, err)
	}

	badConfig := &registryconfig.Config{Registry: targetRegistry, Scheme: registryconfig.SchemeHTTPS, Username: "robot", Password: "wrong", CA: string(ca)}
	if _, err = Sync(t.Context(), &conflictManifest, &SyncOptions{
		Registry: targetRegistry, Arch: "all", Config: badConfig, SourceOptions: sourceOptions,
	}); err == nil || !strings.Contains(err.Error(), "401 Unauthorized") {
		t.Fatalf("Sync() authentication error = %v", err)
	}
}

func TestChartRejectsImageIndex(t *testing.T) {
	m, opts, stop := bundleSourceFixture(t)
	defer stop()
	const target = "charts/example:1.0.0"
	require.NoError(t, crane.Copy(m.Registry+"/pause:3.10", m.Registry+"/"+target, opts...))
	m.Artifacts = append(m.Artifacts, Artifact{Type: ArtifactTypeChart, Target: target,
		Component: Component{Kind: "addon", Name: "example", Version: "1.0.0"}})
	server := httptest.NewServer(quietRegistry())
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	cfg := &registryconfig.Config{Registry: host, Scheme: "http"}
	for _, arch := range []string{ArchAll, ArchAMD64} {
		result, err := Sync(t.Context(), m, &SyncOptions{Registry: host, Config: cfg, Arch: arch, SourceOptions: opts})
		require.Error(t, err)
		require.Contains(t, err.Error(), "platform-independent manifest")
		require.Zero(t, result.Copied)
	}
	_, err := Export(t.Context(), m, ExportOptions{Output: t.TempDir(), SourceOptions: opts})
	require.Error(t, err)
	require.Contains(t, err.Error(), "platform-independent manifest")
	m.Artifacts[len(m.Artifacts)-1].Platforms = []string{PlatformAMD64}
	err = m.Validate()
	require.Error(t, err)
	require.Contains(t, err.Error(), "helm-chart")
}

func TestTagSourcesRejectWrongOrMissingPlatforms(t *testing.T) {
	for _, artifactType := range []string{ArtifactTypePackage, ArtifactTypeRuntime} {
		t.Run(artifactType, func(t *testing.T) {
			config, err := empty.Image.ConfigFile()
			require.NoError(t, err)
			config.OS, config.Architecture = "linux", "amd64"
			config.Config.Labels = map[string]string{
				"org.opencontainers.image.title":   "bootstrap/kubeclipper",
				"org.opencontainers.image.version": "v2.0.11",
			}
			image, err := mutate.ConfigFile(empty.Image, config)
			require.NoError(t, err)
			if artifactType == ArtifactTypePackage {
				image = imagetest.Bootstrap(t, "kubeclipper", "v2.0.11", "amd64", "", []byte("payload"))
			}
			source := &artifactSource{Descriptor: v1.Descriptor{MediaType: types.DockerManifestSchema2}, image: image}
			artifact := Artifact{Type: artifactType,
				Component: Component{Kind: "bootstrap", Name: "kubeclipper", Version: "v2.0.11"},
				Platforms: []string{PlatformARM64}}
			_, _, err = validateSource(source, artifact, ArchARM64)
			require.Error(t, err)
			require.Contains(t, err.Error(), "platform mismatch")
			index := mutate.AppendManifests(empty.Index, mutate.IndexAddendum{Add: image,
				Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: ArchARM64}}})
			indexed := &artifactSource{Descriptor: v1.Descriptor{MediaType: types.OCIImageIndex}, index: index}
			_, _, err = validateSource(indexed, artifact, ArchARM64)
			require.Error(t, err)
			require.Contains(t, err.Error(), "platform mismatch")
			artifact.Platforms = []string{PlatformAMD64, PlatformARM64}
			_, _, err = validateSource(source, artifact, ArchAll)
			require.Error(t, err)
		})
	}
}

func TestTagPackageRejectsLegacyPlatformInPayload(t *testing.T) {
	var payload bytes.Buffer
	tw := tar.NewWriter(&payload)
	body := []byte(`{"platform":{"os":"linux","arch":"arm64"}}`)
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "opt/kubeclipper/resource/kc-package-manifest.json", Mode: 0600, Size: int64(len(body)),
	}))
	_, err := tw.Write(body)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(payload.Bytes())), nil })
	require.NoError(t, err)
	image, err := mutate.AppendLayers(empty.Image, layer)
	require.NoError(t, err)
	image, err = mutate.Config(image, v1.Config{Labels: map[string]string{
		"org.opencontainers.image.title": "bootstrap/kubeclipper", "org.opencontainers.image.version": "v2.0.11",
	}})
	require.NoError(t, err)
	source := &artifactSource{Descriptor: v1.Descriptor{MediaType: types.DockerManifestSchema2}, image: image}
	artifact := Artifact{Type: ArtifactTypePackage,
		Component: Component{Kind: "bootstrap", Name: "kubeclipper", Version: "v2.0.11"},
		Platforms: []string{PlatformAMD64, PlatformARM64}}
	_, _, err = validateSource(source, artifact, ArchARM64)
	require.Error(t, err)
}
