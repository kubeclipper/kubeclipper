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
	"crypto/x509"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	clientv3 "go.etcd.io/etcd/client/v3"
	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

type fakeEtcdHealthClient struct {
	getErr error
	keys   []string
}

func (c *fakeEtcdHealthClient) Get(_ context.Context, key string, _ ...clientv3.OpOption) (*clientv3.GetResponse, error) {
	c.keys = append(c.keys, key)
	return &clientv3.GetResponse{}, c.getErr
}

func (*fakeEtcdHealthClient) Close() error {
	return nil
}

func TestPrecheckServiceDoesNotIgnoreFailureWithAssumeYes(t *testing.T) {
	originalAssumeYes := options.AssumeYes
	options.AssumeYes = true
	t.Cleanup(func() { options.AssumeYes = originalAssumeYes })

	d := NewDeployOptions(options.IOStreams{})
	err := d.precheckService("test", []string{"192.0.2.1"}, func(*sshutils.SSH, string) error {
		return errors.New("precheck failed")
	})
	if err == nil {
		t.Fatal("precheckService() succeeded with --assumeyes after a precheck failure")
	}
	if !strings.Contains(err.Error(), "check: test") || !strings.Contains(err.Error(), "node: [192.0.2.1]") || !strings.Contains(err.Error(), "reason: precheck failed") {
		t.Fatalf("precheckService() error = %v, want check, node, and root cause", err)
	}
}

func TestDeployPrecheckErrorFormatsServiceFailure(t *testing.T) {
	failure := &precheckFailure{
		check: "kc-etcd",
		node:  "[server+agent@172.16.131.208]",
		cause: &existingServiceError{
			name:  "kc-etcd",
			state: systemdUnitState{load: "loaded", active: "active", sub: "running"},
		},
	}
	wrapped := deploymentStage("preflight", "", func() error { return failure })
	if !strings.Contains((&deployPrecheckError{cause: wrapped}).Error(), "clean old environment") {
		t.Fatal("missing cleanup advice after stage wrapping")
	}
	err := (&deployPrecheckError{cause: failure}).Error()
	want := "deploy precheck failed:\n" +
		"  check: kc-etcd\n" +
		"  node: [server+agent@172.16.131.208]\n" +
		"  reason: kc-etcd.service already exists\n" +
		"  state: load=loaded, active=active, sub=running\n" +
		"clean old environment before deploying"
	if err != want {
		t.Fatalf("deploy precheck error = %q, want %q", err, want)
	}
}

func TestParseSystemdUnitState(t *testing.T) {
	state, err := parseSystemdUnitState("loaded\nactive\nrunning\n")
	if err != nil {
		t.Fatalf("parseSystemdUnitState() error = %v", err)
	}
	if got, want := state, (systemdUnitState{load: "loaded", active: "active", sub: "running"}); got != want {
		t.Fatalf("parseSystemdUnitState() = %#v, want %#v", got, want)
	}
	if _, err := parseSystemdUnitState("loaded\nactive"); err == nil {
		t.Fatal("parseSystemdUnitState() succeeded with incomplete state")
	}
}

func TestTimeSyncPrecheckSupportsSystemdTimesyncd(t *testing.T) {
	if !strings.Contains(timeSyncPrecheckCommand, "systemd-timesyncd") {
		t.Fatalf("time synchronization precheck must support systemd-timesyncd: %q", timeSyncPrecheckCommand)
	}
}

func TestCheckEtcdEndpoints(t *testing.T) {
	endpoints := []string{"192.0.2.10:12379", "192.0.2.11:12379"}
	t.Run("all endpoints healthy", func(t *testing.T) {
		clients := []*fakeEtcdHealthClient{{}, {}}
		if err := checkEtcdEndpoints(context.Background(), []etcdHealthClient{clients[0], clients[1]}, endpoints); err != nil {
			t.Fatalf("checkEtcdEndpoints() error = %v", err)
		}
		for _, client := range clients {
			if !reflect.DeepEqual(client.keys, []string{"health"}) {
				t.Fatalf("health check keys = %v, want [health]", client.keys)
			}
		}
	})

	t.Run("endpoint unhealthy", func(t *testing.T) {
		clients := []etcdHealthClient{&fakeEtcdHealthClient{}, &fakeEtcdHealthClient{getErr: errors.New("connection refused")}}
		err := checkEtcdEndpoints(context.Background(), clients, endpoints)
		if err == nil || !strings.Contains(err.Error(), endpoints[1]) {
			t.Fatalf("checkEtcdEndpoints() error = %v, want endpoint %q", err, endpoints[1])
		}
	})
}

