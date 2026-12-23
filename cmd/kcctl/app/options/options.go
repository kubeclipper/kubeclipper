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

package options

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/spf13/pflag"
	"gopkg.in/yaml.v2"
	"k8s.io/client-go/util/homedir"

	"github.com/kubeclipper/kubeclipper/pkg/auditing/option"
	_ "github.com/kubeclipper/kubeclipper/pkg/authentication/identityprovider/oidc"
	"github.com/kubeclipper/kubeclipper/pkg/authentication/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/config"
	"github.com/kubeclipper/kubeclipper/pkg/constatns"
	"github.com/kubeclipper/kubeclipper/pkg/utils/autodetection"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

var (
	HomeDIR = homedir.HomeDir()
)

const (
	DefaultPath                = ".kc"
	DefaultConfig              = "config"
	DefaultCaPath              = "pki"
	DefaultKcctlPKIPath        = "pki/kcctl"
	DefaultEtcdPKIPath         = "pki/etcd"
	DefaultKCPKIPath           = "pki/kc"
	DefaultAgentPKIPath        = "pki/agent"
	DefaultKcServerConfigPath  = "/etc/kubeclipper-server"
	DefaultKcAgentConfigPath   = "/etc/kubeclipper-agent"
	DefaultKcConsoleConfigPath = "/etc/kc-console"
	configDirMode              = 0700

	DefaultRegion = "default"

	// EtcdCa          = "etcd-ca"   //ca
	Ca              = "ca"
	EtcdPeer        = "etcd-peer" // peer
	EtcdServer      = "etcd"      // server
	EtcdKcClient    = "kc-server-etcd-client"
	EtcdHealthCheck = "kube-etcd-healthcheck-client" // healthcheck-client
	KCServer        = "kc-server"
	KCServerAltName = "server.kubeclipper.io"

	AdminKcctlCert = "admin"
)

var AssumeYes bool

var (
	DefaultSSHPath    = filepath.Join(HomeDIR, DefaultPath, "ssh.yaml")
	DefaultConfigPath = filepath.Join(HomeDIR, DefaultPath, DefaultConfig)
)

const (
	ResourceNode      = "node"
	ResourceCluster   = "cluster"
	ResourceUser      = "user"
	ResourceRegistry  = "registry"
	ResourceRole      = "role"
	ResourceConfigMap = "configmap"
	ResourceOperation = "operation"
	UpgradeKcctl      = "kcctl"
	UpgradeAgent      = "agent"
	UpgradeServer     = "server"
	UpgradeConsole    = "console"
	UpgradeAll        = "all"
)

type IOStreams struct {
	// In think, os.Stdin
	In io.Reader
	// Out think, os.Stdout
	Out io.Writer
	// ErrOut think, os.Stderr
	ErrOut io.Writer
}

type CliOptions struct {
	Config string
	cfg    *config.Config
}

func NewCliOptions() *CliOptions {
	return &CliOptions{
		Config: DefaultConfigPath,
		cfg:    config.New(),
	}
}

func (c *CliOptions) AddFlags(flags *pflag.FlagSet) {
	flags.StringVar(&c.Config, "config", c.Config, "Path to the kcctl client configuration")
}

func (c *CliOptions) ToRawConfig() config.Config {
	if c.cfg == nil {
		return config.Config{}
	}
	return *c.cfg
}

func (c *CliOptions) Complete() error {
	var err error
	c.cfg, err = config.TryLoadFromFile(c.Config)
	if os.IsNotExist(err) {
		return fmt.Errorf("API configuration %s not found. Run kcctl login or specify --config", c.Config)
	}
	return err
}

type Etcd struct {
	ClientPort  int    `json:"clientPort" yaml:"clientPort,omitempty"`
	PeerPort    int    `json:"peerPort" yaml:"peerPort,omitempty"`
	MetricsPort int    `json:"metricsPort" yaml:"metricsPort,omitempty"`
	DataDir     string `json:"dataDir" yaml:"dataDir,omitempty"`
}

type OpLog struct {
	Dir       string `json:"dir" yaml:"dir,omitempty"`
	Threshold int    `json:"threshold" yaml:"threshold,omitempty"`
}

type Agents map[string]Metadata // key:ip

func (a Agents) ListIP() []string {
	list := make([]string, 0, len(a))
	for ip := range a {
		list = append(list, ip)
	}
	return list
}

func (a Agents) Exists(ip string) bool {
	_, ok := a[ip]
	return ok
}

func (a Agents) ExistsByID(id string) bool {
	return a.IPForID(id) != ""
}

func (a Agents) IPForID(id string) string {
	if id != "" {
		for host, m := range a {
			if m.AgentID == id {
				return host
			}
		}
	}
	return ""
}

