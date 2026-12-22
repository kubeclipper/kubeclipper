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
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/crane"
	registryserver "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clientv3 "go.etcd.io/etcd/client/v3"
	yamlv2 "gopkg.in/yaml.v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/authentication/oauth"
	"github.com/kubeclipper/kubeclipper/pkg/constatns"
	deliveryregistry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

type fakeEtcdHealthClient struct {
	getErr error
	putErr error
	keys   []string
}

func (c *fakeEtcdHealthClient) Get(_ context.Context, key string, _ ...clientv3.OpOption) (*clientv3.GetResponse, error) {
	c.keys = append(c.keys, key)
	return &clientv3.GetResponse{}, c.getErr
}

func (c *fakeEtcdHealthClient) Put(_ context.Context, key, _ string, _ ...clientv3.OpOption) (*clientv3.PutResponse, error) {
	c.keys = append(c.keys, key)
	return &clientv3.PutResponse{}, c.putErr
}

func (*fakeEtcdHealthClient) Delete(_ context.Context, _ string, _ ...clientv3.OpOption) (*clientv3.DeleteResponse, error) {
	return &clientv3.DeleteResponse{}, nil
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
	err := (&deployPrecheckError{cause: &precheckFailure{
		check: "kc-etcd",
		node:  "[server+agent@172.16.131.208]",
		cause: &existingServiceError{
			name:  "kc-etcd",
			state: systemdUnitState{load: "loaded", active: "active", sub: "running"},
		},
	}}).Error()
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
			if len(client.keys) != 1 || !strings.HasPrefix(client.keys[0], "__kc_deploy_healthcheck__/") {
				t.Fatalf("write probe keys = %v, want one healthcheck probe key", client.keys)
			}
		}
	})

	t.Run("endpoint unhealthy", func(t *testing.T) {
		clients := []etcdHealthClient{&fakeEtcdHealthClient{}, &fakeEtcdHealthClient{putErr: errors.New("etcdserver: request timed out")}}
		err := checkEtcdEndpoints(context.Background(), clients, endpoints)
		if err == nil || !strings.Contains(err.Error(), endpoints[1]) || !strings.Contains(err.Error(), "write probe") {
			t.Fatalf("checkEtcdEndpoints() error = %v, want endpoint %q write probe failure", err, endpoints[1])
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
	if !strings.Contains(content, fmt.Sprintf("jwtSecret: %q", d.deployConfig.AuthenticationOpts.JwtSecret)) {
		t.Fatal("server config does not contain the generated JWT secret")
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
			d.deployConfig.PackageRegistry = "registry.example.test/kubeclipper"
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

func TestKcServerConfigIncludesOAuthOptions(t *testing.T) {
	const clientSecret = "kc-test-'quoted'&secret"
	d := NewDeployOptions(options.IOStreams{})
	d.deployConfig.AuthenticationOpts.OAuthOptions.AccessTokenMaxAge = 15 * time.Second
	d.deployConfig.AuthenticationOpts.OAuthOptions.IdentityProviders = []oauth.IdentityProviderOptions{{
		Name:          "r34-oidc",
		Type:          "OIDC",
		MappingMethod: oauth.MappingMethodAuto,
		Provider: oauth.DynamicOptions{
			"issuer":       "http://127.0.0.1:5556",
			"clientID":     "kc-test-client",
			"clientSecret": clientSecret,
			"endpoint": oauth.DynamicOptions{
				"authURL":       "https://issuer.example.test/auth?one=1&two=2",
				"endSessionURL": "",
			},
		},
	}}

	content, err := d.deployConfig.GetKcServerConfigTemplateContent("192.0.2.10")
	if err != nil {
		t.Fatalf("GetKcServerConfigTemplateContent() error = %v", err)
	}
	for _, want := range []string{
		"oauthOptions:",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("server config does not contain %q:\n%s", want, content)
		}
	}
	var got struct {
		Authentication struct {
			OAuthOptions oauth.Options `yaml:"oauthOptions"`
		} `yaml:"authentication"`
	}
	if err := yamlv2.Unmarshal([]byte(content), &got); err != nil {
		t.Fatalf("generated server config is invalid YAML: %v", err)
	}
	options := got.Authentication.OAuthOptions
	if options.AccessTokenMaxAge != 15*time.Second {
		t.Errorf("accessTokenMaxAge = %s, want 15s", options.AccessTokenMaxAge)
	}
	if len(options.IdentityProviders) != 1 {
		t.Fatalf("identityProviders = %d, want 1", len(options.IdentityProviders))
	}
	provider := options.IdentityProviders[0]
	if provider.Name != "r34-oidc" || provider.Provider["issuer"] != "http://127.0.0.1:5556" || provider.Provider["clientSecret"] != clientSecret {
		t.Errorf("OAuth provider options were not preserved: name=%q issuer=%v clientSecretMatches=%t", provider.Name, provider.Provider["issuer"], provider.Provider["clientSecret"] == clientSecret)
	}
	endpoint, ok := provider.Provider["endpoint"].(map[interface{}]interface{})
	if !ok || endpoint["endSessionURL"] != "" || endpoint["authURL"] != "https://issuer.example.test/auth?one=1&two=2" {
		t.Errorf("OIDC endpoints were not preserved: %#v", provider.Provider["endpoint"])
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
		t.Log(d.etcdConfig(s, false))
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

	t.Log(d.getKcConsoleTemplateContent())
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

func TestDeployOptionsValidateArgsDefaultsPackageRegistry(t *testing.T) {
	d := NewDeployOptions(options.IOStreams{})
	d.deployConfig.AuthenticationOpts.JwtSecret = "test-configured-secret"
	d.deployConfig.ServerIPs = []string{"10.0.0.1"}
	d.deployConfig.SSHConfig.Password = "secret"

	if err := d.ValidateArgs(); err != nil {
		t.Fatalf("ValidateArgs() unexpected error with unset package registry: %+v", err)
	}
	if d.deployConfig.PackageRegistry != deliveryregistry.DefaultPackageRegistry {
		t.Fatalf("package registry = %q, want default %q", d.deployConfig.PackageRegistry, deliveryregistry.DefaultPackageRegistry)
	}
	if !d.packageRegistryDefaulted {
		t.Fatal("ValidateArgs() did not mark the package registry as defaulted")
	}
	if got := d.packageRegistrySource(); got != "default" {
		t.Fatalf("packageRegistrySource() = %q, want default", got)
	}

	explicit := NewDeployOptions(options.IOStreams{})
	explicit.deployConfig.AuthenticationOpts.JwtSecret = "test-configured-secret"
	explicit.deployConfig.ServerIPs = []string{"10.0.0.1"}
	explicit.deployConfig.SSHConfig.Password = "secret"
	explicit.deployConfig.PackageRegistry = "registry.local:5000"
	if err := explicit.ValidateArgs(); err != nil {
		t.Fatalf("ValidateArgs() unexpected error: %+v", err)
	}
	if explicit.deployConfig.PackageRegistry != "registry.local:5000" {
		t.Fatal("explicit package registry was overwritten")
	}
}

func TestPrecheckRequiresDeclaredTagWithoutListing(t *testing.T) {
	manifest, err := releasemanifest.Load("")
	require.NoError(t, err)
	reg := registryserver.New()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/tags/list") {
			http.Error(w, "denied", http.StatusForbidden)
			return
		}
		reg.ServeHTTP(w, r)
	}))
	defer server.Close()
	prefix := strings.TrimPrefix(server.URL, "http://") + "/mirror"
	d := NewDeployOptions(options.IOStreams{})
	d.deployConfig.PackageRegistry = prefix
	d.packageRegistryConfig = &deliveryregistry.Config{Registry: prefix, Scheme: deliveryregistry.SchemeHTTP}
	ref := prefix + "/" + manifest.BootstrapArtifact("kubeclipper").Target
	require.NoError(t, crane.Push(empty.Image, prefix+"/package-kubeclipper:unrelated", crane.Insecure))
	err = d.precheckPackageRegistry()
	require.Error(t, err)
	require.Contains(t, err.Error(), ref)
	require.Contains(t, err.Error(), "404")
	require.NoError(t, crane.Push(empty.Image, ref, crane.Insecure))
	require.NoError(t, d.precheckPackageRegistry())
}

func TestPrecheckPackageRegistryFailureGuidance(t *testing.T) {
	d := NewDeployOptions(options.IOStreams{})
	d.deployConfig.PackageRegistry = "127.0.0.1:1"
	d.packageRegistryDefaulted = true
	d.packageRegistryConfig = &deliveryregistry.Config{Registry: "127.0.0.1:1", Scheme: deliveryregistry.SchemeHTTP}
	err := d.precheckPackageRegistry()
	if err == nil {
		t.Fatal("precheckPackageRegistry() succeeded against a dead registry")
	}
	for _, want := range []string{"127.0.0.1:1", "kcctl registry import", "--package-registry"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("precheck error %q missing guidance fragment %q", err.Error(), want)
		}
	}
}

