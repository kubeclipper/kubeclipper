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

package join

import (
	"context"
	"crypto/x509"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/pkg/errors"
	"github.com/spf13/cobra"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/config"
	"github.com/kubeclipper/kubeclipper/pkg/cli/deploy"
	"github.com/kubeclipper/kubeclipper/pkg/cli/logger"
	"github.com/kubeclipper/kubeclipper/pkg/cli/sudo"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/bootstrap"
	deliveryregistry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/pkg/utils/autodetection"
	certutils "github.com/kubeclipper/kubeclipper/pkg/utils/certs"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

const (
	longDescription = `Add agents or servers to an existing KubeClipper platform over SSH.
Use --agent with an SSH address, or --server with a new server address.
Agent previews read the platform only. Server previews also check SSH and etcd.
A server change requires trusted etcd client certificates on this machine.
` + options.AgentNetworkHelp + `
Both rules inherit the saved platform settings from kubeclipper-config.
If unset there, the agent uses first-found and Kubernetes follows the agent.
Overrides apply only to this join.`
	joinExample = `  # Check expansion from one to three servers
  kcctl join --server 192.168.10.121,192.168.10.122 --dry-run

  # Preview the effective IP rules for a new agent without connecting over SSH
  kcctl join --agent 192.168.10.123 --dry-run

  # Add two agents using the saved network and SSH settings
  kcctl join --agent 192.168.10.123,192.168.10.124

  # Use a private key and assign a region
  kcctl join --agent us-west-1:192.168.10.123 --ssh-key-file ~/.ssh/id_rsa

  # Report a management IP and use a separate network for Kubernetes
  kcctl join --agent 192.168.10.124 --ip-detect 'interface=^ens160$' --node-ip-detect 'cidr=10.20.0.0/16'`
)

type JoinOptions struct {
	options.IOStreams
	deployment *options.Deployment
	cliOpts    *options.CliOptions
	client     *kc.Client

	agentFlags   deploy.AgentFlags
	ipDetect     string
	nodeIPDetect string
	parseAgent   options.Agents

	sshConfig *sshutils.SSH
	sshFlags  options.SSHFlags
	targets   map[string]*sshutils.SSH

	packageRegistry       string
	packageRegistryFiles  deliveryregistry.FileOptions
	packageRegistryConfig *deliveryregistry.Config
}

func NewJoinOptions(streams options.IOStreams) *JoinOptions {
	return &JoinOptions{
		cliOpts:    options.NewCliOptions(),
		IOStreams:  streams,
		deployment: options.NewDeployOptions(),
		sshConfig:  sshutils.NewSSH(),
	}
}

func NewCmdJoin(streams options.IOStreams) *cobra.Command {
	o := NewJoinOptions(streams)
	var change deploy.ServerChange
	cmd := &cobra.Command{
		Use:                   "join (--agent IP[,IP...] | --server IP[,IP...]) [flags]",
		DisableFlagsInUseLine: true,
		Short:                 "Add agents or servers to an existing platform",
		Long:                  longDescription,
		Example:               joinExample,
		Args:                  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if change.Requested() || cmd.Flags().Changed("server") {
				if cmd.Flags().Changed("package-registry") {
					return fmt.Errorf("server joins inherit the platform package registry. Omit --package-registry")
				}
				for _, name := range []string{"agent", "agent-log-port", "float-ip", "ip-detect", "node-ip-detect"} {
					if cmd.Flags().Changed(name) {
						return fmt.Errorf("--server cannot be combined with --%s", name)
					}
				}
				return change.Run(cmd.Context(), o.cliOpts, o.sshFlags, streams)
			}
			if err := o.Complete(); err != nil {
				return err
			}
			if change.DryRun {
				out := cmd.OutOrStdout()
				fmt.Fprintln(out, "Agent join preview (platform inventory only, no host or registry probes)")
				hosts := o.parseAgent.ListIP()
				slices.Sort(hosts)
				for _, h := range hosts {
					fmt.Fprint(out, h)
					deploy.PrintAgentSettings(out, o.parseAgent[h])
					if m, known := o.deployment.Agents[h]; known {
						fmt.Fprintf(out, "  registered ID=%s (retry verifies installed identity and reuses existing settings)", m.AgentID)
					}
					fmt.Fprintln(out)
				}
				nodeRule := o.nodeIPDetect
				if !cmd.Flags().Changed("node-ip-detect") && o.deployment.NodeIPDetect == "" {
					nodeRule = ""
				}
				deploy.PrintNetwork(out, o.ipDetect, nodeRule)
				fmt.Fprintf(out, "Package registry %s\n", o.deployment.PackageRegistry)
				return nil
			}
			if err := o.resolveAccess(); err != nil {
				return err
			}
			if err := o.ValidateArgs(cmd); err != nil {
				return err
			}
			if err := o.preCheck(); err != nil {
				return err
			}
			return o.runJoinAgentNode()
		},
	}
	o.cliOpts.AddFlags(cmd.Flags())
	o.agentFlags.AddFlags(cmd.Flags(), &o.ipDetect, &o.nodeIPDetect)
	cmd.Flags().StringVar(&o.packageRegistry, "package-registry", "", "OCI package registry (inherits the deployment setting)")
	options.AddPackageRegistryFlags(cmd.Flags(), &o.packageRegistryFiles)

	o.sshFlags.AddFlags(cmd.Flags())
	change.Flags(cmd, false, &o.packageRegistryFiles)
	return cmd
}

