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

package deploy

import (
	"bytes"
	"context"
	"crypto"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/kubeclipper/kubeclipper/pkg/membership"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/uuid"
	"github.com/sethvargo/go-password/password"
	"github.com/spf13/cobra"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/homedir"
	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/authentication/user"
	"github.com/kubeclipper/kubeclipper/pkg/cli/config"
	"github.com/kubeclipper/kubeclipper/pkg/cli/logger"
	"github.com/kubeclipper/kubeclipper/pkg/cli/sudo"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	"github.com/kubeclipper/kubeclipper/pkg/constatns"
	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/bootstrap"
	deliveryregistry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/source"
	apierrors "github.com/kubeclipper/kubeclipper/pkg/errors"
	"github.com/kubeclipper/kubeclipper/pkg/query"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/pkg/utils/autodetection"
	certutils "github.com/kubeclipper/kubeclipper/pkg/utils/certs"
	"github.com/kubeclipper/kubeclipper/pkg/utils/netutil"
	"github.com/kubeclipper/kubeclipper/pkg/utils/preflight"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

const (
	kcServerClientIdentity        = "system:kc-server"
	serverUnitName                = "kc-server"
	agentUnitName                 = "kc-agent"
	consoleUnitName               = "kc-console"
	etcdUnitName                  = "kc-etcd"
	loopbackAddress               = "127.0.0.1"
	serviceHealthCheckTimeout     = 5 * time.Second
	authenticationJWTSecretLength = 24
	authenticationJWTSecretDigits = 5
	longDescription               = `With no targets, install both server and agent locally without SSH.
For remote installation, list servers and agents separately. Use the same IP in
both lists for a shared host. A server can run without an agent.
Use kcctl join to expand an existing platform.
` + options.AgentNetworkHelp + `
By default, Kubernetes uses the agent selection rule. For a local deployment,
--ip-detect also selects the local server address.`
	deployExample = `  # Deploy a single-node platform on this host
  kcctl deploy

  # Preview a three-server deployment with two agents before installing
  kcctl deploy --server 192.0.2.1,192.0.2.2,192.0.2.3 --agent east:192.0.2.1,192.0.2.4 \
    --ssh-user ops --ssh-key-file ~/.ssh/id_ed25519 --dry-run

  # Install both roles on one remote host using a private OCI registry
  kcctl deploy --server 192.0.2.1 --agent 192.0.2.1 --ssh-key-file ~/.ssh/id_ed25519 \
    --package-registry registry.example.com/kc --package-registry-username reader \
    --package-registry-password-file ./registry.secret

  # Report a management IP and use a separate network for Kubernetes
  kcctl deploy --ip-detect 'interface=^ens160$' --node-ip-detect 'cidr=10.20.0.0/16'`
)

type DeployOptions struct {
	options.IOStreams
	deployment  *options.Deployment
	sshFlags    options.SSHFlags
	targets     map[string]*sshutils.SSH
	sshConfig   *sshutils.SSH
	allNodes    []string
	servers     map[string]string
	etcdConfigs map[string]string
	workDir     string
	agentFlags  AgentFlags
	aio         bool

	packageRegistryFiles     deliveryregistry.FileOptions
	packageRegistryConfig    *deliveryregistry.Config
	packageRegistryDefaulted bool
}

func NewDeployOptions(streams options.IOStreams) *DeployOptions {
	return &DeployOptions{
		IOStreams:  streams,
		deployment: options.NewDeployOptions(),
		servers:    make(map[string]string),
	}
}

func (d *DeployOptions) nodeRole(ip string) string {
	isServer := slices.Contains(d.deployment.ServerIPs, ip)
	_, isAgent := d.deployment.Agents[ip]
	switch {
	case isServer && isAgent:
		return "server+agent"
	case isServer:
		return "server"
	case isAgent:
		return "agent"
	default:
		return ""
	}
}

func NewCmdDeploy(streams options.IOStreams) *cobra.Command {
	o := NewDeployOptions(streams)
	var dry bool
	var passwordFile string
	cmd := &cobra.Command{
		Use:                   "deploy [flags]",
		DisableFlagsInUseLine: true,
		Short:                 "Deploy KubeClipper locally or on remote hosts",
		Long:                  longDescription,
		Example:               deployExample,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("initial-password-file") {
				if cmd.Flags().Changed("initial-password") {
					return fmt.Errorf("choose either --initial-password or --initial-password-file")
				}
				secret, err := sshutils.ReadPasswordFile(passwordFile)
				if err != nil {
					return fmt.Errorf("--initial-password-file: %w", err)
				}
				o.deployment.AuthenticationOpts.InitialPassword = secret
			}
			if cmd.Flags().Changed("server") && len(o.deployment.ServerIPs) == 0 {
				return fmt.Errorf("--server requires at least one IPv4 address")
			}

			if err := o.Complete(); err != nil {
				return err
			}
			if err := o.ValidateArgs(); err != nil {
				return err
			}
			if err := ConfirmSize(o.IOStreams, 0, len(o.deployment.ServerIPs), options.AssumeYes || dry, false); err != nil {
				return err
			}
			if dry {
				o.printPlan(cmd.OutOrStdout())
				return nil
			}
			logger.Infof("package registry: %s (%s)", o.deployment.PackageRegistry, o.packageRegistrySource())
			if err := deploymentStage("node discovery", "", o.preRun); err != nil {
				return &deployPrecheckError{cause: err}
			}
			if err := deploymentStage("preflight", "", o.preCheck); err != nil {
				return &deployPrecheckError{cause: err}
			}
			return o.RunDeploy()
		},
		Args: cobra.NoArgs,
	}

	cmd.Flags().StringVar(&o.deployment.CalicoIPDetect, "calico-ip-detect", "", "Default Calico IPv4 selection for new clusters")
	o.agentFlags.AddFlags(cmd.Flags(), &o.deployment.IPDetect, &o.deployment.NodeIPDetect)
	auth := o.deployment.AuthenticationOpts
	flags := cmd.Flags()
	options.FlagAliases(flags, map[string]string{
		"authenticate-rate-limiter-max-retries": "login-max-attempts",
		"authenticate-rate-limiter-duration":    "login-lockout-duration",
		"login-history-retention-period":        "login-history-retention",
		"login-history-maximum-entries":         "login-history-limit",
	})
	flags.IntVar(&auth.AuthenticateRateLimiterMaxTries, "login-max-attempts", auth.AuthenticateRateLimiterMaxTries,
		"Failed login attempts before account lockout")
	flags.DurationVar(&auth.AuthenticateRateLimiterDuration, "login-lockout-duration", auth.AuthenticateRateLimiterDuration,
		"Account lockout duration after repeated login failures")
	flags.DurationVar(&auth.LoginHistoryRetentionPeriod, "login-history-retention", auth.LoginHistoryRetentionPeriod,
		"How long to retain login history")
	flags.IntVar(&auth.LoginHistoryMaximumEntries, "login-history-limit", auth.LoginHistoryMaximumEntries,
		"Maximum login history entries to retain")
	flags.BoolVar(&dry, "dry-run", false, "Validate local settings and show roles and addresses without contacting hosts")
	flags.StringVar(
		&auth.InitialPassword,
		"initial-password",
		auth.InitialPassword,
		"Initial admin password (prefer --initial-password-file)",
	)
	flags.Lookup("initial-password").DefValue = ""
	flags.StringVar(
		&passwordFile,
		"initial-password-file",
		"",
		"Read the initial admin password from a single-line file (8-16 characters, uppercase, lowercase and digit)",
	)
	o.deployment.AddFlags(cmd.Flags())
	o.sshFlags.AddFlags(cmd.Flags())
	cmd.Flags().StringVar(&o.deployment.PackageRegistry, "package-registry", "", "OCI registry for platform packages and cluster images")
	options.AddPackageRegistryFlags(cmd.Flags(), &o.packageRegistryFiles)
	o.deployment.AuditOpts.AddFlags(cmd.Flags())

	return cmd
}

