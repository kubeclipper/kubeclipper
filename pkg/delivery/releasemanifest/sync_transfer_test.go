// Copyright 2026 KubeClipper Authors.
// Licensed under the Apache License, Version 2.0.

package releasemanifest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	registryserver "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/stretchr/testify/require"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/packageimage/imagetest"
	registryconfig "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
)

func transferBundle(t *testing.T, seed int64) *Bundle {
	t.Helper()
	path, err := layout.Write(t.TempDir(), empty.Index)
	require.NoError(t, err)
	m := &Manifest{APIVersion: APIVersion, Kind: Kind,
		Metadata:   Metadata{Name: "transfer", Version: "v2.0.11"},
		Registries: Registries{Package: OfficialSourcePrefix, Image: OfficialSourcePrefix}}
	for i, name := range []string{"kubeclipper", "registry", "runtime-a", "runtime-b"} {
		data := make([]byte, 1<<20)
		_, err := rand.New(rand.NewSource(seed + int64(i))).Read(data)
		require.NoError(t, err)
		image := imagetest.Bootstrap(t, name, "v2.0.11", ArchAMD64, "", data)
		digest, err := image.Digest()
		require.NoError(t, err)
		target := "package-v2-bootstrap-" + name + ":v2.0.11"
		require.NoError(t, appendBundleContent(path, target, image))
		m.Artifacts = append(m.Artifacts, Artifact{
			Type: ArtifactTypePackage, Component: Component{Kind: "bootstrap", Name: name, Version: "v2.0.11"},
			Target: target, Source: OfficialSourcePrefix + "/" + target, Digest: digest.String(),
			Platforms: []string{PlatformAMD64},
		})
	}
	return &Bundle{Manifest: m, path: path}
}

func transferOptions(t *testing.T, b *Bundle, handler http.Handler, jobs int) *SyncOptions {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	prefix := strings.TrimPrefix(server.URL, "http://") + "/mirror"
	return &SyncOptions{Registry: prefix, Bundle: b, Jobs: jobs,
		Config: &registryconfig.Config{Registry: prefix, Scheme: "http"}}
}

func TestSyncTargetLimitAndReportOrder(t *testing.T) {
	b := transferBundle(t, 1)
	for _, jobs := range []int{0, 2, 4} {
		t.Run(fmt.Sprintf("jobs%d", jobs), func(t *testing.T) {
			reg := quietRegistry()
			var active, peak int
			var mu sync.Mutex
			started := make(map[string]bool)
			ready := make(chan struct{})
			limit := max(1, jobs)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			opts := transferOptions(t, b, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodHead && strings.Contains(r.URL.Path, "/manifests/") {
					mu.Lock()
					first := !started[r.URL.Path]
					started[r.URL.Path] = true
					if first {
						active++
						peak = max(peak, active)
						if len(started) == limit {
							close(ready)
						}
					}
					mu.Unlock()
					select {
					case <-ready:
					case <-ctx.Done():
						return
					}
				} else if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/manifests/") {
					mu.Lock()
					active--
					mu.Unlock()
				}
				reg.ServeHTTP(w, r)
			}), jobs)
			var report bytes.Buffer
			opts.Out = &report
			result, err := Sync(ctx, b.Manifest, opts)
			require.NoError(t, err)
			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, limit, peak)
			require.Equal(t, SyncResult{Copied: 4}, result)
			var want bytes.Buffer
			for _, a := range b.Manifest.Artifacts {
				fmt.Fprintf(&want, "copy: %s/%s@%s\n", opts.Registry, a.Target, a.Digest)
			}
			require.Equal(t, want.String(), report.String())
		})
	}
}

func TestSyncFailureCancelsPeerAndStopsDispatch(t *testing.T) {
	b := transferBundle(t, 1)
	ready := make(chan struct{})
	canceled := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	opts := transferOptions(t, b, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/":
			w.WriteHeader(http.StatusOK)
		case strings.Contains(r.URL.Path, "kubeclipper/"):
			close(ready)
			<-r.Context().Done()
			close(canceled)
		case strings.Contains(r.URL.Path, "registry/"):
			select {
			case <-ready:
				http.Error(w, "stop", http.StatusForbidden)
			case <-ctx.Done():
				t.Error("second target did not overlap first")
			}
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	}), 2)
	var out bytes.Buffer
	opts.Out = &out
	_, err := Sync(ctx, b.Manifest, opts)
	require.Error(t, err)
	require.Contains(t, err.Error(), "inspect target "+opts.Registry+"/package-v2-bootstrap-registry")
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal("peer was not canceled")
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	require.Len(t, lines, 4)
	for i, status := range []string{"failed", "failed", "not-run", "not-run"} {
		require.True(t, strings.HasPrefix(lines[i], status+": "+opts.Registry+"/"+b.Manifest.Artifacts[i].Target), lines[i])
	}
}

