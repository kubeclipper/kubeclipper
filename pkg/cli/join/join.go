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
	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/pkg/utils/autodetection"
	certutils "github.com/kubeclipper/kubeclipper/pkg/utils/certs"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

const (
	longDescription = `
  Add Server and Agents nodes on kubeclipper platform.

  At least one Server node must be installed before adding an Agents node.`
	joinExample = `
  # Add agent node.
  kcctl join --agent 192.168.10.123

  # Add agent node specify region.
  kcctl join --agent us-west-1:192.168.10.123

  # Add multiple agent nodes.
  kcctl join --agent 192.168.10.123,192.168.10.124

  # Add multiple agent nodes in same region.
  kcctl join --agent us-west-1:192.168.10.123,192.168.10.124

  # Add multiple agent nodes node in different region
  kcctl join --agent us-west-1:1.2.3.4 --agent us-west-2:2.3.4.5

  # add multiple agent nodes which has orderly ip.
  # this will add 10 agent,1.1.1.1, 1.1.1.2, ... 1.1.1.10.
  kcctl join --agent us-west-1:1.1.1.1-1.1.1.10

  # Add multiple agent nodes and config float ip.
  kcctl join --agent 192.168.10.123,192.168.10.124 --float-ip 192.168.10.123:172.20.149.199 --float-ip 192.168.10.124:172.20.149.200

  # Add agent nodes use config file. join config example:
ssh:
  user: root
  password: "0000"
  pkFile: ""
  privateKey: ""
  pkPassword: ""
  port: 22
  connectionTimeout: 1m0s
#	MethodFirst     = "first-found"
#	MethodInterface = "interface="
#	MethodCidr      = "cidr="
#	MethodCanReach  = "can-reach="
ipDetect: first-found
nodeIPDetect: first-found
agents:
  192.168.234.41:
    #region: default
    #floatIP:
    #agentLogPort: 10260
  192.168.234.42:
    #region: default2
    #floatIP:
    #agentLogPort: 10260
  kcctl join --join-config join-config.yaml
  Please read 'kcctl join -h' get more deploy flags`
)

type JoinOptions struct {
	lockPath string
	release  *releasemanifest.Manifest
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
		ipDetect:     autodetection.MethodFirst,
		sshConfig:    sshutils.NewSSH(),
	}
}

