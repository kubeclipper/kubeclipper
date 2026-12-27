// Copyright 2026 KubeClipper Authors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/stretchr/testify/require"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/packageimage"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
)

func TestProtectedReleaseTag(t *testing.T) { //nolint:gocyclo // Exercise each Registry response against the same write-count and readback checks.
	for _, tc := range []struct {
		name, seed, fault string
		wantPuts          int32
		fail              bool
	}{
		{name: "first publish", wantPuts: 1},
		{name: "identical replay", seed: "approved"},
		{name: "conflicting replay", seed: "original", fail: true},
		{name: "same children with a different root", seed: "annotated", fail: true},
		{name: "incomplete same digest", seed: "approved", fault: "broken blob", fail: true},
		{name: "unrecognized missing", fault: "opaque", fail: true},
		{name: "unauthorized read", fault: "read", fail: true},
		{name: "failed write", fault: "deny", wantPuts: 1, fail: true},
		{name: "lost acknowledgement", fault: "lost", wantPuts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
			var puts atomic.Int32
			targetPath := "/v2/source/kc/manifests/v2.0.0"
			active := atomic.Bool{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if active.Load() && tc.fault == "broken blob" && strings.HasPrefix(req.URL.Path, "/v2/source/kc/blobs/") {
					http.NotFound(w, req)
					return
				}
				if req.URL.Path != targetPath || !active.Load() {
					handler.ServeHTTP(w, req)
					return
				}
				if req.Method == http.MethodGet {
					switch tc.fault {
					case "opaque":
						http.NotFound(w, req)
						return
					case "read":
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
				}
				if req.Method == http.MethodPut {
					puts.Add(1)
					switch tc.fault {
					case "deny":
						w.WriteHeader(http.StatusForbidden)
						return
					case "lost":
						rec := httptest.NewRecorder()
						handler.ServeHTTP(rec, req)
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
				}
				handler.ServeHTTP(w, req)
			}))
			defer server.Close()
			repo := strings.TrimPrefix(server.URL, "http://") + "/source/kc"
			opts := []remote.Option{remote.WithContext(t.Context()), remote.WithAuth(authn.Anonymous)}
			candidate := fixtureTag(t, repo+":candidate")
			target := fixtureTag(t, repo+":v2.0.0")
			approved := fixtureIndex(t, "approved")
			require.NoError(t, remote.WriteIndex(candidate, approved, opts...))
			approvedRoot, err := approved.Digest()
			require.NoError(t, err)
			var seeded v1.Hash
			if tc.seed != "" {
				existing := fixtureIndex(t, tc.seed)
				if tc.seed == "annotated" {
					var ok bool
					existing, ok = mutate.Annotations(approved, map[string]string{"fixture": "different root"}).(v1.ImageIndex)
					require.True(t, ok)
				}
				seeded, err = existing.Digest()
				require.NoError(t, err)
				require.NoError(t, remote.WriteIndex(target, existing, opts...))
			}
			fixed, err := remote.Get(candidate.Context().Digest(approvedRoot.String()), opts...)
			require.NoError(t, err)
			txn := transfer{source: fixed, target: target}

			active.Store(true)
			err = txn.commit(opts, false)
			if tc.fail {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.NoError(t, txn.commit(opts, false), "replay performs no additional PUT")
			}
			require.Equal(t, tc.wantPuts, puts.Load())
			active.Store(false)
			current, err := remote.Get(target, opts...)
			if tc.fail {
				if tc.seed != "" {
					require.NoError(t, err)
					require.Equal(t, seeded, current.Digest)
					require.NoError(t, checkGraph(target.Context(), current, opts, map[v1.Hash]bool{}))
				} else {
					require.True(t, absent(err), "%v", err)
				}
			} else {
				require.NoError(t, err)
				require.Equal(t, approvedRoot, current.Digest)
			}
		})
	}
}

