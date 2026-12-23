/*
 *
 *  * Copyright 2021 KubeClipper Authors.
 *  *
 *  * Licensed under the Apache License, Version 2.0 (the "License");
 *  * you may not use this file except in compliance with the License.
 *  * You may obtain a copy of the License at
 *  *
 *  *     http://www.apache.org/licenses/LICENSE-2.0
 *  *
 *  * Unless required by applicable law or agreed to in writing, software
 *  * distributed under the License is distributed on an "AS IS" BASIS,
 *  * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *  * See the License for the specific language governing permissions and
 *  * limitations under the License.
 *
 */

package sshutils

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/olekukonko/tablewriter"

	"golang.org/x/crypto/ssh"
)

type Result struct {
	User     string
	Host     string
	Cmd      string
	PrintCmd string
	Stdout   string
	Stderr   string
	ExitCode int
}

func (r Result) Short() string {
	return fmt.Sprintf("(run `%s` on %s@%s)", r.PrintCmd, r.User, r.Host)
}

// Deprecated
// need not use this method to check error,will automic check when command run.
func (r Result) Error() error {
	return r.error()
}

func (r Result) error() error {
	if r.ExitCode == 0 {
		return nil
	}
	if r.Stderr != "" {
		return fmt.Errorf("%s exitcode %v msg: %s", r.Short(), r.ExitCode, r.Stderr)
	}
	return fmt.Errorf("%s exitcode %v msg: %s", r.Short(), r.ExitCode, r.Stdout)
}

// Deprecated
// use Table to replace
func (r Result) String() string {
	return r.Table()
}

// Table format as table
func (r Result) Table() string {
	buff := new(bytes.Buffer)

	table := tablewriter.NewWriter(buff)
	table.SetHeader([]string{"USER", "HOST", "COMMAND", "STDOUT", "STDERR", "EXIT CODE"})
	data := [][]string{
		{r.User, r.Host, r.PrintCmd, r.Stdout, r.Stderr, strconv.Itoa(r.ExitCode)},
	}

	for _, v := range data {
		table.Append(v)
	}
	table.Render()
	return "\n" + buff.String() + "\n"
}

func (r Result) StdoutToString(place string) string {
	return strings.ReplaceAll(r.Stdout, "\n", place)
}

type SSHRunCmd func(sshConfig *SSH, host, cmd string) (Result, error)

// SSHCmdWithSudo  try to run cmd with sudo.
func SSHCmdWithSudo(sshConfig *SSH, host, cmd string) (Result, error) {
	return SSHCmdWithSudoContext(context.Background(), sshConfig, host, cmd)
}

// SSHCmdWithSudoContext runs a command with sudo and cancels the SSH session with the context.
func SSHCmdWithSudoContext(ctx context.Context, sshConfig *SSH, host, cmd string) (Result, error) {
	return runCommand(ctx, sshConfig, host, cmd, true)
}

// SSHCmd synchronously SSHs to a node running on provider and runs cmd. If there
// is no error performing the SSH, the stdout, stderr, and exit code are
// returned.
func SSHCmd(sshConfig *SSH, host, cmd string) (Result, error) {
	return SSHCmdContext(context.Background(), sshConfig, host, cmd)
}

// SSHCmdContext synchronously runs a remote command and closes the SSH connection on cancellation.
func SSHCmdContext(ctx context.Context, sshConfig *SSH, host, cmd string) (Result, error) {
	return runCommand(ctx, sshConfig, host, cmd, false)
}

func runCommand(ctx context.Context, sshConfig *SSH, host, cmd string, sudo bool) (Result, error) {
	sshConfig = sshConfig.ForHost(host)
	if SSHToCmd(sshConfig, host) {
		result, err := RunCmdAsSSHContext(ctx, cmd)
		if err != nil {
			return result, err
		}
		return result, result.error()
	}
	if err := sshConfig.ValidateTarget(host); err != nil {
		return Result{Host: host}, err
	}
	var out bytes.Buffer
	stderr, code, err := runRemote(ctx, sshConfig, host, cmd, sudo, nil, &out)
	result := Result{User: sshConfig.User, Host: host, Cmd: cmd, PrintCmd: cmd, Stdout: out.String(), Stderr: stderr, ExitCode: code}
	if err != nil {
		return result, fmt.Errorf("SSH %s@%s: %w", sshConfig.User, host, err)
	}
	return result, result.error()
}

const (
	sudoPrompt = "kcctl-sudo-password"
	sudoReady  = "kcctl-sudo-ready"
)

