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

package clean

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/spf13/cobra"
	"golang.org/x/term"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/config"
	"github.com/kubeclipper/kubeclipper/pkg/cli/deploy"
	"github.com/kubeclipper/kubeclipper/pkg/cli/logger"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

const (
	longDescription = `
  Uninstall kubeclipper Platform .

  Uninstall all kubeclipper plug-ins.`
	cleanExample = `
  # Uninstall the entire kubeclipper platform.
  kcctl clean --all
  kcctl clean -A

  # Mock uninstall,without -A flag will only do preCheck and config check.
  kcctl clean

  # Uninstall the entire kubeclipper platform,use specify the auth config.
  kcctl clean -A --config ~/.kc/config

  # Clean up a failed deployment using the local deploy config.
  kcctl clean --all --force

  # Clean up the targets in an explicitly selected deployment file.
  kcctl clean --all --force --deploy-config deploy-config.yaml

  Please read 'kcctl clean -h' get more clean flags`

	unitDir            = "/usr/lib/systemd/system"
	stopAndDisableUnit = `load=$(systemctl show --no-pager --property=LoadState --value "$1") || exit $?
active=$(systemctl show --no-pager --property=ActiveState --value "$1") || exit $?
if [ "$load" != not-found ] || [ "$active" != inactive ]; then
	systemctl stop "$1" || exit $?
fi
if [ -e "$2" ]; then
	systemctl disable --no-reload "$1" || exit $?
	printf 'installed\n'
fi`

	// Use the staged copy when present. A completed deployment removes staging,
	// but leaves a unit and kubeclipper-server on every node that got the bundle.
	removePackageBinaries = `stage=$1
bin=$2
installed=$3
shift 3
for name do
	source="$stage/$name"
	target="$bin/$name"
	if [ ! -f "$target" ] || [ -L "$target" ]; then
		continue
	fi
	if [ -f "$source" ]; then
		cmp -s -- "$source" "$target"
		case $? in
			0) ;;
			1) continue ;;
			*) printf 'could not compare %s with %s\n' "$source" "$target" >&2; exit 1 ;;
		esac
	elif [ "$installed" != true ] || [ ! -f "$bin/kubeclipper-server" ]; then
		continue
	fi
	rm -f -- "$target" || exit $?
done`
)

type CleanOptions struct {
	options.IOStreams
	cliOpts              *options.CliOptions
	deployConfig         *options.DeployConfig
	cleanAll             bool
	force                bool
	explicitDeployConfig bool
	allNodes             []string
	runCommand           sshutils.SSHRunCmd
}

func NewCleanOptions(streams options.IOStreams) *CleanOptions {
	return &CleanOptions{
		IOStreams:    streams,
		cliOpts:      options.NewCliOptions(),
		deployConfig: options.NewDeployOptions(),
		runCommand:   sshutils.SSHCmdWithSudo,
	}
}

func NewCmdClean(streams options.IOStreams) *cobra.Command {
	o := NewCleanOptions(streams)
	cmd := &cobra.Command{
		Use:                   "clean [flags]",
		DisableFlagsInUseLine: true,
		Short:                 "Uninstall kubeclipper platform",
		Long:                  longDescription,
		Example:               cleanExample,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o.explicitDeployConfig = o.force && cmd.Flags().Changed("deploy-config")
			if err := o.Complete(); err != nil {
				return err
			}
			return o.RunClean()
		},
	}
	o.cliOpts.AddFlags(cmd.Flags())
	cmd.Flags().BoolVarP(&o.cleanAll, "all", "A", o.cleanAll, "clean all components for kubeclipper")
	cmd.Flags().BoolVarP(&o.force, "force", "f", o.force, "use the local deploy config without contacting kc-server")
	cmd.Flags().StringVar(&o.deployConfig.Config, "deploy-config", options.DefaultDeployConfigPath,
		"path to the local deploy config used with --force")
	return cmd
}

func (c *CleanOptions) Complete() error {
	if c.force {
		if c.deployConfig.Config == "" {
			return fmt.Errorf("deploy config path is empty")
		}
		if err := c.deployConfig.Complete(); err != nil {
			return fmt.Errorf("read local deploy config: %w", err)
		}
	} else {
		if err := c.cliOpts.Complete(); err != nil {
			return err
		}
		client, err := kc.FromConfig(c.cliOpts.ToRawConfig())
		if err != nil {
			return err
		}
		c.deployConfig, err = deploy.GetDeployConfig(context.Background(), client, false)
		if err != nil {
			return fmt.Errorf("read online deploy config: %w", err)
		}
	}

	c.allNodes = sets.NewString().
		Insert(c.deployConfig.ServerIPs...).
		Insert(c.deployConfig.Agents.ListIP()...).
		List()
	return c.validateTargets()
}