func TestMirrorPreflightsEveryArtifactAndPinsSources(t *testing.T) {
	handler := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	var puts, firstWrites atomic.Int32
	var denyLast atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPut && strings.HasPrefix(req.URL.Path, "/v2/dest/") {
			puts.Add(1)
		}
		if req.Method == http.MethodPut && req.URL.Path == "/v2/other/package-kubeclipper/manifests/v2.0.0" {
			firstWrites.Add(1)
		}
		if req.Method == http.MethodPut && req.URL.Path == "/v2/other/last/manifests/v2" && denyLast.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		handler.ServeHTTP(w, req)
	}))
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	opts := []remote.Option{remote.WithContext(t.Context()), remote.WithAuth(authn.Anonymous)}
	m := &releasemanifest.Manifest{Artifacts: []releasemanifest.Artifact{
		{Target: "package-kubeclipper:v2.0.0", Component: releasemanifest.Component{Kind: "bootstrap", Name: "kubeclipper"}},
		{Target: "last:v2"},
	}}
	p := proof{provenance: provenance{Registry: host + "/source", CoreTag: "candidate-fixture"}, Artifacts: make(map[string]artifact)}
	for i := range m.Artifacts {
		a := &m.Artifacts[i]
		img := fixtureIndex(t, a.Target)
		require.NoError(t, remote.WriteIndex(fixtureTag(t, p.reference(a, p.Registry, true)), img, opts...))
		digest, err := img.Digest()
		require.NoError(t, err)
		p.Artifacts[a.Target] = artifact{Root: digest.String()}
	}
	conflict := fixtureIndex(t, "conflict")
	require.NoError(t, remote.WriteIndex(fixtureTag(t, host+"/dest/last:v2"), conflict, opts...))
	puts.Store(0)
	require.Contains(t, fmt.Sprint(p.mirror(m, host+"/dest", true, true, opts)), "immutable release conflict")
	require.Zero(t, puts.Load(), "a conflict in the last item must stop all writes")
	core := &m.Artifacts[0]
	_, err := readTag(p.reference(core, p.Registry, false), opts)
	require.True(t, absent(err), "preflight did not create the official source")
	require.Error(t, p.mirror(m, host+"/other", false, true, opts))
	require.NoError(t, remote.WriteIndex(fixtureTag(t, host+"/source/last:v2"), conflict, opts...))
	require.Contains(t, fmt.Sprint(p.mirror(m, host+"/other", true, true, opts)), "differs from qualification")
	require.Zero(t, puts.Load())
	last, err := remote.Index(fixtureTag(t, host+"/source/last:v2").Context().Digest(p.Artifacts["last:v2"].Root), opts...)
	require.NoError(t, err)
	require.NoError(t, remote.WriteIndex(fixtureTag(t, host+"/source/last:v2"), last, opts...))
	require.NoError(t, p.mirror(m, host+"/other", true, true, opts))
	_, err = readTag(core.Destination(host+"/other", ""), opts)
	require.True(t, absent(err))
	src, err := readTag(p.reference(core, p.Registry, true), opts)
	require.NoError(t, err)
	require.NoError(t, remote.Put(fixtureTag(t, p.reference(core, p.Registry, false)), src, opts...))
	denyLast.Store(true)
	require.Error(t, p.mirror(m, host+"/other", false, false, opts))
	require.EqualValues(t, 1, firstWrites.Load())
	denyLast.Store(false)
	require.NoError(t, p.mirror(m, host+"/other", false, false, opts))
	require.EqualValues(t, 1, firstWrites.Load(), "retry fills only the missing official tag")
	require.NoError(t, p.checkTags(m, host+"/other", false, opts))
	require.NoError(t, p.mirror(m, host+"/other", false, false, opts))
}

func TestProofBindsEveryManifestTarget(t *testing.T) {
	m, p, err := loadManifest("../../pkg/delivery/releasemanifest/embedded/release-manifest.yaml")
	require.NoError(t, err)
	require.Len(t, m.Artifacts, 41)
	p.Schema = 1
	p.Repository = "kubeclipper/kubeclipper"
	p.Revision = strings.Repeat("a", 40)
	p.RunID, p.RunAttempt = "123", "2"
	p.CoreTag = p.candidateTag()
	p.CNURL = "https://example.invalid/kc"
	p.SourceURL = "https://github.com/" + p.Repository
	p.GlobalURL = p.SourceURL + "/releases/download"
	p.CLI = map[string]string{"amd64": strings.Repeat("d", 64), "arm64": strings.Repeat("e", 64)}
	p.Artifacts = make(map[string]artifact, len(m.Artifacts))
	var index v1.IndexManifest
	for _, a := range m.Artifacts {
		digest, err := v1.NewHash(fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(a.Target))))
		require.NoError(t, err)
		entry := artifact{Root: digest.String(), Platforms: make(map[string]platform)}
		for _, arch := range a.Platforms {
			entry.Platforms[arch] = platform{Digest: digest.String()}
		}
		p.Artifacts[a.Target] = entry
		index.Manifests = append(index.Manifests, v1.Descriptor{
			Digest: digest, Annotations: map[string]string{"org.opencontainers.image.ref.name": a.Target},
		})
	}
	path := filepath.Join(t.TempDir(), "release-proof.json")
	writeProof := func() {
		t.Helper()
		data, err := json.Marshal(p)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0600))
	}
	writeProof()
	reader := proof{provenance: provenance{ManifestHash: p.ManifestHash, Registry: p.Registry, Version: p.Version}}
	require.NoError(t, reader.read(path, m))
	direct, mirrored := filepath.Join(t.TempDir(), "direct.tar.gz"), filepath.Join(t.TempDir(), "mirrored.tar.gz")
	writeBundleIndex(t, direct, &index)
	writeBundleIndex(t, mirrored, &index)
	require.NoError(t, p.checkBundle(direct))
	require.NoError(t, p.checkBundle(mirrored))
	index.Manifests[0].Digest = index.Manifests[1].Digest
	writeBundleIndex(t, mirrored, &index)
	require.Error(t, p.checkBundle(mirrored), "the second archive must match even if live tags have recovered")
	require.NoError(t, p.checkBundle(direct))
	delete(p.Artifacts, m.Artifacts[0].Target)
	p.Artifacts["inserted:v1"] = artifact{Root: index.Manifests[1].Digest.String()}
	writeProof()
	require.Error(t, reader.read(path, m), "a same-count replacement is not the approved inventory")
}