func TestDeployOptionsEtcdEndpoints(t *testing.T) {
	d := NewDeployOptions(options.IOStreams{})
	d.deployConfig.ServerIPs = []string{"192.0.2.10", "192.0.2.11"}
	d.deployConfig.EtcdConfig.ClientPort = 22379

	if got, want := d.etcdEndpoints(), []string{"192.0.2.10:22379", "192.0.2.11:22379"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("etcdEndpoints() = %v, want %v", got, want)
	}
}

func TestDeployOptionsCompleteGeneratesAuthenticationJWTSecret(t *testing.T) {
	d := NewDeployOptions(options.IOStreams{})
	d.deployConfig.ServerIPs = []string{"192.0.2.10"}
	d.deployConfig.AuthenticationOpts.JwtSecret = ""

	if err := d.Complete(); err != nil {
		t.Fatalf("Complete() error = %v", err)
	}
	if d.deployConfig.AuthenticationOpts.JwtSecret == "" {
		t.Fatal("Complete() did not generate authentication JWT secret")
	}
	if errs := d.deployConfig.AuthenticationOpts.Validate(); len(errs) != 0 {
		t.Fatalf("generated authentication options are invalid: %v", errs)
	}
	content, err := d.deployConfig.GetKcServerConfigTemplateContent("192.0.2.10")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "jwtSecret: "+strconv.Quote(d.deployConfig.AuthenticationOpts.JwtSecret)) {
		t.Fatal("server config does not contain the generated JWT secret")
	}
}