func (d *DeployOptions) Complete() error {
	if len(d.deployment.ServerIPs) == 0 && len(d.agentFlags.Hosts) > 0 {
		return fmt.Errorf("--agent requires --server for a new platform. To add agents to an existing platform, use kcctl join --agent IP")
	}
	if err := autodetection.ValidateAgentMethods(d.deployment.IPDetect, d.deployment.NodeIPDetect); err != nil {
		return err
	}
	if err := d.generateAuthenticationJWTSecret(); err != nil {
		return err
	}
	// if both the server and agent are empty, set the all-in-one environment
	if d.deployment.ServerIPs == nil && d.agentFlags.Hosts == nil {
		d.aio = true

		ip, err := netutil.GetDefaultIP(true, d.deployment.IPDetect)
		if err != nil {
			return err
		}
		// set the local host as the kc server and agent
		d.deployment.ServerIPs = []string{ip.String()}
		d.agentFlags.Hosts = []string{ip.String()}
	}

	agents, err := d.agentFlags.Parse(d.deployment.DefaultRegion)
	if err != nil {
		return err
	}
	d.deployment.Agents = agents
	d.allNodes = sets.NewString().
		Insert(d.deployment.ServerIPs...).
		Insert(d.deployment.Agents.ListIP()...).
		List()

	if strings.TrimSpace(d.deployment.PackageRegistry) == "" {
		d.deployment.PackageRegistry, err = source.Registry("")
		if err != nil {
			return err
		}
		d.packageRegistryDefaulted = true
	}
	d.packageRegistryConfig, err = options.ResolvePackageRegistry(d.deployment.PackageRegistry, &d.packageRegistryFiles)
	return err
}

func (d *DeployOptions) printPlan(out io.Writer) {
	c := d.deployment
	fmt.Fprintln(out, "Deployment preview (local validation only, no host or registry probes)")
	fmt.Fprintf(out, "Servers %d, agents %d, API port %d, console port %d\n", len(c.ServerIPs), len(c.Agents), c.ServerPort, c.ConsolePort)
	for _, h := range d.allNodes {
		access := "local"
		if !sshutils.SSHToCmd(d.targets[h], h) {
			access = fmt.Sprintf("ssh %s@%s:%d", d.targets[h].User, h, d.targets[h].Port)
		}
		fmt.Fprintf(out, "%s  %s  %s", h, d.nodeRole(h), access)
		if m, ok := c.Agents[h]; ok {
			PrintAgentSettings(out, m)
		}
		fmt.Fprintln(out)
	}
	PrintNetwork(out, c.IPDetect, c.NodeIPDetect)
	if c.CalicoIPDetect != "" {
		fmt.Fprintf(out, "Calico IP rule %s\n", c.CalicoIPDetect)
	}
	fmt.Fprintf(out, "Package registry %s (%s)\n", c.PackageRegistry, d.packageRegistrySource())
}

func (d *DeployOptions) generateAuthenticationJWTSecret() error {
	secret, err := password.Generate(authenticationJWTSecretLength, authenticationJWTSecretDigits, 0, false, true)
	if err != nil {
		return fmt.Errorf("generate authentication JWT secret: %w", err)
	}
	d.deployment.AuthenticationOpts.JwtSecret = secret
	return nil
}

func validServerIP(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.To4() != nil && ip.String() == host && !ip.IsUnspecified() && !ip.IsMulticast()
}

func (d *DeployOptions) ValidateArgs() error {
	if len(d.deployment.ServerIPs) == 0 {
		return fmt.Errorf("specify at least one server with --server")
	}
	seen := map[string]bool{}
	for _, host := range d.deployment.ServerIPs {
		if !validServerIP(host) {
			return fmt.Errorf("invalid --server %q. Use comma-separated IPv4 addresses without ports", host)
		}
		if seen[host] {
			return fmt.Errorf("duplicate --server address %s", host)
		}
		seen[host] = true
	}

	if errs := d.deployment.AuditOpts.Validate(); len(errs) != 0 {
		return fmt.Errorf("invalid audit settings: %w", errors.Join(errs...))
	}
	if errs := d.deployment.AuthenticationOpts.Validate(); len(errs) != 0 {
		return fmt.Errorf("invalid login settings: %w", errors.Join(errs...))
	}

	if strings.TrimSpace(d.deployment.PackageRegistry) == "" {
		var err error
		d.deployment.PackageRegistry, err = source.Registry("")
		if err != nil {
			return err
		}
		d.packageRegistryDefaulted = true
	}
	if strings.TrimSpace(d.deployment.TempDir) == "" {
		d.deployment.TempDir = config.DefaultPkgPath
	}
	if !filepath.IsAbs(d.deployment.TempDir) {
		return fmt.Errorf("temp directory must be an absolute path")
	}
	if filepath.Clean(d.deployment.TempDir) == string(filepath.Separator) {
		return fmt.Errorf("temp directory must not be the filesystem root")
	}
	e := d.deployment.EtcdConfig
	if e == nil || !filepath.IsAbs(e.DataDir) || filepath.Clean(e.DataDir) == "/" {
		return fmt.Errorf("etcd data directory must be an absolute non-root path")
	}
	if err := utils.ValidateRemoveDir("--etcd-data-dir", e.DataDir); err != nil {
		return err
	}
	if d.deployment.OpLog == nil {
		return fmt.Errorf("missing agent log settings")
	}
	if err := utils.ValidateRemoveDir("--oplog-dir", d.deployment.OpLog.Dir); err != nil {
		return err
	}
	if d.deployment.EtcdHealthCheckTimeout <= 0 {
		return fmt.Errorf("etcd health check timeout must be positive")
	}
	ids := map[string]string{}
	for host, agent := range d.deployment.Agents {
		id := agent.AgentID
		if id == "" {
			continue
		}
		if !utils.SafePackagePath(id) || strings.Contains(id, "/") {
			return fmt.Errorf("invalid agent ID on %s", host)
		}
		if other, ok := ids[id]; ok {
			return fmt.Errorf("duplicate agent ID on %s and %s", other, host)
		}
		ids[id] = host
	}
	if d.deployment.KCServerHealthCheckTimeout <= 0 {
		return fmt.Errorf("kc-server health check timeout must be positive")
	}
	for _, dir := range []string{d.deployment.TempDir, e.DataDir} {
		if !utils.SafePackagePath(dir) {
			return fmt.Errorf("invalid deployment directory %q", dir)
		}
	}
	for _, host := range sets.NewString(d.deployment.ServerIPs...).Insert(d.deployment.Agents.ListIP()...).List() {
		ports, err := d.requiredPorts(host)
		if err != nil {
			return err
		}
		used := map[int]string{}
		for _, p := range ports {
			if p.port < 1 || p.port > 65535 {
				return fmt.Errorf("invalid %s port %d", p.name, p.port)
			}
			if prev, ok := used[p.port]; ok {
				return fmt.Errorf("%s and %s share port %d on %s", prev, p.name, p.port, host)
			}
			used[p.port] = p.name
		}
	}
	if d.deployment.CalicoIPDetect != "" && !autodetection.CheckCalicoMethod(d.deployment.CalicoIPDetect) {
		return fmt.Errorf("invalid --calico-ip-detect %q, use first-found, interface=REGEX or can-reach=IP", d.deployment.CalicoIPDetect)
	}
	targets, err := d.sshFlags.ValidatedTargets(d.allNodes, d.deployment.SSHConfig, d.aio)
	if err != nil {
		return err
	}
	d.targets = targets
	d.sshConfig = sshutils.ForHosts(targets)

	return nil
}

func (d *DeployOptions) run(host string, commands ...string) error {
	return sshutils.DefaultWalk(sshutils.SSHCmdWithSudo(d.sshConfig, host, sshutils.Combine(commands)))
}

func (d *DeployOptions) preRun() error {
	d.deployment.ServerIDs = map[string]string{}
	for _, host := range d.deployment.ServerIPs {
		d.deployment.ServerIDs[host] = uuid.New().String()
	}
	if err := sudo.CheckHosts(d.allNodes, d.targets, d.IOStreams, sshutils.SSHCmdWithSudo); err != nil {
		return err
	}
	for agent, metadata := range d.deployment.Agents {
		if metadata.AgentID == "" {
			metadata.AgentID = uuid.New().String()
			d.deployment.Agents[agent] = metadata
		}
	}
	var mu sync.Mutex
	if err := sshutils.RunOnHosts("hostname", d.deployment.ServerIPs, func(host string) error {
		name, err := sshutils.GetRemoteHostName(d.sshConfig, host)
		if err != nil {
			return err
		}
		mu.Lock()
		d.servers[host] = strings.TrimSpace(name)
		mu.Unlock()
		return nil
	}); err != nil {
		return err
	}
	d.etcdConfigs = make(map[string]string)
	return sshutils.RunOnHosts("kc-etcd preflight", d.deployment.ServerIPs, func(host string) error {
		dir := filepath.Join(d.deployment.EtcdConfig.DataDir, "member")
		if err := d.run(host, "test ! -e "+dir); err != nil {
			return fmt.Errorf("cannot confirm that %s is absent, refusing to bootstrap etcd: %w", dir, err)
		}
		floating, err := sshutils.IsFloatIP(d.sshConfig, host)
		if err != nil {
			return err
		}
		data, err := d.etcdConfig(host, floating)
		if err != nil {
			return err
		}
		mu.Lock()
		d.etcdConfigs[host] = data
		mu.Unlock()
		return nil
	})
}

type precheckFunc func(sshConfig *sshutils.SSH, host string) error