func writeBundleIndex(t *testing.T, output string, index *v1.IndexManifest) {
	t.Helper()
	data, err := json.Marshal(index)
	require.NoError(t, err)
	file, err := os.Create(output)
	require.NoError(t, err)
	z := gzip.NewWriter(file)
	w := tar.NewWriter(z)
	require.NoError(t, w.WriteHeader(&tar.Header{Name: "index.json", Size: int64(len(data)), Mode: 0600}))
	_, err = w.Write(data)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.NoError(t, z.Close())
	require.NoError(t, file.Close())
}

func fixtureTag(t *testing.T, ref string) name.Tag {
	t.Helper()
	tag, err := name.NewTag(ref, name.StrictValidation)
	require.NoError(t, err)
	return tag
}

func fixtureIndex(t *testing.T, label string) v1.ImageIndex {
	t.Helper()
	idx := mutate.IndexMediaType(empty.Index, types.OCIImageIndex)
	for _, arch := range architectures {
		img, err := mutate.ConfigFile(mutate.MediaType(empty.Image, types.OCIManifestSchema1), &v1.ConfigFile{
			OS: "linux", Architecture: arch, RootFS: v1.RootFS{Type: "layers"},
			Config: v1.Config{Labels: map[string]string{"fixture": label}},
		})
		require.NoError(t, err)
		idx = mutate.AppendManifests(idx, mutate.IndexAddendum{Add: img, Descriptor: v1.Descriptor{
			Platform: &v1.Platform{OS: "linux", Architecture: arch},
		}})
	}
	return idx
}

