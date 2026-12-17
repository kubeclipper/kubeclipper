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
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/homedir"

	"github.com/kubeclipper/kubeclipper/pkg/authentication/user"

	"github.com/kubeclipper/kubeclipper/pkg/constatns"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"

	"github.com/kubeclipper/kubeclipper/pkg/utils/autodetection"
	"github.com/kubeclipper/kubeclipper/pkg/utils/netutil"

	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/sethvargo/go-password/password"
	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/pkg/cli/sudo"

	"github.com/kubeclipper/kubeclipper/pkg/cli/config"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"

	"github.com/kubeclipper/kubeclipper/pkg/cli/logger"

	"github.com/spf13/cobra"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	certutils "github.com/kubeclipper/kubeclipper/pkg/utils/certs"
)

const (
	deployExamplePkg              = constatns.KubeClipperReleaseBaseURL + "/release-1.8/kc-amd64.tar.gz"
	kcServerClientIdentity        = "system:kc-server"
	serverUnitName                = "kc-server"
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

  Now only support offline install, so the --pkg parameter must be valid`
	deployExample = `
  # Deploy All-In-One use local host, etcd port will be set automatically. (client-12379 | peer-12380 | metrics-12381)
  kcctl deploy

  # Deploy AIO env and change etcd port
  kcctl deploy --server 192.168.234.3 --agent 192.168.234.3 --passwd 'YOUR-SSH-PASSWORD' --etcd-port 12379 --etcd-peer-port 12380 --etcd-metric-port 12381

  # Deploy HA env
  kcctl deploy --server 192.168.234.3,192.168.234.4,192.168.234.5 --agent 192.168.234.3 --passwd 'YOUR-SSH-PASSWORD' --etcd-port 12379 --etcd-peer-port 12380 --etcd-metric-port 12381

  # Deploy env use SSH key instead of password
  kcctl deploy --server 192.168.234.3 --agent 192.168.234.3 --pk-file ~/.ssh/id_rsa --pkg kc-minimal.tar.gz

  # Deploy env use remove http/https resource server
  kcctl deploy --server 192.168.234.3 --agent 192.168.234.3 \
    --pk-file ~/.ssh/id_rsa \
    --pkg ` + deployExamplePkg + `

  # Deploy env with many agent node in same region.
  kcctl deploy --server 192.168.234.3 --agent us-west-1:192.168.10.123,192.168.10.124 \
    --pk-file ~/.ssh/id_rsa \
    --pkg ` + deployExamplePkg + `

  # Deploy env with many agent node in different region.
  kcctl deploy --server 192.168.234.3 \
    --agent us-west-1:1.1.1.1,1.1.1.2 --agent us-west-2:1.1.1.3 \
    --pk-file ~/.ssh/id_rsa \
    --pkg ` + deployExamplePkg + `

  # Deploy env with many agent node which has orderly ip.
  # this will add 10 agent,1.1.1.1, 1.1.1.2, ... 1.1.1.10.
  kcctl deploy --server 192.168.234.3 --agent us-west-1:1.1.1.1-1.1.1.10 \
    --pk-file ~/.ssh/id_rsa \
    --pkg ` + deployExamplePkg + `
  
  # Deploy env with many agent nodes and specify ip detect method for these nodes
  kcctl deploy --server 192.168.234.3 --agent 192.168.234.3,192.168.234.4 \
    --ip-detect=interface=eth0 --pk-file ~/.ssh/id_rsa \
    --pkg ` + deployExamplePkg + `

  # Deploy env with many agent nodes and specify node ip detect method for these nodes, used for routing between nodes in the kubernetes cluster
  kcctl deploy --server 192.168.234.3 --agent 192.168.234.3,192.168.234.4 \
    --node-ip-detect=interface=eth1 --pk-file ~/.ssh/id_rsa \
    --pkg ` + deployExamplePkg + `

  # Deploy from config.
  kcctl deploy --deploy-config deploy-config.yaml
  # Deploy and config fip to agent node.
  kcctl deploy --server 172.20.149.198 --agent us-west-1:10.0.0.10 --agent us-west-2:20.0.0.11 --fip 10.0.0.10:172.20.149.199 --fip 20.0.0.11:172.20.149.200

  Please read 'kcctl deploy -h' get more deploy flags`
	defaultPkg = constatns.KubeClipperReleaseBaseURL + "/%s/kc-%s.tar.gz"
)

type DeployOptions struct {
	options.IOStreams
	deployConfig *options.DeployConfig
	allNodes     []string
	servers      map[string]string
	etcdConfigs  map[string]string
	workDir      string
	agents       []string // user input's agents,maybe with region,need to parse.
	fips         []string // ip:fip
	aio          bool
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
	flags.StringVar(&auth.InitialPassword, "initial-password", auth.InitialPassword, "admin user password")
	o.deployConfig.AddFlags(cmd.Flags())
	o.deployConfig.AuditOpts.AddFlags(cmd.Flags())

	cmd.AddCommand(NewCmdDeployConfig(o))

	return cmd
}

func (d *DeployOptions) Complete() error {
	if err := d.deployConfig.Complete(); err != nil {
		return err
	}
	if err := d.generateAuthenticationJWTSecret(); err != nil {
		return err
	}
	if d.deployConfig.Pkg == "" {
		v := os.Getenv("KC_VERSION")
		// The tagged kcctl build and the total package use different OSS paths.
		if v == "" || v == "v1.8.0" {
			v = "release-1.8"
		}
		d.deployConfig.Pkg = fmt.Sprintf(defaultPkg, v, runtime.GOARCH)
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

	return nil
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
	if d.deployConfig.Pkg == "" {
		return fmt.Errorf("--pkg must be specified")
	}
	if d.deployConfig.TempDir == "" {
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
	for _, dir := range []string{d.deployConfig.TempDir, d.deployConfig.StaticServerPath, e.DataDir} {
		if !filepath.IsAbs(dir) || filepath.Clean(dir) == "/" || !utils.SafePackagePath(dir) {
			return fmt.Errorf("invalid deployment directory %q", dir)
		}
	}
	if !utils.SafePackagePath(utils.PackageName(d.deployConfig.Pkg)) {
		return fmt.Errorf("invalid package filename")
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
	timeSyncPrecheckCommand = `for service in chrony chronyd ntp ntpd systemd-timesyncd; ` +
		`do systemctl is-active --quiet "$service" && exit 0; done; exit 10`
	timeSyncServiceMissingExitCode = 10
)

var (
	precheckKcEtcdFunc                = generateCommonPreCheckFunc("kc-etcd")
	precheckKcServerFunc              = generateCommonPreCheckFunc(serverUnitName)
	precheckKcAgentFunc               = generateCommonPreCheckFunc("kc-agent")
	precheckNtpFunc      precheckFunc = func(sshConfig *sshutils.SSH, host string) error {
		ret, err := sshutils.SSHCmd(sshConfig, host, timeSyncPrecheckCommand)
		if ret.ExitCode == timeSyncServiceMissingExitCode {
			return fmt.Errorf("no supported time synchronization service is running (chrony, ntp, or systemd-timesyncd)")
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
			{c.ServerPort, serverUnitName}, {c.StaticServerPort, "kc-server-static"}, {c.ConsolePort, "kc-console"},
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

func generateCommonPreCheckFunc(name string) precheckFunc {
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
	if err := d.precheckService("kc-etcd", d.deployConfig.ServerIPs, precheckKcEtcdFunc); err != nil {
		return err
	}
	if err := d.precheckService("kc-console", d.deployConfig.ServerIPs, generateCommonPreCheckFunc("kc-console")); err != nil {
		return err
	}
	if err := d.precheckService(serverUnitName, d.deployConfig.ServerIPs, precheckKcServerFunc); err != nil {
		return err
	}
	if err := d.precheckService("kc-agent", d.allNodes, precheckKcAgentFunc); err != nil {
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
	if err := writeLocalDeployConfig(d.deployConfig); err != nil {
		return fmt.Errorf("save deployment recovery config: %w", err)
	}
	d.workDir = filepath.Join(d.deployConfig.TempDir, "kc-deploy-"+uuid.New().String())
	defer d.removeTempFile()
	for _, step := range []struct {
		name, unit string
		run        func() error
	}{
		{"stage and verify packages", "", d.sendPackage},
		{"issue and distribute certificates", "", d.generateAndSendCerts},
		{"install binaries", "", d.installBinaries},
		{"start kc-etcd", "kc-etcd", d.deployEtcd},
		{"wait for etcd quorum and members", "kc-etcd", d.waitEtcdReady},
		{"start kc-server", serverUnitName, d.deployKcServer},
		{"start kc-agent", "kc-agent", d.deployKcAgent},
		{"start kc-console", "kc-console", d.deployKcConsole},
		{"upload configuration", serverUnitName, d.uploadConfig},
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

func (d *DeployOptions) installBinaries() error {
	return runOnNodes("install KC binaries", d.allNodes, func(host string) error {
		var cmd strings.Builder
		cmd.WriteString("install -m 0755 -t /usr/local/bin/")
		for _, binary := range config.NodeBinaries(slices.Contains(d.deployConfig.ServerIPs, host)) {
			cmd.WriteString(" " + d.workDir + "/kc/bin/" + binary)
		}
		return d.run(host, "mkdir -p /usr/lib/systemd/system /usr/local/bin", cmd.String())
	})
}

func (d *DeployOptions) sendPackage() error {
	c := d.deployConfig
	hook := sshutils.Combine([]string{"chmod 0700 " + d.workDir,
		"tar -xf " + filepath.Join(d.workDir, utils.PackageName(c.Pkg)) + " -C " + d.workDir})
	if err := utils.SendPackageWithTempDir(c.SSHConfig, c.Pkg, d.allNodes, d.workDir, nil, &hook, c.TempDir); err != nil {
		return err
	}
	return runOnNodes("verify KC package", d.allNodes, func(host string) error {
		root := d.workDir + "/kc/"
		machine, err := sshutils.SSHCmd(c.SSHConfig, host, "uname -m")
		if err != nil {
			return err
		}
		release, err := sshutils.SSHCmdWithSudo(c.SSHConfig, host, "cat "+root+"release.json")
		if err != nil {
			return fmt.Errorf("missing KC release.json, use a v1.8 total package: %w", err)
		}
		if err := utils.ValidateRelease(release.Stdout, strings.TrimSpace(machine.Stdout)); err != nil {
			return err
		}
		server := slices.Contains(c.ServerIPs, host)
		required := []string{"release.json"}
		for _, binary := range config.NodeBinaries(server) {
			required = append(required, "bin/"+binary)
		}
		if server {
			required = append(required, "kc-console/index.html", "resource/metadata.json")
		}
		// The manifest uses the standard sha256sum format (64 hex digits and two separators).
		cmds := []string{"cd " + root, "sha256sum --strict -c --quiet SHA256SUMS"}
		for _, file := range required {
			cmds = append(cmds, "test -s "+file, "cut -c67- SHA256SUMS | grep -Fxq -- "+file)
		}
		return d.run(host, sshutils.WrapSh(sshutils.Combine(cmds)))
	})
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
		return utils.PrepareService(d.deployConfig.SSHConfig, host, "kc-etcd", config.EtcdServiceTmpl, false)
	}); err != nil {
		return err
	}
	// Type=notify waits for quorum. Queue all members before polling their endpoints.
	return runOnNodes("start kc-etcd", hosts, func(host string) error { return d.run(host, "systemctl --no-block start kc-etcd") })
}

type etcdHealthClient interface {
	Get(ctx context.Context, key string, opts ...clientv3.OpOption) (*clientv3.GetResponse, error)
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

func newEtcdHealthClients(endpoints []string, tlsConfig *tls.Config) ([]etcdHealthClient, error) {
	clients := make([]etcdHealthClient, 0, len(endpoints))
	for _, endpoint := range endpoints {
		client, err := clientv3.New(clientv3.Config{
			Endpoints:   []string{endpoint},
			DialTimeout: serviceHealthCheckTimeout,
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
		_, err := clients[i].Get(requestCtx, "health")
		cancel()
		if err != nil {
			return fmt.Errorf("endpoint %s is unhealthy: %w", endpoint, err)
		}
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
		dst := d.deployConfig.StaticServerPath
		if err := d.run(host,
			"mkdir -p "+dst+"/kc", "cp -rf "+d.workDir+"/kc/resource/. "+dst+"/", "cp -rf "+d.workDir+"/kc/bin/. "+dst+"/kc/"); err != nil {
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
	return runOnNodes("kc-console", d.deployConfig.ServerIPs, func(host string) error {
		if err := sshutils.InstallConfig(d.deployConfig.SSHConfig, host, "/etc/kc-console/Caddyfile", data+"\n"); err != nil {
			return err
		}
		if err := d.run(host, "mkdir -p /etc/kc-console/dist", "cp -rf "+d.workDir+"/kc/kc-console/. /etc/kc-console/dist/"); err != nil {
			return err
		}
		if err := utils.PrepareService(d.deployConfig.SSHConfig, host, "kc-console", config.KcConsoleServiceTmpl, true); err != nil {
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
	return runOnNodes("kc-agent", d.deployConfig.Agents.ListIP(), func(host string) error {
		data, err := d.deployConfig.GetKcAgentConfigTemplateContent(d.deployConfig.Agents[host])
		if err != nil {
			return err
		}
		if installErr := sshutils.InstallConfig(d.deployConfig.SSHConfig, host,
			"/etc/kubeclipper-agent/kubeclipper-agent.yaml", data); installErr != nil {
			return installErr
		}
		if serviceErr := utils.PrepareService(d.deployConfig.SSHConfig, host, "kc-agent", config.KcAgentService, true); serviceErr != nil {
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

func (d *DeployOptions) uploadConfig() error {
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
	if uploadErr := uploadDeployConfig(c, d.deployConfig); uploadErr != nil {
		return uploadErr
	}
	if certErr := uploadCerts(c); certErr != nil {
		return certErr
	}
	if err := cfg.Dump(); err != nil {
		return err
	}
	return d.sendDefaultAdminConf()
}

func (d *DeployOptions) sendDefaultAdminConf() error {
	return d.installFile(d.deployConfig.ServerIPs, options.DefaultConfigPath, filepath.Join(options.DefaultKcServerConfigPath, "admin.conf"))
}

func createOrUpdateConfigMap(client *kc.Client, cm *v1.ConfigMap) error {
	existing, err := client.DescribeConfigMap(context.TODO(), cm.Name)
	if err == nil && len(existing.Items) > 0 {
		existingCM := existing.Items[0]
		existingCM.Data = cm.Data
		if _, err = client.UpdateConfigMap(context.TODO(), &existingCM); err != nil {
			return fmt.Errorf("update configmap %s: %w", cm.Name, err)
		}
		return nil
	}
	if _, err = client.CreateConfigMap(context.TODO(), cm); err != nil {
		return fmt.Errorf("create configmap %s: %w", cm.Name, err)
	}
	return nil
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
