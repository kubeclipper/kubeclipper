/*
 *
 *  * Copyright 2024 KubeClipper Authors.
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

package registry

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

func TestGetCurrentRegistry(t *testing.T) {
	tests := []struct {
		name string
		cfg  *RegistryConfig
		want *RegistryEntry
	}{
		{
			name: "empty config",
			cfg:  &RegistryConfig{},
			want: nil,
		},
		{
			name: "current not found in registries",
			cfg: &RegistryConfig{
				Current: "10.0.0.1",
				Registries: []RegistryEntry{
					{Node: "10.0.0.2", Port: 5000},
				},
			},
			want: nil,
		},
		{
			name: "current found",
			cfg: &RegistryConfig{
				Current: "10.0.0.2",
				Registries: []RegistryEntry{
					{Node: "10.0.0.1", Port: 5000},
					{Node: "10.0.0.2", Port: 6666},
				},
			},
			want: &RegistryEntry{Node: "10.0.0.2", Port: 6666},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := GetCurrentRegistry(tt.cfg)
			if tt.want == nil {
				if got != nil {
					t.Fatalf("expected nil, got %+v", got)
				}
				return
			}
			if got.Node != tt.want.Node || got.Port != tt.want.Port {
				t.Fatalf("expected %+v, got %+v", tt.want, got)
			}
		})
	}
}

func TestFindRegistry(t *testing.T) {
	cfg := &RegistryConfig{
		Registries: []RegistryEntry{
			{Node: "10.0.0.1", Port: 5000},
			{Node: "10.0.0.2", Port: 6666},
		},
	}
	if e := findRegistry(cfg, "10.0.0.2"); e == nil || e.Port != 6666 {
		t.Fatalf("expected port 6666, got %+v", e)
	}
	if e := findRegistry(cfg, "10.0.0.99"); e != nil {
		t.Fatalf("expected nil, got %+v", e)
	}
}

func TestAddOrUpdateRegistry(t *testing.T) {
	tests := []struct {
		name     string
		cfg      *RegistryConfig
		entry    RegistryEntry
		wantLen  int
		wantNode string
	}{
		{
			name:     "add to empty",
			cfg:      &RegistryConfig{},
			entry:    RegistryEntry{Node: "10.0.0.1", Port: 5000},
			wantLen:  1,
			wantNode: "10.0.0.1",
		},
		{
			name: "add new to existing",
			cfg: &RegistryConfig{
				Current: "10.0.0.1",
				Registries: []RegistryEntry{
					{Node: "10.0.0.1", Port: 5000},
				},
			},
			entry:    RegistryEntry{Node: "10.0.0.2", Port: 6666},
			wantLen:  2,
			wantNode: "10.0.0.2",
		},
		{
			name: "update existing",
			cfg: &RegistryConfig{
				Current: "10.0.0.1",
				Registries: []RegistryEntry{
					{Node: "10.0.0.1", Port: 5000},
				},
			},
			entry:    RegistryEntry{Node: "10.0.0.1", Port: 6666},
			wantLen:  1,
			wantNode: "10.0.0.1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			AddOrUpdateRegistry(tt.cfg, tt.entry)
			if len(tt.cfg.Registries) != tt.wantLen {
				t.Fatalf("expected %d registries, got %d", tt.wantLen, len(tt.cfg.Registries))
			}
			if tt.cfg.Current != tt.wantNode {
				t.Fatalf("expected current=%s, got current=%s", tt.wantNode, tt.cfg.Current)
			}
			found := false
			for _, r := range tt.cfg.Registries {
				if r.Node == tt.entry.Node && r.Port == tt.entry.Port {
					found = true
				}
			}
			if !found {
				t.Fatalf("entry %v not found in registries", tt.entry)
			}
		})
	}
}

func TestRemoveRegistry(t *testing.T) {
	tests := []struct {
		name       string
		cfg        *RegistryConfig
		removeNode string
		wantLen    int
		wantCurr   string
	}{
		{
			name:       "remove from empty",
			cfg:        &RegistryConfig{},
			removeNode: "10.0.0.1",
			wantLen:    0,
			wantCurr:   "",
		},
		{
			name: "remove current with others remaining",
			cfg: &RegistryConfig{
				Current: "10.0.0.1",
				Registries: []RegistryEntry{
					{Node: "10.0.0.1", Port: 5000},
					{Node: "10.0.0.2", Port: 5000},
				},
			},
			removeNode: "10.0.0.1",
			wantLen:    1,
			wantCurr:   "10.0.0.2",
		},
		{
			name: "remove only registry",
			cfg: &RegistryConfig{
				Current: "10.0.0.1",
				Registries: []RegistryEntry{
					{Node: "10.0.0.1", Port: 5000},
				},
			},
			removeNode: "10.0.0.1",
			wantLen:    0,
			wantCurr:   "",
		},
		{
			name: "remove non-current",
			cfg: &RegistryConfig{
				Current: "10.0.0.1",
				Registries: []RegistryEntry{
					{Node: "10.0.0.1", Port: 5000},
					{Node: "10.0.0.2", Port: 5000},
				},
			},
			removeNode: "10.0.0.2",
			wantLen:    1,
			wantCurr:   "10.0.0.1",
		},
		{
			name: "remove nonexistent node",
			cfg: &RegistryConfig{
				Current: "10.0.0.1",
				Registries: []RegistryEntry{
					{Node: "10.0.0.1", Port: 5000},
				},
			},
			removeNode: "10.0.0.99",
			wantLen:    1,
			wantCurr:   "10.0.0.1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			RemoveRegistry(tt.cfg, tt.removeNode)
			if len(tt.cfg.Registries) != tt.wantLen {
				t.Fatalf("expected %d registries, got %d", tt.wantLen, len(tt.cfg.Registries))
			}
			if tt.cfg.Current != tt.wantCurr {
				t.Fatalf("expected current=%s, got current=%s", tt.wantCurr, tt.cfg.Current)
			}
		})
	}
}

func TestRegistryUsesLocalSSH(t *testing.T) {
	dir := t.TempDir()
	old, oldPath := options.DefaultDeployConfigPath, registryConfigPath
	options.DefaultDeployConfigPath = filepath.Join(dir, "deploy-config.yaml")
	registryConfigPath = func() string { return filepath.Join(dir, "registry-config.yaml") }
	t.Cleanup(func() { options.DefaultDeployConfigPath = old; registryConfigPath = oldPath })
	o := NewRegistryOptions(options.IOStreams{})
	o.Node = "192.0.2.1"
	o.RegistryPort = 6666
	o.SSHConfig = &sshutils.SSH{User: "ops", Port: 2222, PkFile: "/key", PkPassword: "secret"}
	if err := o.saveRegistryConfigAfterDeploy(); err != nil {
		t.Fatal(err)
	}
	for _, override := range []bool{false, true} {
		r := NewRegistryOptions(options.IOStreams{})
		cmd := NewCmdRegistryClean(r)
		if override {
			if err := cmd.Flags().Set("user", "other"); err != nil {
				t.Fatal(err)
			}
		}
		r.trackChangedFlags(cmd)
		if err := r.Complete(cmd); err != nil {
			t.Fatal(err)
		}
		want, phrase := "ops", "secret"
		if override {
			want, phrase = "other", ""
		}
		if r.Node != o.Node || r.RegistryPort != 6666 || r.SSHConfig.User != want || r.SSHConfig.Port != 2222 || r.SSHConfig.PkFile != "/key" || r.SSHConfig.PkPassword != phrase {
			t.Fatal("incorrect registry SSH settings")
		}
	}
}

func TestSaveAndLoadRegistryConfig(t *testing.T) {
	dir := t.TempDir()
	origPath := registryConfigPath
	registryConfigPath = func() string { return filepath.Join(dir, "registry-config.yaml") }
	defer func() { registryConfigPath = origPath }()

	cfg := &RegistryConfig{
		Current: "10.0.0.1",
		Registries: []RegistryEntry{
			{
				Node: "10.0.0.1",
				Port: 5000,
			},
			{
				Node: "10.0.0.2",
				Port: 6666,
			},
		},
	}

	if err := SaveRegistryConfig(cfg); err != nil {
		t.Fatalf("SaveRegistryConfig failed: %v", err)
	}

	info, err := os.Stat(filepath.Join(dir, "registry-config.yaml"))
	if err != nil {
		t.Fatalf("stat config file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Fatalf("expected file permission 0600, got %04o", perm)
	}

	loaded, err := LoadRegistryConfig()
	if err != nil {
		t.Fatalf("LoadRegistryConfig failed: %v", err)
	}

	if loaded.Current != cfg.Current {
		t.Fatalf("current: expected %s, got %s", cfg.Current, loaded.Current)
	}
	if len(loaded.Registries) != len(cfg.Registries) {
		t.Fatalf("registries count: expected %d, got %d", len(cfg.Registries), len(loaded.Registries))
	}
	for i, want := range cfg.Registries {
		got := loaded.Registries[i]
		if got.Node != want.Node || got.Port != want.Port {
			t.Fatalf("registry[%d]: expected %+v, got %+v", i, want, got)
		}

	}
}

func TestLoadRegistryConfigNotExist(t *testing.T) {
	dir := t.TempDir()
	origPath := registryConfigPath
	registryConfigPath = func() string { return filepath.Join(dir, "nonexistent.yaml") }
	defer func() { registryConfigPath = origPath }()

	cfg, err := LoadRegistryConfig()
	if err != nil {
		t.Fatalf("expected no error for missing file, got: %v", err)
	}
	if cfg.Current != "" {
		t.Fatalf("expected empty current, got %s", cfg.Current)
	}
	if len(cfg.Registries) != 0 {
		t.Fatalf("expected empty registries, got %d", len(cfg.Registries))
	}
}

func TestLoadRegistryConfigInvalidYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.yaml")
	os.WriteFile(path, []byte("{{invalid yaml"), 0644)

	origPath := registryConfigPath
	registryConfigPath = func() string { return path }
	defer func() { registryConfigPath = origPath }()

	_, err := LoadRegistryConfig()
	if err == nil {
		t.Fatal("expected error for invalid YAML, got nil")
	}
}

func TestRoundTripEmptyConfig(t *testing.T) {
	dir := t.TempDir()
	origPath := registryConfigPath
	registryConfigPath = func() string { return filepath.Join(dir, "registry-config.yaml") }
	defer func() { registryConfigPath = origPath }()

	cfg := &RegistryConfig{}
	if err := SaveRegistryConfig(cfg); err != nil {
		t.Fatalf("SaveRegistryConfig failed: %v", err)
	}

	loaded, err := LoadRegistryConfig()
	if err != nil {
		t.Fatalf("LoadRegistryConfig failed: %v", err)
	}
	if loaded.Current != "" {
		t.Fatalf("expected empty current, got %s", loaded.Current)
	}
	if len(loaded.Registries) != 0 {
		t.Fatalf("expected empty registries, got %d", len(loaded.Registries))
	}
}

func TestInstallRejectsBusyPortBeforeWritingFiles(t *testing.T) {
	if _, err := exec.LookPath("ss"); err != nil {
		if _, err = exec.LookPath("netstat"); err != nil {
			t.Skip("requires ss or netstat")
		}
	}
	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	o := NewRegistryOptions(options.IOStreams{})
	o.Node = "127.0.0.1"
	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatal("expected TCP listener")
	}
	o.RegistryPort = addr.Port
	if err = o.Install(); err == nil || !strings.Contains(err.Error(), "is in use") {
		t.Fatalf("expected port conflict: %v", err)
	}
}
