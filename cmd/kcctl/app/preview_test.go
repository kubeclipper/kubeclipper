package app

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
)

func runPreview(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	cmd := NewKubeClipperCommand(strings.NewReader(""), &out, &out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestRemovedInstallerFlags(t *testing.T) {
	for _, args := range [][]string{{"deploy", "--tls=false"}, {"join", "--resume"}, {"join", "--replace"}, {"drain", "--isolated-server"}} {
		if _, err := runPreview(t, args...); err == nil || !strings.Contains(err.Error(), "unknown flag") {
			t.Errorf("expected unknown flag for %v, got %v", args, err)
		}
	}
}

func TestDeployPreview(t *testing.T) {
	dir := t.TempDir()
	old := options.DefaultSSHPath
	options.DefaultSSHPath = filepath.Join(dir, "ssh.yaml")
	t.Cleanup(func() { options.DefaultSSHPath = old })
	secret := filepath.Join(dir, "initial")
	const value = "TestOnly123"
	if err := os.WriteFile(secret, []byte(value+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := runPreview(t, "deploy", "--server", "192.0.2.1,192.0.2.2", "--agent", "north:192.0.2.1,192.0.2.3", "--dry-run", "--ssh-user", "ops", "--ssh-password", value, "--initial-password-file", secret, "--ip-detect", "interface=mgmt")
	if err != nil || strings.Contains(out, value) {
		t.Fatalf("unexpected preview error or credential disclosure: %v", err)
	}
	for _, want := range []string{"server+agent", "region=north", "ssh ops@192.0.2.2:22", "interface=mgmt (follows agent)", "Servers 2, agents 2"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s", want)
		}
	}
	if _, err = os.Stat(options.DefaultSSHPath); !os.IsNotExist(err) {
		t.Fatal("preview saved SSH settings")
	}
	out, err = runPreview(t, "deploy", "--help")
	if err != nil || strings.Contains(out, options.NewDeployOptions().AuthenticationOpts.InitialPassword) {
		t.Fatal("invalid deploy help or exposed admin password")
	}
	for _, s := range []string{"SSH access:", "Networking:", "Package registry:", "--initial-password-file"} {
		if !strings.Contains(out, s) {
			t.Errorf("missing help for %s", s)
		}
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--agent", "192.0.2.1"}, "kcctl join"},
		{[]string{"--server", ""}, "--server"},
		{[]string{"--server", "192.0.2.1:8080"}, "without ports"},
		{[]string{"--server", "192.0.2.1", "--oplog-dir", "/var/log"}, "--oplog-dir"},
		{[]string{"--server", "192.0.2.1", "--etcd-data-dir", "/var/lib"}, "--etcd-data-dir"},
		{[]string{"--initial-password", value, "--initial-password-file", secret}, "choose either"},
		{[]string{"--server", "192.0.2.1", "--initial-password", "bad"}, "uppercase"},
	} {
		_, err := runPreview(t, append([]string{"deploy", "--dry-run"}, tc.args...)...)
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), value) {
			t.Errorf("expected error mentioning %q", tc.want)
		}
	}
}

func TestAgentPreviewsOnlyReadPlatform(t *testing.T) {
	const id = "22222222-2222-4222-8222-222222222222"
	const node = `{"metadata":{"name":"` + id + `","annotations":{"kubeclipper.io/management-address":"192.0.2.2"}}}`
	var lists atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected %s", r.Method)
			w.WriteHeader(405)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/configmaps/kubeclipper-config"):
			fmt.Fprint(w, `{"data":{"PlatformConfiguration":"consolePort: 80\ntempDir: /tmp/kc\netcd: {clientPort: 12379, peerPort: 12380, metricsPort: 12381, dataDir: /var/lib/kc-etcd}\nopLog: {dir: /var/log/kc-agent}\nnetworking:\n  ipDetect: interface=mgmt\ndefaultRegion: east"}}`)
		case strings.HasSuffix(r.URL.Path, "/servers"):
			fmt.Fprint(w, `{"packageRegistry":"registry.example.com/kc","items":[{"id":"11111111-1111-4111-8111-111111111111","phase":"active","ready":true,"hostname":"a","endpoint":"https://192.0.2.1:8080","managementAddress":"192.0.2.1","memberID":"1","clusterID":"2"}]}`)
		case strings.HasSuffix(r.URL.Path, "/nodes"):
			lists.Add(1)
			fmt.Fprint(w, `{"items":[`+node+`]}`)
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer api.Close()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config")
	data := fmt.Sprintf(`{"servers":{"a":{"server":%q}},"users":{"a":{"token":"test"}},"contexts":{"a":{"server":"a","user":"a"}},"current-context":"a"}`, api.URL)
	if err := os.WriteFile(cfg, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"join", "--agent", "192.0.2.3"}, "region=east"},
		{[]string{"drain", "--agent", id + ",192.0.2.2"}, "Would remove agent " + id + " on 192.0.2.2"},
		{[]string{"clean", "--all"}, "agent=" + id},
	} {
		lists.Store(0)
		out, err := runPreview(t, append(tc.args, "--dry-run", "--config", cfg)...)
		if lists.Load() != 1 {
			t.Errorf("%s made %d node lists", tc.args[0], lists.Load())
		}
		if err != nil || strings.Count(out, tc.want) != 1 {
			t.Errorf("%s: %v %s", tc.args[0], err, out)
		}
	}
	if got, err := os.ReadFile(cfg); err != nil || string(got) != data {
		t.Fatal("preview changed login configuration")
	}
}
