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
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/pkg/errors"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v2"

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
	longDescription = `Add one or more agents to an existing KubeClipper platform over SSH.
` + options.AgentNetworkHelp + `
Both rules inherit the saved platform settings from the deploy-config ConfigMap.
If unset there, the agent uses first-found and Kubernetes follows the agent.
Overrides apply only to this join. Flags take precedence over --join-config.`
	joinExample = `  # Add two agents using the saved network and SSH settings
  kcctl join --agent 192.168.10.123,192.168.10.124

  # Use a private key and assign a region
  kcctl join --agent us-west-1:192.168.10.123 --ssh-key-file ~/.ssh/id_rsa

  # Report a management IP and use a separate network for Kubernetes
  kcctl join --agent 192.168.10.124 --ip-detect 'interface=^ens160$' --node-ip-detect 'cidr=10.20.0.0/16'

  # Add agents from a file with per-node settings
  kcctl join --join-config join-config.yaml`
)

type JoinOptions struct {
	options.IOStreams
	deployConfig *options.DeployConfig
	cliOpts      *options.CliOptions
	client       *kc.Client

	agents       []string // user input agents,maybe with region,need to parse.
	floatIPs     []string // format: ip:floatIP,e.g. 192.168.10.11:172.20.149.199
	ipDetect     string
	nodeIPDetect string
	parseAgent   options.Agents

	sshConfig *sshutils.SSH
	sshFlags  options.SSHFlags
	targets   map[string]*sshutils.SSH

	joinConfigPath string

	packageRegistry       string
	packageRegistryFiles  deliveryregistry.FileOptions
	packageRegistryConfig *deliveryregistry.Config
}

type JoinConfig struct {
	Agents                       options.Agents `json:"agents,omitempty"          yaml:"agents,omitempty"`
	IPDetect                     string         `json:"ipDetect,omitempty"        yaml:"ipDetect,omitempty"`
	NodeIPDetect                 string         `json:"nodeIPDetect,omitempty"    yaml:"nodeIPDetect,omitempty"`
	PackageRegistry              string         `json:"packageRegistry,omitempty" yaml:"packageRegistry,omitempty"`
	PackageRegistryScheme        string         `json:"packageRegistryScheme,omitempty" yaml:"packageRegistryScheme,omitempty"`
	PackageRegistryUsername      string         `json:"packageRegistryUsername,omitempty" yaml:"packageRegistryUsername,omitempty"`
	PackageRegistryPasswordFile  string         `json:"packageRegistryPasswordFile,omitempty" yaml:"packageRegistryPasswordFile,omitempty"`
	PackageRegistryCAFile        string         `json:"packageRegistryCAFile,omitempty" yaml:"packageRegistryCAFile,omitempty"`
	PackageRegistrySkipTLSVerify bool           `json:"packageRegistrySkipTLSVerify,omitempty" yaml:"packageRegistrySkipTLSVerify,omitempty"`
	SSHConfig                    *sshutils.SSH  `json:"ssh,omitempty"             yaml:"ssh,omitempty"`
}

func NewJoinOptions(streams options.IOStreams) *JoinOptions {
	return &JoinOptions{
		cliOpts:      options.NewCliOptions(),
		IOStreams:    streams,
		deployConfig: options.NewDeployOptions(),
		sshConfig:    sshutils.NewSSH(),
	}
}

func NewCmdJoin(streams options.IOStreams) *cobra.Command {
	o := NewJoinOptions(streams)
	cmd := &cobra.Command{
		Use:                   "join (--agent IP[,IP...] | --join-config FILE) [flags]",
		DisableFlagsInUseLine: true,
		Short:                 "Add agents to an existing platform",
		Long:                  longDescription,
		Example:               joinExample,
		Args:                  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := o.Complete(); err != nil {
				return err
			}
			if err := o.ValidateArgs(cmd); err != nil {
				return err
			}
			if err := o.preCheck(); err != nil {
				return err
			}
			return o.RunJoinFunc()
		},
	}
	o.cliOpts.AddFlags(cmd.Flags())
	options.AddAgentFlags(cmd.Flags(), &o.agents, &o.floatIPs, &o.ipDetect, &o.nodeIPDetect)
	cmd.Flags().StringVar(&o.packageRegistry, "package-registry", "", "OCI package registry (inherits the deployment setting)")
	options.AddPackageRegistryFlags(cmd.Flags(), &o.packageRegistryFiles)
	cmd.Flags().StringVar(&o.joinConfigPath, "join-config", "", "YAML file defining agents and their node settings")

	o.sshFlags.AddFlags(cmd.Flags())
	return cmd
}