func TestWriteLocalDeployConfig(t *testing.T) {
	dir := t.TempDir()
	originalPath := options.DefaultDeployConfigPath
	options.DefaultDeployConfigPath = filepath.Join(dir, options.DefaultDeployConfig)
	t.Cleanup(func() { options.DefaultDeployConfigPath = originalPath })

	input := filepath.Join(dir, "input.yaml")
	data := []byte("# keep this input file\nserverIPs: [192.0.2.10]\netcd:\n  dataDir: /data/kc-etcd\n")
	if err := os.WriteFile(input, data, 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G306 -- The synthetic fixture represents an old, less restrictive cache.
	if err := os.WriteFile(options.DefaultDeployConfigPath, []byte("old cache"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := options.NewDeployOptions()
	cfg.Config = input
	if err := cfg.Complete(); err != nil {
		t.Fatal(err)
	}
	cfg.Agents.Add("192.0.2.11", options.Metadata{Region: cfg.DefaultRegion})
	cfg.SSHConfig.PkFile = "test-id"
	cfg.SSHConfig.PrivateKey = "already loaded from key file"
	if err := writeLocalDeployConfig(cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	if got, err := os.ReadFile(input); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("input changed: %q, %v", got, err)
	}
	info, err := os.Stat(options.DefaultDeployConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("recovery config mode = %o, want 0600", info.Mode().Perm())
	}
	recovery := options.NewDeployOptions()
	recovery.Config = options.DefaultDeployConfigPath
	if err := recovery.Complete(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(recovery.ServerIPs, cfg.ServerIPs) || !recovery.Agents.Exists("192.0.2.11") ||
		recovery.EtcdConfig.DataDir != "/data/kc-etcd" || !filepath.IsAbs(recovery.SSHConfig.PkFile) ||
		recovery.SSHConfig.PrivateKey != "" {
		t.Fatalf("unexpected recovery configuration for %s", input)
	}
}

func TestRunDeployRequiresRecoveryFileBeforeWritingCertificates(t *testing.T) {
	dir := t.TempDir()
	oldHome, oldPath := options.HomeDIR, options.DefaultDeployConfigPath
	options.HomeDIR = dir
	options.DefaultDeployConfigPath = filepath.Join(dir, "blocking-file", options.DefaultDeployConfig)
	t.Cleanup(func() { options.HomeDIR, options.DefaultDeployConfigPath = oldHome, oldPath })
	if err := os.WriteFile(filepath.Dir(options.DefaultDeployConfigPath), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	d := NewDeployOptions(options.IOStreams{})
	if err := d.RunDeploy(); err == nil || !strings.Contains(err.Error(), "save deployment recovery config") {
		t.Fatalf("RunDeploy() error = %v, want recovery config write error", err)
	}
	if _, err := os.Stat(filepath.Join(dir, options.DefaultPath)); !os.IsNotExist(err) {
		t.Fatalf("deployment created files before saving the recovery config: %v", err)
	}
}

func TestDeployOptionsValidateTempDir(t *testing.T) {
	for _, tt := range []struct {
		name    string
		tempDir string
		wantErr string
	}{
		{name: "absolute path", tempDir: "/var/lib/kubeclipper/tmp"},
		{name: "relative path", tempDir: "kubeclipper/tmp", wantErr: "absolute"},
		{name: "filesystem root", tempDir: "/", wantErr: "must not be the filesystem root"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := NewDeployOptions(options.IOStreams{})
			d.aio = true
			d.deployConfig.Pkg = "/tmp/kc-amd64.tar.gz"
			d.deployConfig.ServerIPs = []string{"192.0.2.10"}
			d.deployConfig.TempDir = tt.tempDir
			if err := d.Complete(); err != nil {
				t.Fatal(err)
			}

			err := d.ValidateArgs()
			if tt.wantErr == "" && err != nil {
				t.Fatalf("ValidateArgs() error = %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("ValidateArgs() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestKcServerConfigUsesAuthenticationJWTSecret(t *testing.T) {
	d := NewDeployOptions(options.IOStreams{})
	d.deployConfig.ServerIPs = []string{"192.0.2.10"}
	d.deployConfig.AuthenticationOpts.JwtSecret = "authentication-secret"

	content, err := d.deployConfig.GetKcServerConfigTemplateContent("192.0.2.10")
	if err != nil {
		t.Fatalf("GetKcServerConfigTemplateContent() error = %v", err)
	}
	if !strings.Contains(content, `jwtSecret: "authentication-secret"`) {
		t.Fatalf("server config does not use authentication JWT secret:\n%s", content)
	}
}

func TestKcServerCertificateUsesAuthenticatedServerIdentity(t *testing.T) {
	certs := kcServerCertList([]string{options.KCServerAltName}, map[string][]x509.ExtKeyUsage{
		options.KCServer: {x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	})
	if len(certs) != 1 {
		t.Fatalf("expected one kc-server certificate, got %d", len(certs))
	}
	if certs[0].BaseName != options.KCServer {
		t.Fatalf("certificate file basename = %q, want %q", certs[0].BaseName, options.KCServer)
	}
	if certs[0].CommonName != kcServerClientIdentity {
		t.Fatalf("certificate common name = %q, want %q", certs[0].CommonName, kcServerClientIdentity)
	}
}

func TestDeployOptions_getEtcdTemplateContent(t *testing.T) {
	d := NewDeployOptions(options.IOStreams{})
	d.deployConfig.ServerIPs = []string{"192.168.234.3", "192.168.234.4", "192.168.234.5"}
	d.servers = map[string]string{
		"192.168.234.3": "master1",
		"192.168.234.4": "master2",
		"192.168.234.5": "master3",
	}

	for _, s := range d.deployConfig.ServerIPs {
		data, err := d.etcdConfig(s, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"name: " + strconv.Quote(d.servers[s]), "master1=https://192.168.234.3:12380,master2=https://192.168.234.4:12380,master3=https://192.168.234.5:12380", "http://127.0.0.1:12381", "https://127.0.0.1:12379,https://" + s + ":12379"} {
			if !strings.Contains(data, want) {
				t.Fatalf("missing %q in %s", want, data)
			}
		}
		if strings.Count(data, "client-cert-auth: true") != 2 {
			t.Fatal("both listeners require mTLS")
		}
	}
}

func TestDeployOptions_getKcServerConfigTemplateContent(t *testing.T) {
	d := NewDeployOptions(options.IOStreams{})
	d.deployConfig.ServerIPs = []string{"192.168.234.3", "192.168.234.4", "192.168.234.5"}
	d.servers = map[string]string{
		"192.168.234.3": "master1",
		"192.168.234.4": "master2",
		"192.168.234.5": "master3",
	}

	for _, s := range d.deployConfig.ServerIPs {
		t.Log(d.deployConfig.GetKcServerConfigTemplateContent(s))
	}
}

func TestDeployOptions_getKcAgentConfigTemplateContent(t *testing.T) {
	d := NewDeployOptions(options.IOStreams{})
	d.deployConfig.ServerIPs = []string{"192.168.234.3", "192.168.234.4", "192.168.234.5"}
	d.servers = map[string]string{
		"192.168.234.3": "master1",
		"192.168.234.4": "master2",
		"192.168.234.5": "master3",
	}
	metadata := options.Metadata{
		Region:  d.deployConfig.DefaultRegion,
		FloatIP: "1.1.1.1",
	}
	for range d.deployConfig.ServerIPs {
		metadata.AgentID = uuid.New().String()
		t.Log(d.deployConfig.GetKcAgentConfigTemplateContent(metadata))
	}
}

func TestDeployOptions_getKcConsoleTemplateContent(t *testing.T) {
	d := NewDeployOptions(options.IOStreams{})
	d.deployConfig.ServerIPs = []string{"192.168.234.3", "192.168.234.4", "192.168.234.5"}
	d.servers = map[string]string{
		"192.168.234.3": "master1",
		"192.168.234.4": "master2",
		"192.168.234.5": "master3",
	}

	data, err := d.getKcConsoleTemplateContent()
	if err != nil || !strings.Contains(data, "tls_trust_pool file") {
		t.Fatalf("console config: %v %s", err, data)
	}
}

func TestDeployOptions_nodeRole(t *testing.T) {
	tests := []struct {
		name      string
		serverIPs []string
		agentIPs  []string
		queryIP   string
		wantRole  string
	}{
		{
			name:      "server only",
			serverIPs: []string{"10.0.0.1", "10.0.0.2"},
			agentIPs:  []string{"10.0.0.3"},
			queryIP:   "10.0.0.1",
			wantRole:  "server",
		},
		{
			name:      "agent only",
			serverIPs: []string{"10.0.0.1"},
			agentIPs:  []string{"10.0.0.2", "10.0.0.3"},
			queryIP:   "10.0.0.2",
			wantRole:  "agent",
		},
		{
			name:      "AIO node is server+agent",
			serverIPs: []string{"10.0.0.1"},
			agentIPs:  []string{"10.0.0.1", "10.0.0.2"},
			queryIP:   "10.0.0.1",
			wantRole:  "server+agent",
		},
		{
			name:      "unknown IP returns empty",
			serverIPs: []string{"10.0.0.1"},
			agentIPs:  []string{"10.0.0.2"},
			queryIP:   "10.0.0.99",
			wantRole:  "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := NewDeployOptions(options.IOStreams{})
			d.deployConfig.ServerIPs = tt.serverIPs
			d.deployConfig.Agents = make(options.Agents)
			for _, ip := range tt.agentIPs {
				d.deployConfig.Agents[ip] = options.Metadata{}
			}
			got := d.nodeRole(tt.queryIP)
			if got != tt.wantRole {
				t.Errorf("nodeRole(%q) = %q, want %q", tt.queryIP, got, tt.wantRole)
			}
		})
	}
}

func TestPortChecks(t *testing.T) {
	output := "LISTEN 0 4096 [::]:12379 [::]:*\ntcp 0 0 0.0.0.0:8080 0.0.0.0:* LISTEN\nLISTEN 0 12 *:12345 *:123"
	err := checkListeners(output, []servicePort{{12379, "etcd"}, {8080, "console"}, {123, "unused"}})
	if err == nil || !strings.Contains(err.Error(), "etcd") || !strings.Contains(err.Error(), "console") || strings.Contains(err.Error(), "unused") {
		t.Fatalf("incorrect conflicts: %v", err)
	}
	d := NewDeployOptions(options.IOStreams{})
	if err := d.generateAuthenticationJWTSecret(); err != nil {
		t.Fatal(err)
	}
	d.aio = true
	c := d.deployConfig
	c.Pkg = "kc.tar.gz"
	c.ServerIPs = []string{"192.0.2.1"}
	agent := options.Metadata{AgentLogPort: c.ConsolePort}
	c.Agents = options.Agents{"192.0.2.2": agent}
	if err := d.ValidateArgs(); err != nil {
		t.Fatal(err)
	}
	c.Agents[c.ServerIPs[0]] = agent
	if err := d.ValidateArgs(); err == nil || !strings.Contains(err.Error(), "share port") {
		t.Fatalf("expected shared port error: %v", err)
	}
}

func TestRunOnNodesCollectsFailures(t *testing.T) {
	hosts := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"}
	err := runOnNodes("start", hosts, func(host string) error {
		if host == "a" {
			time.Sleep(time.Millisecond)
			return context.DeadlineExceeded
		}
		if host == "i" {
			return context.Canceled
		}
		return nil
	})
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, context.Canceled) || !strings.HasPrefix(err.Error(), "start [a]") {
		t.Fatalf("expected both failures in host order: %v", err)
	}
}

func TestServerYAML(t *testing.T) {
	c := options.NewDeployOptions()
	c.ServerIPs = []string{"192.0.2.1", "192.0.2.2", "192.0.2.3"}
	c.AuthenticationOpts.JwtSecret = "abc: #x\n\"<&'$"
	data, err := c.GetKcServerConfigTemplateContent(c.ServerIPs[1])
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Authentication struct{ JWTSecret string }
		Etcd           struct{ ServerList []string }
	}
	if err := yaml.Unmarshal([]byte(data), &out); err != nil {
		t.Fatal(err)
	}
	if out.Authentication.JWTSecret != c.AuthenticationOpts.JwtSecret || !reflect.DeepEqual(out.Etcd.ServerList, []string{"192.0.2.2:12379", "192.0.2.1:12379", "192.0.2.3:12379"}) {
		t.Fatalf("incorrect server config, endpoints %v", out.Etcd.ServerList)
	}
}

func TestPreRunRejectsExistingEtcd(t *testing.T) {
	d := NewDeployOptions(options.IOStreams{})
	d.deployConfig.ServerIPs = []string{"127.0.0.1"}
	d.deployConfig.EtcdConfig.DataDir = t.TempDir()
	if err := os.Mkdir(d.deployConfig.EtcdConfig.DataDir+"/member", 0700); err != nil {
		t.Fatal(err)
	}
	if err := d.preRun(); err == nil || !strings.Contains(err.Error(), "refusing to bootstrap") {
		t.Fatalf("existing etcd data not protected: %v", err)
	}
}

func TestStagePackageBeforeInstall(t *testing.T) {
	d := NewDeployOptions(options.IOStreams{})
	dir := t.TempDir()
	d.deployConfig.ServerIPs = []string{"127.0.0.1"}
	d.allNodes = d.deployConfig.ServerIPs
	d.deployConfig.TempDir = dir
	d.deployConfig.Pkg = filepath.Join(dir, "kc.tar.gz")
	d.workDir = filepath.Join(dir, "kc-deploy-test")
	for _, sub := range []string{"kc/bin", "kc/resource", "kc/kc-console"} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, sub), 0700))
	}
	for _, file := range []string{"bin/kubeclipper-agent", "bin/kubeclipper-server", "bin/etcd", "bin/etcdctl", "bin/etcdutl", "bin/caddy", "kc-console/index.html", "resource/metadata.json"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "kc", file), []byte("fixture"), 0600))
	}
	release := `{"kc":"v1.8.0","arch":"` + runtime.GOARCH + `","kubernetes":"v1.38.0","containerd":"2.3.8","calico":"v3.33.1","etcd":"3.6.18","caddy":"2.11.9","registry":"3.1.4"}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kc", "release.json"), []byte(release), 0600))
	cmd := exec.CommandContext(t.Context(), "sh", "-c", "sha256sum release.json bin/* >SHA256SUMS")
	cmd.Dir = filepath.Join(dir, "kc")
	require.NoError(t, cmd.Run())
	stage := func() error {
		if out, err := exec.CommandContext(t.Context(), "tar", "-czf", d.deployConfig.Pkg, "-C", dir, "kc").CombinedOutput(); err != nil { // #nosec G204 G702 -- tar reads a test-owned temporary fixture.
			t.Fatalf("tar: %v %s", err, out)
		}
		defer d.removeTempFile()
		return d.sendPackage()
	}
	require.Error(t, stage(), "accepted manifest missing Console and metadata")
	// A joining agent extracts only its binary and the manifests.
	partial := t.TempDir()
	require.NoError(t, exec.CommandContext(t.Context(), "tar", "-xf", d.deployConfig.Pkg, "-C", partial, // #nosec G204 -- test-owned fixture and temporary directory.
		"kc/release.json", "kc/SHA256SUMS", "kc/bin/kubeclipper-agent").Run())
	require.NoError(t, utils.VerifyNodePackage(nil, "", partial, false, true))
	agent := filepath.Join(partial, "kc", "bin", "kubeclipper-agent")
	require.NoError(t, os.WriteFile(agent, []byte("corrupted"), 0600))
	require.Error(t, utils.VerifyNodePackage(nil, "", partial, false, true))
	cmd = exec.CommandContext(t.Context(), "sh", "-c", "sha256sum kc-console/index.html resource/metadata.json >>SHA256SUMS")
	cmd.Dir = filepath.Join(dir, "kc")
	require.NoError(t, cmd.Run())
	require.NoError(t, stage())
	index := filepath.Join(dir, "kc", "kc-console", "index.html")
	require.NoError(t, os.WriteFile(index, []byte("corrupted"), 0600))
	require.Error(t, stage(), "accepted corrupted console")
	require.NoError(t, os.WriteFile(index, []byte("fixture"), 0600))
	require.NoError(t, os.Remove(filepath.Join(dir, "kc", "bin", "etcd")))
	if err := stage(); err == nil || !strings.Contains(err.Error(), "verify KC package") {
		t.Fatalf("missing etcd accepted: %v", err)
	}
	if _, err := os.Stat(d.workDir); !os.IsNotExist(err) {
		t.Fatalf("left staging files behind: %v", err)
	}
}

func TestAgentIdentityValidation(t *testing.T) {
	d := NewDeployOptions(options.IOStreams{})
	if err := d.generateAuthenticationJWTSecret(); err != nil {
		t.Fatal(err)
	}
	d.aio = true
	c := d.deployConfig
	c.Pkg = "kc.tar.gz"
	c.ServerIPs = []string{"192.0.2.1"}
	c.Agents = options.Agents{"192.0.2.2": {AgentID: "shared"}, "192.0.2.3": {AgentID: "shared"}}
	if err := d.ValidateArgs(); err == nil || !strings.Contains(err.Error(), "duplicate agent ID") {
		t.Fatalf("duplicate identity: %v", err)
	}
	c.Agents["192.0.2.3"] = options.Metadata{AgentID: "../bad"}
	if err := d.ValidateArgs(); err == nil {
		t.Fatal("invalid certificate directory accepted")
	}
	c.Agents["192.0.2.3"] = options.Metadata{}
	if err := d.ValidateArgs(); err != nil {
		t.Fatal(err)
	}
	if c.EtcdHealthCheckTimeout != 2*time.Minute || c.KCServerHealthCheckTimeout != 30*time.Second {
		t.Fatal("health timeouts are not independent")
	}
	c.EtcdHealthCheckTimeout = 0
	if err := d.ValidateArgs(); err == nil {
		t.Fatal("invalid etcd timeout accepted")
	}
}

func TestTimePrecheckWithoutSudo(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte("#!/bin/sh\ntest \"$3\" = chronyd\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "systemctl"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	if err := precheckNtpFunc(&sshutils.SSH{User: "operator"}, ""); err != nil {
		t.Fatal(err)
	}
}

func TestDeploymentStageReportsJournal(t *testing.T) {
	err := deploymentStage("start", "kc-agent", func() error { return context.Canceled })
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "journalctl -u kc-agent") {
		t.Fatal(err)
	}
}

func TestDefaultPackageMatchesOSS(t *testing.T) {
	for input, want := range map[string]string{"": "release-1.8", "v1.8.0": "release-1.8", "master": "master"} {
		t.Setenv("KC_VERSION", input)
		d := NewDeployOptions(options.IOStreams{})
		d.deployConfig.ServerIPs = []string{"192.0.2.1"}
		if err := d.Complete(); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(d.deployConfig.Pkg, "/release/"+want+"/kc-"+runtime.GOARCH+".tar.gz") {
			t.Fatal(d.deployConfig.Pkg)
		}
	}
}
