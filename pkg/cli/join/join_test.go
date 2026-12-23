package join

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

func TestJoinOptionsValidateArgsRequiresPackageRegistry(t *testing.T) {
	o := NewJoinOptions(options.IOStreams{})
	o.deployment.ServerIPs = []string{"10.0.0.1"}
	o.parseAgent = options.Agents{
		"10.0.0.2": {Region: "default"},
	}
	o.sshConfig = &sshutils.SSH{User: "ops", Port: 22, Password: "secret"}

	if err := o.ValidateArgs(&cobra.Command{}); err == nil {
		t.Fatalf("ValidateArgs() expected packageRegistry error")
	}

	o.deployment.PackageRegistry = "registry.local:5000"
	if err := o.ValidateArgs(&cobra.Command{}); err != nil {
		t.Fatalf("ValidateArgs() unexpected error: %+v", err)
	}
}

func TestJoinCommandExposesPackageRegistryFlag(t *testing.T) {
	cmd := NewCmdJoin(options.IOStreams{})
	if cmd.Flags().Lookup("package-registry") == nil {
		t.Fatalf("join command must expose --package-registry")
	}
}

func TestJoinFlagsOnly(t *testing.T) {
	cmd := NewCmdJoin(options.IOStreams{})
	require.Nil(t, cmd.Flags().Lookup("join-config"))
	for _, flag := range []string{"float-ip", "agent", "agent-log-port", "ip-detect", "node-ip-detect"} {
		require.NotNil(t, cmd.Flags().Lookup(flag))
	}
}