func (c *CleanOptions) validateTargets() error {
	if len(c.allNodes) == 0 {
		return fmt.Errorf("deploy config has no target nodes")
	}
	cfg := c.deployConfig
	if cfg.SSHConfig == nil || cfg.SSHConfig.User == "" {
		return fmt.Errorf("deploy config has no SSH user")
	}
	for _, host := range c.allNodes {
		if strings.TrimSpace(host) == "" {
			return fmt.Errorf("deploy config contains an empty target node")
		}
		// The SSH helper runs locally when no SSH credentials are configured.
		if sshutils.SSHToCmd(cfg.SSHConfig, host) && (len(c.allNodes) != 1 || !isLocalNode(host)) {
			return fmt.Errorf("node %s requires SSH credentials", host)
		}
	}
	if !c.cleanAll {
		return nil
	}
	return validateCleanupPaths(cfg)
}

func validateCleanupPaths(cfg *options.DeployConfig) error {
	if cfg.TempDir == "" {
		cfg.TempDir = config.DefaultPkgPath
	}
	if !validAbsolutePath(cfg.TempDir) || path.Clean(cfg.TempDir) == "/" {
		return fmt.Errorf("unsafe tempDir %q", cfg.TempDir)
	}
	if len(cfg.ServerIPs) > 0 {
		if cfg.EtcdConfig == nil {
			return fmt.Errorf("deploy config has no etcd configuration")
		}
		if err := validateRemoveDir("etcd.dataDir", cfg.EtcdConfig.DataDir); err != nil {
			return err
		}
		if err := validateRemoveDir("staticServerPath", cfg.StaticServerPath); err != nil {
			return err
		}
	}
	if len(cfg.Agents) > 0 {
		if cfg.OpLog == nil {
			return fmt.Errorf("deploy config has no agent log configuration")
		}
		if err := validateRemoveDir("opLog.dir", cfg.OpLog.Dir); err != nil {
			return err
		}
	}
	return nil
}

func isLocalNode(host string) bool {
	ip := net.ParseIP(host)
	if host == "localhost" || ip.IsLoopback() {
		return true
	}
	if ip == nil {
		return false
	}
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, address := range addresses {
		if address, ok := address.(*net.IPNet); ok && ip.Equal(address.IP) {
			return true
		}
	}
	return false
}

func validAbsolutePath(dir string) bool {
	return path.IsAbs(dir) && !strings.ContainsAny(dir, "\x00\n\r") && !strings.Contains("/"+dir+"/", "/../")
}

func validateRemoveDir(field, dir string) error {
	unsafe := fmt.Errorf("unsafe %s cleanup directory %q", field, dir)
	if !validAbsolutePath(dir) {
		return unsafe
	}
	dir = path.Clean(dir)
	switch dir {
	case "/", "/etc", "/home", "/opt", "/root", "/run", "/srv", "/tmp", "/usr", "/usr/local",
		"/var", "/var/lib", "/var/log", "/var/tmp":
		return unsafe
	}
	for _, systemDir := range []string{"/bin", "/boot", "/dev", "/lib", "/lib64", "/proc", "/sbin", "/sys",
		"/usr/bin", "/usr/lib", "/usr/lib64", "/usr/local/bin", "/usr/local/lib", "/usr/local/sbin", "/usr/sbin", "/etc/systemd"} {
		if dir == systemDir || strings.HasPrefix(dir, systemDir+"/") {
			return unsafe
		}
	}
	return nil
}

func (c *CleanOptions) RunClean() error {
	// Keep password-based sudo available for interactive SSH key users. A
	// non-interactive invocation can use saved credentials or passwordless sudo.
	sshConfig := c.deployConfig.SSHConfig
	if sshConfig.User != "root" && sshConfig.Password == "" && term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprintf(c.Out, "Sudo password for %s (press Enter for passwordless sudo): ", sshConfig.User)
		password, err := utils.WaitInputPasswd()
		fmt.Fprintln(c.Out)
		if err != nil {
			return fmt.Errorf("read sudo password: %w", err)
		}
		sshConfig.Password = password
	}

	if c.cleanAll {
		if !c.force {
			// Save the online configuration in case cleanup stops kc-server
			// before another node can be cleaned.
			if err := c.deployConfig.Write(); err != nil {
				return fmt.Errorf("save deployment recovery config: %w", err)
			}
		}
		servers := sets.NewString(c.deployConfig.ServerIPs...).List()
		agents := sets.NewString(c.deployConfig.Agents.ListIP()...).List()
		logger.Infof("cleaning KubeClipper servers %v and agents %v", servers, agents)
	}

	results := make([]error, len(c.allNodes))
	var wg sync.WaitGroup
	for i, host := range c.allNodes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = c.cleanNode(host)
		}()
	}
	wg.Wait()
	if err := errors.Join(results...); err != nil {
		return err
	}
	if !c.cleanAll {
		logger.Info("clean precheck successful")
		return nil
	}
	if !c.explicitDeployConfig {
		if err := removeLocalDeploymentFiles(); err != nil {
			return err
		}
	}
	logger.Info("clean successful")
	return nil
}

