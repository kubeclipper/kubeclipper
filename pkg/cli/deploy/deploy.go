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
	"encoding/base64"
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
	k8sversion "k8s.io/component-base/version"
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
	longDescription               = `
  Deploy Kubeclipper Platform from deploy-config.yaml or cmd flags.

  Kubeclipper Platform must have one kc-server node at lease, kc-server use etcd as db backend.
  So the number of kc-server nodes must be odd

  If you want to deploy kc-server and kc-agent on the same node, it is better to change etcd port configuration,
  in order to be able to deploy k8s on this node

	Packages are fetched from the OCI package registry before installation.`
	deployExample = `
  kcctl deploy --server 192.168.234.3 --agent 192.168.234.3 \
    --pk-file ~/.ssh/id_rsa --package-registry registry.example.com/kubeclipper

  kcctl deploy --deploy-config deploy-config.yaml`
)

type DeployOptions struct {
	lockPath string
	release  *releasemanifest.Manifest
	options.IOStreams
	deployConfig *options.DeployConfig
	allNodes     []string
	servers      map[string]string
	etcdConfigs  map[string]string
	workDir      string
	agents       []string // user input's agents,maybe with region,need to parse.
	fips         []string // ip:fip
	aio          bool

	// initialPasswordFlag captures the --initial-password flag value. The
	// flag must NOT bind into deployConfig.AuthenticationOpts directly: the
	// deploy-config file is unmarshalled afterwards and its authentication
	// section replaces that struct, silently discarding the flag (R21: the
	// default password came back even with the flag set). Complete
	// re-applies the flag after the config load.
	initialPasswordFlag string
	packageRegistryFlag string

	packageRegistryFiles     deliveryregistry.FileOptions
	packageRegistryConfig    *deliveryregistry.Config
	packageRegistryDefaulted bool
}

func NewDeployOptions(streams options.IOStreams) *DeployOptions {
	return &DeployOptions{
		IOStreams:    streams,
		deployConfig: options.NewDeployOptions(),
		servers:      make(map[string]string),
	}
}