const (
	timeSyncPrecheckCommand        = preflight.TimeSyncCommand
	timeSyncServiceMissingExitCode = 10
)

var (
	precheckNtpFunc precheckFunc = func(sshConfig *sshutils.SSH, host string) error {
		ret, err := sshutils.SSHCmd(sshConfig, host, timeSyncPrecheckCommand)
		if ret.ExitCode == timeSyncServiceMissingExitCode {
			return fmt.Errorf("no supported time synchronization service is running (chrony, ntp, or systemd-timesyncd)")
		}
		if ret.ExitCode != 0 {
			return fmt.Errorf("time synchronization check failed (exit %d): %s", ret.ExitCode, strings.TrimSpace(ret.Stderr))
		}
		return err
	}
)

type servicePort struct {
	port int
	name string
}

func (d *DeployOptions) requiredPorts(host string) ([]servicePort, error) {
	var ports []servicePort
	c := d.deployment
	if slices.Contains(c.ServerIPs, host) {
		e := c.EtcdConfig
		ports = []servicePort{
			{e.ClientPort, "kc-etcd-client"}, {e.PeerPort, "kc-etcd-peer"}, {e.MetricsPort, "kc-etcd-metrics"},
			{c.ServerPort, serverUnitName}, {c.ConsolePort, consoleUnitName},
		}
	}
	if agent, ok := c.Agents[host]; ok {
		port, err := agent.LogPort()
		if err != nil {
			return nil, err
		}
		ports = append(ports, servicePort{port, "kc-agent-log"})
	}
	return ports, nil
}

func checkListeners(output string, ports []servicePort) error {
	listening := utils.ParseListeners(output)
	var conflicts []error
	for _, p := range ports {
		if listening[p.port] {
			conflicts = append(conflicts, fmt.Errorf("port %d is already in use, required by %s", p.port, p.name))
		}
	}
	return errors.Join(conflicts...)
}

func checkPorts(sshConfig *sshutils.SSH, host string, ports []servicePort) error {
	output, err := utils.Listeners(context.Background(), sshConfig, host)
	if err != nil {
		return err
	}
	return checkListeners(output, ports)
}

func PrecheckPortFunc(port int, serviceName string) precheckFunc {
	return func(sshConfig *sshutils.SSH, host string) error {
		return checkPorts(sshConfig, host, []servicePort{{port, serviceName}})
	}
}

// PrecheckServiceFunc requires the named systemd service to be absent on the host.
func PrecheckServiceFunc(name string) precheckFunc {
	return func(sshConfig *sshutils.SSH, host string) error {
		command := fmt.Sprintf(
			"systemctl show --no-pager --property=LoadState --property=ActiveState "+
				"--property=SubState --value %s.service", name)
		ret, err := sshutils.SSHCmdWithSudo(sshConfig, host, command)
		logger.V(2).Infof("exit code %d, err %v", ret.ExitCode, err)
		if err != nil {
			return err
		}
		state, err := parseSystemdUnitState(ret.Stdout)
		if err != nil {
			return fmt.Errorf("read %s.service state: %w", name, err)
		}
		if state.load != "not-found" {
			return &existingServiceError{name: name, state: state}
		}
		return nil
	}
}

type systemdUnitState struct {
	load   string
	active string
	sub    string
}

type existingServiceError struct {
	name  string
	state systemdUnitState
}

func (e *existingServiceError) Error() string {
	return fmt.Sprintf("%s.service already exists", e.name)
}

type precheckFailure struct {
	check string
	node  string
	cause error
}

func (e *precheckFailure) Error() string {
	if serviceErr, ok := e.cause.(*existingServiceError); ok {
		return fmt.Sprintf("check: %s\nnode: %s\nreason: %s.service already exists\nstate: load=%s, active=%s, sub=%s",
			e.check, e.node, serviceErr.name, serviceErr.state.load, serviceErr.state.active, serviceErr.state.sub)
	}
	return fmt.Sprintf("check: %s\nnode: %s\nreason: %v", e.check, e.node, e.cause)
}

func (e *precheckFailure) Unwrap() error { return e.cause }

type deployPrecheckError struct {
	cause error
}

func (e *deployPrecheckError) Error() string {
	message := "deploy precheck failed:\n  " + strings.ReplaceAll(e.cause.Error(), "\n", "\n  ")
	var existing *existingServiceError
	if errors.As(e.cause, &existing) {
		return message + "\nclean old environment before deploying"
	}
	return message
}

func (e *deployPrecheckError) Unwrap() error { return e.cause }

func parseSystemdUnitState(output string) (systemdUnitState, error) {
	values := strings.Split(strings.TrimSpace(output), "\n")
	if len(values) != 3 {
		return systemdUnitState{}, fmt.Errorf("expected load, active, and sub state, got %q", strings.TrimSpace(output))
	}
	return systemdUnitState{
		load:   values[0],
		active: values[1],
		sub:    values[2],
	}, nil
}

func (d *DeployOptions) precheckService(name string, nodes []string, fn precheckFunc) error {
	logger.Infof("============>%s PRECHECK ...", name)
	errs := sshutils.HostErrors(nodes, func(host string) error { return fn(d.sshConfig, host) })
	hasError := false
	for _, err := range errs {
		if err != nil {
			hasError = true
			break
		}
	}
	if !hasError {
		logger.Infof("============>%s PRECHECK OK!", name)
		return nil
	}

	groups := make(map[string][]string)
	var msgOrder []string
	for i, err := range errs {
		if err == nil {
			continue
		}
		msg := err.Error()
		host := nodes[i]
		role := d.nodeRole(host)
		ref := fmt.Sprintf("[%s@%s]", role, host)
		if role == "" {
			ref = fmt.Sprintf("[%s]", host)
		}
		if _, exists := groups[msg]; !exists {
			msgOrder = append(msgOrder, msg)
		}
		groups[msg] = append(groups[msg], ref)
	}
	for _, msg := range msgOrder {
		refs := groups[msg]
		logger.Warnf("%s:", msg)
		for _, ref := range refs {
			logger.Warnf("  - %s", ref)
		}
	}
	for i, err := range errs {
		if err == nil {
			continue
		}
		logger.Errorf("===========>%s PRECHECK FAILED!", name)
		return &precheckFailure{check: name, node: d.nodeReference(nodes, i), cause: err}
	}
	return fmt.Errorf("%s precheck failed", name)
}

func (d *DeployOptions) nodeReference(nodes []string, index int) string {
	if index < 0 || index >= len(nodes) {
		return "[unknown node]"
	}
	host := nodes[index]
	role := d.nodeRole(host)
	if role == "" {
		return fmt.Sprintf("[%s]", host)
	}
	return fmt.Sprintf("[%s@%s]", role, host)
}

func (d *DeployOptions) precheckTimeLag() error {
	return d.precheckService("TIME-LAG", d.allNodes, func(ss *sshutils.SSH, host string) error {
		start := time.Now()
		ret, err := sshutils.SSHCmd(ss, host, "date +%s")
		if err != nil {
			return fmt.Errorf("get timestamp: %w", err)
		}
		midpoint := start.Add(time.Since(start) / 2)
		ts, err := strconv.ParseInt(strings.TrimSpace(ret.Stdout), 10, 64)
		if err != nil {
			return fmt.Errorf("parse timestamp: %w", err)
		}
		diff := time.Unix(ts, 0).Sub(midpoint).Seconds()
		const maxClockSkewSeconds = 5
		if math.Abs(diff) > maxClockSkewSeconds {
			return fmt.Errorf("time lag %.1fs exceeds 5s", diff)
		}
		return nil
	})
}

func (d *DeployOptions) precheckPorts() error {
	return d.precheckService("PORT", d.allNodes, func(ss *sshutils.SSH, host string) error {
		ports, err := d.requiredPorts(host)
		if err != nil {
			return err
		}
		return checkPorts(ss, host, ports)
	})
}

func (d *DeployOptions) preCheck() error {
	if err := d.precheckPackageRegistry(); err != nil {
		return err
	}
	for _, unit := range []string{etcdUnitName, consoleUnitName, serverUnitName, agentUnitName} {
		nodes := d.deployment.ServerIPs
		if unit == agentUnitName {
			nodes = d.allNodes
		}
		if err := d.precheckService(unit, nodes, PrecheckServiceFunc(unit)); err != nil {
			return err
		}
	}
	if err := d.precheckService("DISK", d.allNodes, func(sshConfig *sshutils.SSH, host string) error {
		ret, err := sshutils.SSHCmdWithSudo(sshConfig, host, preflight.DiskCommand("/usr/local", "/var/lib", d.deployment.TempDir))
		if err != nil {
			return fmt.Errorf("disk precheck: %w: %s", err, strings.TrimSpace(ret.Stderr))
		}
		return nil
	}); err != nil {
		return err
	}
	if err := d.precheckTimeLag(); err != nil {
		return err
	}
	if err := d.precheckPorts(); err != nil {
		return err
	}
	if err := d.precheckService("NTP", d.allNodes, precheckNtpFunc); err != nil {
		return err
	}

	if err := sudo.MultiNICError(
		"ipDetect", d.sshConfig, d.IOStreams,
		d.deployment.Agents.ListIP(), d.deployment.IPDetect,
	); err != nil {
		return err
	}
	return nil
}

