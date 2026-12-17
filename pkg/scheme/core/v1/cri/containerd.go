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

package cri

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/pelletier/go-toml"
	"go.uber.org/zap"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kubeclipper/kubeclipper/pkg/component"
	"github.com/kubeclipper/kubeclipper/pkg/logger"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/downloader"
	"github.com/kubeclipper/kubeclipper/pkg/utils/cgroups"
	"github.com/kubeclipper/kubeclipper/pkg/utils/cmdutil"
	"github.com/kubeclipper/kubeclipper/pkg/utils/fileutil"
	"github.com/kubeclipper/kubeclipper/pkg/utils/strutil"
	"github.com/kubeclipper/kubeclipper/pkg/utils/systemctl"
	tmplutil "github.com/kubeclipper/kubeclipper/pkg/utils/template"
)

const (
	containerdSystemdUnitName = "containerd.service"
)

type ContainerdRunnable struct {
	Base
	// Previous KC-managed hosts bound cleanup to entries owned by KC.
	ManagedRegistryHosts map[string]bool `json:"managedRegistryHosts"`
	RegistryConfigDir    string          `json:"registryConfigDir"`
	ImageRegistry        string          `json:"imageRegistry"`
	KubeVersion          string          `json:"kubeVersion"`
	PauseVersion         string          `json:"pauseVersion"`
	PauseRegistry        string          `json:"pauseRegistry"`
	EnableSystemdCgroup  string          `json:"enableSystemdCgroup"`

	installSteps   []v1.Step
	uninstallSteps []v1.Step
	upgradeSteps   []v1.Step
}

func (runnable *ContainerdRunnable) InitStep(ctx context.Context, cluster *v1.Cluster, nodes []v1.StepNode, registries []v1.RegistrySpec) error {
	metadata := component.GetExtraMetadata(ctx)
	runnable.Version = cluster.ContainerRuntime.Version
	runnable.Offline = metadata.Offline
	runnable.DataRootDir = ContainerdDataRootDir(cluster.ContainerRuntime.DataRootDir)
	runnable.ImageRegistry = metadata.ImageRegistry
	runnable.Registies = registries
	runnable.RegistryWithAuth = FilterRegistryWithAuth(runnable.Registies)
	if runnable.RegistryConfigDir == "" {
		runnable.RegistryConfigDir = ContainerdDefaultRegistryConfigDir
	}

	// When systemd is the init system of Linux,
	// it generates and consumes a root cgroup and acts as a cgroup manager.
	runnable.EnableSystemdCgroup = strconv.FormatBool(cgroups.IsRunningSystemd())

	runnable.PauseVersion, runnable.PauseRegistry = runnable.matchPauseVersion(metadata.KubeVersion)
	runtimeBytes, err := json.Marshal(runnable)
	if err != nil {
		logger.Errorf("Failed to marshal container runtime information: %v", err)
	}
	if runnable.PauseVersion == "" {
		runnable.PauseVersion, runnable.PauseRegistry = runnable.matchPauseVersion(cluster.KubernetesVersion)
	}

	// nodes := utils.UnwrapNodeList(metadata.GetAllNodes())
	if len(runnable.installSteps) == 0 {
		runnable.installSteps = []v1.Step{
			{
				ID:         strutil.GetUUID(),
				Name:       "installRuntime",
				Timeout:    metav1.Duration{Duration: 10 * time.Minute},
				ErrIgnore:  false,
				RetryTimes: 1,
				Nodes:      nodes,
				Action:     v1.ActionInstall,
				Commands: []v1.Command{
					{
						Type:          v1.CommandCustom,
						Identity:      fmt.Sprintf(component.RegisterStepKeyFormat, criContainerd, criVersion, component.TypeStep),
						CustomCommand: runtimeBytes,
					},
				},
			},
		}
	}
	if len(runnable.uninstallSteps) == 0 {
		runnable.uninstallSteps = []v1.Step{
			{
				ID:         strutil.GetUUID(),
				Name:       "uninstallRuntime",
				Timeout:    metav1.Duration{Duration: 10 * time.Minute},
				ErrIgnore:  false,
				RetryTimes: 1,
				Nodes:      nodes,
				Action:     v1.ActionUninstall,
				Commands: []v1.Command{
					{
						Type:          v1.CommandCustom,
						Identity:      fmt.Sprintf(component.RegisterTemplateKeyFormat, criContainerd, criVersion, component.TypeStep),
						CustomCommand: runtimeBytes,
					},
				},
			},
		}
	}

	return nil
}