func readJoinConfig(path string) (*JoinConfig, error) {
	joinConfig := &JoinConfig{}
	fData, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	err = yaml.Unmarshal(fData, joinConfig)
	return joinConfig, err
}

func (c *JoinOptions) Complete() error {
	var err error
	var joinSSH *sshutils.SSH
	if c.joinConfigPath != "" {
		joinConfig, err := readJoinConfig(c.joinConfigPath)
		if err != nil {
			return err
		}
		if len(joinConfig.Agents) == 0 {
			return fmt.Errorf("join-config must specify at least one agent node")
		}
		if joinConfig.Agents != nil {
			c.parseAgent = joinConfig.Agents
		}
		if c.ipDetect == "" {
			c.ipDetect = joinConfig.IPDetect
		}
		if c.nodeIPDetect == "" {
			c.nodeIPDetect = joinConfig.NodeIPDetect
		}
		if joinConfig.PackageRegistry != "" {
			c.packageRegistry = joinConfig.PackageRegistry
		}
		c.packageRegistryFiles = deliveryregistry.FileOptions{
			Scheme:        joinConfig.PackageRegistryScheme,
			Username:      joinConfig.PackageRegistryUsername,
			PasswordFile:  joinConfig.PackageRegistryPasswordFile,
			CAFile:        joinConfig.PackageRegistryCAFile,
			SkipTLSVerify: joinConfig.PackageRegistrySkipTLSVerify,
		}
		if joinConfig.SSHConfig != nil {
			joinSSH = joinConfig.SSHConfig
		}
	} else {
		if c.parseAgent, err = deploy.BuildAgent(c.agents, c.floatIPs, c.deployConfig.DefaultRegion); err != nil {
			return err
		}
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
	// deploy config Complete
	c.deployConfig, err = deploy.GetDeployConfig(context.Background(), c.client, false)
	if err != nil {
		return errors.WithMessage(err, "get online deploy-config failed")
	}
	if strings.TrimSpace(c.deployConfig.TempDir) == "" {
		c.deployConfig.TempDir = config.DefaultPkgPath
	}
	if c.packageRegistry != "" {
		c.deployConfig.PackageRegistry = c.packageRegistry
	}
	if c.deployConfig.PackageRegistry != "" {
		if c.packageRegistryFiles.Specified() {
			c.packageRegistryConfig, err = c.packageRegistryFiles.Resolve(c.deployConfig.PackageRegistry)
		} else {
			c.packageRegistryConfig, err = deliveryregistry.Resolve(c.deployConfig.PackageRegistry)
		}
		if err != nil {
			return err
		}
	}
	if networkErr := c.resolveNetwork(); networkErr != nil {
		return networkErr
	}
	return c.resolveAccess(joinSSH)
}

func (c *JoinOptions) resolveNetwork() error {
	if c.ipDetect == "" {
		c.ipDetect = c.deployConfig.IPDetect
	}
	if c.ipDetect == "" {
		c.ipDetect = autodetection.MethodFirst
	}
	if c.nodeIPDetect == "" {
		c.nodeIPDetect = c.deployConfig.NodeIPDetect
	}
	if c.nodeIPDetect == "" {
		c.nodeIPDetect = c.ipDetect
	}
	return autodetection.ValidateAgentMethods(c.ipDetect, c.nodeIPDetect)
}

// Render join overrides on a copy. UpdateDeployConfig persists the original defaults.
func (c *JoinOptions) agentConfig(metadata options.Metadata) (string, error) {
	cfg := *c.deployConfig
	cfg.IPDetect, cfg.NodeIPDetect = c.ipDetect, c.nodeIPDetect
	return cfg.GetKcAgentConfigTemplateContent(metadata)
}

func (c *JoinOptions) resolveAccess(joinSSH *sshutils.SSH) error {
	targets, err := c.sshFlags.Targets(c.parseAgent.ListIP(), joinSSH, false)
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
		if c.deployConfig.Agents.Exists(host) {
			return fmt.Errorf("agent %s already deployed", host)
		}
		if !c.sshConfig.ForHost(host).HasCredentials() {
			return utils.UsageErrorf(cmd, "joining %s requires SSH credentials: use --ssh-key-file or --ssh-password", host)
		}
		if strings.TrimSpace(host) == "" {
			return fmt.Errorf("empty agent address")
		}
	}
	if len(c.parseAgent) == 0 {
		return utils.UsageErrorf(cmd, "specify at least one agent with --agent or --join-config")
	}
	if len(c.deployConfig.ServerIPs) == 0 {
		return utils.UsageErrorf(cmd, "no server found in the deployment configuration")
	}
	if c.deployConfig.PackageRegistry == "" {
		return utils.UsageErrorf(cmd, "join an agent node requires packageRegistry in deploy-config")
	}
	return nil
}