func deploymentStage(name, unit string, run func() error) error {
	start := time.Now()
	logger.Infof("Starting %s", name)
	err := run()
	elapsed := time.Since(start).Round(time.Millisecond)
	if err != nil {
		if unit != "" {
			return fmt.Errorf("%s failed after %s (check journalctl -u %s -b -n 100 --no-pager on the affected host): %w", name, elapsed, unit, err)
		}
		return fmt.Errorf("%s failed after %s: %w", name, elapsed, err)
	}
	logger.Infof("Completed %s in %s", name, elapsed)
	return nil
}

func (d *DeployOptions) RunDeploy() error {
	if err := options.SaveSSH(d.allNodes, d.targets); err != nil {
		return fmt.Errorf("save SSH configuration: %w", err)
	}
	d.workDir = filepath.Join(d.deployment.TempDir, "kc-deploy-"+uuid.New().String())
	defer d.removeTempFile()
	var agentsStartedAt time.Time
	for _, step := range []struct {
		name, unit string
		run        func() error
	}{
		{"install OCI packages", "", d.sendPackage},
		{"issue and distribute certificates", "", d.generateAndSendCerts},
		{"configure package registry", "", d.sendPackageRegistryConfig},
		{"start kc-etcd", etcdUnitName, d.deployEtcd},
		{"wait for etcd quorum and members", etcdUnitName, d.waitEtcdReady},
		{"start kc-server", serverUnitName, d.deployKcServer},
		{"start kc-agent", agentUnitName, func() error { agentsStartedAt = time.Now(); return d.deployKcAgent() }},
		{"start kc-console", consoleUnitName, d.deployKcConsole},
		{"upload configuration", serverUnitName, func() error { return d.uploadConfig(agentsStartedAt) }},
	} {
		if err := deploymentStage(step.name, step.unit, step.run); err != nil {
			return err
		}
	}
	if d.Out != nil {
		fmt.Fprintf(
			d.Out,
			"Deployment complete. API https://%s:%d\nCheck the platform with kcctl get servers, kcctl get nodes and kcctl doctor.\n",
			d.deployment.ServerIPs[0],
			d.deployment.ServerPort,
		)
	}
	return nil
}

func (d *DeployOptions) sendPackage() error {
	return d.installPackages(context.Background(), "")
}

func (d *DeployOptions) installPackages(ctx context.Context, serverVersion string) error {
	return bootstrap.InstallBootstrapAssetsFromRegistry(ctx, bootstrap.BootstrapInstallOptions{
		ServerOnly: serverVersion != "", ServerVersion: serverVersion,
		Registry:       d.deployment.PackageRegistry,
		Arch:           bootstrap.RuntimeArch(),
		SSH:            d.sshConfig,
		Hosts:          d.allNodes,
		NeedAgent:      serverVersion == "",
		RegistryConfig: d.packageRegistryConfig,
		RemoteTempDir:  d.workDir,
	})
}

func (d *DeployOptions) sendPackageRegistryConfig() error {
	if err := InstallPackageRegistryConfig(
		d.sshConfig, d.deployment.ServerIPs, d.packageRegistryConfig, deliveryregistry.ServerConfigPath, d.deployment.TempDir,
	); err != nil {
		return err
	}
	return InstallPackageRegistryConfig(
		d.sshConfig, d.deployment.Agents.ListIP(), d.packageRegistryConfig,
		deliveryregistry.AgentConfigPath, d.deployment.TempDir,
	)
}

// InstallPackageRegistryConfig writes the package registry credentials to the
// protected configuration path used by server or agent processes.
func InstallPackageRegistryConfig(
	sshConfig *sshutils.SSH,
	hosts []string,
	registryConfig *deliveryregistry.Config,
	remotePath string,
	tempDir string,
) error {
	localPath, cleanup, err := writeTemporaryPackageRegistryConfig(registryConfig)
	if err != nil {
		return err
	}
	defer cleanup()
	return copyPackageRegistryConfig(sshConfig, hosts, localPath, remotePath, tempDir)
}

func writeTemporaryPackageRegistryConfig(registryConfig *deliveryregistry.Config) (localPath string, cleanup func(), err error) {
	if registryConfig == nil {
		return "", func() {}, fmt.Errorf("package registry config is required")
	}
	dir, err := os.MkdirTemp("", "kc-package-registry-")
	if err != nil {
		return "", func() {}, fmt.Errorf("create package registry config directory: %w", err)
	}
	localPath = filepath.Join(dir, "package-registry.json")
	if err := deliveryregistry.Write(localPath, registryConfig); err != nil {
		_ = os.RemoveAll(dir)
		return "", func() {}, err
	}
	return localPath, func() { _ = os.RemoveAll(dir) }, nil
}

func copyPackageRegistryConfig(ssh *sshutils.SSH, hosts []string, localPath, remotePath, _ string) error {
	return sshutils.RunOnHosts("install package registry config", hosts, func(host string) error {
		return ssh.CopySudo(host, localPath, remotePath)
	})
}

func (d *DeployOptions) generateAndSendCerts() error {
	var altNames []string
	for _, name := range d.servers {
		altNames = append(altNames, name)
	}
	cas := caList()
	certs := make([]certutils.Config, 0)
	agentCerts := make(map[string]certutils.Config, len(d.deployment.Agents))

	kcctlCommonNameUsages := make(map[string][]x509.ExtKeyUsage)
	kcctlCommonNameUsages[options.AdminKcctlCert] = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	kcctlCert := clientCertList(
		options.DefaultKcctlPKIPath,
		options.Ca,
		append(altNames, d.deployment.Agents.ListIP()...),
		[]string{user.KCCTL},
		kcctlCommonNameUsages,
	)
	certs = append(certs, kcctlCert...)
	for agentIP, metadata := range d.deployment.Agents {
		altNames := certutils.AltNames{DNSNames: map[string]string{metadata.AgentID: metadata.AgentID}, IPs: map[string]net.IP{}}
		if ip := net.ParseIP(agentIP); ip != nil {
			altNames.IPs[ip.String()] = ip
		}
		cert := certutils.Config{
			Path: filepath.Join(options.HomeDIR, options.DefaultPath, "pki", "agents", metadata.AgentID), BaseName: "agent",
			CAName: options.Ca, CommonName: "system:kc-agent:" + metadata.AgentID,
			Organization: []string{"system:kc-agents"}, Year: 100, AltNames: altNames,
			Usages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
		}
		agentCerts[agentIP] = cert
		certs = append(certs, cert)
	}

	ca, key, err := certutils.NewCaCertAndKey(cas[0])
	if err != nil {
		return err
	}
	if stepErr := certutils.WriteCertAndKey(cas[0].Path, cas[0].BaseName, ca, key); stepErr != nil {
		return stepErr
	}
	if stepErr := signCertificates(certs, ca, key); stepErr != nil {
		return stepErr
	}
	if stepErr := d.sendServerCertificates(ca, key, ""); stepErr != nil {
		return stepErr
	}
	if err := sshutils.RunOnHosts("install agent identity", d.deployment.Agents.ListIP(), func(host string) error {
		cert := agentCerts[host]
		return d.sendAgentIdentity(host, &cert, &cas[0])
	}); err != nil {
		return err
	}

	return nil
}

func signCertificates(certs []certutils.Config, ca *x509.Certificate, key crypto.Signer) error {
	for i := range certs {
		cert := certs[i]
		leaf, private, err := certutils.NewCaCertAndKeyFromRoot(cert, ca, key)
		if err != nil {
			return err
		}
		if stepErr := certutils.WriteCertAndKey(cert.Path, cert.BaseName, leaf, private); stepErr != nil {
			return stepErr
		}
	}
	return nil
}

