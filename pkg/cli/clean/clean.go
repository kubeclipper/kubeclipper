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
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/config"
	"github.com/kubeclipper/kubeclipper/pkg/cli/deploy"
	"github.com/kubeclipper/kubeclipper/pkg/cli/logger"
	"github.com/kubeclipper/kubeclipper/pkg/cli/sudo"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/bootstrap"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

const (
	longDescription = `Check access to deployment hosts. Pass --all to uninstall the platform.
A reachable platform API is required to identify hosts.`
	cleanExample = `  # Check host access without uninstalling
  kcctl clean

  # Review all servers and agents without SSH
  kcctl clean --all --dry-run

  # Uninstall all components and delete their data
  kcctl clean --all`

	unitDir = "/usr/lib/systemd/system"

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
	client *kc.Client
	uids   map[string]string
	options.IOStreams
	cliOpts    *options.CliOptions
	deployment *options.Deployment
	cleanAll   bool
	dry        bool
	allNodes   []string
	runCommand sshutils.SSHRunCmd
	sshFlags   options.SSHFlags
	access     map[string]*sshutils.SSH
}

func NewCleanOptions(streams options.IOStreams) *CleanOptions {
	return &CleanOptions{
		IOStreams:  streams,
		cliOpts:    options.NewCliOptions(),
		deployment: options.NewDeployOptions(),
		runCommand: sshutils.SSHCmdWithSudo,
	}
}

func NewCmdClean(streams options.IOStreams) *cobra.Command {
	o := NewCleanOptions(streams)

	cmd := &cobra.Command{
		Use: "clean [flags]", Args: cobra.NoArgs,
		DisableFlagsInUseLine: true,
		Short:                 "Check host access or uninstall KubeClipper with --all",
		Long:                  longDescription,
		Example:               cleanExample,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := o.Complete(); err != nil {
				return err
			}
			if o.dry {
				action := "check access to"
				if o.cleanAll {
					action = "uninstall"
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Would %s the following hosts (platform inventory only, no SSH checks)\n", action)
				for _, host := range o.allNodes {
					fmt.Fprint(cmd.OutOrStdout(), host)
					if id := o.deployment.ServerIDs[host]; id != "" {
						fmt.Fprintf(cmd.OutOrStdout(), "  server=%s", id)
					}
					if agent, ok := o.deployment.Agents[host]; ok {
						fmt.Fprintf(cmd.OutOrStdout(), "  agent=%s", agent.AgentID)
					}
					fmt.Fprintln(cmd.OutOrStdout())
				}
				return nil
			}
			return o.RunClean()
		},
	}
	cmd.Flags().BoolVar(&o.dry, "dry-run", false, "List target hosts and roles from the API without contacting them over SSH")
	o.cliOpts.AddFlags(cmd.Flags())
	o.sshFlags.AddFlags(cmd.Flags())
	cmd.Flags().BoolVarP(&o.cleanAll, "all", "A", o.cleanAll, "Uninstall all KubeClipper components after checking host access")
	return cmd
}

func (c *CleanOptions) Complete() error {
	if err := c.cliOpts.Complete(); err != nil {
		return err
	}
	client, err := kc.FromConfig(c.cliOpts.ToRawConfig())
	if err != nil {
		return err
	}
	d, nodes, err := deploy.LoadAllHosts(context.Background(), client)
	if err != nil {
		return fmt.Errorf("read online host inventory: %w", err)
	}
	c.deployment = d
	c.client = client
	c.uids = map[string]string{}
	for i := range nodes {
		c.uids[nodes[i].Name] = string(nodes[i].UID)
	}
	return c.prepareTargets()
}

func (c *CleanOptions) prepareTargets() error {
	c.allNodes = sets.NewString().
		Insert(c.deployment.ServerIPs...).
		Insert(c.deployment.Agents.ListIP()...).
		List()
	return c.validateTargets()
}

func (c *CleanOptions) validateTargets() error {
	if len(c.allNodes) == 0 {
		return fmt.Errorf("host inventory has no target nodes")
	}
	cfg := c.deployment
	for _, host := range cfg.ServerIPs {
		if cfg.ServerIDs[host] == "" {
			return fmt.Errorf("missing server ID for %s", host)
		}
	}
	for host, agent := range cfg.Agents {
		if agent.AgentID == "" {
			return fmt.Errorf("missing agent ID for %s", host)
		}
	}
	if c.dry {
		return nil
	}
	access, err := c.sshFlags.ValidatedTargets(c.allNodes, nil, false)
	if err != nil {
		return err
	}
	c.access = access
	if !c.cleanAll {
		return nil
	}
	return validateCleanupPaths(cfg)
}

