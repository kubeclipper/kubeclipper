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
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/homedir"

	"github.com/kubeclipper/kubeclipper/pkg/auditing/option"
	_ "github.com/kubeclipper/kubeclipper/pkg/authentication/identityprovider/oidc"
	"github.com/kubeclipper/kubeclipper/pkg/authentication/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/config"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	"github.com/kubeclipper/kubeclipper/pkg/constatns"
	"github.com/kubeclipper/kubeclipper/pkg/utils/autodetection"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sliceutil"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

var (
	HomeDIR = homedir.HomeDir()
)

const (
	Contact = `
 _   __      _          _____ _ _
| | / /     | |        /  __ \ (_)
| |/ / _   _| |__   ___| /  \/ |_ _ __  _ __   ___ _ __
|    \| | | | '_ \ / _ \ |   | | | '_ \| '_ \ / _ \ '__|
| |\  \ |_| | |_) |  __/ \__/\ | | |_) | |_) |  __/ |
\_| \_/\__,_|_.__/ \___|\____/_|_| .__/| .__/ \___|_|
                                 | |   | |
                                 |_|   |_|
        repository: github.com/kubeclipper`
)

const (
	DefaultPath                = ".kc"
	DefaultDeployConfig        = "deploy-config.yaml"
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

const IPDetectDescription = `
To eliminate node specific IP address configuration,the KubeClipper can be configuredto autodetect these IP addresses.
In many systems, there might be multiple physical interfaces on a host, or possibly multiple IP addresses configured 
on a physical interface.In these cases, there are multiple addresses to choose from and soautodetection of the correct 
address can be tricky.

The IP autodetection methods are provided to improve the selection of thecorrect address, by limiting the selection 
based on suitable criteria for your deployment.

The following sections describe the available IP autodetection methods.

1. first-found
The first-found option enumerates all interface IP addresses and returns the first valid IP address (based on IP version
and type of address) on the first valid interface. 
Certain known “local” interfaces are omitted, such as the docker bridge.The order that both the interfaces and the IP 
addresses are listed is system dependent.

This is the default detection method. 
However, since this method only makes a very simplified guess,it is recommended to either configure the node with a 
specific IP address,or to use one of the other detection methods.

2. interface=INTERFACE-REGEX
The interface method uses the supplied interface regular expression to enumerate matching interfaces and to return the 
first IP address on the first matching interface. 
The order that both the interfaces and the IP addresses are listed is system dependent.

Example with valid IP address on interface eth0, eth1, eth2 etc.:
interface=eth.*

3. cidr=CIDR
The cidr method will select any IP address from the node that falls within the given CIDRs.
Example:
cidr=10.0.1.0/24,10.0.2.0/24`

var AssumeYes bool

var (
	DefaultDeployConfigPath = filepath.Join(HomeDIR, DefaultPath, DefaultDeployConfig)
	DefaultConfigPath       = filepath.Join(HomeDIR, DefaultPath, DefaultConfig)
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
	flags.StringVar(&c.Config, "config", c.Config, "Path to the config file to use for CLI requests.")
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
		return fmt.Errorf("auth config %s not exist,please use kcctl login cmd to login first", c.Config)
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

func (a Agents) Delete(id string) {
	ip := a.IPForID(id)
	delete(a, ip)
}

// DeleteByIP removes the entry keyed by the agent host IP. Delete resolves an
// agent ID to its IP instead; deploy-config maintenance paths key entries by
// IP and may hold legacy entries without an AgentID.
func (a Agents) DeleteByIP(ip string) {
	delete(a, ip)
}

func (a Agents) IPForID(id string) string {
	var ip string
	for k, v := range a {
		if v.AgentID == id {
			ip = k
		}
	}
	return ip
}

func (a Agents) Add(ip string, metadata Metadata) {
	a[ip] = metadata
}

// Metadata user custom node info,region will use by filter,use label,others use annotation.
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

type DeployConfig struct {
	DefaultImageRegistry       string                         `json:"defaultImageRegistry" yaml:"defaultImageRegistry"`
	Config                     string                         `json:"-" yaml:"-"`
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

type AgentRegions map[string][]string // key: region, value: ips
type FIPs map[string]string           // key: ip, value: fip

func (a AgentRegions) ListIP() []string {
	set := sets.NewString()
	for _, v := range a {
		set.Insert(v...)
	}
	return set.List()
}

func (a AgentRegions) Add(region, ip string) {
	if a.Exists(ip) {
		return
	}
	a[region] = append(a[region], ip)
}

func (a AgentRegions) Delete(ip string) {
	for region := range a {
		a[region] = sliceutil.RemoveString(a[region], func(item string) bool {
			return item == ip
		})
		if len(a[region]) == 0 {
			delete(a, region)
		}
	}
}

func (a AgentRegions) Exists(ip string) bool {
	for _, agents := range a {
		if sliceutil.HasString(agents, ip) {
			return true
		}
	}
	return false
}

func NewDeployOptions() *DeployConfig {
	return &DeployConfig{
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

/*
NOTE: deploy cmd use local deploy-config,others cmd use online deploy-config.
and clean cmd use online deploy-config first,if can't get online deploy-config,
then use local deploy-config as a downgrade.
*/

func (c *DeployConfig) Complete() error {
	if c.Config == "" {
		return nil
	}

	if !utils.FileExist(c.Config) {
		return fmt.Errorf("%s is not exist", c.Config)
	}
	data, err := os.ReadFile(c.Config)
	if err != nil {
		return err
	}
	// A top-level initialPassword key is silently dropped by the decode (the
	// real field lives under authentication) and deploys then fall back to the
	// built-in default password — reject the mistake instead (R22). Probe the
	// raw bytes before Omitempty, which strips unknown keys.
	var probe map[string]any
	if err := yaml.Unmarshal(data, &probe); err != nil {
		return err
	}
	if _, exists := probe["initialPassword"]; exists {
		return fmt.Errorf("top-level initialPassword in the deploy config is ignored; " +
			"put it under authentication.initialPassword or pass --initial-password")
	}
	bytes, err := Omitempty(data)
	err = yaml.Unmarshal(bytes, c)
	if err != nil {
		return err
	}
	// The file's authentication section replaces the decoded options struct;
	// restore defaults when it was absent or partial so downstream Validate
	// never sees nil nested options (R21 deploy panic).
	if c.AuthenticationOpts == nil {
		c.AuthenticationOpts = options.NewAuthenticateOptions()
	}
	// The Omitempty round-trip above marshals the authentication section
	// field by field with no omitempty tags, so a section that spells only
	// some keys comes back with explicit zeros for the rest — and a deployed
	// server with authenticateRateLimiterMaxTries=0 blocks every login after
	// the first failure with a counter token that never expires (R24). Treat
	// zero as "not set" for the operational knobs and restore the built-in
	// defaults. Credentials (initialPassword, jwtSecret) stay untouched: a
	// missing password must still be a loud Validate error, never a silent
	// fallback to the built-in default.
	c.AuthenticationOpts.RestoreZeroDefaults()
	// fill default region
	for ip := range c.Agents {
		metadata := c.Agents[ip]
		if metadata.Region == "" {
			if c.DefaultRegion == "" {
				return fmt.Errorf("one of region or defaultRegion must specify")
			}
			metadata.Region = c.DefaultRegion
			c.Agents[ip] = metadata
		}
	}

	return nil
}

// Omitempty use unmarshal+marshal to omit empty field.
func Omitempty(data []byte) ([]byte, error) {
	d := new(DeployConfig)
	err := yaml.Unmarshal(data, d)
	if err != nil {
		return nil, err
	}
	marshal, err := yaml.Marshal(d)
	if err != nil {
		return nil, err
	}
	return marshal, nil
}

func (c *DeployConfig) Write() error {
	path := c.Config
	if c.Config == "" {
		path = DefaultDeployConfigPath
	}
	topology := *c
	topology.SSHConfig = nil
	return writePrivateYAML(path, &topology)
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
		return fmt.Errorf("create temporary deploy config for %s: %w", path, err)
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

func (c *DeployConfig) AddFlags(flags *pflag.FlagSet) {
	flags.StringVarP(&c.Config, "deploy-config", "c", c.Config, "Path to the config file to use for Deploy.")
	flags.StringVar(&c.IPDetect, "ip-detect", c.IPDetect, fmt.Sprintf("Kc agent node ip detect method. Used to route between nodes. \n%s", IPDetectDescription))
	flags.StringVar(&c.NodeIPDetect, "node-ip-detect", c.NodeIPDetect, fmt.Sprintf("Kc agent node ip detect method. Used for routing between nodes in the kubernetes cluster. If not specified, ip-detect is inherited. \n%s", IPDetectDescription))
	flags.BoolVar(&c.Debug, "debug", c.Debug, "Deploy kc use debug mode")
	flags.StringVarP(&c.DefaultRegion, "region", "r", c.DefaultRegion, "Kc agent default region")
	flags.BoolVar(&c.TLS, "tls", c.TLS, "Kc api server  use tls mode")
	flags.IntVar(&c.ServerPort, "server-port", c.ServerPort, "Kc server port")
	flags.StringVar(&c.TempDir, "temp-dir", c.TempDir, "Temporary directory used for deployment files (absolute path)")
	flags.StringSliceVar(&c.ServerIPs, "server", c.ServerIPs, "Kc server ips")
	flags.IntVar(&c.EtcdConfig.ClientPort, "etcd-port", c.EtcdConfig.ClientPort, "Etcd port")
	flags.IntVar(&c.EtcdConfig.PeerPort, "etcd-peer-port", c.EtcdConfig.PeerPort, "Etcd peer port")
	flags.IntVar(&c.EtcdConfig.MetricsPort, "etcd-metric-port", c.EtcdConfig.MetricsPort, "Etcd metric port")
	flags.StringVar(&c.EtcdConfig.DataDir, "etcd-data-dir", c.EtcdConfig.DataDir, "Etcd data dir(absolute path)")
	flags.IntVar(&c.ConsolePort, "console-port", c.ConsolePort, "kc console port")
	flags.StringVar(&c.OpLog.Dir, "oplog-dir", c.OpLog.Dir, "kc agent operation log dir")
	flags.IntVar(&c.OpLog.Threshold, "oplog-threshold", c.OpLog.Threshold, "kc agent operation log single threshold")
	flags.DurationVar(&c.EtcdHealthCheckTimeout, "etcd-health-check-timeout", c.EtcdHealthCheckTimeout,
		"timeout for all KC etcd members to become ready")
	flags.DurationVar(&c.KCServerHealthCheckTimeout, "kc-server-health-check-timeout", c.KCServerHealthCheckTimeout, "kc server health check timeout, default is 30s")
}

func AddFlagsToSSH(ssh *sshutils.SSH, flags *pflag.FlagSet) {
	flags.StringVarP(&ssh.User, "user", "u", ssh.User, "SSH user for remote nodes")
	flags.StringVar(&ssh.SudoPasswordFile, "sudo-password-file", "",
		"Read the remote sudo password from this local file (defaults to the SSH password)")
	flags.StringVar(&ssh.Password, "passwd", ssh.Password, "SSH password for remote nodes")
	flags.IntVar(&ssh.Port, "ssh-port", defaultSSHPort, "SSH port for remote nodes")
	flags.StringVar(&ssh.PkFile, "pk-file", ssh.PkFile, "SSH private key file for remote nodes")
	flags.StringVar(&ssh.PkPassword, "pk-passwd", ssh.PkPassword, "Passphrase for the SSH private key")
}

func (c *DeployConfig) GetKcServerConfigTemplateContent(ip string) (string, error) {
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

func (c *DeployConfig) GetKcAgentConfigTemplateContent(metadata Metadata) (string, error) {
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
	data["APIServerEndpoint"] = fmt.Sprintf("https://%s:%d", c.ServerIPs[0], c.ServerPort)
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