func ContainerdDataRootDir(configured string) string {
	return strutil.StringDefaultIfEmpty(containerdDefaultConfigDir, configured)
}

func (runnable *ContainerdRunnable) GetActionSteps(action v1.StepAction) []v1.Step {
	switch action {
	case v1.ActionInstall:
		return runnable.installSteps
	case v1.ActionUninstall:
		return runnable.uninstallSteps
	case v1.ActionUpgrade:
		return runnable.upgradeSteps
	}

	return nil
}

func (runnable *ContainerdRunnable) NewInstance() component.ObjectMeta {
	return &ContainerdRunnable{}
}

func (runnable ContainerdRunnable) Install(ctx context.Context, opts component.Options) ([]byte, error) {
	instance, err := downloader.NewInstance(ctx, criContainerd, runnable.Version, runtime.GOARCH, !runnable.Offline, opts.DryRun)
	if err != nil {
		return nil, err
	}
	if _, err = instance.DownloadAndUnpackConfigs(); err != nil {
		return nil, err
	}
	// When systemd is the init system of Linux,
	// it generates and consumes a root cgroup and acts as a cgroup manager.
	runnable.EnableSystemdCgroup = strconv.FormatBool(cgroups.IsRunningSystemd())

	// generate containerd daemon config file
	if err = runnable.setupContainerdConfig(ctx, opts.DryRun); err != nil {
		return nil, err
	}
	// launch and enable containerd service
	if err = runnable.enableContainerdService(ctx, opts.DryRun); err != nil {
		return nil, err
	}
	// crictl config runtime-endpoint /run/containerd/containerd.sock
	_, err = cmdutil.RunCmdWithContext(ctx, opts.DryRun, "crictl", "config", "runtime-endpoint", "/run/containerd/containerd.sock")
	if err != nil {
		return nil, err
	}
	logger.Debugf("install containerd successfully, online: %b", !runnable.Offline)
	return nil, nil
}

func (runnable ContainerdRunnable) Uninstall(ctx context.Context, opts component.Options) ([]byte, error) {
	runnable.disableContainerdService(ctx, opts.DryRun)

	// remove related binary configuration files
	instance, err := downloader.NewInstance(ctx, criContainerd, runnable.Version, runtime.GOARCH, !runnable.Offline, opts.DryRun)
	if err != nil {
		return nil, err
	}
	if err = instance.RemoveConfigs(); err != nil {
		logger.Error("remove contanierd configs compressed file failed", zap.Error(err))
	}
	// remove containerd run dir
	if err = os.RemoveAll("/run/containerd"); err == nil {
		logger.Debug("remove containerd config dir successfully")
	}
	// remove containerd data dir
	if err = os.RemoveAll(strutil.StringDefaultIfEmpty(containerdDefaultConfigDir, runnable.DataRootDir)); err == nil {
		logger.Debug("remove containerd data dir successfully")
	}
	// remove containerd config dir
	if err = os.RemoveAll(containerdDefaultConfigDir); err == nil {
		logger.Debug("remove containerd config dir successfully")
	}
	// remove containerd data
	if err = os.RemoveAll(containerdDefaultDataDir); err == nil {
		logger.Debug("remove containerd systemd config successfully")
	}
	// reload systemd daemon
	if err = systemctl.ReloadDeamon(ctx); err != nil {
		logger.Warn("failed to reload systemd daemon", zap.Error(err))
	}
	logger.Debug("uninstall containerd successfully")
	return nil, nil
}

func (runnable *ContainerdRunnable) OfflineUpgrade(ctx context.Context, dryRun bool) ([]byte, error) {
	return nil, fmt.Errorf("ContainerdRunnable does not support offlineUpgrade")
}

func (runnable *ContainerdRunnable) OnlineUpgrade(ctx context.Context, dryRun bool) ([]byte, error) {
	return nil, fmt.Errorf("ContainerdRunnable not supported onlineUpgrade")
}