func TestDeployOptionsValidateArgsDoesNotRequirePackage(t *testing.T) {
	d := NewDeployOptions(options.IOStreams{})
	d.deployConfig.AuthenticationOpts.JwtSecret = "test-configured-secret"
	d.deployConfig.ServerIPs = []string{"10.0.0.1"}
	d.deployConfig.SSHConfig.Password = "secret"
	d.deployConfig.PackageRegistry = "registry.local:5000"

	if err := d.ValidateArgs(); err != nil {
		t.Fatalf("ValidateArgs() unexpected error: %+v", err)
	}
}

func TestRetryConfigWriteSucceedsAfterTransient(t *testing.T) {
	calls := 0
	err := retryConfigWrite(func() error {
		calls++
		if calls < 3 {
			return errors.New("etcdserver: request timed out")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("retryConfigWrite = %v, want nil", err)
	}
	if calls != 3 {
		t.Fatalf("calls = %d, want 3", calls)
	}
}

func TestRetryConfigWriteStopsOnPermanentError(t *testing.T) {
	calls := 0
	err := retryConfigWrite(func() error {
		calls++
		return errors.New("access denied by policy")
	})
	if err == nil || calls != 1 {
		t.Fatalf("err=%v calls=%d, want immediate permanent failure", err, calls)
	}
}

func TestIsTransientConfigWrite(t *testing.T) {
	transient := []string{"etcdserver: request timed out", "503 Service Unavailable: Unavailable", "connection refused", "EOF", "etcdserver: no leader", "please try again"}
	for _, msg := range transient {
		if !isTransientConfigWrite(errors.New(msg)) {
			t.Errorf("%q classified as permanent", msg)
		}
	}
	if isTransientConfigWrite(errors.New("validation failed: bad kind")) {
		t.Error("permanent error classified as transient")
	}
}

// The deploy-config file must not discard an explicitly requested
// --initial-password: the file load replaces the authentication section and
// the flag used to bind straight into that struct (R21: the default password
// came back even with the flag set).
func TestCompleteReAppliesInitialPasswordFlag(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "deploy-config.yaml")
	body := `ssh:
  user: root
  port: 22
serverIPs:
- 10.0.0.1
agents:
  10.0.0.1:
    region: default
defaultRegion: default
packageRegistry: 172.16.131.146:5003
tls: true
`
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	d := NewDeployOptions(options.IOStreams{})
	d.deployConfig.Config = cfg
	d.agents = []string{"10.0.0.1"}
	d.initialPasswordFlag = "Custom1Pass"

	if err := d.Complete(); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if got := d.deployConfig.AuthenticationOpts.InitialPassword; got != "Custom1Pass" {
		t.Fatalf("initial password = %q, want the flag value", got)
	}
}

// Without the flag the deploy-config (or the built-in default) stays
// authoritative.
func TestCompleteKeepsConfigInitialPasswordWithoutFlag(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "deploy-config.yaml")
	body := `ssh:
  user: root
  port: 22
serverIPs:
- 10.0.0.1
agents:
  10.0.0.1:
    region: default
defaultRegion: default
packageRegistry: 172.16.131.146:5003
tls: true
authentication:
  initialPassword: FromConfig1
`
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	d := NewDeployOptions(options.IOStreams{})
	d.deployConfig.Config = cfg
	d.agents = []string{"10.0.0.1"}

	if err := d.Complete(); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if got := d.deployConfig.AuthenticationOpts.InitialPassword; got != "FromConfig1" {
		t.Fatalf("initial password = %q, want the config value", got)
	}
}