type Metadata struct {
	AgentID      string `json:"agentID" yaml:"agentID,omitempty"`
	Region       string `json:"region" yaml:"region,omitempty"`
	FloatIP      string `json:"floatIP" yaml:"floatIP,omitempty"`
	AgentLogPort int    `json:"agentLogPort" yaml:"agentLogPort,omitempty"`
}

func (m Metadata) LogPort() (int, error) {
	if m.AgentLogPort == 0 {
		return constatns.DefaultAgentLogPort, nil
	}
	if m.AgentLogPort < 1 || m.AgentLogPort > 65535 {
		return 0, fmt.Errorf("agent log port %d must be between 1 and 65535", m.AgentLogPort)
	}
	return m.AgentLogPort, nil
}

type Deployment struct {
	ServerIDs                  map[string]string              `json:"-" yaml:"serverIDs,omitempty"`
	APIEndpoints               []string                       `json:"-" yaml:"-"`
	CalicoIPDetect             string                         `json:"calicoIPDetect,omitempty" yaml:"calicoIPDetect,omitempty"`
	SSHConfig                  *sshutils.SSH                  `json:"-" yaml:"ssh,omitempty"`
	EtcdConfig                 *Etcd                          `json:"etcd" yaml:"etcd,omitempty"`
	ServerIPs                  []string                       `json:"serverIPs" yaml:"serverIPs,omitempty"`
	Agents                     Agents                         `json:"agents" yaml:"agents,omitempty"`
	IPDetect                   string                         `json:"ipDetect" yaml:"ipDetect,omitempty"`
	NodeIPDetect               string                         `json:"nodeIPDetect" yaml:"nodeIPDetect,omitempty"`
	Debug                      bool                           `json:"debug" yaml:"debug,omitempty"`
	DefaultRegion              string                         `json:"defaultRegion" yaml:"defaultRegion,omitempty"`
	PackageRegistry            string                         `json:"packageRegistry" yaml:"packageRegistry,omitempty"`
	ServerPort                 int                            `json:"serverPort" yaml:"serverPort,omitempty"`
	TLS                        bool                           `json:"tls" yaml:"tls,omitempty"`
	TempDir                    string                         `json:"tempDir" yaml:"tempDir,omitempty"`
	ConsolePort                int                            `json:"consolePort" yaml:"consolePort,omitempty"`
	AuditOpts                  *option.AuditOptions           `json:"audit" yaml:"audit,omitempty"`
	OpLog                      *OpLog                         `json:"opLog" yaml:"opLog,omitempty"`
	AuthenticationOpts         *options.AuthenticationOptions `json:"authentication" yaml:"authentication,omitempty"`
	EtcdHealthCheckTimeout     time.Duration                  `json:"etcdHealthCheckTimeout" yaml:"etcdHealthCheckTimeout,omitempty"`
	KCServerHealthCheckTimeout time.Duration                  `json:"kcServerHealthCheckTimeout" yaml:"kcServerHealthCheckTimeout,omitempty"`
}

func NewDeployOptions() *Deployment {
	return &Deployment{
		IPDetect:  autodetection.MethodFirst,
		SSHConfig: sshutils.NewSSH(),
		EtcdConfig: &Etcd{
			ClientPort:  12379,
			PeerPort:    12380,
			MetricsPort: 12381,
			DataDir:     "/var/lib/kc-etcd",
		},
		Debug:         false,
		DefaultRegion: "default",
		ServerPort:    8080,
		TLS:           true,
		TempDir:       config.DefaultPkgPath,
		AuditOpts:     option.NewAuditOptions(),
		ConsolePort:   80,
		OpLog: &OpLog{
			Dir:       "/var/log/kc-agent",
			Threshold: 1048576,
		},
		AuthenticationOpts:         options.NewAuthenticateOptions(),
		Agents:                     make(Agents),
		EtcdHealthCheckTimeout:     2 * time.Minute,
		KCServerHealthCheckTimeout: time.Second * 30,
	}
}

func writePrivateYAML(path string, value any) error {
	b, err := yaml.Marshal(value)
	if err != nil {
		return fmt.Errorf("dump config failed due to %s", err.Error())
	}
	dir := filepath.Dir(path)
	if err = os.MkdirAll(dir, configDirMode); err != nil {
		return fmt.Errorf("create config directory %s: %w", dir, err)
	}
	file, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*")
	if err != nil {
		return fmt.Errorf("create temporary file for %s: %w", path, err)
	}
	defer os.Remove(file.Name())

	_, writeErr := file.Write(b)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return fmt.Errorf("write config %s: %w", path, err)
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return fmt.Errorf("replace config %s: %w", path, err)
	}
	return nil
}