// runRemote owns the connection and session for commands and file streams.
// stdout is supplied by the caller so downloads never enter command logs.
func runRemote(ctx context.Context, s *SSH, host, cmd string, privileged bool,
	input io.Reader, output io.Writer) (diagnostics string, exitCode int, runErr error) {
	timeout := 10 * time.Minute
	if input != nil {
		timeout = transferTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd, password, err := remoteCommand(s, cmd, privileged, input)
	if err != nil {
		return "", -1, err
	}
	client, err := s.connectContext(ctx, host)
	if err != nil {
		if ctx.Err() != nil {
			return "", -1, ctx.Err()
		}
		return "", -1, err
	}
	defer client.Close()
	stop := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stop()
	session, err := client.NewSession()
	if err != nil {
		if ctx.Err() != nil {
			return "", -1, ctx.Err()
		}
		return "", -1, err
	}
	defer session.Close()
	var stderr bytes.Buffer
	session.Stdout = output
	if password != "" {
		if input == nil {
			input = strings.NewReader("")
		}
		// A custom sudo policy can suppress the prompt. Bound this exchange
		// separately from the much longer command or upload deadline.
		authCtx, authCancel := context.WithCancelCause(ctx)
		defer authCancel(nil)
		timer := time.AfterFunc(time.Minute, func() { authCancel(errors.New("timed out waiting for sudo authorization")); _ = client.Close() })
		defer timer.Stop()
		err = runWithPassword(session, cmd, password, input, &stderr, timer)
		if cause := context.Cause(authCtx); cause != nil {
			return "", -1, cause
		}
	} else {
		session.Stderr = &stderr
		session.Stdin = input
		err = session.Run(cmd)
	}
	if ctx.Err() != nil {
		return stderr.String(), -1, ctx.Err()
	}
	var exit *ssh.ExitError
	if errors.As(err, &exit) {
		return stderr.String(), exit.ExitStatus(), nil
	}
	if err != nil {
		return stderr.String(), -1, err
	}
	return stderr.String(), 0, nil
}

func remoteCommand(s *SSH, cmd string, privileged bool, input io.Reader) (command, password string, err error) {
	if privileged && s.User != "root" {
		password, err = s.sudoPassword()
		if err != nil {
			return "", "", err
		}
		if password != "" {
			cmd = "printf '%s\\n' " + ShellArg(sudoReady) + " >&2\n" + cmd
		}
		if input == nil {
			cmd = "exec </dev/null\n" + cmd
		}
		cmd = sudoCommand(cmd, password != "")
	}
	return cmd, password, nil
}

// sudo may consume zero or one password lines. Send a password only on its
// prompt and start the binary stream only once the privileged shell is ready.
// A second prompt closes stdin, so a failed authentication never consumes data.
func runWithPassword(session *ssh.Session, cmd, password string, src io.Reader, diagnostics *bytes.Buffer, timer *time.Timer) error {
	stdin, err := session.StdinPipe()
	if err != nil {
		return err
	}
	stderr, err := session.StderrPipe()
	if err != nil {
		return err
	}
	if startErr := session.Start(cmd); startErr != nil {
		return startErr
	}
	reader := bufio.NewReader(stderr)
	for {
		line, readErr := reader.ReadString('\n')
		if line == sudoReady+"\n" {
			timer.Stop()
			break
		}
		if line == sudoPrompt+"\n" && password != "" {
			_, err = io.WriteString(stdin, password+"\n")
			if err != nil {
				return err
			}
			password = ""
			continue
		}
		diagnostics.WriteString(line)
		if readErr != nil || line == sudoPrompt+"\n" {
			_ = stdin.Close()
			_, drainErr := diagnostics.ReadFrom(reader)
			if err := session.Wait(); err != nil {
				return err
			}
			if drainErr != nil {
				return drainErr
			}
			return fmt.Errorf("sudo did not authorize command")
		}
	}
	drained := make(chan error, 1)
	go func() { _, drainErr := diagnostics.ReadFrom(reader); drained <- drainErr }()
	_, copyErr := io.Copy(stdin, src)
	_ = stdin.Close()
	drainErr := <-drained
	if err := session.Wait(); err != nil {
		return err
	}
	return errors.Join(copyErr, drainErr)
}

type Walk func(result Result, err error) error

func DefaultWalk(result Result, err error) error {
	if err != nil {
		return err
	}
	return result.Error()
}

// CmdBatch parallel run cmd on many hosts
func CmdBatch(sshConfig *SSH, hosts []string, cmd string, walk Walk) error {
	return doCmdBatch(sshConfig, hosts, cmd, walk, SSHCmd)
}

// CmdBatchWithSudo parallel run cmd with sudo on many hosts
func CmdBatchWithSudo(sshConfig *SSH, hosts []string, cmd string, walk Walk) error {
	return doCmdBatch(sshConfig, hosts, cmd, walk, SSHCmdWithSudo)
}

func doCmdBatch(sshConfig *SSH, hosts []string, cmd string, walk Walk, fn SSHRunCmd) error {
	return RunOnHosts("command", hosts, func(host string) error {
		return walk(fn(sshConfig, host, cmd))
	})
}

// HostErrors limits concurrent connections and returns one result per host in input order.
func HostErrors(hosts []string, fn func(string) error) []error {
	return HostErrorsIndexed(hosts, func(_ int, host string) error { return fn(host) })
}

// HostErrorsIndexed lets workers populate independent slots in a result slice.
func HostErrorsIndexed(hosts []string, fn func(int, string) error) []error {
	errs := make([]error, len(hosts))
	var wg sync.WaitGroup
	const maxParallelNodes = 8
	slots := make(chan struct{}, maxParallelNodes)
	for i, host := range hosts {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			errs[i] = fn(i, host)
		}()
	}
	wg.Wait()
	return errs
}

// RunOnHosts waits for every host and attributes failures to their stage and target.
func RunOnHosts(stage string, hosts []string, fn func(string) error) error {
	errs := HostErrors(hosts, fn)
	for i, err := range errs {
		if err != nil {
			errs[i] = fmt.Errorf("%s [%s]: %w", stage, hosts[i], err)
		}
	}
	return errors.Join(errs...)
}