func (c *CleanOptions) cleanNode(host string) error {
	cfg := c.deployConfig
	sshConfig := *cfg.SSHConfig
	run := func(step, command string) (sshutils.Result, error) {
		result, err := c.runCommand(&sshConfig, host, command)
		if err = sshutils.DefaultWalk(result, err); err != nil {
			return result, fmt.Errorf("node %s, %s: %w", host, step, err)
		}
		return result, nil
	}
	result, err := run("check sudo", "id -u")
	if err != nil {
		return err
	}
	if strings.TrimSpace(result.Stdout) != "0" {
		return fmt.Errorf("node %s, check sudo: cleanup requires root privileges", host)
	}
	if !c.cleanAll {
		return nil
	}

	type service struct {
		unit    string
		dataDir string
	}
	var services []service
	stagingDir := path.Join(cfg.TempDir, "kc")
	paths := []string{
		"/usr/local/bin/kubeclipper-server", "/usr/local/bin/kubeclipper-agent",
		stagingDir,
	}
	if cfg.Agents.Exists(host) {
		services = append(services, service{"kc-agent.service", cfg.OpLog.Dir})
		paths = append(paths, options.DefaultKcAgentConfigPath)
	}
	if slices.Contains(cfg.ServerIPs, host) {
		services = append(services, service{"kc-console.service", ""}, service{"kc-server.service", cfg.StaticServerPath},
			service{"kc-etcd.service", cfg.EtcdConfig.DataDir})
		paths = append(paths, options.DefaultKcServerConfigPath, options.DefaultKcConsoleConfigPath, "/etc/kc/kc.env")
	}
	var dataDirs []string
	installed := "false"
	for _, service := range services {
		unit := service.unit
		unitPath := path.Join(unitDir, unit)
		command := "sh -c " + shellArg(stopAndDisableUnit) + " sh " + unit + " " + unitPath
		result, err := run("stop and disable "+unit, command)
		if err != nil {
			return err
		}
		if strings.TrimSpace(result.Stdout) == "installed" {
			installed = "true"
			if service.dataDir != "" {
				dataDirs = append(dataDirs, service.dataDir)
			}
		}
		paths = append(paths, unitPath, path.Join("/etc/systemd/system/multi-user.target.wants", unit))
	}

	// Keep the units and staging available for a retry if removing data or
	// shared binaries fails.
	binCommand := "sh -c " + shellArg(removePackageBinaries) + " sh " + shellArg(path.Join(stagingDir, "bin")) +
		" /usr/local/bin " + installed + " etcd etcdctl etcdutl caddy"
	if _, err := run("remove package binaries", binCommand); err != nil {
		return err
	}
	if len(dataDirs) > 0 {
		if _, err := run("remove deployment data", removeFilesCommand(dataDirs)); err != nil {
			return err
		}
	}
	_, removeErr := run("remove deployment files", removeFilesCommand(paths))
	_, reloadErr := run("reload systemd", "systemctl daemon-reload")
	return errors.Join(removeErr, reloadErr)
}

func removeFilesCommand(paths []string) string {
	quoted := make([]string, len(paths))
	for i, target := range paths {
		quoted[i] = shellArg(path.Clean(target))
	}
	return "rm -rf -- " + strings.Join(quoted, " ")
}

func shellArg(value string) string {
	// Keep literal ampersands separate from the sudo helper's && separator.
	return "'" + strings.NewReplacer("'", `'\''`, "&", `'\&'`).Replace(value) + "'"
}

func removeLocalDeploymentFiles() error {
	dir := filepath.Dir(options.DefaultDeployConfigPath)
	for _, file := range []string{
		filepath.Join(dir, options.DefaultCaPath),
		filepath.Join(dir, options.DefaultConfig),
		options.DefaultDeployConfigPath,
	} {
		if err := os.RemoveAll(file); err != nil {
			return fmt.Errorf("remove local deployment file %s: %w", file, err)
		}
	}
	return nil
}
