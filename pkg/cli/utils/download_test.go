package utils

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

func TestStagePackageKeepsSourceIndependentFromCleanupDirectory(t *testing.T) {
	sourceDir := t.TempDir()
	source := filepath.Join(sourceDir, "kc-amd64.tar.gz")
	contents := []byte("package contents")
	if err := os.WriteFile(source, contents, 0600); err != nil {
		t.Fatalf("write source package: %v", err)
	}

	tempDir := t.TempDir()
	staged, cleanup, err := stagePackage(source, tempDir)
	if err != nil {
		t.Fatalf("stage package: %v", err)
	}
	defer cleanup()
	if staged == source {
		t.Fatalf("staged package reused source path %q", source)
	}
	wantPrefix := filepath.Join(tempDir, "kc-source") + string(filepath.Separator)
	if !strings.HasPrefix(staged, wantPrefix) {
		t.Fatalf("staged package path = %q, want under %q", staged, wantPrefix)
	}

	if removeErr := os.Remove(source); removeErr != nil {
		t.Fatalf("remove source package: %v", removeErr)
	}
	got, err := os.ReadFile(staged)
	if err != nil {
		t.Fatalf("read staged package after source removal: %v", err)
	}
	if !bytes.Equal(got, contents) {
		t.Fatalf("staged package contents = %q, want %q", got, contents)
	}
}

func TestPackageWaitsForFailedHooks(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "kc.tar.gz")
	if err := os.WriteFile(source, []byte("contents"), 0600); err != nil {
		t.Fatal(err)
	}
	after := "exit 42"
	err := SendPackageWithTempDir(sshutils.NewSSH(), source, []string{"local1", "local2"}, dir, nil, &after, dir)
	if err == nil || strings.Count(err.Error(), "run after hook") != 2 {
		t.Fatalf("expected both hook failures: %v", err)
	}
}

func TestReleaseCacheIsolationAndVerification(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		var name string
		switch strings.TrimSuffix(r.URL.Path, ".sha256") {
		case "/v1.7.0/kc-amd64.tar.gz":
			name = "/v1.7.0/kc-amd64.tar.gz"
		case "/v1.8.0/kc-amd64.tar.gz":
			name = "/v1.8.0/kc-amd64.tar.gz"
		case "/broken/kc-amd64.tar.gz":
			name = "/broken/kc-amd64.tar.gz"
		default:
			http.NotFound(w, r)
			return
		}
		if name != r.URL.Path {
			fmt.Fprintf(w, "%x  kc-amd64.tar.gz\n", sha256.Sum256([]byte(name)))
			return
		}
		requests.Add(1)
		if strings.HasPrefix(name, "/broken/") {
			fmt.Fprint(w, "partial")
			return
		}
		fmt.Fprint(w, name)
	}))
	defer server.Close()
	dir := t.TempDir()
	for _, v := range []string{"v1.7.0", "v1.8.0", "v1.8.0"} {
		want := "/" + v + "/kc-amd64.tar.gz"
		file, _, err := downloadFile(server.URL+want, dir)
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(file)
		if err != nil || string(data) != want {
			t.Fatalf("got %s: %v", data, err)
		}
	}
	if requests.Load() != 2 {
		t.Fatalf("cache missed: %d requests", requests.Load())
	}
	if _, _, err := downloadFile(server.URL+"/broken/kc-amd64.tar.gz", dir); err == nil || !strings.Contains(err.Error(), "SHA256 mismatch") {
		t.Fatalf("bad checksum: %v", err)
	}
	files, globErr := filepath.Glob(filepath.Join(dir, "kc-source", "*", "*"))
	if globErr != nil {
		t.Fatal(globErr)
	}
	if len(files) != 2 {
		t.Fatalf("partial download left behind: %v", files)
	}
}

func TestUnsignedURLNeverReusesStaleDownloads(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".sha256") {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, n.Add(1))
	}))
	defer srv.Close()
	dir := t.TempDir()
	for i := 1; i <= 2; i++ {
		f, _, err := downloadFile(srv.URL+"/master/kc-arm64.tar.gz", dir)
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(f)
		if err != nil || string(b) != fmt.Sprint(i) {
			t.Fatalf("stale content %s: %v", b, err)
		}
	}
}

func TestConsoleReady(t *testing.T) {
	for _, tc := range []struct {
		index, api  int
		contentType string
		want        bool
	}{
		{200, 200, "application/json", true},
		{503, 200, "application/json", false},
		{200, 502, "application/json", false},
		{200, 200, "text/html", false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/index.html":
				w.WriteHeader(tc.index)
			case "/apis/version":
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.api)
			default:
				http.NotFound(w, r)
			}
		}))
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		addr, ok := srv.Listener.Addr().(*net.TCPAddr)
		if !ok {
			t.Fatal("expected TCP listener")
		}
		err := ConsoleReady(ctx, nil, "", addr.Port)
		cancel()
		srv.Close()
		if (err == nil) != tc.want {
			t.Fatalf("probe %+v: %v", tc, err)
		}
	}
}

func TestReleaseMatrix(t *testing.T) {
	data := `{"kc":"v1.8.0","arch":"amd64","kubernetes":"v1.38.0","containerd":"2.3.8","calico":"v3.33.1","etcd":"3.6.18","caddy":"2.11.9","registry":"3.1.4"}`
	for _, ref := range []string{"master", "v1.8.0"} {
		for arch, machine := range map[string]string{"amd64": "x86_64", "arm64": "aarch64"} {
			for _, version := range []string{"v1.36.8", "v1.37.4", "v1.38.0"} {
				release := strings.NewReplacer("v1.8.0", ref, "amd64", arch, "v1.38.0", version).Replace(data)
				if err := ValidateRelease(release, machine); err != nil {
					t.Errorf("%s %s %s: %v", ref, machine, version, err)
				}
			}
		}
	}
	for _, version := range []string{"v1.35.0", "v1.36.7", "v1.37.0", "v1.38.0-rc.1", "v1.39.0"} {
		if err := ValidateRelease(strings.Replace(data, "v1.38.0", version, 1), "amd64"); err == nil {
			t.Errorf("accepted unsupported Kubernetes version %s", version)
		}
	}
	if err := ValidateRelease(data, "aarch64"); err == nil {
		t.Fatal("accepted wrong architecture")
	}
	for _, v := range []string{"v1.8.0", "v1.38.0", "2.3.8", "v3.33.1", "3.6.18", "2.11.9", "3.1.4"} {
		if err := ValidateRelease(strings.Replace(data, v, "invalid", 1), "amd64"); err == nil {
			t.Fatalf("accepted invalid %s", v)
		}
	}
}

func TestDefaultVersion(t *testing.T) {
	for _, tt := range []struct {
		name      string
		available []string
		want      string
	}{
		{"k8s", []string{"v1.39.0-alpha.1", "v1.36.8", "v1.38.0", "v1.37.4"}, "v1.38.0"},
		{"k8s", []string{"v1.36.8"}, "v1.36.8"},
		{"k8s", []string{"v1.38.0-rc.1"}, ""},
		{"containerd", []string{"2.2.4", "2.3.8"}, "2.3.8"},
		{"calico", []string{"v3.31.5", "v3.33.1"}, "v3.33.1"},
		{"docker", []string{"20.10.0"}, "20.10.0"},
	} {
		if got := DefaultVersion(tt.name, tt.available); got != tt.want {
			t.Errorf("%s got %q, want %q", tt.name, got, tt.want)
		}
	}
}
