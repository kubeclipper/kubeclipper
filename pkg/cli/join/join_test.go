package join

import (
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
	o.deployConfig.ServerIPs = []string{"10.0.0.1"}
	o.deployConfig.Config = "deploy-config.yaml"
	o.parseAgent = options.Agents{
		"10.0.0.2": {Region: "default"},
	}
	o.sshConfig = &sshutils.SSH{Password: "secret"}

	if err := o.ValidateArgs(&cobra.Command{}); err == nil {
		t.Fatalf("ValidateArgs() expected packageRegistry error")
	}

	o.deployConfig.PackageRegistry = "registry.local:5000"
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

func TestReadJoinConfigPackageRegistry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "join-config.yaml")
	if err := os.WriteFile(path, []byte("packageRegistry: registry.local:5000\nagents:\n  10.0.0.2: {}\n"), 0644); err != nil {
		t.Fatalf("write join config: %+v", err)
	}
	cfg, err := readJoinConfig(path)
	if err != nil {
		t.Fatalf("readJoinConfig() error: %+v", err)
	}
	if cfg.PackageRegistry != "registry.local:5000" {
		t.Fatalf("PackageRegistry = %q, want registry.local:5000", cfg.PackageRegistry)
	}
}
func TestJoinUsesSeparateLoginsAndKeepsAIO(t *testing.T) {
	old := options.DefaultDeployConfigPath
	dir := t.TempDir()
	options.DefaultDeployConfigPath = filepath.Join(dir, "deploy-config.yaml")
	t.Cleanup(func() { options.DefaultDeployConfigPath = old })
	path := filepath.Join(dir, "ssh.yaml")
	if err := os.WriteFile(path, []byte("hosts:\n  127.0.0.1: {connection: local}\n  192.0.2.1: {user: ops, privateKey: /key1}\n  192.0.2.2: {user: admin, port: 2222, privateKey: /key2}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	o := NewJoinOptions(options.IOStreams{})
	o.parseAgent = options.Agents{"192.0.2.1": {}, "192.0.2.2": {}}
	if err := o.resolveAccess(nil); err != nil {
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
	if err := o.resolveAccess(nil); err != nil {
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
	o.deployConfig.ServerIPs = []string{"192.0.2.10"}
	o.deployConfig.PackageRegistry = "example.com/kc"
	o.deployConfig.Agents = options.Agents{"192.0.2.1": {}}
	o.parseAgent = options.Agents{"192.0.2.1": {}}
	o.sshConfig = &sshutils.SSH{User: "ops", Password: "new-login", Port: 22}
	if err := o.ValidateArgs(&cobra.Command{}); err == nil || !strings.Contains(err.Error(), "already deployed") {
		t.Fatalf("unexpected validation result: %v", err)
	}
}
