/*
 *
 *  * Copyright 2024 KubeClipper Authors.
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

package fetcher

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	containerv1 "github.com/google/go-containerregistry/pkg/v1"

	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/packageimage/imagetest"
	"github.com/kubeclipper/kubeclipper/pkg/simple/downloader"
)

func TestMain(m *testing.M) {
	if os.Getenv("KC_INGEST_CHILD") == "1" || os.Getenv("KC_SNAPSHOT_CHILD") != "" {
		os.Exit(m.Run())
	}
	cacheDir, err := os.MkdirTemp("", "kubeclipper-fetcher-test-")
	if err != nil {
		panic(err)
	}
	if err = os.Setenv(downloader.CacheDirEnv, cacheDir); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(cacheDir)
	os.Exit(code)
}

func TestOCIReference(t *testing.T) {
	t.Setenv(downloader.CacheDirEnv, t.TempDir())
	for _, tt := range []struct {
		name      string
		transport deliveryapis.TransportRef
		want      string
		wantErr   bool
	}{
		{name: "empty", transport: deliveryapis.TransportRef{}, wantErr: true},
		{name: "tag only", transport: deliveryapis.TransportRef{Ref: "registry.local/kc/pkg:v1"}, wantErr: true},
		{name: "tag and digest", transport: deliveryapis.TransportRef{Ref: "registry.local/kc/pkg:v1", Digest: "sha256:abc"}, want: "registry.local/kc/pkg:v1@sha256:abc"},
		{name: "already pinned matching digest", transport: deliveryapis.TransportRef{Ref: "registry.local/kc/pkg@sha256:abc", Digest: "sha256:abc"}, want: "registry.local/kc/pkg@sha256:abc"},
		{name: "already pinned mismatched digest", transport: deliveryapis.TransportRef{Ref: "registry.local/kc/pkg@sha256:abc", Digest: "sha256:def"}, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ociReference(tt.transport)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ociReference() error = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("ociReference() error: %+v", err)
			}
			if got != tt.want {
				t.Fatalf("ociReference() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestOCIArtifactFetcherRejectsTagOnlyReference(t *testing.T) {
	t.Setenv(downloader.CacheDirEnv, t.TempDir())
	fetcher := NewOCIArtifactFetcher(false)
	_, err := fetcher.Fetch(context.Background(), &deliveryapis.ResolvedArtifactPlan{
		KubernetesVersion: "v1.36.0",
		OS:                deliveryapis.DefaultPackageOS,
		Arch:              "amd64",
		Components: []deliveryapis.ResolvedComponent{{
			Kind:    "cni",
			Name:    "calico",
			Version: "v3.31.5",
			Transport: deliveryapis.TransportRef{
				Type: deliveryapis.TransportOCI,
				Ref:  "registry.local:5000/package-v2-calico:v3.31.5",
			},
			Contents: []deliveryapis.ArtifactContent{{Name: deliveryapis.ContentCharts}},
		}},
	})
	if err == nil {
		t.Fatalf("Fetch() error = nil, want digest required error")
	}
}

func TestOCIArtifactFetcherRejectsMismatchedPinnedReference(t *testing.T) {
	t.Setenv(downloader.CacheDirEnv, t.TempDir())
	fetcher := NewOCIArtifactFetcher(false)
	fetcher.PullImage = func(ref string) (containerv1.Image, error) {
		t.Fatalf("PullImage() should not be called for mismatched pinned reference")
		return nil, nil
	}
	_, err := fetcher.Fetch(context.Background(), &deliveryapis.ResolvedArtifactPlan{
		KubernetesVersion: "v1.36.0",
		OS:                deliveryapis.DefaultPackageOS,
		Arch:              "amd64",
		Components: []deliveryapis.ResolvedComponent{{
			Kind:    "cni",
			Name:    "calico",
			Version: "v3.31.5",
			Transport: deliveryapis.TransportRef{
				Type:   deliveryapis.TransportOCI,
				Ref:    "registry.local:5000/package-v2-calico:v3.31.5@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				Digest: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			},
			Contents: []deliveryapis.ArtifactContent{{Name: deliveryapis.ContentCharts}},
		}},
	})
	if err == nil {
		t.Fatalf("Fetch() error = nil, want mismatched digest error")
	}
}

func TestContentFile(t *testing.T) {
	t.Setenv(downloader.CacheDirEnv, t.TempDir())
	for _, tt := range []struct {
		content deliveryapis.ArtifactContent
		want    string
	}{
		{content: deliveryapis.ArtifactContent{Name: deliveryapis.ContentConfigs}, want: downloader.ConfigFilename},
		{content: deliveryapis.ArtifactContent{Name: deliveryapis.ContentCharts}, want: downloader.ChartFilename},
		{content: deliveryapis.ArtifactContent{Name: "descriptor", File: "descriptor.json"}, want: "descriptor.json"},
	} {
		if got := contentFile(tt.content); got != tt.want {
			t.Fatalf("contentFile(%+v) = %q, want %q", tt.content, got, tt.want)
		}
	}
}

func TestOCIArtifactFetcherDryRun(t *testing.T) {
	t.Setenv(downloader.CacheDirEnv, t.TempDir())
	fetcher := NewOCIArtifactFetcher(true)
	result, err := fetcher.Fetch(context.Background(), &deliveryapis.ResolvedArtifactPlan{
		KubernetesVersion: "v1.36.0",
		OS:                deliveryapis.DefaultPackageOS,
		Arch:              "amd64",
		Components: []deliveryapis.ResolvedComponent{
			{
				Slot:    "cni",
				Kind:    "cni",
				Name:    "calico",
				Version: "v3.31.5",
				Transport: deliveryapis.TransportRef{
					Type:   deliveryapis.TransportOCI,
					Ref:    "registry.local:5000/package-v2-calico:v3.31.5",
					Digest: "sha256:4444444444444444444444444444444444444444444444444444444444444444",
				},
				Contents: []deliveryapis.ArtifactContent{
					{Name: deliveryapis.ContentCharts, File: downloader.ChartFilename, MediaType: deliveryapis.MediaTypeChartsLayer},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Fetch() error: %+v", err)
	}
	defer result.Release()
	if len(result.Components) != 1 {
		t.Fatalf("components length = %d, want 1", len(result.Components))
	}
	if result.Components[0].OS != deliveryapis.DefaultPackageOS {
		t.Fatalf("component os = %q", result.Components[0].OS)
	}
	if got := result.Components[0].Files[deliveryapis.ContentCharts]; !strings.HasPrefix(got, downloader.PackageDir("cni", "calico", "v3.31.5", "linux-amd64")+string(filepath.Separator)) || filepath.Base(got) != downloader.ChartFilename {
		t.Fatalf("chart path = %q", got)
	}
	if !strings.HasPrefix(result.Components[0].BaseDir, downloader.PackageDir("cni", "calico", "v3.31.5", "linux-amd64")+string(filepath.Separator)) {
		t.Fatalf("base dir = %q", result.Components[0].BaseDir)
	}
}

func TestOCIArtifactFetcherValidatesPackageManifest(t *testing.T) {
	t.Setenv(downloader.CacheDirEnv, t.TempDir())
	payload := testGzipPayload(t, "chart payload")
	payloadDigest := mustPackageDigest(t, payload, deliveryapis.ContentCharts)
	manifest := fetcherPackageManifest("calico", "v3.31.5", payloadDigest)
	image := fetcherPackageImage(t, manifest, payload)
	manifestDigest := imageDigestString(t, image)
	fetcher := NewOCIArtifactFetcher(false)
	fetcher.PullImage = func(ref string) (containerv1.Image, error) {
		if ref != "registry.local:5000/package-v2-calico:v3.31.5@"+manifestDigest {
			t.Fatalf("pull ref = %q", ref)
		}
		return image, nil
	}
	defer os.RemoveAll(downloader.PackageDir("cni", "calico", "v3.31.5", "linux-amd64"))

	result, err := fetcher.Fetch(context.Background(), fetcherPlanWithTransportDigest("calico", "v3.31.5", payloadDigest, manifestDigest))
	if err != nil {
		t.Fatalf("Fetch() error: %+v", err)
	}
	defer result.Release()
	if len(result.Components) != 1 {
		t.Fatalf("components length = %d, want 1", len(result.Components))
	}
	path := result.Components[0].Files[deliveryapis.ContentCharts]
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error: %+v", err)
	}
	if string(data) != string(payload) {
		t.Fatalf("payload = %q", string(data))
	}
}

func TestOCIArtifactFetcherReusesDigestValidatedCache(t *testing.T) {
	t.Setenv(downloader.CacheDirEnv, t.TempDir())
	payload := testGzipPayload(t, "cached chart payload")
	payloadDigest := mustPackageDigest(t, payload, deliveryapis.ContentCharts)
	manifest := fetcherPackageManifest("calico", "v3.31.5", payloadDigest)
	image := fetcherPackageImage(t, manifest, payload)
	manifestDigest := imageDigestString(t, image)
	plan := fetcherPlanWithTransportDigest("calico", "v3.31.5", payloadDigest, manifestDigest)
	defer os.RemoveAll(downloader.PackageDir("cni", "calico", "v3.31.5", "linux-amd64"))

	pulls := 0
	fetcher := NewOCIArtifactFetcher(false)
	fetcher.PullImage = func(string) (containerv1.Image, error) {
		pulls++
		return image, nil
	}
	if result, err := fetcher.Fetch(context.Background(), plan); err != nil {
		t.Fatalf("initial Fetch() error: %+v", err)
	} else {
		_ = result.Release()
	}
	if result, err := fetcher.Fetch(context.Background(), plan); err != nil {
		t.Fatalf("cached Fetch() error: %+v", err)
	} else {
		_ = result.Release()
	}
	if pulls != 1 {
		t.Fatalf("PullImage() calls = %d, want 1", pulls)
	}
}

func TestOCIArtifactFetcherReusesCacheWithoutResolverSlot(t *testing.T) {
	t.Setenv(downloader.CacheDirEnv, t.TempDir())
	payload := testGzipPayload(t, "cached extension payload")
	payloadDigest := mustPackageDigest(t, payload, deliveryapis.ContentCharts)
	manifest := fetcherPackageManifest("calico", "v3.31.5", payloadDigest)
	image := fetcherPackageImage(t, manifest, payload)
	manifestDigest := imageDigestString(t, image)
	plan := fetcherPlanWithTransportDigest("calico", "v3.31.5", payloadDigest, manifestDigest)
	defer os.RemoveAll(downloader.PackageDir("cni", "calico", "v3.31.5", "linux-amd64"))

	pulls := 0
	fetcher := NewOCIArtifactFetcher(false)
	fetcher.PullImage = func(string) (containerv1.Image, error) {
		pulls++
		return image, nil
	}
	if result, err := fetcher.Fetch(context.Background(), plan); err != nil {
		t.Fatalf("initial Fetch() error: %+v", err)
	} else {
		_ = result.Release()
	}
	plan.Components[0].Slot = ""
	if result, err := fetcher.Fetch(context.Background(), plan); err != nil {
		t.Fatalf("Fetch() without resolver slot error: %+v", err)
	} else {
		_ = result.Release()
	}
	if pulls != 1 {
		t.Fatalf("PullImage() calls = %d, want 1", pulls)
	}
}

func TestOCIArtifactFetcherRejectsTamperedCache(t *testing.T) {
	t.Setenv(downloader.CacheDirEnv, t.TempDir())
	payload := testGzipPayload(t, "cached chart payload")
	payloadDigest := mustPackageDigest(t, payload, deliveryapis.ContentCharts)
	manifest := fetcherPackageManifest("calico", "v3.31.5", payloadDigest)
	image := fetcherPackageImage(t, manifest, payload)
	manifestDigest := imageDigestString(t, image)
	plan := fetcherPlanWithTransportDigest("calico", "v3.31.5", payloadDigest, manifestDigest)
	packageDir := downloader.PackageDir("cni", "calico", "v3.31.5", "linux-amd64")
	defer os.RemoveAll(packageDir)

	pulls := 0
	fetcher := NewOCIArtifactFetcher(false)
	fetcher.PullImage = func(string) (containerv1.Image, error) {
		pulls++
		return image, nil
	}
	result, err := fetcher.Fetch(context.Background(), plan)
	if err != nil {
		t.Fatalf("initial Fetch() error: %+v", err)
	} else {
		_ = result.Release()
	}
	if err = os.WriteFile(result.Components[0].Files[deliveryapis.ContentCharts], []byte("tampered"), 0644); err != nil {
		t.Fatalf("tamper cached payload: %+v", err)
	}
	if result, err := fetcher.Fetch(context.Background(), plan); err != nil {
		t.Fatalf("refetch after cache tamper: %+v", err)
	} else {
		_ = result.Release()
	}
	if pulls != 1 {
		t.Fatalf("PullImage() calls = %d, want 1 (verified local content reuse)", pulls)
	}
}

func TestOCIArtifactFetcherReusesVerifiedDigestAcrossReferences(t *testing.T) {
	t.Setenv(downloader.CacheDirEnv, t.TempDir())
	payload := testGzipPayload(t, "cached chart payload")
	payloadDigest := mustPackageDigest(t, payload, deliveryapis.ContentCharts)
	manifest := fetcherPackageManifest("calico", "v3.31.5", payloadDigest)
	image := fetcherPackageImage(t, manifest, payload)
	manifestDigest := imageDigestString(t, image)
	plan := fetcherPlanWithTransportDigest("calico", "v3.31.5", payloadDigest, manifestDigest)
	defer os.RemoveAll(downloader.PackageDir("cni", "calico", "v3.31.5", "linux-amd64"))

	pulls := 0
	fetcher := NewOCIArtifactFetcher(false)
	fetcher.PullImage = func(string) (containerv1.Image, error) {
		pulls++
		return image, nil
	}
	if result, err := fetcher.Fetch(context.Background(), plan); err != nil {
		t.Fatalf("initial Fetch() error: %+v", err)
	} else {
		_ = result.Release()
	}
	plan.Components[0].Transport.Ref = "mirror.local:5000/package-v2-calico:v3.31.5"
	if result, err := fetcher.Fetch(context.Background(), plan); err != nil {
		t.Fatalf("Fetch() with changed reference error: %+v", err)
	} else {
		_ = result.Release()
	}
	if pulls != 1 {
		t.Fatalf("PullImage() calls = %d, want 1 (verified local content reuse)", pulls)
	}
}

func TestOCIArtifactFetcherRejectsPulledDigestMismatch(t *testing.T) {
	t.Setenv(downloader.CacheDirEnv, t.TempDir())
	payload := testGzipPayload(t, "chart payload")
	payloadDigest := mustPackageDigest(t, payload, deliveryapis.ContentCharts)
	manifest := fetcherPackageManifest("calico", "v3.31.5", payloadDigest)
	image := fetcherPackageImage(t, manifest, payload)
	fetcher := NewOCIArtifactFetcher(false)
	fetcher.PullImage = func(ref string) (containerv1.Image, error) {
		return image, nil
	}
	defer os.RemoveAll(downloader.PackageDir("cni", "calico", "v3.31.5", "linux-amd64"))

	if _, err := fetcher.Fetch(context.Background(), fetcherPlan("calico", "v3.31.5", payloadDigest)); err == nil {
		t.Fatalf("Fetch() expected pulled digest mismatch error")
	}
}

func TestOCIArtifactFetcherRejectsMismatchedPackageManifest(t *testing.T) {
	t.Setenv(downloader.CacheDirEnv, t.TempDir())
	payload := testGzipPayload(t, "chart payload")
	payloadDigest := mustPackageDigest(t, payload, deliveryapis.ContentCharts)
	manifest := fetcherPackageManifest("flannel", "v3.31.5", payloadDigest)
	image := fetcherPackageImage(t, manifest, payload)
	manifestDigest := imageDigestString(t, image)
	fetcher := NewOCIArtifactFetcher(false)
	fetcher.PullImage = func(ref string) (containerv1.Image, error) {
		return image, nil
	}
	defer os.RemoveAll(downloader.PackageDir("cni", "calico", "v3.31.5", "linux-amd64"))

	if _, err := fetcher.Fetch(context.Background(), fetcherPlanWithTransportDigest("calico", "v3.31.5", payloadDigest, manifestDigest)); err == nil {
		t.Fatalf("Fetch() expected manifest identity error")
	}
}

func TestPayloadVerificationPreservesDigestSemantics(t *testing.T) {
	for _, name := range []string{deliveryapis.ContentConfigs, deliveryapis.ContentCharts, deliveryapis.ContentBinary} {
		t.Run(name, func(t *testing.T) {
			payload := []byte("binary-payload")
			if name != deliveryapis.ContentBinary {
				payload = testGzipPayload(t, "payload")
			}
			p := filepath.Join(t.TempDir(), "payload")
			if err := os.WriteFile(p, payload, 0600); err != nil {
				t.Fatal(err)
			}
			file := deliveryapis.PackageManifestFile{Name: name, Digest: mustPackageDigest(t, payload, name)}
			if name != deliveryapis.ContentBinary {
				sum := sha256.Sum256(payload)
				file.FileDigest = "sha256:" + hex.EncodeToString(sum[:])
			}
			if err := verifyPayload(t.Context(), p, file); err != nil {
				t.Fatal(err)
			}
			if name != deliveryapis.ContentBinary {
				payload[4] ^= 1 // gzip mtime changes without changing the decompressed payload.
				if err := os.WriteFile(p, payload, 0600); err != nil {
					t.Fatal(err)
				}
				if err := verifyPayload(t.Context(), p, file); err == nil || !strings.Contains(err.Error(), "archive digest mismatch") {
					t.Fatalf("expected archive digest mismatch, got %v", err)
				}
			}
			file.Digest = "sha256:" + strings.Repeat("a", 64)
			if err := verifyPayload(t.Context(), p, file); err == nil {
				t.Fatal("bad digest accepted")
			}
		})
	}
}

func mustPackageDigest(t *testing.T, data []byte, contentName string) string {
	t.Helper()
	digest, err := packageFilePayloadDigest(data, contentName)
	if err != nil {
		t.Fatalf("packageFilePayloadDigest() error: %+v", err)
	}
	return digest
}

func testGzipPayload(t *testing.T, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	if err := tw.WriteHeader(&tar.Header{
		Name: "payload.txt",
		Mode: 0644,
		Size: int64(len(content)),
	}); err != nil {
		t.Fatalf("write payload header: %+v", err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatalf("write payload: %+v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %+v", err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatalf("close gzip: %+v", err)
	}
	return buf.Bytes()
}

func fetcherPlan(name, version, digest string) *deliveryapis.ResolvedArtifactPlan {
	return fetcherPlanWithTransportDigest(name, version, digest, "sha256:4444444444444444444444444444444444444444444444444444444444444444")
}

func fetcherPlanWithTransportDigest(name, version, digest, transportDigest string) *deliveryapis.ResolvedArtifactPlan {
	return &deliveryapis.ResolvedArtifactPlan{
		KubernetesVersion: "v1.36.0",
		OS:                deliveryapis.DefaultPackageOS,
		Arch:              "amd64",
		Components: []deliveryapis.ResolvedComponent{
			{
				Slot:    "cni",
				Kind:    "cni",
				Name:    name,
				Version: version,
				OS:      deliveryapis.DefaultPackageOS,
				Transport: deliveryapis.TransportRef{
					Type:   deliveryapis.TransportOCI,
					Ref:    "registry.local:5000/package-v2-" + name + ":" + version,
					Digest: transportDigest,
				},
				Contents: []deliveryapis.ArtifactContent{
					{
						Name:      deliveryapis.ContentCharts,
						File:      downloader.ChartFilename,
						Digest:    digest,
						MediaType: deliveryapis.MediaTypeChartsLayer,
					},
				},
			},
		},
	}
}

func imageDigestString(t *testing.T, image containerv1.Image) string {
	t.Helper()
	digest, err := image.Digest()
	if err != nil {
		t.Fatalf("image Digest() error: %+v", err)
	}
	return digest.String()
}

func fetcherPackageManifest(name, version, digest string) deliveryapis.PackageManifest {
	return deliveryapis.PackageManifest{
		SchemaVersion:  2,
		Kind:           "cni",
		Name:           name,
		Version:        version,
		ContentProfile: deliveryapis.ContentProfileAddon,
		Platform: deliveryapis.PackageManifestPlatform{
			OS:   deliveryapis.DefaultPackageOS,
			Arch: "amd64",
		},
		Contents: []deliveryapis.PackageManifestFile{
			{
				Name:      deliveryapis.ContentCharts,
				File:      downloader.ChartFilename,
				Digest:    digest,
				MediaType: deliveryapis.MediaTypeChartsLayer,
			},
		},
	}
}

func fetcherPackageImage(t *testing.T, manifest deliveryapis.PackageManifest, payload []byte) containerv1.Image {
	t.Helper()
	return imagetest.Build(t, manifest, map[string][]byte{manifest.Contents[0].File: payload})
}

func packageFilePayloadDigest(data []byte, contentName string) (string, error) {
	if isPlainFileContent(contentName) {
		sum := sha256.Sum256(data)
		return "sha256:" + hex.EncodeToString(sum[:]), nil
	}
	gzr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	defer gzr.Close()
	hash := sha256.New()
	if _, err = io.Copy(hash, gzr); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(hash.Sum(nil)), nil
}
