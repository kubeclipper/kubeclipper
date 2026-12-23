package sudo

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

// A non-interactive stdin can never answer the sudo password prompt; the
// precheck used to spin there forever burning CPU and log (R21: 1.5GB of
// prompt spam in four minutes). It must fail fast with the reason instead of
// looping, and it must fail rather than hang when the target is unreachable.
func TestPreCheckErrorFailsFastOnUnreachableHost(t *testing.T) {
	old := time.Now()
	sshConfig := &sshutils.SSH{User: "kcprobe", PkFile: "/nonexistent/id_test"} // non-root; the bogus key path forces the real SSH path (no local fallback)
	streams := options.IOStreams{In: strings.NewReader(""), Out: &strings.Builder{}, ErrOut: &strings.Builder{}}
	// An unresolvable host fails the SSH dial instantly; the refusal must
	// surface as a precheck failure, not a prompt loop.
	err := PreCheckError("sudo", sshConfig, streams, []string{"kc-sudo-test-host.invalid"})
	if err == nil {
		t.Fatal("sudo precheck against a refused host returned nil, want an error")
	}
	if strings.Contains(err.Error(), "a password is required") {
		t.Fatalf("dial failure misclassified as password prompt: %v", err)
	}
	if time.Since(old) > 30*time.Second {
		t.Fatal("precheck spun instead of failing fast")
	}
}

func TestCheckHostsChecksEffectiveUIDAndCollectsFailures(t *testing.T) {
	old := options.AssumeYes
	options.AssumeYes = true
	defer func() { options.AssumeYes = old }()
	hosts := []string{"first", "second", "third"}
	s := &sshutils.SSH{User: "ops", Port: 22, PkFile: "key"}
	access := map[string]*sshutils.SSH{"first": s, "second": s, "third": s}
	err := CheckHosts(hosts, access, options.IOStreams{}, func(_ *sshutils.SSH, host, cmd string) (sshutils.Result, error) {
		if cmd != "id -u" {
			t.Errorf("unexpected command %q", cmd)
		}
		switch host {
		case "first":
			return sshutils.Result{Stdout: "1000\n"}, nil
		case "second":
			return sshutils.Result{Stdout: "0\n"}, nil
		default:
			return sshutils.Result{ExitCode: 1, Stderr: "permission denied"}, nil
		}
	})
	if err == nil || !strings.Contains(err.Error(), "expected effective UID 0") || !strings.Contains(err.Error(), "permission denied") || strings.Contains(err.Error(), "second") {
		t.Fatalf("unexpected result %v", err)
	}
}

func TestRejectedCredentialsKeepLastVerifiedValue(t *testing.T) {
	old := options.DefaultSSHPath
	dir := t.TempDir()
	options.DefaultSSHPath = filepath.Join(dir, "ssh.yaml")
	t.Cleanup(func() { options.DefaultSSHPath = old })
	hosts := []string{"192.0.2.1", "192.0.2.2"}
	access := map[string]*sshutils.SSH{
		hosts[0]: {User: "ops", Port: 22, Password: "previous"},
		hosts[1]: {User: "other", Port: 22, Password: "unchanged"},
	}
	require.NoError(t, options.SaveSSH(hosts, access))
	run := func(s *sshutils.SSH, host, _ string) (sshutils.Result, error) {
		if host == hosts[0] && s.Password != "new" {
			return sshutils.Result{}, sshutils.ErrLoginPassword
		}
		return sshutils.Result{Stdout: "0\n"}, nil
	}
	count := 0
	err := checkHosts(hosts, access, run, func(prompt string) (string, error) {
		count++
		require.Contains(t, prompt, "ops@192.0.2.1")
		require.NotContains(t, prompt, "previous")
		return "bad", nil
	})
	require.ErrorIs(t, err, sshutils.ErrLoginPassword)
	require.Equal(t, 2, count)
	require.Equal(t, "previous", access[hosts[0]].Password)
	saved, err := (options.SSHFlags{}).Targets(hosts, nil, false)
	require.NoError(t, err)
	require.Equal(t, "previous", saved[hosts[0]].Password)
	require.NoError(t, checkHosts(hosts, access, run, func(string) (string, error) { return "new", nil }))
	saved, err = (options.SSHFlags{}).Targets(hosts, nil, false)
	require.NoError(t, err)
	require.Equal(t, "new", saved[hosts[0]].Password)
	require.Equal(t, "unchanged", saved[hosts[1]].Password)
}

func TestDoNotPromptForNetworkOrAuthorizationFailures(t *testing.T) {
	hosts := []string{"192.0.2.1", "192.0.2.2"}
	s := &sshutils.SSH{User: "ops", Port: 22, Password: "login"}
	err := checkHosts(hosts, map[string]*sshutils.SSH{hosts[0]: s, hosts[1]: s}, func(_ *sshutils.SSH, host, _ string) (sshutils.Result, error) {
		if host == hosts[0] {
			return sshutils.Result{}, errors.New("connection refused")
		}
		return sshutils.Result{ExitCode: 1, Stderr: "user is not in the sudoers file"}, nil
	}, func(string) (string, error) { t.Fatal("unexpected password prompt"); return "", nil })
	require.Error(t, err)
	require.Contains(t, err.Error(), "connection refused")
	require.Error(t, err)
	require.Contains(t, err.Error(), "sudoers")
}

func TestMultipleInterfaces(t *testing.T) {
	one := "2: ens3 inet 192.0.2.1/24 scope global ens3\n2: ens3 inet 192.0.2.2/24 scope global secondary ens3\n"
	if multipleInterfaces(one + "3: br-ddbf3386d4cd inet 172.19.0.1/16 scope global br-ddbf3386d4cd\n") {
		t.Fatal("Docker bridge or secondary address counted as a second NIC")
	}
	if !multipleInterfaces(one + "4: br-office inet 198.51.100.1/24 scope global br-office\n") {
		t.Fatal("ordinary bridge should remain eligible")
	}
}
