//go:build ignore

// Only run inside the disposable container created by run.sh.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/pflag"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/sudo"

	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

func check(e error) {
	if e != nil {
		panic(e)
	}
}

func checkRemoteFailure(s *sshutils.SSH, host string) {
	result, err := sshutils.SSHCmdWithSudo(s, host, "printf output; printf failure >&2; exit 42")
	if err == nil || result.ExitCode != 42 || result.Stdout != "output" || !strings.Contains(result.Stderr, "failure") {
		panic("lost remote exit status or output")
	}

	// The probe and sshd share a disposable container. Verify we timed out
	// during command execution, not during authentication.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	_, err = sshutils.SSHCmdWithSudoContext(ctx, s, host, "touch /root/started && sleep 20")
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 8*time.Second {
		panic("remote command deadline not honored")
	}
	_, err = os.Stat("/root/started")
	check(err)
	result, err = sshutils.SSHCmdWithSudo(s, host, "printf recovered")
	check(err)
	if result.Stdout != "recovered" {
		panic("unexpected output after cancellation")
	}
	fmt.Println("PASS remote exit status, timeout and subsequent command")
}

// Use sshd's real listener and model a minimal system where only root can
// query systemd. The probe runs inside the disposable SSH fixture.
func checkAgentReadiness(s *sshutils.SSH, host string, port int) {
	const systemctl = "/usr/local/bin/systemctl"
	const script = `#!/bin/sh
[ "$*" = "is-active --quiet kc-agent" ] || exit 2
[ "$(id -u)" = 0 ] || exit 1
[ ! -f /root/agent-inactive ] || exit 3
`
	check(os.WriteFile(systemctl, []byte(script), 0755))
	defer os.Remove(systemctl)
	check(utils.WaitAgent(s, host, port, 10*time.Second))
	check(os.WriteFile("/root/agent-inactive", nil, 0600))
	if err := utils.WaitAgent(s, host, port, 10*time.Second); err == nil {
		panic("accepted inactive agent with an open port")
	}
	fmt.Println("PASS privileged agent readiness and inactive service rejection")
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "precheck" {
		var flags options.SSHFlags
		flags.AddFlags(pflag.CommandLine)
		check(pflag.CommandLine.Parse(os.Args[2:]))
		targets := os.Getenv("PROBE_HOSTS")
		if targets == "" {
			targets = "127.0.0.1"
		}
		hosts := strings.Split(targets, ",")
		access, err := flags.Targets(hosts, nil, false)
		check(err)
		check(sudo.CheckHosts(hosts, access, options.IOStreams{In: os.Stdin, Out: os.Stdout, ErrOut: os.Stderr}, sshutils.SSHCmdWithSudo))
		return
	}

	h := "127.0.0.1"
	for _, user := range []string{"free", "pw", "no", "cached", "bad"} {
		login := &sshutils.SSH{User: user, Port: 2287, PkFile: "/key"}
		if user != "free" {
			login.SudoPasswordFile = "/secret"
		}
		if user == "bad" {
			login.SudoPasswordFile = "/bad"
		}
		s := sshutils.ForHosts(map[string]*sshutils.SSH{h: login, "127.0.0.3": sshutils.NewSSH()})
		result, e := sshutils.SSHCmdWithSudo(s, h, "test \"$(id -u)\" = 0 && printf '%s' 'literal && $HOME' | cat > /root/check && cat /root/check")
		dest := "/root/data with ' && chars/" + user
		if user == "no" || user == "bad" {
			if e == nil {
				panic("accepted denied sudo")
			}
			if e = sshutils.InstallConfig(s, h, dest, "never"); e == nil {
				panic("accepted denied install")
			}
			if _, e = os.Stat(dest); !os.IsNotExist(e) {
				panic("unauthorized file")
			}
			fmt.Println("PASS denied", user)
			continue
		}
		check(e)
		if result.Stdout != "literal && $HOME" {
			panic(result.Stdout)
		}
		if user == "pw" {
			checkAgentReadiness(s, h, login.Port)
			checkRemoteFailure(s, h)
		}
		data := strings.Repeat("data\n\x00$(abc)\xff&&", 120000)
		check(sshutils.InstallConfig(s, h, dest, data))
		check(s.DownloadSudo(h, "/out", dest))
		b, e := os.ReadFile("/out")
		check(e)
		if !bytes.Equal(b, []byte(data)) {
			panic("contents")
		}
		st, e := os.Stat(dest)
		check(e)
		if st.Mode().Perm() != 0600 {
			panic("mode")
		}
		check(s.CopySudo(h, "/out", dest))
		b, e = os.ReadFile(dest)
		check(e)
		if !bytes.Equal(b, []byte(data)) {
			panic("copy")
		}
		fmt.Println("PASS", user)
	}
}