func (runnable *ContainerdRunnable) matchPauseVersion(kubeVersion string) (string, string) {
	registry := "k8s.gcr.io"
	if kubeVersion == "" {
		return "", registry
	}
	kubeVersion = strings.ReplaceAll(kubeVersion, "v", "")
	kubeVersion = strings.ReplaceAll(kubeVersion, ".", "")

	kubeVersion = strings.Join(strings.Split(kubeVersion, "")[0:3], "")

	if v, _ := strconv.Atoi(kubeVersion); v >= 125 {
		registry = "registry.k8s.io"
	}
	return k8sMatchPauseVersion[kubeVersion], registry
}

func (runnable *ContainerdRunnable) isContainerdV2() bool {
	if runnable.Version == "" {
		return false
	}
	version := strings.TrimPrefix(runnable.Version, "v")
	parts := strings.SplitN(version, ".", 2)
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return false
	}
	return major >= 2
}

func containerdConfigVersion(configPath string) int {
	conf, err := toml.LoadFile(configPath)
	if err != nil {
		return 2
	}
	v := conf.Get("version")
	if v == nil {
		return 2
	}
	if n, ok := v.(int64); ok {
		return int(n)
	}
	return 2
}

func (runnable *ContainerdRunnable) setupContainerdConfig(ctx context.Context, dryRun bool) error {
	// Use the configured online mirror when no image repository is provided.
	if !runnable.Offline && runnable.ImageRegistry == "" {
		runnable.ImageRegistry = component.GetRepoMirror(ctx)
		logger.Info("render containerd config, the default repo mirror proxy will be used",
			zap.String("image_repository", runnable.ImageRegistry))
	}
	if runnable.RegistryConfigDir == "" {
		runnable.RegistryConfigDir = ContainerdDefaultRegistryConfigDir
	}
	cf := filepath.Join(containerdDefaultConfigDir, "config.toml")
	if err := os.MkdirAll(containerdDefaultConfigDir, 0755); err != nil {
		return err
	}
	// First-time install: full template rendering to generate complete config.toml
	if err := fileutil.WriteFileWithContext(ctx, cf, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644, runnable.renderTo, dryRun); err != nil {
		return err
	}

	// render certs.d
	return runnable.renderRegistryConfig(dryRun)
}

// mergeRegistryAuthIntoConfig selectively updates only the registry.configs.auth section
// in the existing config.toml, preserving all other configuration such as nvidia runtime
// settings or manual user edits.
// Follows the same pattern as addOrRemoveContainerdInsecureRegistry in pkg/component/utils/registry.go.
func (runnable *ContainerdRunnable) mergeRegistryAuthIntoConfig(ctx context.Context, configPath string, dryRun bool) error {
	if dryRun {
		return nil
	}

	configVer := containerdConfigVersion(configPath)
	pluginPrefix := "io.containerd.grpc.v1.cri"
	if configVer >= 3 {
		pluginPrefix = "io.containerd.cri.v1.images"
	}

	// Load existing config.toml
	conf, err := toml.LoadFile(configPath)
	if err != nil {
		if os.IsNotExist(err) {
			// File doesn't exist: fallback to full template rendering
			logger.Infof("containerd config not found, generating full config")
			return fileutil.WriteFileWithContext(ctx, configPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644, runnable.renderTo, dryRun)
		}
		return fmt.Errorf("failed to load containerd config: %w", err)
	}

	// Ensure plugins.<pluginPrefix>.registry.configs path exists
	registryPath := []string{"plugins", pluginPrefix, "registry"}
	if conf.GetPath(registryPath) == nil {
		configsTree, treeErr := toml.TreeFromMap(map[string]interface{}{})
		if treeErr != nil {
			return fmt.Errorf("failed to create configs tree: %w", treeErr)
		}
		conf.SetPath([]string{"plugins", pluginPrefix, "registry", "configs"}, configsTree)
	}

	registryTree := conf.GetPath(registryPath)
	registryToml, ok := registryTree.(*toml.Tree)
	if !ok {
		return fmt.Errorf("unexpected type at registry path in containerd config")
	}

	if !registryToml.Has("configs") {
		configsTree, treeErr := toml.TreeFromMap(map[string]interface{}{})
		if treeErr != nil {
			return fmt.Errorf("failed to create configs tree: %w", treeErr)
		}
		registryToml.Set("configs", configsTree)
	}

	configsTree, ok := registryToml.Get("configs").(*toml.Tree)
	if !ok {
		return fmt.Errorf("unexpected type at registry.configs in containerd config")
	}

	// Build set of hosts that should have auth configured
	authHosts := make(map[string]struct{}, len(runnable.RegistryWithAuth))
	for _, reg := range runnable.RegistryWithAuth {
		if reg.Host != "" && reg.RegistryAuth != nil {
			authHosts[reg.Host] = struct{}{}
		}
	}

	// Remove auth entries for hosts no longer in the registry list.
	// Access host subtrees via conf.GetPath (not configsTree.Get) because
	// go-toml's Get treats dots in key names as path separators.
	for _, host := range configsTree.Keys() {
		if runnable.ManagedRegistryHosts != nil && !runnable.ManagedRegistryHosts[host] {
			continue
		}
		if _, want := authHosts[host]; !want {
			hostTree, ok := conf.GetPath([]string{"plugins", pluginPrefix, "registry", "configs", host}).(*toml.Tree)
			if !ok {
				continue
			}
			if hostTree.Has("auth") {
				if err := hostTree.Delete("auth"); err != nil {
					return fmt.Errorf("delete auth for %s: %w", host, err)
				} else {
					logger.Infof("removed registry auth config for %s", host)
				}
			}
		}
	}

	// For each RegistryWithAuth, build an auth Tree and set only the auth subsection
	for _, reg := range runnable.RegistryWithAuth {
		if reg.Host == "" || reg.RegistryAuth == nil {
			continue
		}
		authTree, treeErr := toml.TreeFromMap(map[string]interface{}{
			"username":      reg.RegistryAuth.Username,
			"password":      reg.RegistryAuth.Password,
			"auth":          "",
			"identitytoken": "",
		})
		if treeErr != nil {
			return fmt.Errorf("failed to create auth tree for %s: %w", reg.Host, treeErr)
		}
		conf.SetPath([]string{"plugins", pluginPrefix, "registry", "configs", reg.Host, "auth"}, authTree)
		logger.Infof("updated registry auth config for %s", reg.Host)
	}

	// Serialize and write back, preserving file mode
	data, err := conf.ToTomlString()
	if err != nil {
		return fmt.Errorf("failed to serialize containerd config: %w", err)
	}

	info, err := os.Stat(configPath)
	if err != nil {
		return fmt.Errorf("failed to stat containerd config: %w", err)
	}

	if err = os.WriteFile(configPath, []byte(data), info.Mode()); err != nil {
		return fmt.Errorf("failed to write containerd config: %w", err)
	}

	return nil
}

