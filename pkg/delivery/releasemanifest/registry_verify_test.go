package releasemanifest

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	registryserver "github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/stretchr/testify/require"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/packageimage/imagetest"
	registryconfig "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
)

func TestVerifyLocalPlatformEvidence(t *testing.T) {
	m, src, shutdown := bundleSourceFixture(t)
	files, err := Export(t.Context(), m, ExportOptions{Output: t.TempDir(), SourceOptions: src})
	require.NoError(t, err)
	bundle, err := OpenBundle(t.Context(), files.Bundle)
	require.NoError(t, err)
	defer bundle.Close()
	target := httptest.NewServer(registryserver.New())
	defer target.Close()
	prefix := strings.TrimPrefix(target.URL, "http://") + "/kc"
	cfg := &registryconfig.Config{Registry: prefix, Scheme: "http"}
	_, err = Sync(t.Context(), m, &SyncOptions{Registry: prefix, Config: cfg, Arch: ArchAMD64, SourceOptions: src})
	require.NoError(t, err)
	shutdown()
	opts := VerifyOptions{Config: cfg, Arch: ArchAMD64, Bundle: bundle}
	report, err := Verify(t.Context(), m, opts)
	require.NoError(t, err)
	require.True(t, report.OK(), "%+v", report.Items)
	require.Equal(t, report.Items[0].ExpectedDigest, report.Items[0].ActualDigest)
	ref := prefix + "/" + m.Artifacts[0].Target
	original, err := crane.Pull(ref, crane.Insecure)
	require.NoError(t, err)
	require.NoError(t, crane.Push(empty.Image, ref, crane.Insecure))
	report, err = Verify(t.Context(), m, opts)
	require.NoError(t, err)
	require.Equal(t, "conflict", report.Items[0].Status)
	require.Equal(t, 2, report.Counts["matched"])
	require.NoError(t, crane.Push(original, ref, crane.Insecure))
	opts.Bundle = nil
	m.Artifacts = m.Artifacts[:1]
	report, err = Verify(t.Context(), m, opts)
	require.NoError(t, err)
	require.True(t, report.OK())
	require.Empty(t, report.Items[0].ExpectedDigest)
	opts.Arch = ArchARM64
	report, err = Verify(t.Context(), m, opts)
	require.NoError(t, err)
	require.Equal(t, "conflict", report.Items[0].Status)
	opts.Arch = ArchAll
	report, err = Verify(t.Context(), m, opts)
	require.NoError(t, err)
	require.False(t, report.OK(), "one image cannot satisfy both architectures")
	m.Artifacts[0].Platforms = []string{PlatformAMD64}
	opts.Arch = ArchARM64
	_, err = Verify(t.Context(), m, opts)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no release artifacts")
	for _, local := range []*Bundle{nil, bundle} {
		_, err = Sync(t.Context(), m, &SyncOptions{Registry: prefix, Config: cfg, Arch: ArchARM64, Bundle: local})
		require.Error(t, err)
		require.Contains(t, err.Error(), "no release artifacts selected for arm64")
	}
}

func TestVerifyIndexSelection(t *testing.T) {
	m, _, shutdown := bundleSourceFixture(t)
	shutdown()
	m.Artifacts = m.Artifacts[:1]
	a := &m.Artifacts[0]
	a.Platforms = []string{PlatformAMD64}
	target := httptest.NewServer(registryserver.New())
	defer target.Close()
	prefix := strings.TrimPrefix(target.URL, "http://") + "/kc"
	cfg := &registryconfig.Config{Registry: prefix, Scheme: "http"}
	img := verifierImage(t, ArchAMD64, true)
	for _, tc := range []struct {
		name     string
		variants []string
		want     string
	}{
		{"default", []string{"v1"}, "matched"},
		{"incompatible", []string{"v3"}, "missing"},
		{"ambiguous", []string{"", "v1"}, "unresolved"},
		{"ambiguous reversed", []string{"v1", ""}, "unresolved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var idx v1.ImageIndex = empty.Index
			for _, variant := range tc.variants {
				p := &v1.Platform{OS: "linux", Architecture: ArchAMD64, Variant: variant}
				idx = mutate.AppendManifests(idx, mutate.IndexAddendum{Add: img, Descriptor: v1.Descriptor{Platform: p}})
			}
			require.NoError(t, writeContent(prefix+"/"+a.Target, idx, []crane.Option{crane.Insecure}))
			r, err := Verify(t.Context(), m, VerifyOptions{Config: cfg, Arch: ArchAMD64})
			require.NoError(t, err)
			require.Equal(t, tc.want, r.Items[0].Status)
		})
	}
}

