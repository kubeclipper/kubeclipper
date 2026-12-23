/*
 *
 *  * Copyright 2026 KubeClipper Authors.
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

package clean

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

func useTemporaryDeployConfig(t *testing.T, data string) string {
	t.Helper()
	originalPath := options.DefaultDeployConfigPath
	options.DefaultDeployConfigPath = filepath.Join(t.TempDir(), options.DefaultDeployConfig)
	t.Cleanup(func() { options.DefaultDeployConfigPath = originalPath })
	if err := os.WriteFile(options.DefaultDeployConfigPath, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(data, "192.0.2.11") {
		require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(options.DefaultDeployConfigPath), "ssh.yaml"), []byte("defaults: {privateKey: /test/key}\n"), 0600))
	}
	return options.DefaultDeployConfigPath
}

const multiNodeConfig = `serverIPs:
  - 192.0.2.10
agents:
  192.0.2.10:
    region: default
  192.0.2.11:
    region: default
tempDir: /var/tmp/kc-install
etcd:
  dataDir: /srv/kc-etcd
opLog:
  dir: /srv/kc-log
`

func TestCleanExplicitConfigTargetsEachRoleOnce(t *testing.T) {
	defaultConfig := useTemporaryDeployConfig(t, "other deployment")
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(defaultConfig), "ssh.yaml"), []byte("defaults: {privateKey: /test/key}\n"), 0600))
	explicitConfig := filepath.Join(t.TempDir(), "explicit.yaml")
	if err := os.WriteFile(explicitConfig, []byte(multiNodeConfig), 0600); err != nil {
		t.Fatal(err)
	}
	c := NewCleanOptions(options.IOStreams{})
	c.force, c.cleanAll, c.explicitDeployConfig = true, true, true
	c.deployConfig.Config = explicitConfig
	var mu sync.Mutex
	commands := map[string][]string{}
	c.runCommand = func(_ *sshutils.SSH, host, command string) (sshutils.Result, error) {
		mu.Lock()
		commands[host] = append(commands[host], command)
		mu.Unlock()
		if strings.Contains(command, " sh kc-") {
			return sshutils.Result{Stdout: "installed\n"}, nil
		}
		return sshutils.Result{Stdout: "0\n"}, nil
	}

	if err := c.Complete(); err != nil {
		t.Fatal(err)
	}
	if err := c.RunClean(); err != nil {
		t.Fatal(err)
	}
	combined := commands["192.0.2.10"]
	agent := commands["192.0.2.11"]
	require.Len(t, combined, 9)
	require.Len(t, agent, 6)
	require.Equal(t, "id -u", combined[0])
	require.Equal(t, "id -u", agent[0])
	require.Equal(t, "systemctl daemon-reload", combined[8])
	require.Equal(t, "systemctl daemon-reload", agent[5])
	for _, dir := range []string{"/srv/kc-etcd", "/srv/kc-log"} {
		require.Contains(t, combined[6], sshutils.ShellArg(dir))
	}
	require.Contains(t, combined[7], sshutils.ShellArg("/var/tmp/kc-install/kc"))
	require.Contains(t, combined[5], " true etcd etcdctl etcdutl caddy")
	require.Contains(t, agent[2], " true etcd etcdctl etcdutl caddy")
	require.Equal(t, "rm -rf -- '/srv/kc-log'", agent[3])
	for file, want := range map[string]string{defaultConfig: "other deployment", explicitConfig: multiNodeConfig} {
		if got, err := os.ReadFile(file); err != nil || string(got) != want {
			t.Errorf("configuration %s changed, read error: %v", file, err)
		}
	}
}

func TestCleanPartialFailureKeepsRecoveryConfig(t *testing.T) {
	recovery := useTemporaryDeployConfig(t, multiNodeConfig)
	unrelated := filepath.Join(filepath.Dir(recovery), "other.yaml")
	if err := os.WriteFile(unrelated, nil, 0600); err != nil {
		t.Fatal(err)
	}

	c := NewCleanOptions(options.IOStreams{})
	c.force, c.cleanAll = true, true
	c.deployConfig.Config = recovery
	var mu sync.Mutex
	cleaned := map[string]bool{}
	unreachable := true
	c.runCommand = func(_ *sshutils.SSH, host, command string) (sshutils.Result, error) {
		if unreachable && host == "192.0.2.11" {
			return sshutils.Result{}, errors.New("connection refused")
		}
		if command == "systemctl daemon-reload" {
			mu.Lock()
			cleaned[host] = true
			mu.Unlock()
		}
		return sshutils.Result{Stdout: "0\n"}, nil
	}
	if err := c.Complete(); err != nil {
		t.Fatal(err)
	}
	err := c.RunClean()
	if err == nil || !strings.Contains(err.Error(), "192.0.2.11, check sudo: connection refused") {
		t.Fatalf("clean error = %v, want failure for unreachable agent", err)
	}
	if len(cleaned) != 0 {
		t.Fatalf("unexpected initial results: %v", cleaned)
	}
	if _, err := os.Stat(recovery); err != nil {
		t.Fatalf("recovery config unavailable after failure: %v", err)
	}
	unreachable = false
	if err := c.RunClean(); err != nil || !cleaned["192.0.2.11"] || !cleaned["192.0.2.10"] {
		t.Fatalf("retry results: %v, %v", cleaned, err)
	}
	if _, err := os.Stat(recovery); !os.IsNotExist(err) {
		t.Errorf("recovery config remains after successful cleanup: %v", err)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Errorf("unrelated config was lost: %v", err)
	}
}

func TestCleanBeforePackageInstallationPreservesDataDirs(t *testing.T) {
	input := useTemporaryDeployConfig(t, multiNodeConfig)
	c := NewCleanOptions(options.IOStreams{})
	c.force, c.cleanAll, c.explicitDeployConfig = true, true, true
	c.deployConfig.Config = input
	var removed string
	c.runCommand = func(_ *sshutils.SSH, host, command string) (sshutils.Result, error) {
		if command == "id -u" {
			return sshutils.Result{Stdout: "0\n"}, nil
		}
		if host == "192.0.2.10" && strings.HasPrefix(command, "rm ") {
			removed += command
		}
		return sshutils.Result{}, nil
	}

	require.NoError(t, c.Complete())
	require.NoError(t, c.RunClean())
	require.Contains(t, removed, options.DefaultKcServerConfigPath)
	require.Contains(t, removed, options.DefaultKcAgentConfigPath)
	for _, dir := range []string{"/srv/kc-etcd", "/srv/kc-log"} {
		require.NotContains(t, removed, dir)
	}
}

func TestRemovePackageBinaries(t *testing.T) {
	for _, test := range []struct {
		name              string
		installed         string
		hasPlatformBinary bool
		stagedFiles       map[string]string
		wantRemoved       []string
	}{
		{name: "before package copy", installed: "false"},
		{name: "joined agent", installed: "true"},
		{
			name: "partial copy", installed: "false",
			stagedFiles: map[string]string{"etcd": "installed etcd", "caddy": "staged caddy"},
			wantRemoved: []string{"etcd"},
		},
		{
			name: "installed bundle without staging", installed: "true", hasPlatformBinary: true,
			wantRemoved: []string{"etcd", "caddy"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			staging, bin := t.TempDir(), t.TempDir()
			installedFiles := map[string]string{"etcd": "installed etcd", "caddy": "installed caddy"}
			for name, value := range installedFiles {
				require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(value), 0600))
			}
			if test.hasPlatformBinary {
				require.NoError(t, os.WriteFile(filepath.Join(bin, "kubeclipper-server"), nil, 0600))
			}
			for name, value := range test.stagedFiles {
				require.NoError(t, os.WriteFile(filepath.Join(staging, name), []byte(value), 0600))
			}

			// #nosec G204 -- the script is constant and gets test paths as positional arguments.
			out, err := exec.CommandContext(t.Context(), "sh", "-c", removePackageBinaries,
				"sh", staging, bin, test.installed, "etcd", "caddy").CombinedOutput()
			require.NoError(t, err, "%s", out)
			for name, want := range installedFiles {
				file := filepath.Join(bin, name)
				if slices.Contains(test.wantRemoved, name) {
					require.NoFileExists(t, file)
				} else {
					content, err := os.ReadFile(file)
					require.NoError(t, err)
					require.Equal(t, want, string(content))
				}
			}
		})
	}
}

func TestCleanNodeFailureReportsStep(t *testing.T) {
	recovery := useTemporaryDeployConfig(t, "serverIPs: [127.0.0.1]\n")
	for _, test := range []struct {
		name     string
		match    string
		wantStep string
		wantRm   bool
	}{
		{"failed stop", " sh kc-etcd.service ", "stop and disable kc-etcd.service", false},
		{"failed binary removal", " etcd etcdctl etcdutl caddy", "remove package binaries", false},
		{"failed data removal", " '/var/lib/kc-etcd'", "remove deployment data", false},
		{"failed reload", "systemctl daemon-reload", "reload systemd", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := NewCleanOptions(options.IOStreams{})
			c.force, c.cleanAll = true, true
			c.deployConfig.Config = recovery
			removed := false
			c.runCommand = func(_ *sshutils.SSH, _, command string) (sshutils.Result, error) {
				if strings.Contains(command, test.match) {
					return sshutils.Result{ExitCode: 1, Stderr: "operation failed"}, nil
				}
				if strings.Contains(command, " sh kc-") {
					return sshutils.Result{Stdout: "installed\n"}, nil
				}
				removed = removed || strings.HasPrefix(command, "rm -rf -- '/usr/local/bin/kubeclipper-server'")
				return sshutils.Result{Stdout: "0\n"}, nil
			}
			if err := c.Complete(); err != nil {
				t.Fatal(err)
			}
			if err := c.RunClean(); err == nil || !strings.Contains(err.Error(), "127.0.0.1, "+test.wantStep) {
				t.Fatalf("clean error = %v, want %s", err, test.wantStep)
			}
			if removed != test.wantRm {
				t.Errorf("ran removal = %v, want %v", removed, test.wantRm)
			}
		})
	}
	if _, err := os.Stat(recovery); err != nil {
		t.Fatalf("recovery config unavailable after failure: %v", err)
	}
}

func TestCleanValidatesTargetsBeforeRunning(t *testing.T) {
	for _, test := range []struct {
		name, data, want string
	}{
		{"no nodes", "{}", "no target nodes"},
		{"no SSH credentials", "serverIPs: [192.0.2.10]\n", "requires SSH credentials"},
		{"shared directory", strings.Replace(multiNodeConfig, "/srv/kc-etcd", "/var/lib", 1), "unsafe etcd.dataDir"},
		{"relative directory", strings.Replace(multiNodeConfig, "/srv/kc-log", "kc-log", 1), "unsafe opLog.dir"},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := useTemporaryDeployConfig(t, test.data)
			cmd := NewCmdClean(options.IOStreams{})
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			cmd.SetArgs([]string{"--all", "--force", "--deploy-config", input})
			if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("clean error = %v, want %s", err, test.want)
			}
			cmd.SetArgs([]string{"--all", "--force", "--deploy-config", input + ".missing"})
			if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "read local deploy config") {
				t.Fatalf("clean error = %v, want missing deploy config", err)
			}
		})
	}
}

func TestCleanWithoutAllOnlyChecksSudo(t *testing.T) {
	const data = "serverIPs: [127.0.0.1]\n"
	input := useTemporaryDeployConfig(t, data)
	c := NewCleanOptions(options.IOStreams{})
	c.force = true
	c.deployConfig.Config = input
	c.runCommand = func(_ *sshutils.SSH, _, command string) (sshutils.Result, error) {
		if command != "id -u" {
			return sshutils.Result{}, errors.New("unexpected command: " + command)
		}
		return sshutils.Result{Stdout: "0\n"}, nil
	}
	if err := c.Complete(); err != nil {
		t.Fatal(err)
	}
	if err := c.RunClean(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(input); err != nil || string(got) != data {
		t.Errorf("precheck changed deployment config, read error: %v", err)
	}
}

func TestShellArgPreservesLiteralPath(t *testing.T) {
	const value = "/data/KubeClipper's files && backups"
	arg := sshutils.ShellArg(value)

	// #nosec G204 -- printf receives a quoted constant test path.
	output, err := exec.CommandContext(t.Context(), "sh", "-c", "printf '%s' "+arg).Output()
	if err != nil || string(output) != value {
		t.Fatalf("quoted path prints %q, want %q: %v", output, value, err)
	}
}