func validateCleanupPaths(cfg *options.Deployment) error {
	if cfg.TempDir == "" {
		cfg.TempDir = config.DefaultPkgPath
	}
	if !utils.ValidAbsolutePath(cfg.TempDir) || path.Clean(cfg.TempDir) == "/" {
		return fmt.Errorf("unsafe tempDir %q", cfg.TempDir)
	}
	if len(cfg.ServerIPs) > 0 {
		if cfg.EtcdConfig == nil {
			return fmt.Errorf("host inventory has no etcd configuration")
		}
		if err := utils.ValidateRemoveDir("etcd.dataDir", cfg.EtcdConfig.DataDir); err != nil {
			return err
		}
	}
	if len(cfg.Agents) > 0 {
		if cfg.OpLog == nil {
			return fmt.Errorf("host inventory has no agent log configuration")
		}
		if err := utils.ValidateRemoveDir("opLog.dir", cfg.OpLog.Dir); err != nil {
			return err
		}
	}
	return nil
}

func (c *CleanOptions) RunClean() error {
	if err := sudo.CheckHosts(c.allNodes, c.access, c.IOStreams, c.runCommand); err != nil {
		return err
	}
	var independent []string
	for _, host := range c.allNodes {
		server := slices.Contains(c.deployment.ServerIPs, host)
		if !server {
			independent = append(independent, host)
		}
		if err := deploy.VerifyHost(c.deployment, host, c.access[host], c.runCommand); err != nil {
			id := c.deployment.Agents[host].AgentID
			if !server && c.cleanAll && c.uids[id] != "" && bootstrap.AgentRemoved(c.access[host], host, id, c.uids[id]) {
				continue
			}
			return err
		}
	}
	if !c.cleanAll {
		logger.Info("clean precheck successful")
		return nil
	}
	servers := sets.NewString(c.deployment.ServerIPs...).List()
	agents := c.deployment.Agents.ListIP()
	logger.Infof("cleaning KubeClipper servers %v and agents %v", servers, agents)

	if err := errors.Join(sshutils.HostErrors(independent, c.cleanAgent)...); err != nil {
		return err
	}
	if err := errors.Join(sshutils.HostErrors(servers, c.cleanNode)...); err != nil {
		return err
	}
	if c.cliOpts.Config == options.DefaultConfigPath {
		if err := removeLocalDeploymentFiles(); err != nil {
			return err
		}
	} else {
		logger.Info("Custom --config selected. Local client files were preserved.")
	}
	logger.Info("clean successful")
	return nil
}

func (c *CleanOptions) cleanAgent(host string) error {
	if c.client == nil {
		return c.cleanNode(host)
	}
	id := c.deployment.Agents[host].AgentID
	return bootstrap.DrainAgent(c.access[host], host, id, c.uids[id], c.client, func() error {
		return deploy.VerifyHost(c.deployment, host, c.access[host], c.runCommand)
	}, func() error { return c.cleanNode(host) })
}

func (c *CleanOptions) cleanNode(host string) error {
	cfg := c.deployment
	sshConfig := c.access[host]
	run := func(step, command string) (sshutils.Result, error) {
		result, err := c.runCommand(sshConfig, host, command)
		if err = sshutils.DefaultWalk(result, err); err != nil {
			return result, fmt.Errorf("node %s, %s: %w", host, step, err)
		}
		return result, nil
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
		services = append(services, service{"kc-console.service", ""}, service{"kc-server.service", ""},
			service{"kc-etcd.service", cfg.EtcdConfig.DataDir})
		paths = append(paths, options.DefaultKcServerConfigPath, options.DefaultKcConsoleConfigPath)
	}
	var dataDirs []string
	installed := "false"
	for _, service := range services {
		unit := service.unit
		unitPath := path.Join(unitDir, unit)
		command := "sh -c " + sshutils.ShellArg(utils.StopAndDisableUnit) + " sh " + unit + " " + unitPath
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
	binCommand := "sh -c " + sshutils.ShellArg(removePackageBinaries) + " sh " + sshutils.ShellArg(cfg.TempDir) +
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
		quoted[i] = sshutils.ShellArg(path.Clean(target))
	}
	return "rm -rf -- " + strings.Join(quoted, " ")
}

func removeLocalDeploymentFiles() error {
	dir := filepath.Dir(options.DefaultConfigPath)
	for _, file := range []string{
		filepath.Join(dir, options.DefaultCaPath),
		filepath.Join(dir, options.DefaultConfig),
	} {
		if err := os.RemoveAll(file); err != nil {
			return fmt.Errorf("remove local deployment file %s: %w", file, err)
		}
	}
	return nil
}