func (c *JoinOptions) Complete() error {
	var err error
	if len(c.agentFlags.Hosts) == 0 {
		return fmt.Errorf("specify --agent IP or --server IP. Run kcctl join --help for examples")
	}
	if validationErr := autodetection.ValidateAgentMethods(c.ipDetect, c.nodeIPDetect); validationErr != nil {
		return validationErr
	}
	if err = c.cliOpts.Complete(); err != nil {
		return err
	}
	c.client, err = kc.FromConfig(c.cliOpts.ToRawConfig())
	if err != nil {
		return err
	}
	c.deployment, err = deploy.LoadInventory(context.Background(), c.client)
	if err != nil {
		return errors.WithMessage(err, "read platform inventory")
	}
	c.parseAgent, err = c.agentFlags.Parse(c.deployment.DefaultRegion)
	if err != nil {
		return err
	}
	if len(c.deployment.APIEndpoints) == 0 {
		return fmt.Errorf("no ready server endpoints")
	}
	if strings.TrimSpace(c.deployment.TempDir) == "" {
		c.deployment.TempDir = config.DefaultPkgPath
	}
	if c.packageRegistry != "" {
		c.deployment.PackageRegistry = c.packageRegistry
	}
	if c.deployment.PackageRegistry != "" {
		c.packageRegistryConfig, err = options.ResolvePackageRegistry(c.deployment.PackageRegistry, &c.packageRegistryFiles)
		if err != nil {
			return err
		}
	}
	if networkErr := c.resolveNetwork(); networkErr != nil {
		return networkErr
	}
	return nil
}

func (c *JoinOptions) resolveNetwork() error {
	if c.ipDetect == "" {
		c.ipDetect = c.deployment.IPDetect
	}
	if c.ipDetect == "" {
		c.ipDetect = autodetection.MethodFirst
	}
	if c.nodeIPDetect == "" {
		c.nodeIPDetect = c.deployment.NodeIPDetect
	}
	if c.nodeIPDetect == "" {
		c.nodeIPDetect = c.ipDetect
	}
	return autodetection.ValidateAgentMethods(c.ipDetect, c.nodeIPDetect)
}

// Render per-join overrides without mutating the shared defaults.
func (c *JoinOptions) agentConfig(metadata options.Metadata) (string, error) {
	cfg := *c.deployment
	cfg.IPDetect, cfg.NodeIPDetect = c.ipDetect, c.nodeIPDetect
	return cfg.GetKcAgentConfigTemplateContent(metadata)
}

func (c *JoinOptions) resolveAccess() error {
	targets, err := c.sshFlags.Targets(c.parseAgent.ListIP(), nil, false)
	if err != nil {
		return err
	}
	c.targets = targets
	c.sshConfig = sshutils.ForHosts(targets)
	return nil
}

func (c *JoinOptions) preCheck() error {
	hosts := c.parseAgent.ListIP()
	if err := sudo.PreCheckError("sudo", c.sshConfig, c.IOStreams, hosts); err != nil {
		return err
	}
	err := sshutils.RunOnHosts("join preflight", hosts, func(host string) error {
		if id, e := c.installed(host); e != nil || id != "" {
			return e
		}
		if err := deploy.PrecheckServiceFunc("kc-agent")(c.sshConfig, host); err != nil {
			return err
		}
		port, err := c.parseAgent[host].LogPort()
		if err != nil {
			return err
		}
		return deploy.PrecheckPortFunc(port, "kc-agent-log")(c.sshConfig, host)
	})
	if err != nil {
		return err
	}
	return sudo.MultiNICError("ipDetect", c.sshConfig, c.IOStreams, hosts, c.ipDetect)
}

func (c *JoinOptions) ValidateArgs(cmd *cobra.Command) error {
	for host := range c.parseAgent {
		if c.deployment.Agents.Exists(host) && c.deployment.Agents[host].AgentID == "" {
			return fmt.Errorf("agent %s already deployed", host)
		}
		if err := c.sshConfig.ForHost(host).ValidateTarget(host); err != nil {
			return err
		}
		if strings.TrimSpace(host) == "" {
			return fmt.Errorf("empty agent address")
		}
	}
	if c.deployment.PackageRegistry == "" {
		return utils.UsageErrorf(cmd, "joining an agent requires a package registry")
	}
	return nil
}