type transferMeter struct {
	next                             http.Handler
	active, peak, requests, uploaded atomic.Int64
	delay                            time.Duration
}

type countedBody struct {
	io.ReadCloser
	total *atomic.Int64
}

func (b countedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.total.Add(int64(n))
	return n, err
}

func (m *transferMeter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.requests.Add(1)
	n := m.active.Add(1)
	defer m.active.Add(-1)
	for peak := m.peak.Load(); n > peak; peak = m.peak.Load() {
		if m.peak.CompareAndSwap(peak, n) {
			break
		}
	}
	time.Sleep(m.delay)
	if r.Method == http.MethodPatch {
		r.Body = countedBody{r.Body, &m.uploaded}
	}
	m.next.ServeHTTP(w, r)
}

func quietRegistry() http.Handler {
	return registryserver.New(registryserver.Logger(log.New(io.Discard, "", 0)))
}

func TestSyncTransferRecovery(t *testing.T) {
	b := transferBundle(t, 1)
	for _, jobs := range []int{1, 2, 4} {
		for _, point := range []string{"layer", "before-manifest", "after-manifest"} {
			t.Run(fmt.Sprintf("%s/jobs%d", point, jobs), func(t *testing.T) {
				reg := quietRegistry()
				var interrupted atomic.Bool
				meter := &transferMeter{delay: time.Millisecond}
				meter.next = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.Contains(r.URL.Path, "bootstrap-runtime-b/") && !interrupted.Load() {
						if point == "layer" && r.Method == http.MethodPatch && r.ContentLength > 1<<19 {
							_, err := io.CopyN(io.Discard, r.Body, 1<<19)
							if err != nil {
								t.Error(err)
							}
							interrupted.Store(true)
							http.Error(w, "partial upload", http.StatusBadRequest)
							return
						}
						if point != "layer" && r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/manifests/") {
							if point == "after-manifest" {
								rec := httptest.NewRecorder()
								reg.ServeHTTP(rec, r)
								if rec.Code != http.StatusCreated {
									t.Errorf("commit: %d", rec.Code)
								}
							}
							interrupted.Store(true)
							http.Error(w, "interrupted", http.StatusBadRequest)
							return
						}
					}
					reg.ServeHTTP(w, r)
				})
				opts := transferOptions(t, b, meter, jobs)
				// Seed one complete tag even when all four workers start together.
				first := *b.Manifest
				first.Artifacts = first.Artifacts[:1]
				_, err := Sync(t.Context(), &first, opts)
				require.NoError(t, err)
				_, err = Sync(t.Context(), b.Manifest, opts)
				require.Error(t, err)
				require.True(t, interrupted.Load())
				require.Eventually(t, func() bool { return meter.active.Load() == 0 }, time.Second, time.Millisecond)
				meter.uploaded.Store(0)
				meter.peak.Store(0)
				start := time.Now()
				res, err := Sync(t.Context(), b.Manifest, opts)
				require.NoError(t, err)
				t.Logf("resume bytes=%d skipped=%d elapsed=%s peak=%d", meter.uploaded.Load(), res.Skipped, time.Since(start), meter.peak.Load())
				require.Positive(t, res.Skipped)
				require.Equal(t, 4, res.Copied+res.Skipped)
				if point == "layer" {
					require.GreaterOrEqual(t, meter.uploaded.Load(), int64(1<<20))
				} else if jobs == 1 {
					require.Zero(t, meter.uploaded.Load())
				}
				if point == "after-manifest" {
					require.GreaterOrEqual(t, res.Skipped, 2)
				}
			})
		}
	}
}

// TestSyncWriterProcess runs in a separate process so that fixture construction
// and the registry's in-memory blobs are excluded from importer RSS.
func TestSyncWriterProcess(t *testing.T) {
	prefix := os.Getenv("KC_TEST_WRITER_PREFIX")
	if prefix == "" {
		t.Skip("subprocess only")
	}
	require.True(t, strings.HasPrefix(prefix, "127.0.0.1:"))
	jobs, err := strconv.Atoi(os.Getenv("KC_TEST_WRITER_JOBS"))
	require.NoError(t, err)
	m, err := Parse([]byte(os.Getenv("KC_TEST_WRITER_MANIFEST")))
	require.NoError(t, err)
	b := &Bundle{Manifest: m, path: layout.Path(os.Getenv("KC_TEST_WRITER_LAYOUT"))}
	start := time.Now()
	res, err := Sync(t.Context(), m, &SyncOptions{Registry: prefix, Bundle: b, Jobs: jobs,
		Config: &registryconfig.Config{Registry: prefix, Scheme: "http"}})
	require.NoError(t, err)
	t.Logf("us=%d copied=%d skipped=%d", time.Since(start).Microseconds(), res.Copied, res.Skipped)
}

