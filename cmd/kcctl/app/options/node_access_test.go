package options

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

func localInventory(t *testing.T) string {
	t.Helper()
	old := DefaultDeployConfigPath
	dir := t.TempDir()
	DefaultDeployConfigPath = filepath.Join(dir, "deploy-config.yaml")
	t.Cleanup(func() { DefaultDeployConfigPath = old })
	return dir
}

func TestSSHInventory(t *testing.T) {
	dir := localInventory(t)
	password := filepath.Join(dir, "password")
	require.NoError(t, os.WriteFile(password, []byte("login-secret\n"), 0600))
	input := "defaults: {user: ops, privateKey: /keys/default, port: 2222}\nhosts:\n  192.0.2.1: {passwordFile: " + password + ", sudoPasswordFile: /sudo}\n  192.0.2.2: {user: ubuntu}\n  127.0.0.1: {connection: local}\n"
	require.NoError(t, os.WriteFile(sshPath(), []byte(input), 0600))
	var opts SSHFlags
	hosts := []string{"192.0.2.1", "192.0.2.2", "127.0.0.1"}
	targets, err := opts.Targets(hosts, nil, false)
	require.NoError(t, err)
	a, b := targets[hosts[0]], targets[hosts[1]]
	require.Equal(t, "login-secret", a.Password)
	require.Empty(t, a.PkFile)
	require.Equal(t, "/sudo", a.SudoPasswordFile)
	require.Equal(t, "ubuntu", b.User)
	require.Equal(t, 2222, b.Port)
	require.Equal(t, "/keys/default", b.PkFile)
	require.Empty(t, b.Password)
	require.NoError(t, SaveSSH(hosts, targets))
	original, err := os.ReadFile(sshPath())
	require.NoError(t, err)
	require.Equal(t, input, string(original))
	flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
	opts.AddFlags(flags)
	require.NoError(t, flags.Parse([]string{"--passwd", "one-time", "--ssh-port", "2022"}))
	override, err := opts.Targets(hosts, nil, false)
	require.NoError(t, err)
	require.Empty(t, override[hosts[0]].PasswordFile)
	require.Empty(t, override[hosts[1]].PkFile)
	require.Equal(t, 2022, override[hosts[1]].Port)
	require.True(t, sshutils.SSHToCmd(override[hosts[2]], hosts[2]))
	require.NoError(t, SaveSSH(hosts[:1], override))
	data, err := os.ReadFile(sshPath())
	require.NoError(t, err)
	require.NotContains(t, string(data), "one-time")
	require.NotContains(t, string(data), "login-secret")
	info, err := os.Stat(sshPath())
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	saved, err := (SSHFlags{}).Targets(hosts, nil, false)
	require.NoError(t, err)
	require.NoError(t, saved[hosts[0]].ValidateTarget(hosts[0]))
	require.Equal(t, "one-time", saved[hosts[0]].Password)
	require.Equal(t, "ubuntu", saved[hosts[1]].User)
}

func TestSSHInventoryRejectsInvalidTargets(t *testing.T) {
	localInventory(t)
	for _, item := range []string{"connection: local", "connection: invalid", "privateKey: /key, passwordFile: /pw", "password: plaintext", "passwordFile: /missing/kc-test-password"} {
		require.NoError(t, os.WriteFile(sshPath(), []byte("hosts: {192.0.2.1: {"+item+"}}"), 0600))
		_, err := (SSHFlags{}).Targets([]string{"192.0.2.1"}, nil, false)
		require.Error(t, err)
	}
}

func TestSSHStaysOutOfTopology(t *testing.T) {
	localInventory(t)
	c := NewDeployOptions()
	c.ServerIPs = []string{"192.0.2.1"}
	c.SSHConfig = &sshutils.SSH{User: "operator", PkFile: "/key", Password: "secret", PkPassword: "phrase", PrivateKey: "private"}
	data, err := yaml.Marshal(c)
	require.NoError(t, err)
	require.NotContains(t, string(data), "ssh:")
	require.NoError(t, c.Write())
	data, err = os.ReadFile(DefaultDeployConfigPath)
	require.NoError(t, err)
	require.NotContains(t, string(data), "ssh:")
	require.Equal(t, "secret", c.SSHConfig.Password)
	require.NoError(t, yaml.Unmarshal([]byte("ssh: {password: ignored}\n"), &c))
	require.Equal(t, "secret", c.SSHConfig.Password)
}