func (d *DeployOptions) nodeRole(ip string) string {
	isServer := slices.Contains(d.deployConfig.ServerIPs, ip)
	_, isAgent := d.deployConfig.Agents[ip]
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
	cmd := &cobra.Command{
		Use:                   "deploy (-c CONFIG | [flags])",
		DisableFlagsInUseLine: true,
		Short:                 "Deploy Kubeclipper platform",
		Long:                  longDescription,
		Example:               deployExample,
		RunE: func(_ *cobra.Command, _ []string) error {
			if err := o.Complete(); err != nil {
				return err
			}
			if err := o.ValidateArgs(); err != nil {
				return err
			}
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

	cmd.Flags().StringArrayVar(&o.agents, "agent", o.agents, "Kc agent region and ips.")
	cmd.Flags().StringArrayVar(&o.fips, "float-ip", o.fips, "Kc agent ip and float ip.")
	auth := o.deployConfig.AuthenticationOpts
	flags := cmd.Flags()
	flags.IntVar(&auth.AuthenticateRateLimiterMaxTries, "authenticate-rate-limiter-max-retries", auth.AuthenticateRateLimiterMaxTries,
		"maximum number of retry times within the valid period")
	flags.DurationVar(&auth.AuthenticateRateLimiterDuration, "authenticate-rate-limiter-duration", auth.AuthenticateRateLimiterDuration,
		"specifies the lock duration of the user")
	flags.DurationVar(&auth.LoginHistoryRetentionPeriod, "login-history-retention-period", auth.LoginHistoryRetentionPeriod,
		"login-history-retention-period defines how long login history should be kept.")
	flags.IntVar(&auth.LoginHistoryMaximumEntries, "login-history-maximum-entries", auth.LoginHistoryMaximumEntries,
		"login-history-maximum-entries defines how many entries of login history should be kept.")
	// Bound to a dedicated field: Complete re-applies it after the
	// deploy-config load so the file cannot silently discard it. Empty
	// default keeps the config-file value authoritative unless the flag is
	// given explicitly.
	flags.StringVar(&o.initialPasswordFlag, "initial-password", "", "admin user password (default: the built-in admin default password, or authentication.initialPassword from the deploy config)")
	o.deployConfig.AddFlags(cmd.Flags())
	cmd.Flags().StringVar(&o.lockPath, "release-lock", "", "Trusted local release-lock.yaml (required for locked offline releases)")
	cmd.Flags().StringVar(&o.packageRegistryFlag, "package-registry", "", "OCI registry for KubeClipper packages and the default cluster image registry")
	addPackageRegistryClientFlags(cmd, &o.packageRegistryFiles)
	o.deployConfig.AuditOpts.AddFlags(cmd.Flags())

	cmd.AddCommand(NewCmdDeployConfig(o))

	return cmd
}

func (d *DeployOptions) Complete() error {
	if err := d.deployConfig.Complete(); err != nil {
		return err
	}
	// Re-apply the explicit --initial-password flag after the config load:
	// the file's authentication section (or its absence resetting the struct)
	// must not discard an explicitly requested initial password.
	if d.packageRegistryFlag != "" {
		d.deployConfig.PackageRegistry = d.packageRegistryFlag
	}
	if d.initialPasswordFlag != "" {
		d.deployConfig.AuthenticationOpts.InitialPassword = d.initialPasswordFlag
	}
	if err := d.generateAuthenticationJWTSecret(); err != nil {
		return err
	}
	// if both the server and agent are empty, set the all-in-one environment
	if d.deployConfig.ServerIPs == nil && d.agents == nil {
		d.aio = true

		ip, err := netutil.GetDefaultIP(true, d.deployConfig.IPDetect)
		if err != nil {
			return err
		}
		// set the local host as the kc server and agent
		d.deployConfig.ServerIPs = []string{ip.String()}
		d.agents = []string{ip.String()}
	}

	// if specify config，ignore flags.
	if d.deployConfig.Config == "" {
		agents, err := BuildAgent(d.agents, d.fips, d.deployConfig.DefaultRegion)
		if err != nil {
			return err
		}
		d.deployConfig.Agents = agents
	}

	d.allNodes = sets.NewString().
		Insert(d.deployConfig.ServerIPs...).
		Insert(d.deployConfig.Agents.ListIP()...).
		List()

	if d.deployConfig.NodeIPDetect == "" {
		logger.Infof("node-ip-detect inherits from ip-detect: %s", d.deployConfig.IPDetect)
		d.deployConfig.NodeIPDetect = d.deployConfig.IPDetect
	}

	if d.aio {
		logger.Infof("run in aio mode.")
	}
	if strings.TrimSpace(d.deployConfig.PackageRegistry) == "" {
		var err error
		d.deployConfig.PackageRegistry, err = source.Registry("")
		if err != nil {
			return err
		}
		d.packageRegistryDefaulted = true
	}
	{
		var err error
		if d.packageRegistryFiles.Specified() {
			d.packageRegistryConfig, err = d.packageRegistryFiles.Resolve(d.deployConfig.PackageRegistry)
		} else {
			d.packageRegistryConfig, err = deliveryregistry.Resolve(d.deployConfig.PackageRegistry)
		}
		if err != nil {
			return err
		}
		logger.Infof("package registry: %s (%s)", d.deployConfig.PackageRegistry, d.packageRegistrySource())
	}

	return nil
}

func addPackageRegistryClientFlags(cmd *cobra.Command, opts *deliveryregistry.FileOptions) {
	cmd.Flags().StringVar(&opts.Scheme, "package-registry-scheme", opts.Scheme,
		"Package Registry transport scheme: https or http (default https)")
	cmd.Flags().StringVar(&opts.Username, "package-registry-username", opts.Username,
		"Package Registry username or robot account")
	cmd.Flags().StringVar(&opts.PasswordFile, "package-registry-password-file", opts.PasswordFile,
		"File containing the Package Registry password or token")
	cmd.Flags().StringVar(&opts.CAFile, "package-registry-ca-file", opts.CAFile,
		"PEM CA file used to verify the Package Registry")
	cmd.Flags().BoolVar(&opts.SkipTLSVerify, "package-registry-skip-tls-verify", opts.SkipTLSVerify,
		"Skip Package Registry TLS verification (not recommended)")
}

func (d *DeployOptions) generateAuthenticationJWTSecret() error {
	secret, err := password.Generate(authenticationJWTSecretLength, authenticationJWTSecretDigits, 0, false, true)
	if err != nil {
		return fmt.Errorf("generate authentication JWT secret: %w", err)
	}
	d.deployConfig.AuthenticationOpts.JwtSecret = secret
	return nil
}

func (d *DeployOptions) ValidateArgs() error {
	if !d.deployConfig.TLS {
		return fmt.Errorf("operation v2 requires TLS because kc-agent communicates with kc-server over mTLS")
	}
	if errs := d.deployConfig.AuditOpts.Validate(); len(errs) != 0 {
		return fmt.Errorf("%d errors in audit occured: %v", len(errs), errs)
	}
	if errs := d.deployConfig.AuthenticationOpts.Validate(); len(errs) != 0 {
		return fmt.Errorf("%d errors in AuthenticationOpts occured: %v", len(errs), errs)
	}

	if d.deployConfig.IPDetect != "" && !autodetection.CheckMethod(d.deployConfig.IPDetect) {
		return fmt.Errorf("invalid ip detect method,suppot [first-found,interface=xxx,cidr=xxx] now")
	}
	if d.deployConfig.NodeIPDetect != "" && !autodetection.CheckMethod(d.deployConfig.NodeIPDetect) {
		return fmt.Errorf("invalid node ip detect method,suppot [first-found,interface=xxx,cidr=xxx] now")
	}
	if strings.TrimSpace(d.deployConfig.PackageRegistry) == "" {
		var err error
		d.deployConfig.PackageRegistry, err = source.Registry("")
		if err != nil {
			return err
		}
		d.packageRegistryDefaulted = true
	}
	if strings.TrimSpace(d.deployConfig.TempDir) == "" {
		d.deployConfig.TempDir = config.DefaultPkgPath
	}
	if !filepath.IsAbs(d.deployConfig.TempDir) {
		return fmt.Errorf("temp directory must be an absolute path")
	}
	if filepath.Clean(d.deployConfig.TempDir) == string(filepath.Separator) {
		return fmt.Errorf("temp directory must not be the filesystem root")
	}
	e := d.deployConfig.EtcdConfig
	if e == nil || !filepath.IsAbs(e.DataDir) || filepath.Clean(e.DataDir) == "/" {
		return fmt.Errorf("etcd data directory must be an absolute non-root path")
	}
	if d.deployConfig.EtcdHealthCheckTimeout <= 0 {
		return fmt.Errorf("etcd health check timeout must be positive")
	}
	ids := map[string]string{}
	for host, agent := range d.deployConfig.Agents {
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
	if d.deployConfig.KCServerHealthCheckTimeout <= 0 {
		return fmt.Errorf("kc-server health check timeout must be positive")
	}
	for _, dir := range []string{d.deployConfig.TempDir, e.DataDir} {
		if !utils.SafePackagePath(dir) {
			return fmt.Errorf("invalid deployment directory %q", dir)
		}
	}
	for _, host := range sets.NewString(d.deployConfig.ServerIPs...).Insert(d.deployConfig.Agents.ListIP()...).List() {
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
	if sets.NewString(d.deployConfig.ServerIPs...).Len() != len(d.deployConfig.ServerIPs) {
		return fmt.Errorf("duplicate server addresses")
	}
	if !d.aio && d.deployConfig.SSHConfig.PkFile == "" && d.deployConfig.SSHConfig.Password == "" {
		return fmt.Errorf("one of --pk-file or --passwd must be specified")
	}
	if d.deployConfig.SSHConfig.Port <= 0 {
		return fmt.Errorf("ssh connection port must be a positive number")
	}
	if len(d.deployConfig.ServerIPs) == 0 {
		return fmt.Errorf("must specify at least one server")
	}
	if len(d.deployConfig.ServerIPs)%2 == 0 {
		return fmt.Errorf("the number of servers must be odd")
	}
	return nil
}

func nodeErrors(hosts []string, fn func(string) error) []error {
	errs := make([]error, len(hosts))
	var wg sync.WaitGroup
	const maxParallelNodes = 8
	slots := make(chan struct{}, maxParallelNodes)
	for i, host := range hosts {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			errs[i] = fn(host)
		}()
	}
	wg.Wait()
	return errs
}

func runOnNodes(stage string, hosts []string, fn func(string) error) error {
	errs := nodeErrors(hosts, fn)
	for i, err := range errs {
		if err != nil {
			errs[i] = fmt.Errorf("%s [%s]: %w", stage, hosts[i], err)
		}
	}
	return errors.Join(errs...)
}

func (d *DeployOptions) run(host string, commands ...string) error {
	return sshutils.DefaultWalk(sshutils.SSHCmdWithSudo(d.deployConfig.SSHConfig, host, sshutils.Combine(commands)))
}

func (d *DeployOptions) preRun() error {
	for agent, metadata := range d.deployConfig.Agents {
		if metadata.AgentID == "" {
			metadata.AgentID = uuid.New().String()
			d.deployConfig.Agents[agent] = metadata
		}
	}
	var mu sync.Mutex
	if err := runOnNodes("hostname", d.deployConfig.ServerIPs, func(host string) error {
		name, err := sshutils.GetRemoteHostName(d.deployConfig.SSHConfig, host)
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
	return runOnNodes("kc-etcd preflight", d.deployConfig.ServerIPs, func(host string) error {
		dir := filepath.Join(d.deployConfig.EtcdConfig.DataDir, "member")
		if err := d.run(host, "test ! -e "+dir); err != nil {
			return fmt.Errorf("cannot confirm that %s is absent, refusing to bootstrap etcd: %w", dir, err)
		}
		floating, err := sshutils.IsFloatIP(d.deployConfig.SSHConfig, host)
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
	c := d.deployConfig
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
	errs := nodeErrors(nodes, func(host string) error { return fn(d.deployConfig.SSHConfig, host) })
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
		nodes := d.deployConfig.ServerIPs
		if unit == agentUnitName {
			nodes = d.allNodes
		}
		if err := d.precheckService(unit, nodes, PrecheckServiceFunc(unit)); err != nil {
			return err
		}
	}
	if err := d.precheckService("DISK", d.allNodes, func(sshConfig *sshutils.SSH, host string) error {
		ret, err := sshutils.SSHCmdWithSudo(sshConfig, host, preflight.DiskCommand("/usr/local", "/var/lib", d.deployConfig.TempDir))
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
	if err := sudo.PreCheckError("sudo", d.deployConfig.SSHConfig, d.IOStreams, d.allNodes); err != nil {
		return err
	}
	if err := sudo.MultiNICError(
		"ipDetect", d.deployConfig.SSHConfig, d.IOStreams,
		d.deployConfig.Agents.ListIP(), d.deployConfig.IPDetect,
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
	release, err := releasemanifest.BootstrapManifest(context.Background(), k8sversion.Get().GitVersion, d.deployConfig.PackageRegistry, d.lockPath)
	if err != nil {
		return err
	}
	return d.deployRelease(release)
}

func (d *DeployOptions) deployRelease(release *releasemanifest.Manifest) error {
	d.release = release
	if err := writeLocalDeployConfig(d.deployConfig); err != nil {
		return fmt.Errorf("save deployment recovery config: %w", err)
	}
	d.workDir = filepath.Join(d.deployConfig.TempDir, "kc-deploy-"+uuid.New().String())
	defer d.removeTempFile()
	var agentsStartedAt time.Time
	for _, step := range []struct {
		name, unit string
		run        func() error
	}{
		{"install OCI packages", "", d.sendPackage},
		{"stage release lock", "", func() error {
			if !release.Locked() {
				return nil
			}
			return release.StageLock(func(local, remote string) error {
				return copyPackageRegistryConfig(d.deployConfig.SSHConfig, d.deployConfig.ServerIPs, local, remote, d.deployConfig.TempDir)
			})
		}},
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
	if err := writeLocalDeployConfig(d.deployConfig); err != nil {
		return fmt.Errorf("sync local deploy config: %w", err)
	}
	fmt.Printf("\033[1;40;36m%s\033[0m\n", options.Contact)
	return nil
}

func (d *DeployOptions) sendPackage() error {
	return bootstrap.InstallBootstrapAssetsFromRegistry(context.Background(), bootstrap.BootstrapInstallOptions{
		Release:        d.release,
		Registry:       d.deployConfig.PackageRegistry,
		Arch:           bootstrap.RuntimeArch(),
		Version:        k8sversion.Get().GitVersion,
		SSH:            d.deployConfig.SSHConfig,
		Hosts:          d.allNodes,
		NeedAgent:      true,
		RegistryConfig: d.packageRegistryConfig,
		RemoteTempDir:  d.workDir,
	})
}

func (d *DeployOptions) sendPackageRegistryConfig() error {
	if err := InstallPackageRegistryConfig(
		d.deployConfig.SSHConfig, d.deployConfig.ServerIPs, d.packageRegistryConfig, deliveryregistry.ServerConfigPath, d.deployConfig.TempDir,
	); err != nil {
		return err
	}
	return InstallPackageRegistryConfig(
		d.deployConfig.SSHConfig, d.deployConfig.Agents.ListIP(), d.packageRegistryConfig,
		deliveryregistry.AgentConfigPath, d.deployConfig.TempDir,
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

func copyPackageRegistryConfig(sshConfig *sshutils.SSH, hosts []string, localPath, remotePath, tempDir string) error {
	if strings.TrimSpace(tempDir) == "" {
		tempDir = config.DefaultPkgPath
	}
	for _, host := range hosts {
		if err := sshConfig.CopySudoWithTempDir(host, localPath, remotePath, tempDir); err != nil {
			return fmt.Errorf("copy package registry config to %s: %w", host, err)
		}
		result, err := sshutils.SSHCmdWithSudo(sshConfig, host, fmt.Sprintf("chmod %o %s", deliveryregistry.PrivateFileMode, remotePath))
		if err != nil {
			return fmt.Errorf("set package registry config mode on %s: %w", host, err)
		}
		if err := result.Error(); err != nil {
			return fmt.Errorf("set package registry config mode on %s: %w", host, err)
		}
	}
	return nil
}

func (d *DeployOptions) generateAndSendCerts() error {
	var altNames []string
	for _, name := range d.servers {
		altNames = append(altNames, name)
	}
	cas := caList()
	certs := make([]certutils.Config, 0)
	agentCerts := make(map[string]certutils.Config, len(d.deployConfig.Agents))

	kcctlCommonNameUsages := make(map[string][]x509.ExtKeyUsage)
	kcctlCommonNameUsages[options.AdminKcctlCert] = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	kcctlCert := clientCertList(
		options.DefaultKcctlPKIPath,
		options.Ca,
		append(altNames, d.deployConfig.Agents.ListIP()...),
		[]string{user.KCCTL},
		kcctlCommonNameUsages,
	)
	certs = append(certs, kcctlCert...)
	for agentIP, metadata := range d.deployConfig.Agents {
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

	etcdCommonNameUsages := make(map[string][]x509.ExtKeyUsage)
	etcdCommonNameUsages[options.EtcdServer] = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}
	etcdCommonNameUsages[options.EtcdPeer] = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}
	etcdCommonNameUsages[options.EtcdKcClient] = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	etcdCommonNameUsages[options.EtcdHealthCheck] = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}

	etcdCert := certList(options.DefaultEtcdPKIPath, options.Ca, append(altNames, d.deployConfig.ServerIPs...), etcdCommonNameUsages)
	certs = append(certs, etcdCert...)

	var kcCerts []certutils.Config
	if d.deployConfig.TLS {
		nameUsages := map[string][]x509.ExtKeyUsage{
			options.KCServer: {x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		}
		names := append(altNames, d.deployConfig.ServerIPs...)
		names = append(names, options.KCServerAltName)
		kcCerts = kcServerCertList(names, nameUsages)
		certs = append(certs, kcCerts...)
	}

	CACerts := map[string]*x509.Certificate{}
	CAKeys := map[string]crypto.Signer{}

	for _, ca := range cas {
		caCert, caKey, err := certutils.NewCaCertAndKey(ca)
		if err != nil {
			return err
		}
		CACerts[ca.CommonName] = caCert
		CAKeys[ca.CommonName] = caKey

		err = certutils.WriteCertAndKey(ca.Path, ca.BaseName, caCert, caKey)
		if err != nil {
			return err
		}
	}

	for _, cert := range certs {
		caCert, ok := CACerts[cert.CAName]
		if !ok {
			return fmt.Errorf("root ca cert not found %s", cert.CAName)
		}
		caKey, ok := CAKeys[cert.CAName]
		if !ok {
			return fmt.Errorf("root ca key not found %s", cert.CAName)
		}

		Cert, Key, err := certutils.NewCaCertAndKeyFromRoot(cert, caCert, caKey)
		if err != nil {
			return err
		}
		err = certutils.WriteCertAndKey(cert.Path, cert.BaseName, Cert, Key)
		if err != nil {
			return err
		}
	}

	if err := d.sendCertAndKey(cas, options.DefaultCaPath); err != nil {
		return err
	}
	if err := d.sendCertAndKey(etcdCert, options.DefaultEtcdPKIPath); err != nil {
		return err
	}
	if err := runOnNodes("install agent identity", d.deployConfig.Agents.ListIP(), func(host string) error {
		cert := agentCerts[host]
		return d.sendAgentIdentity(host, &cert, &cas[0])
	}); err != nil {
		return err
	}

	if d.deployConfig.TLS {
		err := d.sendConsoleCert(cas, options.DefaultCaPath)
		if err != nil {
			return err
		}
		err = d.sendCertAndKey(kcCerts, options.DefaultKCPKIPath)
		if err != nil {
			return err
		}
	}
	return nil
}

func (d *DeployOptions) deployEtcd() error {
	hosts := d.deployConfig.ServerIPs
	if err := runOnNodes("prepare kc-etcd", hosts, func(host string) error {
		data := d.etcdConfigs[host]
		if data == "" {
			return fmt.Errorf("missing etcd configuration")
		}
		if err := sshutils.InstallConfig(d.deployConfig.SSHConfig, host, "/etc/kubeclipper-server/etcd.yaml", data); err != nil {
			return err
		}
		return utils.PrepareService(d.deployConfig.SSHConfig, host, etcdUnitName, config.EtcdServiceTmpl, false)
	}); err != nil {
		return err
	}
	// Type=notify waits for quorum. Queue all members before polling their endpoints.
	return runOnNodes("start kc-etcd", hosts, func(host string) error { return d.run(host, "systemctl --no-block start kc-etcd") })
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

	ctx, cancel := context.WithTimeout(context.Background(), d.deployConfig.EtcdHealthCheckTimeout)
	defer cancel()
	if err := retryFunc(ctx, 3*time.Second, "waitEtcdReady", "cluster", func(string) error {
		return checkEtcdEndpoints(ctx, clients, endpoints)
	}); err != nil {
		return fmt.Errorf("etcd cluster is not ready: %w", err)
	}
	return nil
}

func (d *DeployOptions) etcdEndpoints() []string {
	endpoints := make([]string, 0, len(d.deployConfig.ServerIPs))
	for _, host := range d.deployConfig.ServerIPs {
		endpoints = append(endpoints, net.JoinHostPort(host, strconv.Itoa(d.deployConfig.EtcdConfig.ClientPort)))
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

func newEtcdHealthClients(endpoints []string, tlsConfig *tls.Config) ([]etcdHealthClient, error) {
	clients := make([]etcdHealthClient, 0, len(endpoints))
	for _, endpoint := range endpoints {
		client, err := clientv3.New(clientv3.Config{
			Endpoints:   []string{endpoint},
			DialTimeout: serviceHealthCheckTimeout,
			DialOptions: []grpc.DialOption{grpc.WithContextDialer(dialDirect)},
			TLS:         tlsConfig,
		})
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
	e := d.deployConfig.EtcdConfig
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
		"NodeName": d.servers[ip], "InitialCluster": strings.Join(members, ","), "DataDIR": e.DataDir,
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
	scheme := "http"
	if d.deployConfig.TLS {
		scheme = "https"
	}
	for k := range d.servers {
		upstreams = append(upstreams, scheme+"://"+net.JoinHostPort(k, strconv.Itoa(d.deployConfig.ServerPort)))
	}
	var data = make(map[string]interface{})
	data["TLS"] = d.deployConfig.TLS
	data["TLSServerName"] = options.KCServerAltName
	data["CACert"] = filepath.Join(options.DefaultKcConsoleConfigPath, options.DefaultCaPath, "ca.crt")
	data["ConsolePort"] = d.deployConfig.ConsolePort
	slices.Sort(upstreams)
	data["ServerUpstream"] = strings.Join(upstreams, " ")
	var buffer bytes.Buffer
	if err := tmpl.Execute(&buffer, data); err != nil {
		return "", err
	}
	return buffer.String(), nil
}

func (d *DeployOptions) deployKcServer() error {
	return runOnNodes(serverUnitName, d.deployConfig.ServerIPs, func(host string) error {
		data, err := d.deployConfig.GetKcServerConfigTemplateContent(host)
		if err != nil {
			return err
		}
		if err := sshutils.InstallConfig(d.deployConfig.SSHConfig, host, "/etc/kubeclipper-server/kubeclipper-server.yaml", data); err != nil {
			return err
		}
		if err := utils.PrepareService(d.deployConfig.SSHConfig, host, serverUnitName, config.KcServerService, true); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), d.deployConfig.KCServerHealthCheckTimeout)
		defer cancel()
		return retryFunc(ctx, 3*time.Second, "kc-server health", host, d.waitServerRunning)
	})
}

func (d *DeployOptions) waitServerRunning(host string) error {
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	if d.deployConfig.TLS {
		ca, err := os.ReadFile(filepath.Join(options.HomeDIR, options.DefaultPath, options.DefaultCaPath, options.Ca+".crt"))
		if err != nil {
			return err
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(ca) {
			return fmt.Errorf("invalid KC server CA certificate")
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: roots, ServerName: options.KCServerAltName, MinVersion: tls.VersionTLS12}
	}
	client := &http.Client{Transport: tr, Timeout: serviceHealthCheckTimeout}

	addr := fmt.Sprintf("http://%s:%v/healthz", host, d.deployConfig.ServerPort)
	if d.deployConfig.TLS {
		addr = fmt.Sprintf("https://%s:%v/healthz", host, d.deployConfig.ServerPort)
	}
	resp, err := client.Get(addr)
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
	return runOnNodes(consoleUnitName, d.deployConfig.ServerIPs, func(host string) error {
		if err := sshutils.InstallConfig(d.deployConfig.SSHConfig, host, "/etc/kc-console/Caddyfile", data+"\n"); err != nil {
			return err
		}
		if err := d.run(host, "mkdir -p /etc/kc-console/dist", "cp -rf "+d.workDir+"/kc/kc-console/. /etc/kc-console/dist/"); err != nil {
			return err
		}
		if err := utils.PrepareService(d.deployConfig.SSHConfig, host, consoleUnitName, config.KcConsoleServiceTmpl, true); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), d.deployConfig.KCServerHealthCheckTimeout)
		defer cancel()
		return retryFunc(ctx, time.Second, "console HTTP", host, func(host string) error {
			probe, stop := context.WithTimeout(ctx, serviceHealthCheckTimeout)
			defer stop()
			return utils.ConsoleReady(probe, d.deployConfig.SSHConfig, host, d.deployConfig.ConsolePort)
		})
	})
}

func (d *DeployOptions) deployKcAgent() error {
	return runOnNodes(agentUnitName, d.deployConfig.Agents.ListIP(), func(host string) error {
		data, err := d.deployConfig.GetKcAgentConfigTemplateContent(d.deployConfig.Agents[host])
		if err != nil {
			return err
		}
		if installErr := sshutils.InstallConfig(d.deployConfig.SSHConfig, host,
			"/etc/kubeclipper-agent/kubeclipper-agent.yaml", data); installErr != nil {
			return installErr
		}
		if serviceErr := utils.PrepareService(d.deployConfig.SSHConfig, host, agentUnitName, config.KcAgentService, true); serviceErr != nil {
			return serviceErr
		}
		port, err := d.deployConfig.Agents[host].LogPort()
		if err != nil {
			return err
		}
		return utils.WaitAgent(d.deployConfig.SSHConfig, host, port, d.deployConfig.KCServerHealthCheckTimeout)
	})
}

func (d *DeployOptions) installFile(hosts []string, source, dest string) error {
	data, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	return runOnNodes("install "+dest, hosts, func(host string) error {
		return sshutils.InstallConfig(d.deployConfig.SSHConfig, host, dest, string(data))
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
	if len(d.deployConfig.Agents) == 0 {
		return nil
	}
	var lastErr error
	err := wait.PollImmediateUntilWithContext(ctx, 3*time.Second, func(ctx context.Context) (bool, error) {
		nodes, err := client.ListNodes(ctx, kc.Queries(*query.New()))
		if err != nil {
			lastErr = fmt.Errorf("read kc-agent readiness: %w", err)
			return false, nil
		}
		lastErr = agentsReady(d.deployConfig.Agents, nodes.Items, startedAt)
		if lastErr != nil {
			return false, nil
		}
		// Ready can remain true during the server's lost-heartbeat grace
		// period. Confirm the process is still running at completion.
		for host := range d.deployConfig.Agents {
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
	result, err := sshutils.SSHCmdWithSudoContext(ctx, d.deployConfig.SSHConfig, host,
		"systemctl is-active --quiet kc-agent.service")
	if err != nil {
		return err
	}
	return result.Error()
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
	if err := runOnNodes("clean staging directory", d.allNodes, func(host string) error {
		return d.run(host, "rm -rf -- "+d.workDir)
	}); err != nil {
		logger.Warnf("%v", err)
	}
}

func (d *DeployOptions) sendCertAndKey(contents []certutils.Config, pki string) error {
	for _, content := range contents {
		for _, suffix := range []string{".key", ".crt"} {
			name := content.BaseName + suffix
			if err := d.installFile(d.deployConfig.ServerIPs, filepath.Join(content.Path, name),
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
		if err := d.installFile(d.deployConfig.ServerIPs, filepath.Join(content.Path, name),
			filepath.Join(options.DefaultKcConsoleConfigPath, pki, name)); err != nil {
			return err
		}
	}
	return nil
}

func (d *DeployOptions) uploadConfig(agentsStartedAt time.Time) error {
	scheme := "http"
	if d.deployConfig.TLS {
		scheme = "https"
	}
	host := fmt.Sprintf("%s://%s:%d", scheme, d.deployConfig.ServerIPs[0],
		d.deployConfig.ServerPort)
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
	d.deployConfig.DefaultImageRegistry = constatns.DefaultImageRegistryName
	if err := uploadDeployConfig(c, d.deployConfig); err != nil {
		return err
	}
	if err := uploadDeliveryPolicy(c); err != nil {
		return err
	}
	if err := uploadCerts(c); err != nil {
		return err
	}
	if err := cfg.Dump(); err != nil {
		return err
	}
	if err := d.sendDefaultAdminConf(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), d.deployConfig.KCServerHealthCheckTimeout)
	defer cancel()
	return d.waitAgentsReady(ctx, c, agentsStartedAt, d.agentServiceRunning)
}

func (d *DeployOptions) sendDefaultAdminConf() error {
	return d.installFile(d.deployConfig.ServerIPs, options.DefaultConfigPath, filepath.Join(options.DefaultKcServerConfigPath, "admin.conf"))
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

func uploadDeployConfig(client *kc.Client, deployConfig *options.DeployConfig) error {
	dcData, err := yaml.Marshal(deployConfig)
	if err != nil {
		return err
	}
	dc := &v1.ConfigMap{
		TypeMeta: metav1.TypeMeta{
			Kind:       v1.KindConfigMap,
			APIVersion: v1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: constatns.DeployConfigConfigMapName,
		},
		Data: map[string]string{
			constatns.DeployConfigConfigMapKey: string(dcData),
		},
	}
	return createOrUpdateConfigMap(client, dc)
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

func uploadCerts(client *kc.Client) error {
	caPath := filepath.Join(options.HomeDIR, options.DefaultPath, options.DefaultCaPath)
	cacrt, err := os.ReadFile(fmt.Sprintf("%s/ca.crt", caPath))
	if err != nil {
		return err
	}
	cakey, err := os.ReadFile(fmt.Sprintf("%s/ca.key", caPath))
	if err != nil {
		return err
	}
	cacm := &v1.ConfigMap{
		TypeMeta: metav1.TypeMeta{
			Kind:       v1.KindConfigMap,
			APIVersion: v1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: constatns.KcCertsConfigMapName,
		},
		Data: map[string]string{
			"ca.crt": base64.StdEncoding.EncodeToString(cacrt),
			"ca.key": base64.StdEncoding.EncodeToString(cakey),
		},
	}
	if updateErr := createOrUpdateConfigMap(client, cacm); updateErr != nil {
		return updateErr
	}

	etcdPath := filepath.Join(options.HomeDIR, options.DefaultPath, options.DefaultEtcdPKIPath)
	etcdcrt, err := os.ReadFile(fmt.Sprintf("%s/etcd.crt", etcdPath))
	if err != nil {
		return err
	}
	etcdkey, err := os.ReadFile(fmt.Sprintf("%s/etcd.key", etcdPath))
	if err != nil {
		return err
	}
	etcdpeercrt, err := os.ReadFile(fmt.Sprintf("%s/etcd-peer.crt", etcdPath))
	if err != nil {
		return err
	}
	etcdpeerkey, err := os.ReadFile(fmt.Sprintf("%s/etcd-peer.key", etcdPath))
	if err != nil {
		return err
	}
	etcdclientcrt, err := os.ReadFile(fmt.Sprintf("%s/kc-server-etcd-client.crt", etcdPath))
	if err != nil {
		return err
	}
	etcdclientkey, err := os.ReadFile(fmt.Sprintf("%s/kc-server-etcd-client.key", etcdPath))
	if err != nil {
		return err
	}
	etcdhealthcheckcrt, err := os.ReadFile(fmt.Sprintf("%s/kube-etcd-healthcheck-client.crt", etcdPath))
	if err != nil {
		return err
	}
	etcdhealthcheckkey, err := os.ReadFile(fmt.Sprintf("%s/kube-etcd-healthcheck-client.key", etcdPath))
	if err != nil {
		return err
	}
	etcdcm := &v1.ConfigMap{
		TypeMeta: metav1.TypeMeta{
			Kind:       v1.KindConfigMap,
			APIVersion: v1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: constatns.KcEtcdCertsConfigMapName,
		},
		Data: map[string]string{
			"etcd.crt":                         base64.StdEncoding.EncodeToString(etcdcrt),
			"etcd.key":                         base64.StdEncoding.EncodeToString(etcdkey),
			"etcd-peer.crt":                    base64.StdEncoding.EncodeToString(etcdpeercrt),
			"etcd-peer.key":                    base64.StdEncoding.EncodeToString(etcdpeerkey),
			"kc-server-etcd-client.crt":        base64.StdEncoding.EncodeToString(etcdclientcrt),
			"kc-server-etcd-client.key":        base64.StdEncoding.EncodeToString(etcdclientkey),
			"kube-etcd-healthcheck-client.crt": base64.StdEncoding.EncodeToString(etcdhealthcheckcrt),
			"kube-etcd-healthcheck-client.key": base64.StdEncoding.EncodeToString(etcdhealthcheckkey),
		},
	}
	return createOrUpdateConfigMap(client, etcdcm)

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
	case d.packageRegistryFlag != "" || d.packageRegistryFiles.Specified():
		return "flag"
	default:
		return "deploy-config"
	}
}

// precheckPackageRegistry verifies the effective package registry is reachable
// and carries the bootstrap catalog before touching any node. Offline or
// mirror environments must fail here quickly with actionable guidance instead
// of timing out later during package transfer.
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
	if _, err = crane.ListTags(d.packageRegistryConfig.Registry+"/"+deliveryapis.PackageRepository("bootstrap", "kubeclipper"), opts...); err != nil {
		return d.packageRegistryPrecheckError(err)
	}
	logger.Infof("============>PACKAGE-REGISTRY PRECHECK OK!")
	return nil
}

func (d *DeployOptions) packageRegistryPrecheckError(cause error) error {
	return fmt.Errorf("PACKAGE-REGISTRY PRECHECK FAILED: package registry %q (%s) is unreachable or missing the bootstrap catalog: %w; "+
		"run 'kcctl registry sync' or offline 'kcctl registry import --bundle <file>' to mirror the release into a local registry "+
		"and pass --package-registry <that registry>",
		d.deployConfig.PackageRegistry, d.packageRegistrySource(), cause)
}