// Joining a server uses a private staging directory to preserve the management machine's existing certificates.
func (d *DeployOptions) sendServerCertificates(ca *x509.Certificate, key crypto.Signer, dir string) error {
	var names []string
	for _, h := range d.deployment.ServerIPs {
		names = append(names, h, d.servers[h])
	}
	both := []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}
	groups := map[string][]certutils.Config{
		options.DefaultEtcdPKIPath: certList(options.DefaultEtcdPKIPath, options.Ca, names, map[string][]x509.ExtKeyUsage{
			options.EtcdServer: both, options.EtcdPeer: both,
			options.EtcdKcClient: {x509.ExtKeyUsageClientAuth}, options.EtcdHealthCheck: {x509.ExtKeyUsageClientAuth},
		}),
		options.DefaultKCPKIPath: kcServerCertList(append(names, options.KCServerAltName), map[string][]x509.ExtKeyUsage{options.KCServer: both}),
	}
	if err := d.sendCertAndKey(caList(), options.DefaultCaPath); err != nil {
		return err
	}
	for path, group := range groups {
		if dir != "" {
			for i := range group {
				group[i].Path = dir
			}
		}
		if err := signCertificates(group, ca, key); err != nil {
			return err
		}
		if err := d.sendCertAndKey(group, path); err != nil {
			return err
		}
	}
	return d.sendConsoleCert(caList(), options.DefaultCaPath)
}

func (d *DeployOptions) deployEtcd() error {
	hosts := d.deployment.ServerIPs
	if err := sshutils.RunOnHosts("prepare kc-etcd", hosts, func(host string) error {
		data := d.etcdConfigs[host]
		if data == "" {
			return fmt.Errorf("missing etcd configuration")
		}
		if err := sshutils.InstallConfig(d.sshConfig, host, "/etc/kubeclipper-server/etcd.yaml", data); err != nil {
			return err
		}
		return utils.PrepareService(d.sshConfig, host, etcdUnitName, config.EtcdServiceTmpl, false)
	}); err != nil {
		return err
	}
	// Type=notify waits for quorum. Queue all members before polling their endpoints.
	return sshutils.RunOnHosts("start kc-etcd", hosts, func(host string) error { return d.run(host, "systemctl --no-block start kc-etcd") })
}

type etcdHealthClient interface {
	Get(ctx context.Context, key string, opts ...clientv3.OpOption) (*clientv3.GetResponse, error)
	Put(ctx context.Context, key, val string, opts ...clientv3.OpOption) (*clientv3.PutResponse, error)
	Delete(ctx context.Context, key string, opts ...clientv3.OpOption) (*clientv3.DeleteResponse, error)
	Close() error
}

func (d *DeployOptions) waitEtcdReady() error {
	tlsConfig, err := d.etcdHealthTLSConfig()
	if err != nil {
		return fmt.Errorf("load etcd health check credentials: %w", err)
	}

	endpoints := d.etcdEndpoints()
	clients, err := newEtcdHealthClients(endpoints, tlsConfig)
	if err != nil {
		return fmt.Errorf("create etcd health check clients: %w", err)
	}
	defer closeEtcdHealthClients(clients)

	ctx, cancel := context.WithTimeout(context.Background(), d.deployment.EtcdHealthCheckTimeout)
	defer cancel()
	if err := retryFunc(ctx, 3*time.Second, "waitEtcdReady", "cluster", func(string) error {
		return checkEtcdEndpoints(ctx, clients, endpoints)
	}); err != nil {
		return fmt.Errorf("etcd cluster is not ready: %w", err)
	}
	return nil
}

func (d *DeployOptions) etcdEndpoints() []string {
	endpoints := make([]string, 0, len(d.deployment.ServerIPs))
	for _, host := range d.deployment.ServerIPs {
		endpoints = append(endpoints, d.clientAddress(host))
	}
	return endpoints
}

func (*DeployOptions) etcdHealthTLSConfig() (*tls.Config, error) {
	basePath := filepath.Join(options.HomeDIR, options.DefaultPath)
	clientCert, err := tls.LoadX509KeyPair(
		filepath.Join(basePath, options.DefaultEtcdPKIPath, options.EtcdHealthCheck+".crt"),
		filepath.Join(basePath, options.DefaultEtcdPKIPath, options.EtcdHealthCheck+".key"),
	)
	if err != nil {
		return nil, err
	}

	caCert, err := os.ReadFile(filepath.Join(basePath, options.DefaultCaPath, options.Ca+".crt"))
	if err != nil {
		return nil, err
	}
	rootCAs := x509.NewCertPool()
	if !rootCAs.AppendCertsFromPEM(caCert) {
		return nil, fmt.Errorf("parse etcd CA certificate")
	}

	return &tls.Config{
		Certificates: []tls.Certificate{clientCert},
		RootCAs:      rootCAs,
		MinVersion:   tls.VersionTLS12,
	}, nil
}

// dialDirect skips HTTP(S)_PROXY: grpc-go routes connections through the
// environment proxy by default, and the proxy cannot reach cluster-internal
// node addresses, which made the etcd write probe fail with a TLS handshake
// EOF even though the node was healthy.
func dialDirect(ctx context.Context, addr string) (net.Conn, error) {
	var dialer net.Dialer
	return dialer.DialContext(ctx, "tcp", addr)
}

// Membership requests can use any available endpoint. Health checks probe each endpoint separately.
func (d *DeployOptions) etcdClient() (*clientv3.Client, error) {
	cfg, err := d.etcdHealthTLSConfig()
	if err != nil {
		return nil, err
	}
	return newEtcdClient(d.etcdEndpoints(), cfg)
}

func newEtcdClient(endpoints []string, tlsConfig *tls.Config) (*clientv3.Client, error) {
	return clientv3.New(clientv3.Config{
		Endpoints: endpoints, TLS: tlsConfig, DialTimeout: serviceHealthCheckTimeout,
		DialOptions: []grpc.DialOption{grpc.WithContextDialer(dialDirect)},
	})
}

func newEtcdHealthClients(endpoints []string, tlsConfig *tls.Config) ([]etcdHealthClient, error) {
	clients := make([]etcdHealthClient, 0, len(endpoints))
	for _, endpoint := range endpoints {
		client, err := newEtcdClient([]string{endpoint}, tlsConfig)
		if err != nil {
			closeEtcdHealthClients(clients)
			return nil, err
		}
		clients = append(clients, client)
	}
	return clients, nil
}

func closeEtcdHealthClients(clients []etcdHealthClient) {
	for _, client := range clients {
		_ = client.Close()
	}
}

func checkEtcdEndpoints(ctx context.Context, clients []etcdHealthClient, endpoints []string) error {
	if len(clients) != len(endpoints) {
		return fmt.Errorf("etcd health client count %d does not match endpoint count %d", len(clients), len(endpoints))
	}
	for i, endpoint := range endpoints {
		requestCtx, cancel := context.WithTimeout(ctx, serviceHealthCheckTimeout)
		// A linearizable read only proves a committed read-index; the very
		// first writes after bootstrap can still time out while proposals
		// cannot be committed (leader still settling, slow initial fsync).
		// Probe the actual write path with a put+delete round trip.
		probeKey := fmt.Sprintf("__kc_deploy_healthcheck__/%d", time.Now().UnixNano())
		if _, err := clients[i].Put(requestCtx, probeKey, "1"); err != nil {
			cancel()
			return fmt.Errorf("endpoint %s is unhealthy (write probe): %w", endpoint, err)
		}
		if _, err := clients[i].Delete(requestCtx, probeKey); err != nil {
			cancel()
			return fmt.Errorf("endpoint %s is unhealthy (write probe cleanup): %w", endpoint, err)
		}
		cancel()
	}
	return nil
}

func (d *DeployOptions) etcdConfig(ip string, isFloatIP bool) (string, error) {
	return d.renderEtcdConfig(ip, isFloatIP, "new")
}
func (d *DeployOptions) renderEtcdConfig(ip string, isFloatIP bool, state string) (string, error) {
	if state != "existing" && state != "new" {
		return "", fmt.Errorf("invalid etcd cluster state")
	}
	e := d.deployment.EtcdConfig
	if d.servers[ip] == "" {
		return "", fmt.Errorf("missing etcd member name for %s", ip)
	}
	endpoint := func(host string, port int) string { return net.JoinHostPort(host, strconv.Itoa(port)) }
	members := make([]string, 0, len(d.servers))
	names := sets.NewString()
	for host, name := range d.servers {
		if name == "" || names.Has(name) || strings.ContainsAny(name, ",=") {
			return "", fmt.Errorf("invalid or duplicate etcd member name %q", name)
		}
		names.Insert(name)
		members = append(members, name+"=https://"+endpoint(host, e.PeerPort))
	}
	slices.Sort(members)
	client := "https://" + endpoint(ip, e.ClientPort)
	if ip != loopbackAddress {
		client = "https://" + endpoint(loopbackAddress, e.ClientPort) + "," + client
	}
	peer := "https://" + endpoint(ip, e.PeerPort)
	if isFloatIP {
		client = "https://" + endpoint("0.0.0.0", e.ClientPort)
		peer = "https://" + endpoint("0.0.0.0", e.PeerPort)
	}
	certDir := filepath.Join(options.DefaultKcServerConfigPath, options.DefaultEtcdPKIPath)
	data := map[string]string{
		"ClusterState": state, "NodeName": d.servers[ip], "InitialCluster": strings.Join(members, ","), "DataDIR": e.DataDir,
		"AdvertiseAddress": endpoint(ip, e.ClientPort), "PeerAddress": endpoint(ip, e.PeerPort),
		"ClientURLs": client, "PeerURLs": peer, "MetricsURLs": "http://" + endpoint(loopbackAddress, e.MetricsPort),
		"ServerCertPath":    filepath.Join(certDir, options.EtcdServer+".crt"),
		"ServerCertKeyPath": filepath.Join(certDir, options.EtcdServer+".key"),
		"PeerCertPath":      filepath.Join(certDir, options.EtcdPeer+".crt"),
		"PeerCertKeyPath":   filepath.Join(certDir, options.EtcdPeer+".key"),
		"CaPath":            filepath.Join(options.DefaultKcServerConfigPath, options.DefaultCaPath, options.Ca+".crt"),
	}
	tmpl, err := template.New("etcd").Option("missingkey=error").Parse(config.EtcdConfigTmpl)
	if err != nil {
		return "", err
	}
	var buffer bytes.Buffer
	if err := tmpl.Execute(&buffer, data); err != nil {
		return "", err
	}
	return buffer.String(), nil
}