func (c *JoinOptions) runJoinAgentNode() error {
	serverVersion, err := c.client.Version(context.Background())
	if err != nil {
		return errors.Wrap(err, "get running server version")
	}
	if strings.TrimSpace(serverVersion.GitVersion) == "" {
		return fmt.Errorf("running server has no package version")
	}
	hosts := c.parseAgent.ListIP()
	sort.Strings(hosts)
	for _, ip := range hosts {
		if err := c.installOrResume(ip, serverVersion.GitVersion, c.parseAgent[ip]); err != nil {
			return err
		}
		// Keep access information for successful nodes even if a later join fails.
		saveErr := options.SaveSSH([]string{ip}, c.targets)

		if saveErr != nil {
			return fmt.Errorf("agent %s joined, but saving local SSH configuration failed: %w", ip, saveErr)
		}
	}
	logger.Info("agent node join completed. Check registration with kcctl get nodes")
	return nil
}

func (c *JoinOptions) agentNodeFiles(node string, metadata options.Metadata, version string) error {
	if err := bootstrap.InstallBootstrapAssetsFromRegistry(context.Background(), bootstrap.BootstrapInstallOptions{
		Registry:       c.deployment.PackageRegistry,
		Arch:           bootstrap.RuntimeArch(),
		ServerVersion:  version,
		SSH:            c.sshConfig,
		Hosts:          []string{node},
		NeedAgent:      false,
		RegistryConfig: c.packageRegistryConfig,
		RemoteTempDir:  c.deployment.TempDir,
	}); err != nil {
		return errors.Wrap(err, "install bootstrap agent from registry")
	}
	if err := deploy.InstallPackageRegistryConfig(
		c.sshConfig, []string{node}, c.packageRegistryConfig, deliveryregistry.AgentConfigPath, c.deployment.TempDir,
	); err != nil {
		return errors.Wrap(err, "install package registry config")
	}
	err := c.sendCerts(node, metadata.AgentID)
	if err != nil {
		return err
	}
	agentConfig, err := c.agentConfig(metadata)
	if err != nil {
		return err
	}
	if err := sshutils.InstallConfig(c.sshConfig, node, "/etc/kubeclipper-agent/kubeclipper-agent.yaml", agentConfig); err != nil {
		return err
	}
	return nil
}

func (c *JoinOptions) enableAgent(node string, metadata options.Metadata) error {
	started := time.Now()
	if err := utils.PrepareService(c.sshConfig, node, "kc-agent", config.KcAgentService, true); err != nil {
		return err
	}
	port, err := metadata.LogPort()
	if err != nil {
		return err
	}
	if err := utils.WaitAgent(c.sshConfig, node, port, c.deployment.KCServerHealthCheckTimeout); err != nil {
		return fmt.Errorf("check journalctl -u kc-agent on %s: %w", node, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return deploy.WaitRegistered(ctx, c.client, node, metadata, started)
}

func (c *JoinOptions) sendCerts(ip, agentID string) error {
	caPath := filepath.Join(options.HomeDIR, options.DefaultPath, options.DefaultCaPath)
	caConfig := certutils.Config{Path: caPath, BaseName: options.Ca, CommonName: options.Ca}
	caCert, caKey, err := certutils.LoadCaCertAndKeyFromDisk(caConfig)
	if err != nil {
		return fmt.Errorf("load KubeClipper CA: %w", err)
	}
	altNames := certutils.AltNames{DNSNames: map[string]string{agentID: agentID}, IPs: map[string]net.IP{}}
	if parsed := net.ParseIP(ip); parsed != nil {
		altNames.IPs[parsed.String()] = parsed
	}
	certConfig := certutils.Config{
		Path: filepath.Join(options.HomeDIR, options.DefaultPath, "pki", "agents", agentID), BaseName: "agent",
		CAName: options.Ca, CommonName: "system:kc-agent:" + agentID, Organization: []string{"system:kc-agents"},
		Year: 100, AltNames: altNames, Usages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
	}
	cert, key, err := certutils.NewCaCertAndKeyFromRoot(certConfig, caCert, caKey)
	if err != nil {
		return err
	}
	if err := certutils.WriteCertAndKey(certConfig.Path, certConfig.BaseName, cert, key); err != nil {
		return err
	}
	destination := filepath.Join(options.DefaultKcAgentConfigPath, options.DefaultAgentPKIPath)
	sources := []string{
		filepath.Join(caPath, options.Ca+".crt"),
		filepath.Join(certConfig.Path, "agent.crt"),
		filepath.Join(certConfig.Path, "agent.key"),
	}
	for _, source := range sources {
		data, err := os.ReadFile(source)
		if err != nil {
			return err
		}
		if err := sshutils.InstallConfig(c.sshConfig, ip, filepath.Join(destination, filepath.Base(source)), string(data)); err != nil {
			return err
		}
	}
	return nil
}
