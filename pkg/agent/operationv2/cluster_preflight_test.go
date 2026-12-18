package operationv2

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	agentclient "github.com/kubeclipper/kubeclipper/pkg/simple/client/agent"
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
	payload, err := json.Marshal(agentclient.NodePreflightRequest{DataPaths: []string{path}})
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
	if len(checks) != 5 || checks[2].Name != "disk" || checks[2].Path != path || checks[2].Actual == "" || checks[3].Name != "ports" || checks[4].Status != corev1.PreflightUnverified {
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
			got := checkNodeMemory(tc.total, nil, tc.controlPlane)
			if got.Status == corev1.PreflightWarning && (got.ReasonCode != "BelowRecommended" || got.ThresholdBytes != recommendedMemory) {
				t.Fatalf("missing stable warning identity: %+v", got)
			}
			if got.Status != tc.want {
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