func TestQualifiedCoreCLI(t *testing.T) { //nolint:funlen // Keep the two-architecture build and extraction roundtrip in one fixture.
	dir := t.TempDir()
	p := proof{provenance: provenance{
		Version: "v2.0.0", SourceURL: "https://github.com/fixture/kc",
		GlobalURL: "https://github.com/fixture/kc/releases/download", CNURL: "https://example.invalid/kc",
	}}
	write := func(path, body string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, path), []byte(body), 0600))
	}
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "cmd", "kcctl"), 0700))
	write("go.mod", "module "+modulePath+"\n\ngo 1.26\n")
	write("cmd/kcctl/main.go", "package main\nfunc main() {}\n")
	for _, args := range [][]string{{"init", "-q", "--template="}, {"add", "go.mod", "cmd/kcctl/main.go"},
		{"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "fixture"}} {
		fixtureCommand(t, dir, "git", args...)
	}
	p.Revision = strings.TrimSpace(fixtureCommand(t, dir, "git", "rev-parse", "HEAD"))
	server := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	defer server.Close()
	p.Registry = strings.TrimPrefix(server.URL, "http://") + "/fixture"
	p.CoreTag = "candidate-fixture"
	m := &releasemanifest.Manifest{Artifacts: []releasemanifest.Artifact{{
		Target: "package-kubeclipper:v2.0.0", Type: releasemanifest.ArtifactTypePackage,
		Component: releasemanifest.Component{Kind: "bootstrap", Name: "kubeclipper", Version: p.Version},
		Platforms: []string{"linux/amd64", "linux/arm64"},
	}}}
	opts := []remote.Option{remote.WithContext(t.Context()), remote.WithAuth(authn.Anonymous)}
	src := p.reference(&m.Artifacts[0], p.Registry, true)
	idx := mutate.IndexMediaType(empty.Index, types.OCIImageIndex)
	original := make(map[string][]byte)
	for _, arch := range architectures {
		var flags strings.Builder
		flags.WriteString("-X " + modulePath + "/pkg/delivery/source.GlobalPackageRegistry=" + p.Registry +
			" -X " + modulePath + "/pkg/delivery/source.GlobalReleaseBaseURL=" + p.GlobalURL +
			" -X " + modulePath + "/pkg/delivery/source.CNReleaseBaseURL=" + p.CNURL)
		for _, versionPkg := range []string{"k8s.io/component-base/version", "k8s.io/client-go/pkg/version"} {
			flags.WriteString(" -X '" + versionPkg + ".gitCommit=" + p.Revision + "' -X '" + versionPkg +
				".gitVersion=" + p.Version + "' -X '" + versionPkg + ".gitTreeState=clean'")
		}
		path := filepath.Join(t.TempDir(), "kcctl")
		fixtureCommand(t, dir, "env", "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0",
			"go", "build", "-ldflags", flags.String(), "-o", path, "./cmd/kcctl")
		var err error
		original[arch], err = os.ReadFile(path)
		require.NoError(t, err)
		img := fixtureCore(t, &p, arch, original[arch], false)
		idx = mutate.AppendManifests(idx, mutate.IndexAddendum{Add: img, Descriptor: v1.Descriptor{
			Platform: &v1.Platform{OS: "linux", Architecture: arch},
		}})
	}
	require.NoError(t, remote.WriteIndex(fixtureTag(t, src), idx, opts...))
	entry, err := inspect(src, &m.Artifacts[0], opts)
	require.NoError(t, err)
	p.Artifacts = map[string]artifact{m.Artifacts[0].Target: entry}
	p.CLI, err = p.coreCLI(m, "", opts)
	require.NoError(t, err)
	out := filepath.Join(t.TempDir(), "release")
	require.NoError(t, p.extractCLI(m, out, opts))
	for _, arch := range architectures {
		got, readErr := os.ReadFile(filepath.Join(out, "kcctl-linux-"+arch))
		require.NoError(t, readErr)
		require.True(t, bytes.Equal(original[arch], got), "%s release bytes differ from package payload", arch)
		t.Logf("linux/%s fixture: %s", arch, p.CLI[arch])
	}
	require.NoError(t, p.verifyFiles(out))
	require.NoError(t, p.promote(m, opts))
	require.NoError(t, p.promote(m, opts))
	stable, err := readTag(p.reference(&m.Artifacts[0], p.Registry, false), opts)
	require.NoError(t, err)
	require.Equal(t, entry.Root, stable.Digest.String())
	require.Error(t, p.extractCLI(m, out, opts), "replay must not overwrite the output directory")
	require.NoError(t, os.WriteFile(filepath.Join(out, "kcctl-linux-arm64"), original["amd64"], 0600))
	require.Contains(t, fmt.Sprint(p.verifyFiles(out)), "qualified kcctl SHA-256")

	for _, tc := range []struct {
		name, arch string
		extra      bool
	}{
		{"swapped architecture", "arm64", false}, {"extra tar entry", "amd64", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			img := fixtureCore(t, &p, tc.arch, original["amd64"], tc.extra)
			_, err := p.extractChild(img, tc.arch, filepath.Join(t.TempDir(), "kcctl"))
			require.Error(t, err)
		})
	}
}

func fixtureCommand(t *testing.T, dir, tool string, args ...string) string {
	t.Helper()
	// All commands and inputs are synthetic, using a newly created fixture repository.
	cmd := exec.CommandContext(t.Context(), tool, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_COUNT=0", "GIT_TEMPLATE_DIR=", "GOPROXY=off", "GOSUMDB=off")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s: %s", tool, out)
	return string(out)
}

func fixtureCore(t *testing.T, p *proof, arch string, cli []byte, extra bool) v1.Image {
	t.Helper()
	pkg := apis.PackageManifest{SchemaVersion: apis.PackageSchemaVersion,
		Kind: "bootstrap", Name: "kubeclipper", Version: p.Version, SourceRevision: p.Revision,
		ContentProfile: apis.ContentProfileBinary,
	}
	pkg.Platform.OS, pkg.Platform.Arch = "linux", arch
	var layers []v1.Layer
	for _, binary := range []string{"kubeclipper-agent", "kubeclipper-server", "kcctl"} {
		payload := []byte(binary)
		if binary == "kcctl" {
			payload = cli
		}
		var archive bytes.Buffer
		tw := tar.NewWriter(&archive)
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: packageimage.Root + binary, Mode: 0755, Size: int64(len(payload))}))
		_, err := tw.Write(payload)
		require.NoError(t, err)
		if binary == "kcctl" && extra {
			require.NoError(t, tw.WriteHeader(&tar.Header{Name: "unexpected", Mode: 0644}))
		}
		require.NoError(t, tw.Close())
		layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(archive.Bytes())), nil
		}, tarball.WithMediaType(types.OCILayer))
		require.NoError(t, err)
		layers = append(layers, layer)
		pkg.Contents = append(pkg.Contents, apis.PackageManifestFile{
			Name: binary, File: binary, MediaType: apis.MediaTypeBinaryLayer,
			Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(payload)),
		})
	}
	image, err := packageimage.Build(pkg, layers, p.SourceURL)
	require.NoError(t, err)
	return image
}