func NewCmdJoin(streams options.IOStreams) *cobra.Command {
	o := NewJoinOptions(streams)
	cmd := &cobra.Command{
		Use:                   "join [flags]",
		DisableFlagsInUseLine: true,
		Short:                 "Join kubeclipper agent node",
		Long:                  longDescription,
		Example:               joinExample,
		Args:                  cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			utils.CheckErr(o.Complete())
			utils.CheckErr(o.ValidateArgs(cmd))
			if !o.preCheck() {
				utils.CheckErr(fmt.Errorf("join precheck failed"))
				return
			}
			utils.CheckErr(o.RunJoinFunc())
		},
	}
	o.cliOpts.AddFlags(cmd.Flags())
	ipDetectDescription := fmt.Sprintf("Kc agent node ip detect method. Used to route between nodes. \n%s", options.IPDetectDescription)
	cmd.Flags().StringVar(&o.ipDetect, "ip-detect", o.ipDetect, ipDetectDescription)
	nodeIPDetectDescription := fmt.Sprintf(
		"Kc agent node ip detect method. Used for routing between nodes in the kubernetes cluster. "+
			"If not specified, ip-detect is inherited. \n%s",
		options.IPDetectDescription,
	)
	cmd.Flags().StringVar(&o.nodeIPDetect, "node-ip-detect", o.nodeIPDetect, nodeIPDetectDescription)
	cmd.Flags().StringArrayVar(&o.agents, "agent", o.agents, "join agent node.")
	cmd.Flags().StringArrayVar(&o.floatIPs, "float-ip", o.floatIPs, "Kc agent ip and float ip.")
	cmd.Flags().StringVar(&o.lockPath, "release-lock", "", "Trusted local release-lock.yaml (required for locked offline releases)")
	cmd.Flags().StringVar(&o.packageRegistry, "package-registry", "", "OCI registry for KubeClipper packages. Default is inherited from the deploy config.")
	cmd.Flags().StringVar(&o.packageRegistryFiles.Scheme, "package-registry-scheme", o.packageRegistryFiles.Scheme,
		"Package Registry transport scheme: https or http (default https)")
	cmd.Flags().StringVar(&o.packageRegistryFiles.Username, "package-registry-username", o.packageRegistryFiles.Username,
		"Package Registry username or robot account")
	cmd.Flags().StringVar(&o.packageRegistryFiles.PasswordFile, "package-registry-password-file", o.packageRegistryFiles.PasswordFile,
		"File containing the Package Registry password or token")
	cmd.Flags().StringVar(&o.packageRegistryFiles.CAFile, "package-registry-ca-file", o.packageRegistryFiles.CAFile,
		"PEM CA file used to verify the Package Registry")
	cmd.Flags().BoolVar(&o.packageRegistryFiles.SkipTLSVerify, "package-registry-skip-tls-verify", o.packageRegistryFiles.SkipTLSVerify,
		"Skip Package Registry TLS verification (not recommended)")
	cmd.Flags().StringVar(&o.joinConfigPath, "join-config", "", "path to the join config file to use for join")

	options.AddFlagsToSSH(o.sshConfig, cmd.Flags())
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
		if joinConfig.IPDetect != "" {
			c.ipDetect = joinConfig.IPDetect
		}
		if joinConfig.NodeIPDetect != "" {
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
			c.sshConfig = joinConfig.SSHConfig
		}
	} else {
		if c.parseAgent, err = deploy.BuildAgent(c.agents, c.floatIPs, c.deployConfig.DefaultRegion); err != nil {
			return err
		}
	}

	// config Complete
	if err = c.cliOpts.Complete(); err != nil {
		return err
	}
	c.client, err = kc.FromConfig(c.cliOpts.ToRawConfig())
	if err != nil {
		return err
	}
	// deploy config Complete
	c.deployConfig, err = deploy.GetDeployConfig(context.Background(), c.client, true)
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
	// overwrite by specify
	if c.ipDetect != "" {
		c.deployConfig.IPDetect = c.ipDetect
	}
	if c.nodeIPDetect == "" {
		logger.Infof("node-ip-detect inherits from ip-detect: %s", c.ipDetect)
	} else {
		c.deployConfig.NodeIPDetect = c.nodeIPDetect
	}
	// When joining agent nodes, the corresponding pk-file or password is not saved,
	// which causes operational complexity but avoids problems caused by different pk-file or password
	// between nodes
	if c.sshConfig != nil {
		if c.sshConfig.Port == 0 {
			c.sshConfig.Port = sshutils.NewSSH().Port
		}
		if c.sshConfig.User == "" {
			c.sshConfig.User = sshutils.NewSSH().User
		}
	} else {
		c.sshConfig = c.deployConfig.SSHConfig
	}
	return nil
}

func (c *JoinOptions) preCheck() bool {
	if !sudo.PreCheck("sudo", c.sshConfig, c.IOStreams, append(c.parseAgent.ListIP(), c.deployConfig.ServerIPs...)) {
		return false
	}
	// check if the node is already added
	for _, agent := range c.parseAgent.ListIP() {
		if !c.preCheckKcAgent(agent) {
			return false
		}
		// kc-agent aborts startup when it cannot bind the task log port, so
		// verify it is free before installing the node.
		logPort, err := c.parseAgent[agent].LogPort()
		if err != nil {
			logger.Errorf("check node %s failed: %s", agent, err.Error())
			return false
		}
		if err := deploy.PrecheckPortFunc(logPort, "kc-agent-log")(c.sshConfig, agent); err != nil {
			logger.Errorf("check node %s failed: %s", agent, err.Error())
			return false
		}
	}
	return sudo.MultiNIC("ipDetect", c.sshConfig, c.IOStreams, c.parseAgent.ListIP(), c.ipDetect)
}

