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
	"fmt"
	"os"
	"path/filepath"

	"k8s.io/client-go/util/homedir"
	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/pkg/cli/config"
)

const DefaultRegistryConfigFile = "registry-config.yaml"

type RegistryEntry struct {
	Node string `json:"node" yaml:"node"`
	Port int    `json:"port" yaml:"port"`
}

type RegistryConfig struct {
	Current    string          `json:"current,omitempty" yaml:"current,omitempty"`
	Registries []RegistryEntry `json:"registries,omitempty" yaml:"registries,omitempty"`
}

var registryConfigPath = func() string {
	return filepath.Join(homedir.HomeDir(), config.DefaultConfigPath, DefaultRegistryConfigFile)
}

func LoadRegistryConfig() (*RegistryConfig, error) {
	path := registryConfigPath()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &RegistryConfig{}, nil
		}
		return nil, fmt.Errorf("read registry config: %w", err)
	}
	cfg := &RegistryConfig{}
	if err = yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse registry config: %w", err)
	}
	return cfg, nil
}

func SaveRegistryConfig(cfg *RegistryConfig) error {
	path := registryConfigPath()
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal registry config: %w", err)
	}
	if err = config.WritePrivateFile(path, data); err != nil {
		return fmt.Errorf("write registry config: %w", err)
	}
	return nil
}

func GetCurrentRegistry(cfg *RegistryConfig) *RegistryEntry {
	if cfg.Current == "" {
		return nil
	}
	for i := range cfg.Registries {
		if cfg.Registries[i].Node == cfg.Current {
			return &cfg.Registries[i]
		}
	}
	return nil
}

// findRegistry returns the registry entry matching the given node, or nil.
func findRegistry(cfg *RegistryConfig, node string) *RegistryEntry {
	for i := range cfg.Registries {
		if cfg.Registries[i].Node == node {
			return &cfg.Registries[i]
		}
	}
	return nil
}

func AddOrUpdateRegistry(cfg *RegistryConfig, entry RegistryEntry) {
	for i, r := range cfg.Registries {
		if r.Node == entry.Node {
			cfg.Registries[i] = entry
			cfg.Current = entry.Node
			return
		}
	}
	cfg.Registries = append(cfg.Registries, entry)
	cfg.Current = entry.Node
}

func RemoveRegistry(cfg *RegistryConfig, node string) {
	for i, r := range cfg.Registries {
		if r.Node == node {
			cfg.Registries = append(cfg.Registries[:i], cfg.Registries[i+1:]...)
			break
		}
	}
	if cfg.Current == node {
		cfg.Current = ""
		if len(cfg.Registries) > 0 {
			cfg.Current = cfg.Registries[0].Node
		}
	}
}