func (c *Deployment) AddFlags(flags *pflag.FlagSet) {
	flags.BoolVar(&c.Debug, "debug", c.Debug, "Enable debug logging for KubeClipper services")
	flags.StringVarP(&c.DefaultRegion, "region", "r", c.DefaultRegion, "Default region for agents without a REGION: prefix")
	flags.BoolVar(&c.TLS, "tls", c.TLS, "Use TLS for the KubeClipper API (required)")
	flags.IntVar(&c.ServerPort, "server-port", c.ServerPort, "KubeClipper API port")
	flags.StringVar(&c.TempDir, "temp-dir", c.TempDir, "Temporary directory used for deployment files (absolute path)")
	flags.StringSliceVar(&c.ServerIPs, "server", c.ServerIPs, "Server IPv4 addresses, comma-separated. Use 1, 3 or 5 for most deployments")
	flags.IntVar(&c.EtcdConfig.ClientPort, "etcd-port", c.EtcdConfig.ClientPort, "etcd client port")
	flags.IntVar(&c.EtcdConfig.PeerPort, "etcd-peer-port", c.EtcdConfig.PeerPort, "etcd peer port")
	flags.IntVar(&c.EtcdConfig.MetricsPort, "etcd-metric-port", c.EtcdConfig.MetricsPort, "etcd metrics port")
	flags.StringVar(&c.EtcdConfig.DataDir, "etcd-data-dir", c.EtcdConfig.DataDir, "Absolute path to the etcd data directory")
	flags.IntVar(&c.ConsolePort, "console-port", c.ConsolePort, "Web console port")
	flags.StringVar(&c.OpLog.Dir, "oplog-dir", c.OpLog.Dir, "Agent operation log directory")
	flags.IntVar(&c.OpLog.Threshold, "oplog-threshold", c.OpLog.Threshold, "Maximum bytes returned per operation log read")
	flags.DurationVar(&c.EtcdHealthCheckTimeout, "etcd-health-check-timeout", c.EtcdHealthCheckTimeout,
		"Time to wait for all etcd members to become ready")
	flags.DurationVar(&c.KCServerHealthCheckTimeout, "kc-server-health-check-timeout", c.KCServerHealthCheckTimeout,
		"Time to wait for the KubeClipper API to become ready")
}

const (
	sshUserFlag      = "ssh-user"
	sshPasswordFlag  = "ssh-password"
	sshKeyFileFlag   = "ssh-key-file"
	sshKeyUnlockFlag = "ssh-key-passphrase"
)

func AddFlagsToSSH(ssh *sshutils.SSH, flags *pflag.FlagSet) {
	FlagAliases(flags, map[string]string{
		"user": sshUserFlag, "passwd": sshPasswordFlag, "pk-file": sshKeyFileFlag, "pk-passwd": sshKeyUnlockFlag,
	})
	flags.StringVarP(&ssh.User, sshUserFlag, "u", ssh.User, "SSH login username")
	flags.StringVar(&ssh.SudoPasswordFile, "sudo-password-file", "",
		"File containing the sudo password (defaults to the SSH password)")
	flags.StringVar(&ssh.Password, sshPasswordFlag, ssh.Password, "SSH login password")
	flags.IntVar(&ssh.Port, "ssh-port", defaultSSHPort, "SSH port")
	flags.StringVar(&ssh.PkFile, sshKeyFileFlag, ssh.PkFile, "Path to the SSH private key")
	flags.StringVar(&ssh.PkPassword, sshKeyUnlockFlag, ssh.PkPassword, "Passphrase for the SSH private key")
}