func writerProcess(t *testing.T, ctx context.Context, opts *SyncOptions, timed bool) *exec.Cmd {
	t.Helper()
	data, err := json.Marshal(opts.Bundle.Manifest)
	require.NoError(t, err)
	args := []string{os.Args[0], "-test.v", "-test.run=^TestSyncWriterProcess$"}
	if timed {
		args = append([]string{"/usr/bin/time", "-f", "rss_kib=%M"}, args...)
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Env = append(os.Environ(), "KC_TEST_WRITER_PREFIX="+opts.Registry,
		"KC_TEST_WRITER_MANIFEST="+string(data), "KC_TEST_WRITER_LAYOUT="+string(opts.Bundle.path),
		fmt.Sprintf("KC_TEST_WRITER_JOBS=%d", opts.Jobs))
	return cmd
}

func TestSyncColdTrial(t *testing.T) {
	value := os.Getenv("KC_TEST_IMPORT_JOBS")
	if value == "" {
		t.Skip("set KC_TEST_IMPORT_JOBS to measure one cold and warm import")
	}
	jobs, err := strconv.Atoi(value)
	require.NoError(t, err)
	b := transferBundle(t, 1)
	meter := &transferMeter{next: quietRegistry(), delay: time.Millisecond}
	opts := transferOptions(t, b, meter, jobs)
	for _, expected := range []string{"copied=4 skipped=0", "copied=0 skipped=4"} {
		out, err := writerProcess(t, t.Context(), opts, true).CombinedOutput()
		require.NoError(t, err, string(out))
		require.Contains(t, string(out), expected)
		t.Logf("jobs=%d bytes=%d peak=%d requests=%d\n%s", jobs, meter.uploaded.Load(), meter.peak.Swap(0), meter.requests.Swap(0), out)
		if expected == "copied=4 skipped=0" {
			require.Positive(t, meter.uploaded.Swap(0))
		}
	}
	require.Zero(t, meter.uploaded.Load())
}

func TestSyncImmutableWriters(t *testing.T) {
	first, other := transferBundle(t, 1), transferBundle(t, 2)
	first.Manifest.Artifacts = first.Manifest.Artifacts[:1]
	other.Manifest.Artifacts = other.Manifest.Artifacts[:1]
	for _, tc := range []struct {
		name   string
		second *Bundle
		want   int32
	}{{"same", first, 2}, {"different", other, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			reg := quietRegistry()
			var heads atomic.Int32
			var mu sync.Mutex
			var committed []byte
			barrier := make(chan struct{})
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/manifests/") {
					if r.Method == http.MethodHead {
						switch heads.Add(1) {
						case 1:
							select {
							case <-barrier:
							case <-ctx.Done():
								t.Error("writers did not overlap")
							}
							http.NotFound(w, r)
							return
						case 2:
							close(barrier)
							http.NotFound(w, r)
							return
						}
					}
					if r.Method == http.MethodPut {
						mu.Lock()
						defer mu.Unlock()
						body, err := io.ReadAll(r.Body)
						if err != nil {
							t.Error(err)
							return
						}
						if committed != nil && !bytes.Equal(committed, body) {
							http.Error(w, "immutable", http.StatusConflict)
							return
						}
						committed = body
						r.Body = io.NopCloser(bytes.NewReader(body))
					}
				}
				reg.ServeHTTP(w, r)
			}))
			defer server.Close()
			defer cancel()
			var writers sync.WaitGroup
			var successes atomic.Int32
			for _, b := range []*Bundle{first, tc.second} {
				cmd := writerProcess(t, ctx, &SyncOptions{Bundle: b, Registry: strings.TrimPrefix(server.URL, "http://") + "/race"}, false)
				writers.Add(1)
				go func() {
					defer writers.Done()
					out, err := cmd.CombinedOutput()
					if err == nil {
						successes.Add(1)
					} else if !bytes.Contains(out, []byte("409")) {
						t.Errorf("writer failed: %s %v", out, err)
					}
				}()
			}
			writers.Wait()
			require.Equal(t, tc.want, successes.Load())
		})
	}
}