func TestJoinUsesSeparateLoginsAndKeepsAIO(t *testing.T) {
	old := options.DefaultSSHPath
	dir := t.TempDir()
	options.DefaultSSHPath = filepath.Join(dir, "ssh.yaml")
	t.Cleanup(func() { options.DefaultSSHPath = old })
	path := filepath.Join(dir, "ssh.yaml")
	if err := os.WriteFile(path, []byte("hosts:\n  127.0.0.1: {connection: local}\n  192.0.2.1: {user: ops, privateKey: /key1}\n  192.0.2.2: {user: admin, port: 2222, privateKey: /key2}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	o := NewJoinOptions(options.IOStreams{})
	o.parseAgent = options.Agents{"192.0.2.1": {}, "192.0.2.2": {}}
	if err := o.resolveAccess(); err != nil {
		t.Fatal(err)
	}
	a, b := o.sshConfig.ForHost("192.0.2.1"), o.sshConfig.ForHost("192.0.2.2")
	require.Equal(t, "ops", a.User)
	require.Equal(t, 22, a.Port)
	require.Equal(t, "/key1", a.PkFile)
	require.Equal(t, "admin", b.User)
	require.Equal(t, 2222, b.Port)
	require.Equal(t, "/key2", b.PkFile)
	flags := pflag.NewFlagSet("join", pflag.ContinueOnError)
	o.sshFlags.AddFlags(flags)
	if err := flags.Parse([]string{"--pk-file", "key3", "--user", "alice", "--pk-passwd", "hiddenPhrase"}); err != nil {
		t.Fatal(err)
	}
	o.parseAgent = options.Agents{"192.0.2.3": {}}
	if err := o.resolveAccess(); err != nil {
		t.Fatal(err)
	}
	if err := options.SaveSSH(o.parseAgent.ListIP(), o.targets); err != nil {
		t.Fatal(err)
	}
	saved, err := (options.SSHFlags{}).Targets([]string{"127.0.0.1", "192.0.2.1", "192.0.2.3"}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	remote := saved["192.0.2.3"]
	if remote.User != "alice" || !filepath.IsAbs(remote.PkFile) || remote.PkPassword != "hiddenPhrase" || saved["192.0.2.1"].User != "ops" || !sshutils.SSHToCmd(saved["127.0.0.1"], "127.0.0.1") {
		t.Fatal("bad local SSH config after join")
	}
}

func TestRejectExistingAgentBeforeSSH(t *testing.T) {
	o := NewJoinOptions(options.IOStreams{})
	o.deployment.ServerIPs = []string{"192.0.2.10"}
	o.deployment.PackageRegistry = "example.com/kc"
	o.deployment.Agents = options.Agents{"192.0.2.1": {}}
	o.parseAgent = options.Agents{"192.0.2.1": {}}
	o.sshConfig = &sshutils.SSH{User: "ops", Password: "new-login", Port: 22}
	if err := o.ValidateArgs(&cobra.Command{}); err == nil || !strings.Contains(err.Error(), "ambiguous agent management address") {
		t.Fatalf("unexpected validation result: %v", err)
	}
}

func TestJoinNetworkDefaults(t *testing.T) {
	const mgmt, data = "interface=^eth0$", "cidr=10.0.0.0/8"
	for _, tc := range []struct{ saved, node, agentOverride, nodeOverride, want, wantNode string }{
		{"", "", "", "", "first-found", "first-found"},
		{mgmt, data, "", "", mgmt, data},
		{mgmt, data, "first-found", "", "first-found", data},
		{mgmt, "", data, "", data, data},
		{mgmt, data, "", mgmt, mgmt, mgmt},
	} {
		o := NewJoinOptions(options.IOStreams{})
		o.deployment.ServerIPs = []string{"10.1.2.3"}
		o.deployment.IPDetect, o.deployment.NodeIPDetect = tc.saved, tc.node
		o.ipDetect, o.nodeIPDetect = tc.agentOverride, tc.nodeOverride
		require.NoError(t, o.resolveNetwork())
		cfg, err := o.agentDeployment().GetKcAgentConfigTemplateContent(options.Metadata{Region: "test"})
		require.NoError(t, err)
		require.Contains(t, cfg, "ipDetect: \""+tc.want+"\"")
		require.Contains(t, cfg, "nodeIPDetect: \""+tc.wantNode+"\"")
		require.Equal(t, tc.saved, o.deployment.IPDetect)
		require.Equal(t, tc.node, o.deployment.NodeIPDetect)
	}
}

func TestJoinReadsPlatformNetworkSettings(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected write %s", r.Method)
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/configmaps/kubeclipper-config"):
			fmt.Fprint(w, `{"data":{"PlatformConfiguration":"consolePort: 80\ntempDir: /tmp/kc\netcd: {clientPort: 12379, peerPort: 12380, metricsPort: 12381, dataDir: /var/lib/kc-etcd}\nopLog: {dir: /var/log/kc-agent}\nnetworking:\n  ipDetect: interface=mgmt\n  nodeIPDetect: interface=data\ndefaultRegion: north"}}`)
		case strings.HasSuffix(r.URL.Path, "/servers"):
			fmt.Fprint(w, `{"items":[{"id":"11111111-1111-4111-8111-111111111111","phase":"active","ready":true,"hostname":"a","endpoint":"https://192.0.2.1:8080","managementAddress":"192.0.2.1","memberID":"1","clusterID":"2"}]}`)
		case strings.HasSuffix(r.URL.Path, "/nodes"):
			fmt.Fprint(w, `{"items":[]}`)
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	}))
	defer server.Close()
	dir := t.TempDir()
	old := options.DefaultSSHPath
	options.DefaultSSHPath = filepath.Join(dir, "ssh.yaml")
	t.Cleanup(func() { options.DefaultSSHPath = old })
	auth := fmt.Sprintf(`{"servers":{"a":{"server":%q}},"users":{"a":{"token":"test"}},
		"contexts":{"a":{"server":"a","user":"a"}},"current-context":"a"}`, server.URL)
	cfg := filepath.Join(dir, "config")
	require.NoError(t, os.WriteFile(cfg, []byte(auth), 0600))
	for _, tc := range []struct{ flag, want string }{{"", "interface=mgmt"}, {"interface=flag", "interface=flag"}, {"", "interface=mgmt"}} {
		o := NewJoinOptions(options.IOStreams{})
		o.cliOpts.Config, o.agentFlags.Hosts = cfg, []string{"192.0.2.2"}
		o.ipDetect = tc.flag
		require.NoError(t, o.Complete())
		require.Equal(t, tc.want, o.ipDetect)
		require.Equal(t, "interface=data", o.nodeIPDetect)
		require.Equal(t, "interface=mgmt", o.deployment.IPDetect)
	}
}