// The seeded default image registry resource must carry the scheme the
// registry actually answers on: containerd turns it into hosts.toml, and a
// mismatch fails every cluster image pull with "server gave HTTP response to
// HTTPS client" (observed live while the configured scheme defaulted to
// https against a plain-HTTP registry).

func TestDialDirectIgnoresProxyEnvironment(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("https_proxy", "http://127.0.0.1:1")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("listen on loopback: %v", err)
	}
	defer ln.Close()

	conn, err := dialDirect(context.Background(), ln.Addr().String())
	if err != nil {
		t.Fatalf("dialDirect bypassed proxy but failed: %v", err)
	}
	conn.Close()
}

// TestLiveNTPPrecheck executes the production check only when explicitly enabled.
func TestLiveNTPPrecheck(t *testing.T) {
	if os.Getenv("KC_READINESS_LIVE") != "1" {
		t.Skip("live acceptance is opt-in")
	}
	err := precheckNtpFunc(nil, "")
	want := os.Getenv("KC_READINESS_WANT")
	if want == "" {
		if err != nil {
			t.Fatal(err)
		}
	} else if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("want %q, got %v", want, err)
	}
	t.Logf("production NTP precheck: %v", err)
}

func TestLiveTimeLagPrecheck(t *testing.T) {
	if os.Getenv("KC_TIME_LAG_LIVE") != "1" {
		t.Skip("live KVM acceptance is opt-in")
	}
	d := NewDeployOptions(options.IOStreams{})
	d.allNodes = []string{os.Getenv("KC_TIME_LAG_HOST")}
	d.deployConfig.SSHConfig = &sshutils.SSH{User: "root", Port: 22, PkFile: os.Getenv("KC_TIME_LAG_KEY")}
	err := d.precheckTimeLag()
	want := os.Getenv("KC_TIME_LAG_WANT")
	if want == "" {
		if err != nil {
			t.Fatal(err)
		}
	} else if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("want %q, got %v", want, err)
	}
	t.Logf("production TIME-LAG precheck: %v", err)
}