func (c *JoinOptions) ValidateArgs(cmd *cobra.Command) error {
	if c.sshConfig.PkFile == "" && c.sshConfig.Password == "" {
		return utils.UsageErrorf(cmd, "one of pkfile or password must be specified, please config it in %s", c.deployConfig.Config)
	}
	if c.ipDetect != "" && !autodetection.CheckMethod(c.ipDetect) {
		return utils.UsageErrorf(cmd, "invalid ip detect method, support [first-found,interface=xxx,cidr=xxx] now")
	}
	if c.nodeIPDetect != "" && !autodetection.CheckMethod(c.nodeIPDetect) {
		return utils.UsageErrorf(cmd, "invalid node ip detect method, support [first-found,interface=xxx,cidr=xxx] now")
	}
	if len(c.parseAgent) == 0 {
		return utils.UsageErrorf(cmd, "must specified at least one agent node")
	}
	if len(c.deployConfig.ServerIPs) == 0 {
		logger.Error("join an agent node requires specifying at least one server node")
		logger.Info("example: kcctl join --agent 172.10.10.20 --server 172.10.10.10")
		return utils.UsageErrorf(cmd, "join an agent node requires specifying at least one server node")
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
	if err := c.runJoinServerNode(); err != nil {
		return fmt.Errorf("join server node failed: %s", err.Error())
	}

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
	c.release, err = releasemanifest.BootstrapManifest(context.Background(), serverVersion.GitVersion, c.deployConfig.PackageRegistry, c.lockPath)
	if err != nil {
		return err
	}
	for ip := range c.parseAgent {
		metadata := c.parseAgent[ip]
		metadata.AgentID = uuid.New().String()
		c.parseAgent[ip] = metadata
		if err := c.agentNodeFiles(ip, metadata, serverVersion.GitVersion); err != nil {
			return err
		}
		if err := c.enableAgent(ip, metadata); err != nil {
			return err
		}
	}
	if err := deploy.UpdateDeployConfig(context.Background(), c.client, c.deployConfig, true); err != nil {
		logger.Warn("agent joined, but updating deploy-config failed: ", err)
	}
	logger.Info("agent node join completed. show command: 'kcctl get node'")
	return nil
}

func (c *JoinOptions) preCheckKcAgent(ip string) bool {
	// check if the node is already in deploy config
	if c.deployConfig.Agents.Exists(ip) {
		logger.Errorf("node %s is already deployed", ip)
		return false
	}
	// check if kc-agent is running
	ret, err := sshutils.SSHCmdWithSudo(c.sshConfig, ip, "systemctl --all --type service | grep kc-agent | wc -l")
	logger.V(2).Info(ret.String())
	if err != nil {
		logger.Errorf("check node %s failed: %s", ip, err.Error())
		return false
	}
	if ret.StdoutToString("") != "0" {
		logger.Errorf("kc-agent service exist on %s, please clean old environment", ip)
		return false
	}
	return true
}

func (c *JoinOptions) agentNodeFiles(node string, metadata options.Metadata, version string) error {
	if err := bootstrap.InstallBootstrapAssetsFromRegistry(context.Background(), bootstrap.BootstrapInstallOptions{
		Release:        c.release,
		Registry:       c.deployConfig.PackageRegistry,
		Arch:           bootstrap.RuntimeArch(),
		Version:        version,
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
	agentConfig, err := c.deployConfig.GetKcAgentConfigTemplateContent(metadata)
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

func (c *JoinOptions) runJoinServerNode() error {
	for _, node := range c.deployConfig.ServerIPs {
		if err := c.checkServerNode(node); err != nil {
			return err
		}
	}
	return nil
}

func (c *JoinOptions) checkServerNode(node string) error {
	// TODO: implement server node pre-check validation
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
