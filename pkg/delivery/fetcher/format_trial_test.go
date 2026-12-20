// Copyright 2026 KubeClipper Authors.
// Licensed under the Apache License, Version 2.0.

package fetcher

import (
	"archive/tar"
	"bytes"
	"io"
	"log"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/packageimage"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/packageimage/imagetest"
	deliveryregistry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/simple/downloader"
)

func trialRoot(t *testing.T, arch string, names ...string) ([]byte, []apis.ArtifactContent) {
	t.Helper()
	var contents []apis.ArtifactContent
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	add := func(name string, data []byte) {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(data))}))
		_, err := tw.Write(data)
		require.NoError(t, err)
	}
	for _, name := range names {
		size := 1 << 20
		if name == "kubeclipper-server" {
			size *= 3
		}
		data := make([]byte, size)
		_, err := rand.New(rand.NewSource(int64(size))).Read(data[:size/2])
		require.NoError(t, err)
		copy(data[size/2:], data[:size/2])
		add("opt/kubeclipper/resource/"+name, data)
		hash := digest.FromBytes(data).String()
		contents = append(contents, apis.ArtifactContent{Name: name, File: name, Digest: hash})
	}
	require.NoError(t, tw.Close())
	return buf.Bytes(), contents
}

type trialResponse struct {
	http.ResponseWriter
	total *atomic.Int64
}

func (w trialResponse) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.total.Add(int64(n))
	return n, err
}

func TestFormatTrialJoin(t *testing.T) {
	const agent, server, cli = "kubeclipper-agent", "kubeclipper-server", "kcctl"
	for _, arch := range []string{"amd64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			_, files := trialRoot(t, arch, agent, server, cli)
			a, _ := trialRoot(t, arch, agent)
			s, _ := trialRoot(t, arch, server)
			k, _ := trialRoot(t, arch, cli)
			agentLayer, serverLayer, cliLayer := imagetest.Layer(t, a), imagetest.Layer(t, s), imagetest.Layer(t, k)
			agentHash, err := agentLayer.Digest()
			require.NoError(t, err)
			serverHash, err := serverLayer.Digest()
			require.NoError(t, err)
			cliHash, err := cliLayer.Digest()
			require.NoError(t, err)
			var requests, transferred, agents, servers, clis atomic.Int64
			reg := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.Method == "GET" {
					switch {
					case strings.HasSuffix(r.URL.Path, "/blobs/"+agentHash.String()):
						agents.Add(1)
					case strings.HasSuffix(r.URL.Path, "/blobs/"+serverHash.String()):
						servers.Add(1)
					case strings.HasSuffix(r.URL.Path, "/blobs/"+cliHash.String()):
						clis.Add(1)
					}
				}
				reg.ServeHTTP(trialResponse{w, &transferred}, r)
			}))
			defer srv.Close()
			host := strings.TrimPrefix(srv.URL, "http://")
			f := NewOCIArtifactFetcherWithConfig(false, &deliveryregistry.Config{Registry: host, Scheme: "http"})
			push := func(tag string, layers ...v1.Layer) apis.ResolvedComponent {
				pkg := apis.PackageManifest{SchemaVersion: apis.PackageSchemaVersion, Kind: "bootstrap", Name: "kubeclipper", Version: "vtest", Platform: apis.PackageManifestPlatform{OS: "linux", Arch: arch}}
				for _, file := range files {
					pkg.Contents = append(pkg.Contents, apis.PackageManifestFile{Name: file.Name, File: file.File, Digest: file.Digest, MediaType: apis.MediaTypeBinaryLayer})
				}
				img, err := packageimage.Build(pkg, layers, "")
				require.NoError(t, err)
				ref := host + "/trial/bootstrap:" + tag
				require.NoError(t, crane.Push(img, ref, crane.Insecure))
				md, err := img.Digest()
				require.NoError(t, err)
				return apis.ResolvedComponent{Kind: "bootstrap", Name: "kubeclipper", Version: "vtest",
					Transport: apis.TransportRef{Type: apis.TransportOCI, Ref: ref, Digest: md.String()}}
			}
			measure := func(label string, components ...apis.ResolvedComponent) int64 {
				t.Setenv(downloader.CacheDirEnv, t.TempDir())
				plan := &apis.ResolvedArtifactPlan{OS: "linux", Arch: arch, Components: components}
				var cold int64
				for _, phase := range []string{"cold", "warm"} {
					requests.Store(0)
					transferred.Store(0)
					agents.Store(0)
					servers.Store(0)
					clis.Store(0)
					start := time.Now()
					result, err := f.Fetch(t.Context(), plan)
					require.NoError(t, err)
					t.Logf("%s %s bytes=%d requests=%d agentGET=%d serverGET=%d cliGET=%d elapsed=%s", label, phase, transferred.Load(), requests.Load(), agents.Load(), servers.Load(), clis.Load(), time.Since(start))
					require.Zero(t, clis.Load())
					require.Len(t, result.Components, len(components))
					for i, c := range components {
						for _, file := range c.Contents {
							data, err := os.ReadFile(result.Components[i].Files[file.Name])
							require.NoError(t, err)
							require.Equal(t, file.Digest, digest.FromBytes(data).String())
						}
					}
					require.NoError(t, result.Release())
					if phase == "cold" {
						cold = transferred.Load()
						require.Positive(t, cold)
						require.Equal(t, int64(1), agents.Load())
						if label == "deploy" {
							require.Equal(t, int64(1), servers.Load())
						} else {
							require.Zero(t, servers.Load())
						}
					} else {
						require.Zero(t, requests.Load())
					}
				}
				return cold
			}
			multi := push("multi", agentLayer, serverLayer, cliLayer)
			multi.Contents = files[:1]
			join := measure("join", multi)
			multi.Contents = files[:2]
			require.Less(t, join, measure("deploy", multi))
		})
	}
}