func TestWaitAgentsReady(t *testing.T) {
	started := time.Now().UTC().Truncate(time.Second)
	readyNode := func(id, ip string, status v1.ConditionStatus, heartbeat time.Time) v1.Node {
		return v1.Node{ObjectMeta: metav1.ObjectMeta{Name: id}, Status: v1.NodeStatus{
			Ipv4DefaultIP: ip,
			Conditions:    []v1.NodeCondition{{Type: v1.NodeReady, Status: status, LastHeartbeatTime: metav1.NewTime(heartbeat)}},
		}}
	}
	first := readyNode("agent-a", "192.0.2.10", v1.ConditionTrue, started.Add(time.Second))
	second := readyNode("agent-b", "192.0.2.11", v1.ConditionTrue, started.Add(time.Second))
	for _, tt := range []struct {
		name         string
		nodes        []v1.Node
		apiStatus    int
		processErr   error
		blockProcess bool
		wantErr      string
	}{
		{name: "all agents ready", nodes: []v1.Node{first, second}},
		{name: "heartbeat then process exit", nodes: []v1.Node{first, second}, processErr: errors.New("process exited after heartbeat"), wantErr: "192.0.2.11"},
		{name: "process probe canceled", nodes: []v1.Node{first, second}, blockProcess: true, wantErr: "context deadline exceeded"},
		{name: "allowed node clock skew", nodes: []v1.Node{first, readyNode("agent-b", "192.0.2.11", v1.ConditionTrue, started.Add(-5*time.Second))}},
		{name: "missing agent", nodes: []v1.Node{first}, wantErr: "192.0.2.11"},
		{name: "stale readiness after process exit", nodes: []v1.Node{first, readyNode("agent-b", "192.0.2.11", v1.ConditionTrue, started.Add(-time.Minute))}, wantErr: "192.0.2.11"},
		{name: "agent not ready", nodes: []v1.Node{first, readyNode("agent-b", "192.0.2.11", v1.ConditionFalse, started.Add(time.Second))}, wantErr: "192.0.2.11"},
		{name: "wrong agent identity", nodes: []v1.Node{first, readyNode("old-agent-b", "192.0.2.11", v1.ConditionTrue, started.Add(time.Second))}, wantErr: "agent-b"},
		{name: "API unavailable", apiStatus: http.StatusServiceUnavailable, wantErr: "read kc-agent readiness"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasPrefix(r.URL.Query().Get("paging"), "limit=-1,") {
					t.Errorf("readiness must request all nodes, got %s", r.URL.RawQuery)
				}
				if r.URL.Path != kc.ListNodesPath {
					t.Errorf("unexpected readiness path %s", r.URL.Path)
				}
				if tt.apiStatus != 0 {
					w.WriteHeader(tt.apiStatus)
					return
				}
				if err := json.NewEncoder(w).Encode(kc.NodesList{Items: tt.nodes}); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			client, err := kc.NewClientWithOpts(kc.WithEndpoint(server.URL))
			if err != nil {
				t.Fatal(err)
			}
			d := NewDeployOptions(options.IOStreams{})
			d.deployConfig.Agents = options.Agents{"192.0.2.10": {AgentID: "agent-a"}, "192.0.2.11": {AgentID: "agent-b"}}
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			checked := make(map[string]bool)
			err = d.waitAgentsReady(ctx, client, started, func(ctx context.Context, host string) error {
				checked[host] = true
				if host == "192.0.2.11" {
					if tt.blockProcess {
						<-ctx.Done()
						return ctx.Err()
					}
					return tt.processErr
				}
				return nil
			})
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				if len(checked) != len(d.deployConfig.Agents) {
					t.Fatalf("only checked processes %v", checked)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) || !strings.Contains(err.Error(), "timed out") {
				t.Fatalf("waitAgentsReady = %v, want timeout with %q", err, tt.wantErr)
			}
		})
	}
}