func (d *DeployOptions) getKcConsoleTemplateContent() (string, error) {
	tmpl, err := template.New("text").Parse(config.KcCaddyTmpl)
	if err != nil {
		return "", err
	}
	var upstreams []string
	const scheme = "https"
	for k := range d.servers {
		upstreams = append(upstreams, scheme+"://"+net.JoinHostPort(k, strconv.Itoa(d.deployment.ServerPort)))
	}
	var data = make(map[string]interface{})
	data["TLSServerName"] = options.KCServerAltName
	data["CACert"] = filepath.Join(options.DefaultKcConsoleConfigPath, options.DefaultCaPath, "ca.crt")
	data["ConsolePort"] = d.deployment.ConsolePort
	slices.Sort(upstreams)
	data["ServerUpstream"] = strings.Join(upstreams, " ")
	var buffer bytes.Buffer
	if err := tmpl.Execute(&buffer, data); err != nil {
		return "", err
	}
	return buffer.String(), nil
}

func (d *DeployOptions) deployKcServer() error {
	return sshutils.RunOnHosts(serverUnitName, d.deployment.ServerIPs, func(host string) error {
		data, err := d.deployment.GetKcServerConfigTemplateContent(host)
		if err != nil {
			return err
		}
		if err := sshutils.InstallConfig(d.sshConfig, host, "/etc/kubeclipper-server/kubeclipper-server.yaml", data); err != nil {
			return err
		}
		return d.startServerService(context.Background(), host)
	})
}

func (d *DeployOptions) startServerService(parent context.Context, host string) error {
	if err := utils.PrepareService(d.sshConfig, host, serverUnitName, config.KcServerService, true); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, d.deployment.KCServerHealthCheckTimeout)
	defer cancel()
	return retryFunc(ctx, time.Second, "kc-server health", host, d.waitServerRunning)
}

func (d *DeployOptions) waitServerRunning(host string) error {
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	ca, err := os.ReadFile(filepath.Join(options.HomeDIR, options.DefaultPath, options.DefaultCaPath, options.Ca+".crt"))
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return fmt.Errorf("invalid KC server CA certificate")
	}
	tr.TLSClientConfig = &tls.Config{RootCAs: roots, ServerName: options.KCServerAltName, MinVersion: tls.VersionTLS12}
	client := &http.Client{Transport: tr, Timeout: serviceHealthCheckTimeout}

	addr := fmt.Sprintf("https://%s:%v/healthz", host, d.deployment.ServerPort)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, addr, http.NoBody)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	const maxHealthBody = 1024
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxHealthBody))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusOK && strings.TrimSpace(string(body)) == "ok" {
		return nil
	}

	return fmt.Errorf("kc-server %s /healthz returned HTTP %d without a valid health response", host, resp.StatusCode)
}

func retryFunc(ctx context.Context, intervalTime time.Duration, funcName, host string, fn func(host string) error) error {
	ticker := time.NewTicker(intervalTime)
	defer ticker.Stop()

	for {
		err := fn(host)
		if err == nil {
			return nil
		}
		logger.Infof("function '%s' running error: %s. about to enter retry", funcName, err.Error())

		select {
		case <-ctx.Done():
			logger.Warnf("retry function '%s' timeout...", funcName)
			return fmt.Errorf("%s on %s: %w (last error: %w)", funcName, host, ctx.Err(), err)
		case <-ticker.C:
		}
	}
}

func (d *DeployOptions) deployKcConsole() error {
	data, err := d.getKcConsoleTemplateContent()
	if err != nil {
		return err
	}
	return sshutils.RunOnHosts(consoleUnitName, d.deployment.ServerIPs, func(host string) error {
		if err := sshutils.InstallConfig(d.sshConfig, host, "/etc/kc-console/Caddyfile", data+"\n"); err != nil {
			return err
		}
		if err := d.run(host, "mkdir -p /etc/kc-console/dist", "cp -rf "+d.workDir+"/kc/kc-console/. /etc/kc-console/dist/"); err != nil {
			return err
		}
		if err := utils.PrepareService(d.sshConfig, host, consoleUnitName, config.KcConsoleServiceTmpl, true); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), d.deployment.KCServerHealthCheckTimeout)
		defer cancel()
		return retryFunc(ctx, time.Second, "console HTTP", host, func(host string) error {
			probe, stop := context.WithTimeout(ctx, serviceHealthCheckTimeout)
			defer stop()
			return utils.ConsoleReady(probe, d.sshConfig, host, d.deployment.ConsolePort)
		})
	})
}

func (d *DeployOptions) deployKcAgent() error {
	return sshutils.RunOnHosts(agentUnitName, d.deployment.Agents.ListIP(), func(host string) error {
		data, err := d.deployment.GetKcAgentConfigTemplateContent(d.deployment.Agents[host])
		if err != nil {
			return err
		}
		if installErr := sshutils.InstallConfig(d.sshConfig, host,
			"/etc/kubeclipper-agent/kubeclipper-agent.yaml", data); installErr != nil {
			return installErr
		}
		if serviceErr := utils.PrepareService(d.sshConfig, host, agentUnitName, config.KcAgentService, true); serviceErr != nil {
			return serviceErr
		}
		port, err := d.deployment.Agents[host].LogPort()
		if err != nil {
			return err
		}
		return utils.WaitAgent(d.sshConfig, host, port, d.deployment.KCServerHealthCheckTimeout)
	})
}

func (d *DeployOptions) installFile(hosts []string, source, dest string) error {
	data, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	return sshutils.RunOnHosts("install "+dest, hosts, func(host string) error {
		return sshutils.InstallConfig(d.sshConfig, host, dest, string(data))
	})
}