func TestVerifyRejectsMislabeledIndexAndPackage(t *testing.T) {
	m, _, stop := bundleSourceFixture(t)
	stop()
	m.Artifacts = m.Artifacts[:1]
	a := &m.Artifacts[0]
	a.Platforms = []string{PlatformAMD64}
	server := httptest.NewServer(quietRegistry())
	defer server.Close()
	prefix := strings.TrimPrefix(server.URL, "http://") + "/kc"
	cfg := &registryconfig.Config{Registry: prefix, Scheme: "http"}
	for _, tc := range []struct{ arch, version, reason string }{
		{ArchARM64, "v2.0.11", "platform mismatch"},
		{ArchAMD64, "v2.0.10", "identity mismatch"},
	} {
		img := imagetest.Bootstrap(t, "kubeclipper", tc.version, tc.arch, "", []byte("payload"))
		idx := mutate.AppendManifests(empty.Index, mutate.IndexAddendum{Add: img, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: ArchAMD64}}})
		require.NoError(t, writeContent(prefix+"/"+a.Target, idx, []crane.Option{crane.Insecure}))
		for _, deep := range []bool{false, true} {
			report, err := Verify(t.Context(), m, VerifyOptions{Arch: ArchAMD64, Config: cfg, Deep: deep})
			require.NoError(t, err)
			require.Equal(t, "conflict", report.Items[0].Status)
			require.Contains(t, report.Items[0].Issues[0].Detail, tc.reason)
		}
	}
}

func TestVerifyDeepDetectsSameSizeDamageAndReadFailure(t *testing.T) {
	m, _, shutdown := bundleSourceFixture(t)
	shutdown()
	m.Artifacts = m.Artifacts[:1]
	a := &m.Artifacts[0]
	a.Platforms = []string{PlatformAMD64}
	img := verifierImage(t, ArchAMD64, true)
	reg := registryserver.New()
	var failure atomic.Int32
	failure.Store(-1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failure.Load() >= 0 && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/") {
			if failure.Load() != 0 {
				http.Error(w, "unavailable", http.StatusForbidden)
				return
			}
			rec := httptest.NewRecorder()
			reg.ServeHTTP(rec, r)
			data := rec.Body.Bytes()
			data[0] ^= 1
			_, _ = w.Write(data)
			return
		}
		reg.ServeHTTP(w, r)
	}))
	defer server.Close()
	prefix := strings.TrimPrefix(server.URL, "http://") + "/kc"
	require.NoError(t, crane.Push(img, prefix+"/"+a.Target, crane.Insecure))
	opts := VerifyOptions{Arch: ArchAll, Config: &registryconfig.Config{Registry: prefix, Scheme: "http"}}
	r, err := Verify(t.Context(), m, opts)
	require.NoError(t, err)
	require.True(t, r.OK())
	failure.Store(0)
	opts.Deep = true
	r, err = Verify(t.Context(), m, opts)
	require.NoError(t, err)
	require.Len(t, r.Items[0].Issues, 2)
	require.Equal(t, "conflict", r.Items[0].Status)
	failure.Store(1)
	r, err = Verify(t.Context(), m, opts)
	require.NoError(t, err)
	require.Equal(t, "error", r.Items[0].Status)
}