func TestUploadDefaultRegistryPrefixAndReconcile(t *testing.T) {
	for _, prefix := range []string{"", "qualified/team"} {
		t.Run(prefix, func(t *testing.T) {
			registryServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
			defer registryServer.Close()
			host := strings.TrimPrefix(registryServer.URL, "https://")
			address := strings.TrimSuffix(host+"/"+prefix, "/")
			cfg := &deliveryregistry.Config{Registry: address, Scheme: "https", CA: "test-ca", Username: "test-user", Password: "test-password", SkipTLSVerify: true}
			current := v1.Registry{}
			creates, deletes := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.Method {
				case http.MethodGet:
					if current.Name == "" {
						w.WriteHeader(http.StatusNotFound)
						assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"code": 404, "reason": "NotFound", "message": "registry not found"}))
						return
					}
					visible := current.DeepCopy()
					if visible.RegistryAuth != nil {
						visible.RegistryAuth.Password = "******"
					}
					assert.NoError(t, json.NewEncoder(w).Encode(visible))
				case http.MethodDelete:
					deletes++
					current = v1.Registry{}
					w.WriteHeader(http.StatusOK)
				case http.MethodPost:
					creates++
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&current))
					visible := current.DeepCopy()
					if visible.RegistryAuth != nil {
						visible.RegistryAuth.Password = "******"
					}
					assert.NoError(t, json.NewEncoder(w).Encode(visible))
				default:
					t.Errorf("unexpected method %s", r.Method)
				}
			}))
			defer server.Close()
			client, err := kc.NewClientWithOpts(kc.WithEndpoint(server.URL))
			require.NoError(t, err)
			require.NoError(t, uploadDefaultRegistry(client, cfg))
			expected := v1.RegistrySpec{Host: host, RepositoryPrefix: prefix, Scheme: "https", CA: "test-ca", SkipVerify: true, RegistryAuth: &v1.RegistryAuth{Username: "test-user", Password: "test-password"}}
			require.Equal(t, constatns.DefaultImageRegistryName, current.Name)
			require.Equal(t, expected, current.RegistrySpec)
			require.NoError(t, uploadDefaultRegistry(client, cfg))
			if creates != 1 || deletes != 0 {
				t.Fatal("identical deploy changed registry")
			}
			current.Host = address + "/old"
			err = uploadDefaultRegistry(client, cfg)
			require.Error(t, err)
			require.Contains(t, err.Error(), "different configuration")
			require.Equal(t, 1, creates)
			require.Equal(t, 0, deletes)
			// Explicit edits and credential changes are also conflicts, never replacements.
			delete(current.Annotations, v1.RegistrySeedConfigDigestAnnotation)
			require.Error(t, uploadDefaultRegistry(client, cfg))
			cfg.Password = "new-test-password"
			require.Error(t, uploadDefaultRegistry(client, cfg))
			current.CA = "old-ca"
			require.Error(t, uploadDefaultRegistry(client, cfg))
			require.Equal(t, 1, creates)
			require.Equal(t, 0, deletes)

		})
	}
}

