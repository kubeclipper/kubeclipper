package operationv2

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/md5" //nolint:gosec // Fixtures use the digest format in the existing package manifest.
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/downloader"
)

func TestClusterPreflightOnAgentListener(t *testing.T) {
	h := &LogHandler{}
	request := verifiedRequest(corev1.AgentClusterPreflightPath, "system:kc-agent:other")
	request.Method = http.MethodPost
	response := httptest.NewRecorder()
	h.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("expected unauthorized, got %d", response.Code)
	}

	directory := t.TempDir()
	path := filepath.Join(directory, "not-created-yet", "data")
	payload, err := json.Marshal(corev1.NodePreflightRequest{DataPaths: []string{path}})
	if err != nil {
		t.Fatal(err)
	}
	request = verifiedRequest(corev1.AgentClusterPreflightPath, DefaultServerClientIdentity)
	request.Method = http.MethodPost
	request.Body = io.NopCloser(bytes.NewReader(payload))
	response = httptest.NewRecorder()
	h.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	var checks []corev1.PreflightCheck
	if err := json.Unmarshal(response.Body.Bytes(), &checks); err != nil {
		t.Fatal(err)
	}
	if len(checks) != 5 || checks[2].Name != "disk" || checks[2].Path != path || checks[2].Actual == "" || checks[3].Name != "ports" || checks[4].Status != corev1.PreflightSkipped {
		t.Fatalf("unexpected checks: %+v", checks)
	}
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("preflight changed a target path, stat: %v", err)
	}
}

func TestNodeMemorySeverity(t *testing.T) {
	for _, tc := range []struct {
		name         string
		total        uint64
		controlPlane bool
		want         corev1.PreflightStatus
	}{
		{"unreadable", 0, true, corev1.PreflightUnverified},
		{"control plane below minimum", minControlPlaneMemory - 1, true, corev1.PreflightFailed},
		{"control plane at minimum", minControlPlaneMemory, true, corev1.PreflightWarning},
		{"worker below recommendation", minControlPlaneMemory - 1, false, corev1.PreflightWarning},
		{"at recommendation", recommendedMemory, true, corev1.PreflightPassed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := checkNodeMemory(tc.total, nil, tc.controlPlane); got.Status != tc.want {
				t.Fatalf("got %+v, want %s", got, tc.want)
			}
		})
	}
}

func TestNodePortConflicts(t *testing.T) {
	root := t.TempDir()
	netDir := filepath.Join(root, "net")
	require.NoError(t, os.Mkdir(netDir, 0755))

	writeSockets := func(file, sockets string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(netDir, file), []byte("header\n"+sockets), 0600))
	}
	writeSockets("tcp",
		"0: 0100007F:192B 00000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 1\n"+
			"1: 0100007F:280A 0100007F:C000 01 00000000:00000000 00:00000000 00000000 0 0 2\n")

	// A worker ignores the API-server listener and an established kubelet connection.
	worker := checkNodePorts(false, root)
	require.Equal(t, corev1.PreflightPassed, worker.Status)
	require.Equal(t, "10250", worker.Actual)

	writeSockets("tcp6",
		"0: 00000000000000000000000000000000:192B 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 3\n"+
			"1: 00000000000000000000000000000000:280A 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 4\n")
	controlPlane := checkNodePorts(true, root)
	require.Equal(t, corev1.PreflightFailed, controlPlane.Status)
	require.Equal(t, "TCP ports already in use: 6443, 10250", controlPlane.Reason)
	worker = checkNodePorts(false, root)
	require.Equal(t, corev1.PreflightFailed, worker.Status)
	require.Equal(t, "TCP ports already in use: 10250", worker.Reason)

	writeSockets("tcp6", "")
	writeSockets("tcp", "invalid socket row\n")
	require.Equal(t, corev1.PreflightUnverified, checkNodePorts(true, root).Status)
}

func TestContainerdRequirementsUseSelectedArchive(t *testing.T) {
	if runtime.GOOS != "linux" || elfMachines[runtime.GOARCH] == 0 {
		t.Skip("requires a Linux ELF for the supported architecture")
	}
	// Use a real ELF from the test host to exercise custom archive inspection without network downloads.
	binary, err := os.ReadFile("/bin/true")
	require.NoError(t, err)
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	files := tar.NewWriter(gz)
	require.NoError(t, files.WriteHeader(&tar.Header{Name: "usr/local/bin/containerd", Mode: 0755, Size: int64(len(binary))}))
	_, err = files.Write(binary)
	require.NoError(t, err)
	require.NoError(t, files.Close())
	require.NoError(t, gz.Close())
	digest := fmt.Sprintf("%x", md5.Sum(archive.Bytes())) //nolint:gosec // Build a fixture digest in the existing package format.
	onlineDigest := "68b605f38d44d4a3b4ad3b7fb462c171"
	if runtime.GOARCH == "arm64" {
		onlineDigest = "a52b73602796dfdf7d99170a90ba591b"
	}
	var archiveReads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/online/containerd/2.2.4/" + runtime.GOARCH + "/manifest.json":
			fmt.Fprintf(w, `[{"name":"configs.tar.gz","digest":"%s"}]`, onlineDigest)
		case "/containerd/2.2.4/" + runtime.GOARCH + "/manifest.json":
			fmt.Fprintf(w, `[{"name":"configs.tar.gz","digest":"%s"}]`, digest)
		case "/containerd/2.2.4/" + runtime.GOARCH + "/configs.tar.gz":
			archiveReads.Add(1)
			_, writeErr := w.Write(archive.Bytes())
			assert.NoError(t, writeErr)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	originalSource := downloader.CloudStaticServer
	downloader.CloudStaticServer = server.URL + "/online"
	downloader.SetOptions(&downloader.Options{Address: server.URL})
	t.Cleanup(func() {
		downloader.CloudStaticServer = originalSource
		downloader.SetOptions(nil)
	})

	online, err := containerdRequirements(t.Context(), "2.2.4", false)
	require.NoError(t, err)
	require.NotNil(t, online.minimum)
	require.Equal(t, "2.34", online.minimum.String())
	custom, err := containerdRequirements(t.Context(), "2.2.4", true)
	require.NoError(t, err)
	require.Equal(t, int32(1), archiveReads.Load())
	direct, err := inspectContainerdArchive(bytes.NewReader(archive.Bytes()), digest, elfMachines[runtime.GOARCH])
	require.NoError(t, err)
	require.Equal(t, direct, custom)
	_, err = inspectContainerdArchive(bytes.NewReader(archive.Bytes()), onlineDigest, elfMachines[runtime.GOARCH])
	require.Error(t, err)
	require.Contains(t, err.Error(), "does not match its manifest digest")
}
