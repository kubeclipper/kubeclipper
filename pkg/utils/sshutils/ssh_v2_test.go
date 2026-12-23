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
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestSSHCmdWithSudoContextCancelsLocalCommand(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	startedAt := time.Now()
	_, err := SSHCmdWithSudoContext(ctx, nil, "", "sleep 30")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(startedAt); elapsed > time.Second {
		t.Fatalf("command cancellation took %s", elapsed)
	}
}

func TestSSHCmd(t *testing.T) {
	defer func() {
		Cmd("rm", "/tmp/d.txt")
		Cmd("rm", "/tmp/dd.txt")
	}()
	ret, err := SSHCmd(nil, "", "bash -c \"echo 123\"")
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, "123", ret.StdoutToString(""))

	_, err = SSHCmd(nil, "", WrapEcho("12345", "/tmp/d.txt"))
	if err != nil {
		t.Fatal(err)
	}
	ret, err = RunCmdAsSSH("cat /tmp/d.txt")
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, "12345", ret.StdoutToString(""))

	_, err = SSHCmdWithSudo(nil, "", WrapEcho("54321", "/tmp/dd.txt"))
	if err != nil {
		t.Fatal(err)
	}
	ret, err = RunCmdAsSSH("cat /tmp/dd.txt")
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, "54321", ret.StdoutToString(""))
}

func TestSSHTable(t *testing.T) {
	ret, err := SSHCmdWithSudo(nil, "", "ls .")
	if err != nil {
		t.Fatal(err)
	}
	t.Log(ret.Table())
}

func TestInstallConfigPreservesSecrets(t *testing.T) {
	dest := t.TempDir() + "/nested/config.yaml"
	fixture := "key: 'a & $HOME $(echo bad) \" < >'\n"
	if err := InstallConfig(nil, "", dest, fixture); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dest)
	if err != nil || string(got) != fixture {
		t.Fatalf("configuration changed: %v", err)
	}
	info, err := os.Stat(dest)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("expected private file: %v", err)
	}
}

func TestInterfaceAddressDetection(t *testing.T) {
	for _, line := range []string{"2: eth0 inet 192.0.2.1/24 scope global", "inet addr:192.0.2.1 Mask:255.255.255.0"} {
		if floating, err := isFloatingAddress(line, "192.0.2.1"); err != nil || floating {
			t.Fatalf("local address misclassified: %v", err)
		}
		if floating, err := isFloatingAddress(line, "192.0.2.11"); err != nil || !floating {
			t.Fatalf("floating address misclassified: %v", err)
		}
	}
	if _, err := isFloatingAddress("", "192.0.2.1"); err == nil {
		t.Fatal("empty interface list accepted")
	}
}

func TestLocalAndRemoteRouting(t *testing.T) {
	for _, s := range []*SSH{nil, NewSSH(), {User: ""}} {
		dest := t.TempDir() + "/never"
		for _, host := range []string{"192.0.2.99", "not-local.invalid"} {
			if _, err := SSHCmdWithSudo(s, host, "touch "+ShellArg(dest)); err == nil {
				t.Fatal("remote command accepted without credentials")
			}
			if err := InstallConfig(s, host, dest, "test"); err == nil {
				t.Fatal("remote install accepted without credentials")
			}
			if _, err := os.Stat(dest); !os.IsNotExist(err) {
				t.Fatal("remote operation ran locally")
			}
		}
	}
	result, err := SSHCmd(NewSSH(), "127.0.0.1", "exit 17")
	if result.ExitCode != 17 || err == nil {
		t.Fatal("lost local exit status")
	}
	if SSHToCmd(&SSH{User: "root", PkFile: "key"}, "127.0.0.1") {
		t.Fatal("explicit SSH ignored")
	}
}

func TestBatchReportsEveryFailure(t *testing.T) {
	err := doCmdBatch(NewSSH(), []string{"alpha", "beta"}, "", DefaultWalk, func(_ *SSH, host, _ string) (Result, error) {
		if host == "beta" {
			time.Sleep(time.Millisecond)
		}
		return Result{}, errors.New("failed")
	})
	if err == nil || !strings.Contains(err.Error(), "alpha") || !strings.Contains(err.Error(), "beta") {
		t.Fatalf("batch error: %v", err)
	}
}

func TestCancelDuringHandshake(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, cmdErr := SSHCmdContext(ctx, &SSH{User: "test", Password: "test"}, listener.Addr().String(), "true")
		done <- cmdErr
	}()
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("handshake: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("handshake ignored cancellation")
	}
}