// waitAgentsReady requires a heartbeat from this deployment, rather than a
// stale Ready condition left by a previous Agent process. Allow the 5s clock
// skew accepted by precheckTimeLag and the API timestamp second precision.
func (d *DeployOptions) waitAgentsReady(
	ctx context.Context,
	client *kc.Client,
	startedAt time.Time,
	checkRunning func(context.Context, string) error,
) error {
	if len(d.deployment.Agents) == 0 {
		return nil
	}
	var lastErr error
	err := wait.PollImmediateUntilWithContext(ctx, 3*time.Second, func(ctx context.Context) (bool, error) {
		nodes, err := client.ListNodes(ctx, kc.Queries(*query.New()))
		if err != nil {
			lastErr = fmt.Errorf("read kc-agent readiness: %w", err)
			return false, nil
		}
		lastErr = agentsReady(d.deployment.Agents, nodes.Items, startedAt)
		if lastErr != nil {
			return false, nil
		}
		// Ready can remain true during the server's lost-heartbeat grace
		// period. Confirm the process is still running at completion.
		for host := range d.deployment.Agents {
			if err := checkRunning(ctx, host); err != nil {
				lastErr = fmt.Errorf("kc-agent on %s is not running: %w", host, err)
				return false, nil
			}
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("kc-agent readiness failed: %w: %w", err, lastErr)
	}
	return nil
}

func (d *DeployOptions) agentServiceRunning(ctx context.Context, host string) error {
	result, err := sshutils.SSHCmdWithSudoContext(ctx, d.sshConfig, host,
		"systemctl is-active --quiet kc-agent.service")
	if err != nil {
		return err
	}
	return result.Error()
}

func WaitRegistered(ctx context.Context, cli *kc.Client, host string, meta options.Metadata, started time.Time) error {
	return retryFunc(ctx, time.Second, "wait for registered agent", host, func(string) error {
		nodes, err := cli.DescribeNode(ctx, meta.AgentID)
		if err != nil {
			return err
		}
		if len(nodes.Items) != 1 || nodes.Items[0].Annotations[membership.Management] != host {
			return fmt.Errorf("agent %s management address not verified", meta.AgentID)
		}
		return agentsReady(options.Agents{host: meta}, nodes.Items, started)
	})
}

func agentsReady(agents options.Agents, nodes []v1.Node, startedAt time.Time) error {
	for ip, metadata := range agents {
		ready := false
		for i := range nodes {
			node := &nodes[i]
			if metadata.AgentID != "" && node.Name != metadata.AgentID ||
				metadata.AgentID == "" && node.Status.Ipv4DefaultIP != ip {
				continue
			}
			for _, condition := range node.Status.Conditions {
				if condition.Type == v1.NodeReady && condition.Status == v1.ConditionTrue &&
					!condition.LastHeartbeatTime.Time.Before(startedAt.Add(-5*time.Second).Truncate(time.Second)) {
					ready = true
				}
			}
		}
		if !ready {
			return fmt.Errorf("kc-agent on %s (id %s) has no fresh Ready heartbeat", ip, metadata.AgentID)
		}
	}
	return nil
}

func (d *DeployOptions) sendAgentIdentity(agentIP string, cert, ca *certutils.Config) error {
	destination := filepath.Join(options.DefaultKcAgentConfigPath, options.DefaultAgentPKIPath)
	sources := []string{
		path.Join(cert.Path, cert.BaseName+".crt"),
		path.Join(cert.Path, cert.BaseName+".key"),
		path.Join(ca.Path, ca.BaseName+".crt"),
	}
	for _, source := range sources {
		if err := d.installFile([]string{agentIP}, source, filepath.Join(destination, filepath.Base(source))); err != nil {
			return err
		}
	}
	return nil
}

func (d *DeployOptions) removeTempFile() {
	if d.workDir == "" {
		return
	}
	if err := sshutils.RunOnHosts("clean staging directory", d.allNodes, func(host string) error {
		return d.run(host, "rm -rf -- "+d.workDir)
	}); err != nil {
		logger.Warnf("%v", err)
	}
}

func (d *DeployOptions) sendCertAndKey(contents []certutils.Config, pki string) error {
	for _, content := range contents {
		for _, suffix := range []string{".key", ".crt"} {
			name := content.BaseName + suffix
			if err := d.installFile(d.deployment.ServerIPs, filepath.Join(content.Path, name),
				filepath.Join(options.DefaultKcServerConfigPath, pki, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *DeployOptions) sendConsoleCert(contents []certutils.Config, pki string) error {
	for _, content := range contents {
		name := content.BaseName + ".crt"
		if err := d.installFile(d.deployment.ServerIPs, filepath.Join(content.Path, name),
			filepath.Join(options.DefaultKcConsoleConfigPath, pki, name)); err != nil {
			return err
		}
	}
	return nil
}

func (d *DeployOptions) uploadConfig(agentsStartedAt time.Time) error {
	const scheme = "https"
	host := fmt.Sprintf("%s://%s:%d", scheme, d.deployment.ServerIPs[0],
		d.deployment.ServerPort)
	cfg := config.Config{
		Servers: map[string]*config.Server{
			"default-cert": {
				Server:               host,
				TLSServerName:        options.KCServerAltName,
				CertificateAuthority: path.Join(homedir.HomeDir(), options.DefaultPath, options.DefaultCaPath, options.Ca+".crt"),
			},
		},
		AuthInfos: map[string]*config.AuthInfo{
			"kcctl-admin": {
				ClientCertificate: path.Join(
					homedir.HomeDir(),
					options.DefaultPath,
					options.DefaultKcctlPKIPath,
					options.AdminKcctlCert+".crt",
				),
				ClientKey: path.Join(
					homedir.HomeDir(),
					options.DefaultPath,
					options.DefaultKcctlPKIPath,
					options.AdminKcctlCert+".key",
				),
			},
		},
		CurrentContext: fmt.Sprintf("%s@default-cert", "kcctl-admin"),
		Contexts: map[string]*config.Context{
			fmt.Sprintf("%s@default-cert", "kcctl-admin"): {
				AuthInfo: "kcctl-admin",
				Server:   "default-cert",
			},
		},
	}
	c, err := kc.FromConfig(cfg)
	if err != nil {
		return err
	}
	if err := uploadDefaultRegistry(c, d.packageRegistryConfig); err != nil {
		return err
	}
	if err := initializePlatformDefaults(c, d.deployment); err != nil {
		return err
	}
	if err := uploadDeliveryPolicy(c); err != nil {
		return err
	}
	if err := d.registerServers(c); err != nil {
		return err
	}
	if err := cfg.Dump(); err != nil {
		return err
	}
	if err := d.sendDefaultAdminConf(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), d.deployment.KCServerHealthCheckTimeout)
	defer cancel()
	return d.waitAgentsReady(ctx, c, agentsStartedAt, d.agentServiceRunning)
}

func (d *DeployOptions) sendDefaultAdminConf() error {
	return d.installFile(d.deployment.ServerIPs, options.DefaultConfigPath, filepath.Join(options.DefaultKcServerConfigPath, "admin.conf"))
}

// configWriteAttempts / configWriteRetryGap keep retrying the very first
// etcd writes after a fresh kc-server start: the API can answer /healthz
// while etcd is still electing a leader, and "request timed out" must not
// abort a deployment whose services are already installed (that used to
// leave the platform between states where even a follow-up deploy/clean
// could not proceed without manual surgery).
const (
	configWriteAttempts = 6
	configWriteRetryGap = 5 * time.Second
)

func createOrUpdateConfigMap(client *kc.Client, cm *v1.ConfigMap) error {
	err := retryConfigWrite(func() error {
		return putConfigMap(client, cm)
	})
	if err != nil {
		return fmt.Errorf("upload configmap %s failed: %w", cm.Name, err)
	}
	return nil
}

func putConfigMap(client *kc.Client, cm *v1.ConfigMap) error {
	existing, err := client.DescribeConfigMap(context.TODO(), cm.Name)
	if err == nil && len(existing.Items) > 0 {
		existingCM := existing.Items[0]
		existingCM.Data = cm.Data
		if _, err = client.UpdateConfigMap(context.TODO(), &existingCM); err != nil {
			return err
		}
		return nil
	}
	_, err = client.CreateConfigMap(context.TODO(), cm)
	return err
}

func retryConfigWrite(put func() error) error {
	var err error
	for attempt := 1; attempt <= configWriteAttempts; attempt++ {
		if err = put(); err == nil {
			return nil
		}
		if !isTransientConfigWrite(err) || attempt == configWriteAttempts {
			break
		}
		logger.Warnf("configmap write failed (attempt %d/%d): %v; retrying", attempt, configWriteAttempts, err)
		time.Sleep(configWriteRetryGap)
	}
	return err
}

func isTransientConfigWrite(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, marker := range []string{"request timed out", "Unavailable", "connection refused", "EOF", "no leader", "try again"} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func initializePlatformDefaults(client *kc.Client, deployment *options.Deployment) error {
	calico := deployment.CalicoIPDetect
	if calico == "" {
		calico = autodetection.MethodFirst
	}
	dcData, err := yaml.Marshal(
		membership.Defaults{
			ConsolePort: deployment.ConsolePort, TempDir: deployment.TempDir, Etcd: *deployment.EtcdConfig, OpLog: *deployment.OpLog,
			Networking: membership.Network{
				IPDetect:       deployment.IPDetect,
				NodeIPDetect:   deployment.NodeIPDetect,
				CalicoIPDetect: calico,
			},
			DefaultRegion: deployment.DefaultRegion,
		},
	)
	if err != nil {
		return err
	}
	dc := &v1.ConfigMap{
		TypeMeta: metav1.TypeMeta{
			Kind:       v1.KindConfigMap,
			APIVersion: v1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: membership.DefaultsName,
		},
		Data: map[string]string{
			membership.DefaultsKey: string(dcData),
		},
	}
	return retryConfigWrite(func() error {
		_, e := client.CreateConfigMap(context.Background(), dc)
		if e != nil {
			old, getErr := client.DescribeConfigMap(context.Background(), dc.Name)
			if getErr == nil && old.Items[0].Data[membership.DefaultsKey] == string(dcData) {
				return nil
			}
		}
		return e
	})
}

// uploadDefaultRegistry seeds the cluster image Registry resource named
// constatns.DefaultImageRegistryName, mirroring the Package Registry endpoint
// for the explicit platform default.
func uploadDefaultRegistry(client *kc.Client, reg *deliveryregistry.Config) error {
	if reg == nil || reg.Registry == "" {
		return nil
	}
	scheme, skipVerify, ca := reg.Scheme, reg.SkipTLSVerify, reg.CA
	host, prefix := deliveryregistry.SplitPrefix(reg.Registry)
	registry := &v1.Registry{
		TypeMeta: metav1.TypeMeta{
			Kind:       v1.KindRegistry,
			APIVersion: v1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: constatns.DefaultImageRegistryName,
		},
		RegistrySpec: v1.RegistrySpec{
			Scheme:           scheme,
			Host:             host,
			RepositoryPrefix: prefix,
			SkipVerify:       skipVerify,
			CA:               ca,
		},
	}
	if reg.Username != "" {
		registry.RegistryAuth = &v1.RegistryAuth{
			Username: reg.Username,
			Password: reg.Password,
		}
	}
	// The API masks registry passwords; compare a configuration digest as well as
	// the visible fields so credential changes and unchanged deploys are distinguished.
	specJSON, marshalErr := json.Marshal(registry.RegistrySpec)
	if marshalErr != nil {
		return marshalErr
	}
	registry.Annotations = map[string]string{v1.RegistrySeedConfigDigestAnnotation: fmt.Sprintf("%x", sha256.Sum256(specJSON))}
	visibleSpec := registry.RegistrySpec
	if visibleSpec.RegistryAuth != nil {
		visibleAuth := *visibleSpec.RegistryAuth
		visibleAuth.Password = "******"
		visibleSpec.RegistryAuth = &visibleAuth
	}
	existing, describeErr := client.DescribeRegistries(context.TODO(), constatns.DefaultImageRegistryName)
	if describeErr != nil && !apierrors.IsNotFound(describeErr) {
		return fmt.Errorf("read default image registry failed: %w", describeErr)
	}
	if describeErr == nil &&
		len(existing.Items) > 0 && existing.Items[0].Name == constatns.DefaultImageRegistryName {
		if existing.Items[0].Annotations[v1.RegistrySeedConfigDigestAnnotation] == registry.Annotations[v1.RegistrySeedConfigDigestAnnotation] &&
			reflect.DeepEqual(existing.Items[0].RegistrySpec, visibleSpec) {
			return nil
		}
		return fmt.Errorf("default image registry %q already exists with different configuration; update it explicitly before deploying", constatns.DefaultImageRegistryName)
	}
	// The first etcd writes race the leader election the same way the
	// configmap uploads do; reuse the same retry policy.
	err := retryConfigWrite(func() error {
		_, createErr := client.CreateRegistry(context.TODO(), registry)
		return createErr
	})
	if err != nil {
		return fmt.Errorf("create default image registry failed: %w", err)
	}
	logger.Infof("default image registry %q (%s %s) initialized", constatns.DefaultImageRegistryName, scheme, reg.Registry)
	return nil
}

func uploadDeliveryPolicy(client *kc.Client) error {
	existing, err := client.DescribeConfigMap(context.TODO(), deliveryapis.DeliveryPolicyConfigMapName)
	if err == nil && len(existing.Items) > 0 {
		return nil
	}
	policyData, err := json.MarshalIndent(deliveryapis.DefaultSupportPolicy(), "", "  ")
	if err != nil {
		return err
	}
	policy := &v1.ConfigMap{
		TypeMeta: metav1.TypeMeta{
			Kind:       v1.KindConfigMap,
			APIVersion: v1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: deliveryapis.DeliveryPolicyConfigMapName,
		},
		Data: map[string]string{
			deliveryapis.DeliveryPolicyConfigMapKey: string(policyData),
		},
	}
	return createOrUpdateConfigMap(client, policy)
}

func caList() []certutils.Config {
	certPath := filepath.Join(options.HomeDIR, options.DefaultPath, options.DefaultCaPath)
	return []certutils.Config{
		{
			Path:         certPath,
			BaseName:     options.Ca,
			CommonName:   options.Ca,
			Organization: []string{"kubeclipper.io"},
			Year:         100,
			AltNames:     certutils.AltNames{},
			Usages:       []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		},
	}
}

func certList(pki, caName string, altNames []string, commonNameUsage map[string][]x509.ExtKeyUsage) []certutils.Config {
	certPath := filepath.Join(options.HomeDIR, options.DefaultPath, pki)
	alt := certutils.AltNames{
		DNSNames: map[string]string{
			"localhost": "localhost",
		},
		IPs: map[string]net.IP{
			loopbackAddress:           net.ParseIP(loopbackAddress),
			net.IPv6loopback.String(): net.IPv6loopback,
		},
	}
	for _, altName := range altNames {
		if ip := net.ParseIP(altName); ip != nil {
			alt.IPs[ip.String()] = ip
			continue
		}
		alt.DNSNames[altName] = altName
	}
	logger.V(2).Infof("Etcd alt DNS : [%v], Etcd alt IPs: [%v]", alt.DNSNames, alt.IPs)
	certConfig := make([]certutils.Config, 0)
	for commonName, usages := range commonNameUsage {
		conf := certutils.Config{
			Path:         certPath,
			BaseName:     commonName,
			CAName:       caName,
			CommonName:   commonName,
			Organization: []string{"kubeclipper.io"},
			Year:         100,
			AltNames:     alt,
			Usages:       usages,
		}
		certConfig = append(certConfig, conf)
	}
	return certConfig
}

func kcServerCertList(altNames []string, commonNameUsage map[string][]x509.ExtKeyUsage) []certutils.Config {
	certs := certList(options.DefaultKCPKIPath, options.Ca, altNames, commonNameUsage)
	for i := range certs {
		if certs[i].BaseName == options.KCServer {
			certs[i].CommonName = kcServerClientIdentity
		}
	}
	return certs
}

func clientCertList(pki, caName string, altNames, organization []string, commonNameUsage map[string][]x509.ExtKeyUsage) []certutils.Config {
	certPath := filepath.Join(options.HomeDIR, options.DefaultPath, pki)
	alt := certutils.AltNames{
		DNSNames: map[string]string{
			"localhost": "localhost",
		},
		IPs: map[string]net.IP{
			loopbackAddress:           net.ParseIP(loopbackAddress),
			net.IPv6loopback.String(): net.IPv6loopback,
		},
	}
	for _, altName := range altNames {
		if ip := net.ParseIP(altName); ip != nil {
			alt.IPs[ip.String()] = ip
			continue
		}
		alt.DNSNames[altName] = altName
	}
	logger.V(2).Infof("client cert alt DNS : [%v], client cert alt IPs: [%v]", alt.DNSNames, alt.IPs)
	certConfig := make([]certutils.Config, 0)
	for commonName, usages := range commonNameUsage {
		conf := certutils.Config{
			Path:         certPath,
			BaseName:     commonName,
			CAName:       caName,
			CommonName:   commonName,   // e.g. kcctl,parse as username
			Organization: organization, // e.g. system:kcctl,parse as userGroup
			Year:         100,
			AltNames:     alt,
			Usages:       usages,
		}
		certConfig = append(certConfig, conf)
	}
	return certConfig
}

// packageRegistrySource reports where the effective package registry came from.
func (d *DeployOptions) packageRegistrySource() string {
	switch {
	case d.packageRegistryDefaulted && os.Getenv("KCZONE") != "":
		return "KCZONE"
	case d.packageRegistryDefaulted:
		return "default"
	default:
		return "flag"
	}
}

// Check the exact core tag before touching any node.
func (d *DeployOptions) precheckPackageRegistry() error {
	logger.Infof("============>PACKAGE-REGISTRY PRECHECK ...")
	if d.packageRegistryConfig == nil {
		return fmt.Errorf("package registry configuration is not resolved")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	opts, err := d.packageRegistryConfig.CraneOptions(ctx)
	if err != nil {
		return d.packageRegistryPrecheckError(err)
	}
	manifest, err := releasemanifest.Load("")
	if err != nil {
		return err
	}
	ref := manifest.BootstrapArtifact("kubeclipper").Destination(d.packageRegistryConfig.Registry, "")
	if _, err := crane.Head(ref, opts...); err != nil {
		return d.packageRegistryPrecheckError(fmt.Errorf("check %s: %w", ref, err))
	}
	logger.Infof("============>PACKAGE-REGISTRY PRECHECK OK!")
	return nil
}

func (d *DeployOptions) packageRegistryPrecheckError(cause error) error {
	return fmt.Errorf("PACKAGE-REGISTRY PRECHECK FAILED: package registry %q (%s) is unreachable or missing the required bootstrap tag: %w; "+
		"run 'kcctl registry sync' or offline 'kcctl registry import --bundle <file>' to mirror the release into a local registry "+
		"and pass --package-registry <that registry>",
		d.deployment.PackageRegistry, d.packageRegistrySource(), cause)
}