func TestBase64SSHCredentialsStayOnTheirHost(t *testing.T) {
	dir := localInventory(t)
	hosts := []string{"192.0.2.10", "192.0.2.11"}
	s := &sshutils.SSH{User: "admin", Port: 2222, PkFile: "/key", HostKey: "SHA256:test", Password: "login-value", PkPassword: "phrase-value", SudoPassword: "sudo-value"}
	require.NoError(t, SaveSSH(hosts[:1], map[string]*sshutils.SSH{hosts[0]: s}))
	data, err := os.ReadFile(sshPath())
	require.NoError(t, err)
	for field, secret := range map[string]string{
		"password":           s.Password,
		"privateKeyPassword": s.PkPassword,
		"sudoPassword":       s.SudoPassword,
	} {
		require.NotContains(t, string(data), secret)
		require.Contains(t, string(data), field+": "+base64.StdEncoding.EncodeToString([]byte(secret)))
	}
	keyPath := filepath.Join(dir, "ssh.key")
	require.NoFileExists(t, keyPath)
	info, err := os.Stat(sshPath())
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	targets, err := (SSHFlags{}).Targets(hosts, nil, false)
	require.NoError(t, err)
	got := targets[hosts[0]]
	require.Equal(t, s.Password, got.Password)
	require.Equal(t, s.PkPassword, got.PkPassword)
	require.Equal(t, s.SudoPassword, got.SudoPassword)
	require.Equal(t, s.HostKey, got.HostKey)
	require.Empty(t, targets[hosts[1]].Password)
	require.NoError(t, SaveSSH(hosts[:1], targets))
	again, err := os.ReadFile(sshPath())
	require.NoError(t, err)
	require.Equal(t, data, again)
	require.NoError(t, os.Chmod(sshPath(), 0644))
	_, err = (SSHFlags{}).Targets(hosts, nil, false)
	require.Error(t, err)
	require.Contains(t, err.Error(), "0600")
	require.NoFileExists(t, keyPath)
}

func TestInvalidBase64DoesNotPrintCredentials(t *testing.T) {
	localInventory(t)
	const host = "192.0.2.1"
	require.NoError(t, os.WriteFile(sshPath(), []byte("hosts: {192.0.2.1: {password: bad-secret}}"), 0600))
	_, err := (SSHFlags{}).Targets([]string{host}, nil, false)
	require.Error(t, err)
	require.Contains(t, err.Error(), "password")
	require.NotContains(t, err.Error(), "bad-secret")
}

func TestSSHOverrideDoesNotReusePasswordFiles(t *testing.T) {
	dir := localInventory(t)
	path := filepath.Join(dir, "login")
	require.NoError(t, os.WriteFile(path, []byte("only-for-ops"), 0600))
	hosts := []string{"127.0.0.1"}
	require.NoError(t, os.WriteFile(sshPath(), []byte("hosts: {127.0.0.1: {user: ops, passwordFile: "+path+", sudoPasswordFile: /sudo, hostKey: fingerprint}}"), 0600))
	for _, arg := range []string{"--user=alice", "--ssh-port=2222"} {
		var opts SSHFlags
		flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
		opts.AddFlags(flags)
		require.NoError(t, flags.Parse([]string{arg}))
		targets, err := opts.Targets(hosts, nil, false)
		require.NoError(t, err)
		s := targets[hosts[0]]
		require.Empty(t, s.Password)
		require.Empty(t, s.SudoPasswordFile)
		require.Error(t, s.ValidateTarget(hosts[0]))
		if s.Port == 22 {
			require.Equal(t, "fingerprint", s.HostKey)
		}
	}
}

func TestParallelSSHUpdates(t *testing.T) {
	localInventory(t)
	hosts := make([]string, 20)
	for i := range hosts {
		hosts[i] = fmt.Sprintf("192.0.2.%d", i+1)
	}
	errs := sshutils.HostErrors(hosts, func(host string) error {
		return SaveSSH([]string{host}, map[string]*sshutils.SSH{host: {User: "ops", Port: 22, PkFile: "/key", HostKey: "fingerprint-" + host}})
	})
	for _, err := range errs {
		require.NoError(t, err)
	}
	cfg, err := readSSHFile()
	require.NoError(t, err)
	require.Len(t, cfg.Hosts, len(hosts))
	for _, host := range hosts {
		require.Equal(t, "fingerprint-"+host, cfg.Hosts[host].HostKey)
	}
}