func (c *Deployment) GetKcServerConfigTemplateContent(ip string) (string, error) {
	tmpl, err := template.New("text").Parse(config.KcServerConfigTmpl)
	if err != nil {
		return "", fmt.Errorf("template parse failed: %s", err.Error())
	}
	oauthOptions, err := yaml.Marshal(c.AuthenticationOpts.OAuthOptions)
	if err != nil {
		return "", fmt.Errorf("marshal OAuth options: %w", err)
	}
	oauthOptionsYAML := strings.TrimSuffix(string(oauthOptions), "\n")
	oauthOptionsYAML = "    " + strings.ReplaceAll(oauthOptionsYAML, "\n", "\n    ")
	// Prefer the local member but allow the server to survive a local etcd outage.
	etcdEndpoints := []string{net.JoinHostPort(ip, strconv.Itoa(c.EtcdConfig.ClientPort))}
	for _, host := range c.ServerIPs {
		if host != ip {
			etcdEndpoints = append(etcdEndpoints, net.JoinHostPort(host, strconv.Itoa(c.EtcdConfig.ClientPort)))
		}
	}
	var data = make(map[string]interface{})
	data["ServerID"] = c.ServerIDs[ip]
	data["ServerAddress"] = ip
	data["ServerPort"] = c.ServerPort
	if c.TLS {
		data["TLS"] = true
		data["TLSCertFile"] = filepath.Join(DefaultKcServerConfigPath, DefaultKCPKIPath, fmt.Sprintf("%s.crt", KCServer))
		data["TLSPrivateKey"] = filepath.Join(DefaultKcServerConfigPath, DefaultKCPKIPath, fmt.Sprintf("%s.key", KCServer))
		data["CACertFile"] = filepath.Join(DefaultKcServerConfigPath, DefaultCaPath, "ca.crt")
	}
	data["JwtSecret"] = c.AuthenticationOpts.JwtSecret
	data["InitialPassword"] = c.AuthenticationOpts.InitialPassword
	data["OAuthOptions"] = oauthOptionsYAML
	data["RetentionPeriod"] = c.AuditOpts.RetentionPeriod
	data["MaximumEntries"] = c.AuditOpts.MaximumEntries
	data["AuditLevel"] = c.AuditOpts.AuditLevel
	data["AuthenticateRateLimiterMaxTries"] = c.AuthenticationOpts.AuthenticateRateLimiterMaxTries
	data["AuthenticateRateLimiterDuration"] = c.AuthenticationOpts.AuthenticateRateLimiterDuration
	data["LoginHistoryMaximumEntries"] = c.AuthenticationOpts.LoginHistoryMaximumEntries
	data["LoginHistoryRetentionPeriod"] = c.AuthenticationOpts.LoginHistoryRetentionPeriod
	if c.Debug {
		data["LogLevel"] = "debug"
	} else {
		data["LogLevel"] = "info"
	}
	data["EtcdEndpoints"] = etcdEndpoints
	data["EtcdCaPath"] = filepath.Join(DefaultKcServerConfigPath, DefaultCaPath, fmt.Sprintf("%s.crt", Ca))
	data["EtcdCertPath"] = filepath.Join(DefaultKcServerConfigPath, DefaultEtcdPKIPath, fmt.Sprintf("%s.crt", EtcdKcClient))
	data["EtcdKeyPath"] = filepath.Join(DefaultKcServerConfigPath, DefaultEtcdPKIPath, fmt.Sprintf("%s.key", EtcdKcClient))

	var buffer bytes.Buffer
	if err := tmpl.Execute(&buffer, data); err != nil {
		return "", fmt.Errorf("template execute failed: %s", err.Error())
	}
	return buffer.String(), nil
}

func (c *Deployment) GetKcAgentConfigTemplateContent(metadata Metadata) (string, error) {
	tmpl, err := template.New("text").Parse(config.KcAgentConfigTmpl)
	if err != nil {
		return "", fmt.Errorf("template parse failed: %s", err.Error())
	}
	var data = make(map[string]interface{})
	data["AgentID"] = metadata.AgentID
	data["Region"] = metadata.Region
	data["FloatIP"] = metadata.FloatIP
	logPort, err := metadata.LogPort()
	if err != nil {
		return "", err
	}
	data["AgentLogPort"] = logPort
	data["IPDetect"] = c.IPDetect
	data["NodeIPDetect"] = c.NodeIPDetect
	if c.NodeIPDetect == "" {
		data["NodeIPDetect"] = c.IPDetect
	}
	endpoints := c.APIEndpoints
	if len(endpoints) == 0 {
		for _, ip := range c.ServerIPs {
			endpoints = append(endpoints, fmt.Sprintf("https://%s:%d", ip, c.ServerPort))
		}
	}
	if len(endpoints) == 0 {
		return "", fmt.Errorf("no server endpoint available")
	}
	data["APIServerEndpoint"] = endpoints[0]
	data["APIServerEndpoints"] = endpoints
	data["APIServerCAFile"] = filepath.Join(DefaultKcAgentConfigPath, DefaultAgentPKIPath, "ca.crt")
	data["AgentCertFile"] = filepath.Join(DefaultKcAgentConfigPath, DefaultAgentPKIPath, "agent.crt")
	data["AgentKeyFile"] = filepath.Join(DefaultKcAgentConfigPath, DefaultAgentPKIPath, "agent.key")
	if c.Debug {
		data["LogLevel"] = "debug"
	} else {
		data["LogLevel"] = "info"
	}
	data["OpLogDir"] = c.OpLog.Dir
	data["OpLogThreshold"] = c.OpLog.Threshold
	var buffer bytes.Buffer
	if err = tmpl.Execute(&buffer, data); err != nil {
		return "", fmt.Errorf("template execute failed: %s", err.Error())
	}
	return buffer.String(), nil
}