func TestSplitMirrorRejectsOverlappingTargetsBeforeAccess(t *testing.T) {
	m, _, shutdown := bundleSourceFixture(t)
	shutdown()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.NotFound(w, r)
	}))
	defer server.Close()
	prefix := strings.TrimPrefix(server.URL, "http://") + "/kc"
	pkg := &registryconfig.Config{Registry: prefix + "/packages", Scheme: "http"}
	img := &registryconfig.Config{Registry: prefix, Scheme: "http"}
	for i := range m.Artifacts {
		if m.Artifacts[i].Type == ArtifactTypeRuntime {
			m.Artifacts[i].Target = "packages/" + m.Artifacts[0].Target
		}
	}
	_, err := Verify(t.Context(), m, VerifyOptions{Arch: ArchAll, Config: pkg, ImageConfig: img})
	require.Error(t, err)
	require.Contains(t, err.Error(), "same destination")
	_, err = Sync(t.Context(), m, &SyncOptions{Registry: pkg.Registry, Config: pkg, ImageConfig: img,
		SourceOptions: []crane.Option{crane.WithTransport(forbiddenSourceTransport{t})}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "same destination")
	require.Zero(t, requests.Load())
}

func TestVerifyOfflineSplitRegistry(t *testing.T) {
	m, src, shutdown := bundleSourceFixture(t)
	files, err := Export(t.Context(), m, ExportOptions{Output: t.TempDir(), SourceOptions: src})
	require.NoError(t, err)
	shutdown()
	bundle, err := OpenBundle(t.Context(), files.Bundle)
	require.NoError(t, err)
	defer bundle.Close()
	reg := registryserver.New()
	var writes, blobReads atomic.Int32
	var damage atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead && r.Method != http.MethodGet {
			writes.Add(1)
		}
		if strings.Contains(r.URL.Path, "/blobs/") {
			if r.Method == http.MethodGet {
				blobReads.Add(1)
			}
			if damage.Load() && strings.Contains(r.URL.Path, "/images/pause/") {
				http.NotFound(w, r)
				return
			}
		}
		reg.ServeHTTP(w, r)
	}))
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	packages := &registryconfig.Config{Registry: host + "/packages", Scheme: "http"}
	images := &registryconfig.Config{Registry: host + "/images", Scheme: "http"}
	_, err = Sync(t.Context(), bundle.Manifest, &SyncOptions{
		Registry: packages.Registry, Config: packages, ImageConfig: images, Bundle: bundle, Jobs: 2,
		SourceOptions: []crane.Option{crane.WithTransport(forbiddenSourceTransport{t})},
	})
	require.NoError(t, err)
	_, err = crane.Head(images.Registry+"/pause:3.10", crane.Insecure)
	require.NoError(t, err)
	_, err = crane.Head(packages.Registry+"/pause:3.10", crane.Insecure)
	require.Error(t, err)
	local, err := m.WithRegistry(packages.Registry)
	require.NoError(t, err)
	reexport, err := Export(t.Context(), local, ExportOptions{ImageRegistry: images.Registry, Output: t.TempDir(), SourceOptions: []crane.Option{crane.Insecure}})
	require.NoError(t, err)
	reopened, err := OpenBundle(t.Context(), reexport.Bundle)
	require.NoError(t, err)
	defer reopened.Close()
	require.Equal(t, local, reopened.Manifest)
	writes.Store(0)
	blobReads.Store(0)
	opts := VerifyOptions{Config: packages, ImageConfig: images, Bundle: bundle, Arch: ArchAll}
	report, err := Verify(t.Context(), bundle.Manifest, opts)
	require.NoError(t, err)
	require.True(t, report.OK(), "%+v", report.Items)
	require.Equal(t, 6, report.Counts["matched"])
	require.Zero(t, blobReads.Load())
	opts.Deep = true
	opts.Arch = ArchAMD64
	report, err = Verify(t.Context(), bundle.Manifest, opts)
	require.NoError(t, err)
	require.True(t, report.OK(), "%+v", report.Items)
	require.Equal(t, 3, report.Counts["matched"])
	require.Positive(t, blobReads.Load())
	damage.Store(true)
	report, err = Verify(t.Context(), bundle.Manifest, opts)
	require.NoError(t, err)
	require.False(t, report.OK())
	require.Equal(t, 2, report.Counts["matched"])
	require.Equal(t, 1, report.Counts["missing"])
	require.Len(t, report.Items[2].Issues, 2)
	_, err = Sync(t.Context(), bundle.Manifest, &SyncOptions{
		Registry: packages.Registry, Config: packages, ImageConfig: images, Bundle: bundle,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "incomplete target")
	require.Zero(t, writes.Load())
}