func (c *JoinOptions) RunJoinFunc() error {
	return c.RunJoinNode()
}

func (c *JoinOptions) RunJoinNode() error {
	if err := c.runJoinAgentNode(); err != nil {
		return fmt.Errorf("join agent node failed: %s", err.Error())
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
		metadata := c.parseAgent[ip]
		metadata.AgentID = uuid.New().String()

		c.parseAgent[ip] = metadata
		if err := c.agentNodeFiles(ip, metadata, serverVersion.GitVersion); err != nil {
			return err
		}
		if err := c.enableAgent(ip, metadata); err != nil {
			return err
		}
		// Keep access information for successful nodes even if a later join fails.
		saveErr := options.SaveSSH([]string{ip}, c.targets)
		if err := deploy.UpdateDeployConfig(context.Background(), c.client, c.deployConfig, true); err != nil {
			if saveErr != nil {
				return fmt.Errorf("agent %s joined, but saving local SSH configuration failed: %w, updating deploy-config failed: %w", ip, saveErr, err)
			}
			return fmt.Errorf("agent %s joined, but updating deploy-config failed: %w", ip, err)
		}
		if saveErr != nil {
			return fmt.Errorf("agent %s joined, but saving local SSH configuration failed: %w", ip, saveErr)
		}
	}
	logger.Info("agent node join completed. show command: 'kcctl get node'")
	return nil
}

func (c *JoinOptions) agentNodeFiles(node string, metadata options.Metadata, version string) error {
	if err := bootstrap.InstallBootstrapAssetsFromRegistry(context.Background(), bootstrap.BootstrapInstallOptions{
		Registry:       c.deployConfig.PackageRegistry,
		Arch:           bootstrap.RuntimeArch(),
		ServerVersion:  version,
		SSH:            c.sshConfig,
		Hosts:          []string{node},
		NeedAgent:      false,
		RegistryConfig: c.packageRegistryConfig,
		RemoteTempDir:  c.deployConfig.TempDir,
	}); err != nil {
		return errors.Wrap(err, "install bootstrap agent from registry")
	}
	if err := deploy.InstallPackageRegistryConfig(
		c.sshConfig, []string{node}, c.packageRegistryConfig, deliveryregistry.AgentConfigPath, c.deployConfig.TempDir,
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
	if err := utils.PrepareService(c.sshConfig, node, "kc-agent", config.KcAgentService, true); err != nil {
		return err
	}
	port, err := metadata.LogPort()
	if err != nil {
		return err
	}
	if err := utils.WaitAgent(c.sshConfig, node, port, c.deployConfig.KCServerHealthCheckTimeout); err != nil {
		return fmt.Errorf("check journalctl -u kc-agent on %s: %w", node, err)
	}
	// add deploy-config
	if c.deployConfig.Agents == nil {
		c.deployConfig.Agents = make(options.Agents)
	}
	c.deployConfig.Agents.Add(node, metadata)
	return nil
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