func TestExplicitPackageRegistryOverridesDeployConfig(t *testing.T) {
	d := NewDeployOptions(options.IOStreams{})
	path := filepath.Join(t.TempDir(), "deploy.yaml")
	require.NoError(t, os.WriteFile(path, []byte("packageRegistry: file.example.com/team\nserverIPs: [192.0.2.10]\n"), 0600))
	d.deployConfig.Config = path
	d.packageRegistryFlag = "flag.example.com/team"
	require.NoError(t, d.Complete())
	require.Equal(t, "flag.example.com/team", d.deployConfig.PackageRegistry)
	require.Equal(t, "flag", d.packageRegistrySource())
}

func TestDeployUsesZoneWithExplicitRegistryOverride(t *testing.T) {
	t.Setenv("KCZONE", "cn")
	for _, test := range []struct {
		explicit, saved, want, source string
	}{
		{"", "", "registry.cn-hangzhou.aliyuncs.com/kubeclipper-release", "KCZONE"},
		{"harbor.example.com/kc", "", "harbor.example.com/kc", "flag"},
		{"", "harbor.example.com/saved", "harbor.example.com/saved", "deploy-config"},
		{"harbor.example.com/kc", "harbor.example.com/saved", "harbor.example.com/kc", "flag"},
	} {
		d := NewDeployOptions(options.IOStreams{})
		d.deployConfig.ServerIPs = []string{"192.0.2.10"}
		d.deployConfig.PackageRegistry = test.saved
		d.packageRegistryFlag = test.explicit
		require.NoError(t, d.Complete())
		require.Equal(t, test.want, d.deployConfig.PackageRegistry)
		require.Equal(t, test.source, d.packageRegistrySource())
	}
}

func TestWriteLocalDeployConfig(t *testing.T) {
	dir := t.TempDir()
	originalPath := options.DefaultDeployConfigPath
	options.DefaultDeployConfigPath = filepath.Join(dir, options.DefaultDeployConfig)
	t.Cleanup(func() { options.DefaultDeployConfigPath = originalPath })

	input := filepath.Join(dir, "input.yaml")
	data := []byte("# keep this input file\nserverIPs: [192.0.2.10]\netcd:\n  dataDir: /data/kc-etcd\n")
	if err := os.WriteFile(input, data, 0600); err != nil {
		t.Fatal(err)
	}
	// #nosec G306 -- The synthetic fixture represents an old, less restrictive cache.
	if err := os.WriteFile(options.DefaultDeployConfigPath, []byte("old cache"), 0644); err != nil {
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
	if info.Mode().Perm() != 0600 {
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
	if err := os.WriteFile(filepath.Dir(options.DefaultDeployConfigPath), nil, 0600); err != nil {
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
	c.PackageRegistry = "example.com/kc"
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
func TestAgentIdentityValidation(t *testing.T) {
	d := NewDeployOptions(options.IOStreams{})
	if err := d.generateAuthenticationJWTSecret(); err != nil {
		t.Fatal(err)
	}
	d.aio = true
	c := d.deployConfig
	c.PackageRegistry = "example.com/kc"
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
