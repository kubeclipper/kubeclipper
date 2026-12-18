package registry

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	registryserver "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/stretchr/testify/require"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
)

func TestVerifyCommandChartAndInputBoundaries(t *testing.T) {
	server := httptest.NewServer(registryserver.New())
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://") + "/kc"
	d, err := empty.Image.Digest()
	require.NoError(t, err)
	require.NoError(t, crane.Push(empty.Image, host+"/charts/example:1.0.0", crane.Insecure))
	path := filepath.Join(t.TempDir(), "manifest.yaml")
	require.NoError(t, os.WriteFile(path, []byte(importTestManifest+`
- type: helm-chart
  component: {kind: addon, name: example, version: 1.0.0}
  source: ghcr.io/kubeclipper/kubeclipper/charts/example:1.0.0
  target: charts/example:1.0.0
  digest: `+d.String()+"\n"), 0600))
	var out bytes.Buffer
	run := func(args ...string) error {
		out.Reset()
		cmd := NewCmdRegistry(options.IOStreams{Out: &out})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs(append([]string{"verify", "--target", host, "--target-scheme", "http", "--arch", "arm64"}, args...))
		return cmd.Execute()
	}
	require.Error(t, run())
	require.Error(t, run("--manifest", path, "--bundle", path))
	require.Error(t, run("--manifest", path, "--output", "yaml"))
	require.Error(t, run("--manifest", path, "--image-target-scheme", "http"))
	require.NoError(t, run("--manifest", path, "--deep"))
	require.Contains(t, out.String(), "matched "+host+"/charts/example:1.0.0")
	require.Contains(t, out.String(), "1/1 matched")
}

func TestVerifyCommandAndSplitPreview(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manifest.yaml")
	require.NoError(t, os.WriteFile(path, []byte(importTestManifest+`
- type: runtime-image
  component: {kind: k8s, name: k8s, version: v1.37.0}
  source: ghcr.io/kubeclipper/kubeclipper/pause:3.10
  target: pause:3.10
  platforms: ["linux/amd64"]
`), 0600))
	var out bytes.Buffer
	streams := options.IOStreams{Out: &out, ErrOut: &out}
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	flags := []string{"--manifest", path, "--target", host + "/pkg", "--image-target", host + "/img",
		"--target-scheme", "http", "--image-target-scheme", "http"}
	cmd := NewCmdRegistry(streams)
	cmd.SetArgs(append([]string{"sync", "--dry-run"}, flags...))
	require.NoError(t, cmd.Execute())
	require.Contains(t, out.String(), "-> "+host+"/img/pause:3.10")
	require.Contains(t, out.String(), "-> "+host+"/pkg/package-v2-k8s:")
	out.Reset()
	cmd = NewCmdRegistry(streams)
	cmd.SetArgs(append([]string{"verify", "--output", "json"}, flags...))
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	require.Error(t, cmd.Execute())
	var report releasemanifest.VerifyReport
	require.NoError(t, json.Unmarshal(out.Bytes(), &report), out.String())
	require.Equal(t, 5, report.Counts["missing"])
	require.Equal(t, 1, report.Counts["unresolved"])
	require.False(t, report.OK())
}