func (runnable *ContainerdRunnable) enableContainerdService(ctx context.Context, dryRun bool) error {
	if dryRun {
		logger.Debugf("dry run enable and restart systemd unit %s", containerdSystemdUnitName)
		return nil
	}

	if err := systemctl.ReloadDeamon(ctx); err != nil {
		return err
	}
	logger.Debug("reload systemd daemon successfully")
	if err := systemctl.EnableUnit(ctx, containerdSystemdUnitName); err != nil {
		return err
	}
	logger.Debugf("enable systemd unit %s successfully", containerdSystemdUnitName)
	if err := systemctl.RestartUnit(ctx, containerdSystemdUnitName); err != nil {
		return err
	}
	logger.Debugf("restart systemd unit %s successfully", containerdSystemdUnitName)
	return nil
}

func (runnable *ContainerdRunnable) disableContainerdService(ctx context.Context, dryRun bool) {
	if dryRun {
		logger.Debugf("dry run stop and disable systemd unit %s", containerdSystemdUnitName)
		return
	}

	if err := systemctl.StopUnit(ctx, containerdSystemdUnitName); err != nil {
		logger.Warnf("failed to stop systemd unit %s", containerdSystemdUnitName, zap.Error(err))
	} else {
		logger.Debugf("stop systemd unit %s successfully", containerdSystemdUnitName)
	}
	if err := systemctl.DisableUnit(ctx, containerdSystemdUnitName); err != nil {
		logger.Warnf("failed to disable systemd unit %s", containerdSystemdUnitName, zap.Error(err))
	} else {
		logger.Debugf("disable systemd unit %s successfully", containerdSystemdUnitName)
	}
}

func (runnable *ContainerdRunnable) renderTo(w io.Writer) error {
	at := tmplutil.New()
	if runnable.isContainerdV2() {
		_, err := at.RenderTo(w, configTomlV3Template, runnable)
		return err
	}
	_, err := at.RenderTo(w, configTomlTemplate, runnable)
	return err
}

func (runnable *ContainerdRunnable) renderRegistryConfig(dryRun bool) error {
	if dryRun {
		return nil
	}
	regCfgs := ToContainerdRegistryConfig(runnable.Registies)
	for _, cfg := range regCfgs {
		if err := cfg.renderConfigs(runnable.RegistryConfigDir); err != nil {
			return err
		}
	}
	return nil
}

type ContainerdRegistryConfigure struct {
	Registries         map[string]*ContainerdRegistry `json:"registries,omitempty"` // 用于生成hosts.toml
	ConfigDir          string                         `json:"configDir"`
	ContainerdRunnable *ContainerdRunnable            `json:"containerdRunnable,omitempty"`
}

func (c *ContainerdRegistryConfigure) Install(ctx context.Context, opts component.Options) ([]byte, error) {
	if opts.DryRun {
		return nil, nil
	}
	if c.ContainerdRunnable.ManagedRegistryHosts == nil {
		c.ContainerdRunnable.ManagedRegistryHosts = make(map[string]bool)
	}
	if err := c.syncRegistryFiles(); err != nil {
		return nil, err
	}
	// Selectively merge registry auth into config.toml
	cf := filepath.Join(containerdDefaultConfigDir, "config.toml")
	const configDirMode = 0755
	if err := os.MkdirAll(containerdDefaultConfigDir, configDirMode); err != nil {
		return nil, fmt.Errorf("create containerd config directory: %w", err)
	}
	if err := c.ContainerdRunnable.mergeRegistryAuthIntoConfig(ctx, cf, false); err != nil {
		return nil, fmt.Errorf("merge containerd registry auth: %w", err)
	}
	// Retain ownership until both file and credential cleanup have succeeded.
	for host := range c.ContainerdRunnable.ManagedRegistryHosts {
		if _, keep := c.Registries[host]; !keep && filepath.IsLocal(host) && filepath.Base(host) == host && host != "." {
			err := os.Remove(filepath.Join(c.ConfigDir, host, registryMarker))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
	}
	if err := systemctl.ReloadDeamon(ctx); err != nil {
		return nil, fmt.Errorf("reload systemd: %w", err)
	}
	if err := systemctl.RestartUnit(ctx, containerdSystemdUnitName); err != nil {
		return nil, fmt.Errorf("restart containerd: %w", err)
	}

	return nil, nil
}

// A node can finish writing a host before another node fails. Remember
// that local write even if the controller never commits the target.
const registryMarker = ".kubeclipper-managed"
const markerMode = 0600

func (c *ContainerdRegistryConfigure) syncRegistryFiles() error {
	entries, err := os.ReadDir(c.ConfigDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read registry config dir:%s failed:%w", c.ConfigDir, err)
	}
	oldDirs := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		host := entry.Name()
		if _, err := os.Stat(filepath.Join(c.ConfigDir, host, registryMarker)); err == nil {
			c.ContainerdRunnable.ManagedRegistryHosts[host] = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if c.ContainerdRunnable.ManagedRegistryHosts[host] {
			oldDirs[host] = struct{}{}
		}
	}
	for _, r := range c.Registries {
		err := r.renderConfigs(c.ConfigDir)
		if err != nil {
			return fmt.Errorf("renderConfigs to %s failed:%w", c.ConfigDir, err)
		}
		if err := os.WriteFile(filepath.Join(c.ConfigDir, r.Server, registryMarker), nil, markerMode); err != nil {
			return err
		}
		delete(oldDirs, r.Server)
	}
	for d := range oldDirs {
		for _, name := range []string{"hosts.toml", d + ".pem"} {
			if err := os.Remove(filepath.Join(c.ConfigDir, d, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("clear registry config for %s: %w", d, err)
			}
		}
	}

	return nil
}

func (c *ContainerdRegistryConfigure) Uninstall(_ context.Context, _ component.Options) ([]byte, error) {
	return nil, nil
}

func (c *ContainerdRegistryConfigure) NewInstance() component.ObjectMeta {
	return new(ContainerdRegistryConfigure)
}

const (
	CapabilityPull    = "pull"
	CapabilityPush    = "push"
	CapabilityResolve = "resolve"
)

type ContainerdHost struct {
	Scheme       string // http or https
	Host         string
	Capabilities []string
	SkipVerify   bool
	CA           []byte
}

type ContainerdRegistry struct {
	Server string // not contain scheme, example: docker.io
	Hosts  []ContainerdHost
}

// generate hosts.toml and ca file
func (h *ContainerdRegistry) renderConfigs(dir string) error {
	hostDir := filepath.Join(dir, h.Server)
	err := os.MkdirAll(hostDir, 0755)
	if err != nil {
		return err
	}

	c := HostFile{
		Server:      h.Server,
		HostConfigs: make(map[string]HostFileConfig),
	}
	if len(h.Hosts) > 0 {
		// containerd uses server as the default endpoint. Preserve h.Server as
		// the certs.d directory name and add the scheme only to this endpoint.
		c.Server = fmt.Sprintf("%s://%s", h.Hosts[0].Scheme, h.Server)
	}
	for _, host := range h.Hosts {
		var (
			caFile     = ""
			skipVerify *bool
		)
		if host.SkipVerify {
			b := host.SkipVerify
			skipVerify = &b
		}
		if len(host.CA) > 0 {
			caFile = filepath.Join(hostDir, fmt.Sprintf("%s.pem", host.Host))
			if err = os.WriteFile(caFile, host.CA, 0666); err != nil {
				return fmt.Errorf("write ca file:%s failed:%w", caFile, err)
			}
		}
		hostConfig := HostFileConfig{
			Capabilities: host.Capabilities,
			SkipVerify:   skipVerify,
		}
		if caFile != "" {
			hostConfig.CACert = caFile
		}
		c.HostConfigs[fmt.Sprintf("%s://%s", host.Scheme, host.Host)] = hostConfig
	}
	f, err := os.Create(filepath.Join(hostDir, "hosts.toml"))
	if err != nil {
		return err
	}
	defer f.Close()
	return toml.NewEncoder(f).Encode(c)
}

type HostFileConfig struct {
	// Capabilities determine what operations a host is
	// capable of performing. Allowed values
	//  - pull
	//  - resolve
	//  - push
	Capabilities []string `toml:"capabilities,omitempty"`

	// CACert are the public key certificates for TLS
	// Accepted types
	// - string - Single file with certificate(s)
	// - []string - Multiple files with certificates
	CACert interface{} `toml:"ca,omitempty,omitempty"`

	// Client keypair(s) for TLS with client authentication
	// Accepted types
	// - string - Single file with public and private keys
	// - []string - Multiple files with public and private keys
	// - [][2]string - Multiple keypairs with public and private keys in separate files
	Client interface{} `toml:"client,omitempty"`

	// SkipVerify skips verification of the server's certificate chain
	// and host name. This should only be used for testing or in
	// combination with other methods of verifying connections.
	SkipVerify *bool `toml:"skip_verify,omitempty"`

	// Header are additional header files to send to the server
	Header map[string]interface{} `toml:"header,omitempty"`

	// OverridePath indicates the API root endpoint is defined in the URL
	// path rather than by the API specification.
	// This may be used with non-compliant OCI registries to override the
	// API root endpoint.
	OverridePath bool `toml:"override_path,omitempty"`

	// TODO: Credentials: helper? name? username? alternate domain? token?
}

type HostFile struct {
	// Server specifies the default server. When `host` is
	// also specified, those hosts are tried first.
	Server string `toml:"server"`
	// HostConfigs store the per-host configuration
	HostConfigs map[string]HostFileConfig `toml:"host"`
}

func ToContainerdRegistryConfig(registries []v1.RegistrySpec) map[string]*ContainerdRegistry {
	cfgs := make(map[string]*ContainerdRegistry, len(registries))
	for _, r := range registries {
		cfg, ok := cfgs[r.Host]
		if !ok {
			cfg = &ContainerdRegistry{
				Server: r.Host,
			}
			cfgs[r.Host] = cfg
		}
		cfg.Hosts = append(cfg.Hosts, ContainerdHost{
			Scheme:       r.Scheme,
			Host:         r.Host,
			Capabilities: []string{CapabilityPull, CapabilityPush, CapabilityResolve},
			SkipVerify:   r.SkipVerify,
			CA:           []byte(r.CA),
		})
	}
	return cfgs
}

// FilterRegistryWithAuth 过滤带认证的 Registry 用于生成 config.toml 文件
func FilterRegistryWithAuth(registries []v1.RegistrySpec) []v1.RegistrySpec {
	list := make([]v1.RegistrySpec, 0)
	for _, r := range registries {
		if r.RegistryAuth != nil {
			list = append(list, r)
		}
	}
	return list
}
