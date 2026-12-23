/*
 *
 *  * Copyright 2026 KubeClipper Authors.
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

package upgrade

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	registryserver "github.com/google/go-containerregistry/pkg/registry"
	"github.com/stretchr/testify/require"

	cmdoptions "github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/packageimage/imagetest"
	deliveryregistry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
)

const testReleaseManifest = `
apiVersion: delivery.kubeclipper.io/v1alpha1
kind: ReleaseManifest
metadata:
  name: kubeclipper
  version: v2.0.3
  sourceRevision: b23a9ab2aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
registry: registry.internal:5000
artifacts:
  - type: package-image
    component:
      kind: bootstrap
      name: kubeclipper
      version: v2.0.3-rc.4
    target: package-kubeclipper:v2.0.3-rc.4
    platforms:
      - linux/amd64
      - linux/arm64
    sourceRevision: b23a9ab2aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
  - type: package-image
    component:
      kind: bootstrap
      name: console
      version: v2.0.3-rc.4
    target: package-console:v2.0.3-rc.4
    platforms:
      - linux/amd64
      - linux/arm64
    sourceRevision: b23a9ab2aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
`

func parseTestManifest(t *testing.T) *releasemanifest.Manifest {
	t.Helper()
	manifest, err := releasemanifest.Parse([]byte(testReleaseManifest))
	if err != nil {
		t.Fatalf("parse release manifest: %v", err)
	}
	return manifest
}

const testReleaseManifestNoConsole = `
apiVersion: delivery.kubeclipper.io/v1alpha1
kind: ReleaseManifest
metadata:
  name: kubeclipper
  version: v2.0.3
  sourceRevision: b23a9ab2aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
registry: registry.internal:5000
artifacts:
  - type: package-image
    component:
      kind: bootstrap
      name: kubeclipper
      version: v2.0.3-rc.4
    target: package-kubeclipper:v2.0.3-rc.4
    platforms:
      - linux/amd64
      - linux/arm64
    sourceRevision: b23a9ab2aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
`

func TestEvaluateVersionPolicyDowngradeRefused(t *testing.T) {
	err := evaluateVersionPolicy("v2.0.4", "v2.0.3")
	if err == nil || !strings.Contains(err.Error(), "refusing implicit downgrade") {
		t.Fatalf("expected downgrade refusal, got %v", err)
	}
}

func TestEvaluateVersionPolicySameVersionIdempotent(t *testing.T) {
	if err := evaluateVersionPolicy("v2.0.3-rc.4", "v2.0.3-rc.4"); err != nil {
		t.Fatalf("same version must be an idempotent no-op, got %v", err)
	}
}

func TestEvaluateVersionPolicyCandidateUpgradeAllowed(t *testing.T) {
	if err := evaluateVersionPolicy("v2.0.3-rc.3", "v2.0.3-rc.4"); err != nil {
		t.Fatalf("same-version re-install must be allowed, got %v", err)
	}
}

func TestEvaluateVersionPolicyUpgradeAllowed(t *testing.T) {
	if err := evaluateVersionPolicy("v2.0.3", "v2.0.4"); err != nil {
		t.Fatalf("forward upgrade must be allowed, got %v", err)
	}
}

func TestNormalizeUnameArch(t *testing.T) {
	for uname, want := range map[string]string{"x86_64": "amd64", "aarch64": "arm64"} {
		got, err := normalizeUnameArch(uname)
		if err != nil || got != want {
			t.Fatalf("normalizeUnameArch(%q) = %q, %v; want %q", uname, got, err, want)
		}
	}
	if _, err := normalizeUnameArch("ppc64le"); err == nil {
		t.Fatal("unsupported architecture must be rejected")
	}
}

func TestBootstrapConsoleArtifact(t *testing.T) {
	manifest := parseTestManifest(t)
	artifact := manifest.BootstrapArtifact("console")
	if artifact == nil {
		t.Fatal("bootstrap/console artifact not found")
	}
	if artifact.Component.Name != "console" || artifact.Component.Version != "v2.0.3-rc.4" {
		t.Fatalf("unexpected console artifact component %+v", artifact.Component)
	}
	if artifact.Target != "package-console:v2.0.3-rc.4" {
		t.Fatalf("unexpected artifact target %q", artifact.Target)
	}
}

func TestRequiredArtifactsFor(t *testing.T) {
	manifest := parseTestManifest(t)
	for _, component := range []string{"server", "agent", "kcctl"} {
		artifacts, err := requiredArtifactsFor(component, manifest)
		if err != nil || len(artifacts) != 1 || artifacts[0].Component.Name != "kubeclipper" {
			t.Fatalf("component %s: expected exactly the kubeclipper artifact, got %+v, %v", component, artifacts, err)
		}
	}
	consoleArtifacts, err := requiredArtifactsFor("console", manifest)
	if err != nil || len(consoleArtifacts) != 1 || consoleArtifacts[0].Component.Name != "console" {
		t.Fatalf("console: expected exactly the console artifact, got %+v, %v", consoleArtifacts, err)
	}
	allArtifacts, err := requiredArtifactsFor("all", manifest)
	if err != nil || len(allArtifacts) != 2 {
		t.Fatalf("all: expected both artifacts, got %+v, %v", allArtifacts, err)
	}
	if allArtifacts[0].Component.Name != "kubeclipper" || allArtifacts[1].Component.Name != "console" {
		t.Fatalf("all: artifact order must keep the platform package primary, got %s then %s",
			allArtifacts[0].Component.Name, allArtifacts[1].Component.Name)
	}

	// A manifest without the console package must be rejected for console/all.
	bare := parseBareManifest(t)
	if _, err := requiredArtifactsFor("console", bare); err == nil || !strings.Contains(err.Error(), "bootstrap/console") {
		t.Fatalf("console upgrade without console artifact must be refused, got %v", err)
	}
	if _, err := requiredArtifactsFor("all", bare); err == nil || !strings.Contains(err.Error(), "bootstrap/console") {
		t.Fatalf("upgrade all without console artifact must be refused, got %v", err)
	}
	if artifacts, err := requiredArtifactsFor("server", bare); err != nil || len(artifacts) != 1 {
		t.Fatalf("server upgrade must not require the console artifact, got %+v, %v", artifacts, err)
	}
}

func TestParseVersionJSON(t *testing.T) {
	// platform binaries print plain JSON
	info, err := parseVersionJSON(`{"gitVersion":"v2.0.3-rc.4","gitCommit":"b23a9ab2"}` + "\n")
	if err != nil || info.GitCommit != "b23a9ab2" {
		t.Fatalf("plain JSON parse failed: %+v, %v", info, err)
	}
	// kcctl prefixes the JSON with a banner line
	info, err = parseVersionJSON("kcctl version:\n" + `{"gitVersion":"v2.0.3-rc.4","gitCommit":"b23a9ab2"}` + "\n")
	if err != nil || info.GitCommit != "b23a9ab2" || info.GitVersion != "v2.0.3-rc.4" {
		t.Fatalf("banner-prefixed JSON parse failed: %+v, %v", info, err)
	}
	// kcctl with a reachable platform config appends the server version object;
	// the CLIENT object (first) is the one that identifies the binary
	info, err = parseVersionJSON("kcctl version:\n" +
		"{\n\t\"gitVersion\": \"v2.0.3-rc.4\",\n\t\"gitCommit\": \"b23a9ab2\"\n}\n" +
		"kubeclipper-server version:\n" +
		"{\n\t\"gitVersion\": \"v2.0.3-rc.9\",\n\t\"gitCommit\": \"88d4820b\"\n}\n")
	if err != nil || info.GitCommit != "b23a9ab2" {
		t.Fatalf("two-object output must parse to the first object: %+v, %v", info, err)
	}
	if _, err := parseVersionJSON("no json here"); err == nil {
		t.Fatal("output without JSON must fail to parse")
	}
}

// parseBareManifest: same release manifest minus the console artifact —
// the shape manifests had before the console component was added.
func parseBareManifest(t *testing.T) *releasemanifest.Manifest {
	t.Helper()
	manifest, err := releasemanifest.Parse([]byte(testReleaseManifestNoConsole))
	if err != nil {
		t.Fatalf("parse bare release manifest: %v", err)
	}
	return manifest
}

func TestBootstrapKubeClipperArtifact(t *testing.T) {
	manifest := parseTestManifest(t)
	artifact := manifest.BootstrapArtifact("kubeclipper")
	if artifact == nil {
		t.Fatal("bootstrap/kubeclipper artifact not found")
	}
	if artifact.Component.Version != "v2.0.3-rc.4" {
		t.Fatalf("unexpected component version %q", artifact.Component.Version)
	}
	if artifact.Target != "package-kubeclipper:v2.0.3-rc.4" {
		t.Fatalf("unexpected artifact target %q", artifact.Target)
	}
}

func TestManifestArtifactKeepsTargetPathAndTag(t *testing.T) {
	// The upgrade consumes registry + artifact.target verbatim so a
	// synced bundle keeps its repository path and pinned tag: the registry
	// prefix is only mapped, never re-resolved to a different tag.
	manifest := parseTestManifest(t)
	artifact := manifest.BootstrapArtifact("kubeclipper")
	wantRef := manifest.Registry + "/" + artifact.Target
	if wantRef != "registry.internal:5000/package-kubeclipper:v2.0.3-rc.4" {
		t.Fatalf("target reference %q does not keep the manifest repository path and tag", wantRef)
	}
	if !strings.Contains(artifact.Target, ":") {
		t.Fatal("artifact target must include the pinned tag")
	}
}

func TestDedupNodes(t *testing.T) {
	nodes := []nodePlan{
		{role: roleServer, host: "10.0.0.1", arch: "amd64", currentVersion: "rev-1"},
		{role: roleServer, host: "10.0.0.2", arch: "amd64", currentVersion: "rev-1"},
		{role: roleServer, host: "10.0.0.1", arch: "amd64", currentVersion: ""},     // duplicate, probe glitch
		{role: roleAgent, host: "10.0.0.1", arch: "amd64", currentVersion: "rev-1"}, // same host, other role: keep
		{role: roleAgent, host: "10.0.0.1", arch: "amd64", currentVersion: "rev-1"}, // duplicate
	}
	kept := dedupNodes(nodes)
	if len(kept) != 3 {
		t.Fatalf("expected 3 nodes after dedup, got %d: %+v", len(kept), kept)
	}
	if kept[0].role != roleServer || kept[0].host != "10.0.0.1" || kept[0].currentVersion != "rev-1" {
		t.Fatalf("first occurrence must win, got %+v", kept[0])
	}
	if kept[2].role != roleAgent {
		t.Fatalf("agent entry for the same host must be kept, got %+v", kept[2])
	}
}

func TestEvaluateVersionPolicyPrereleaseDowngradeRefused(t *testing.T) {
	// A manifest pinning the current revision but claiming an older version
	// must be refused as a downgrade, not treated as an idempotent re-run.
	err := evaluateVersionPolicy("v2.0.3-rc.4", "v2.0.2")
	if err == nil || !strings.Contains(err.Error(), "refusing implicit downgrade") {
		t.Fatalf("expected downgrade refusal despite matching revision, got %v", err)
	}
}

func TestLoadManifestReleaseBaseURL(t *testing.T) {
	for _, validChecksum := range []bool{true, false} {
		t.Run(fmt.Sprintf("validChecksum=%v", validChecksum), func(t *testing.T) {
			var requested []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requested = append(requested, r.URL.Path)
				switch r.URL.Path {
				case "/v2.0.3/release-manifest-v2.0.3.yaml":
					fmt.Fprint(w, testReleaseManifest)
				case "/v2.0.3/release-manifest-v2.0.3.yaml.sha256":
					data := testReleaseManifest
					if !validChecksum {
						data = "corrupt"
					}
					fmt.Fprintf(w, "%x  release-manifest-v2.0.3.yaml\n", sha256.Sum256([]byte(data)))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			o := &UpgradeOptions{version: "v2.0.3", releaseBaseURL: server.URL + "/"}
			err := o.loadManifest()
			if !validChecksum {
				if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
					t.Fatalf("expected checksum rejection, got %v", err)
				}
				if o.manifest != nil {
					t.Fatal("invalid manifest must not be loaded")
				}
			} else if err != nil || o.manifest == nil || o.manifest.Metadata.SourceRevision != parseTestManifest(t).Metadata.SourceRevision {
				t.Fatalf("load fork manifest: %v", err)
			}
			if len(requested) != 2 {
				t.Fatalf("expected manifest and checksum requests, got %v", requested)
			}
		})
	}
}

func TestLoadManifestUsesDomesticRegistryAndExplicitOverride(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".sha256") {
			_, _ = fmt.Fprintf(w, "%x  release-manifest-v2.0.3.yaml\n", sha256.Sum256([]byte(testReleaseManifest)))
			return
		}
		_, _ = fmt.Fprint(w, testReleaseManifest)
	}))
	defer server.Close()
	t.Setenv("KCZONE", "cn")
	t.Setenv("KC_DOWNLOAD_URL", server.URL)
	for _, test := range []struct {
		explicit, saved, want string
	}{
		{"", "", "registry.cn-hangzhou.aliyuncs.com/kubeclipper-release"},
		{"docker.io/kubeclipper", "", "docker.io/kubeclipper"},
		{"", "harbor.example.com/saved", "harbor.example.com/saved"},
		{"docker.io/kubeclipper", "harbor.example.com/saved", "docker.io/kubeclipper"},
	} {
		o := &UpgradeOptions{version: "v2.0.3", packageRegistry: test.explicit,
			deployConfig: &cmdoptions.DeployConfig{PackageRegistry: test.saved}}
		if err := o.loadManifest(); err != nil {
			t.Fatal(err)
		}
		if o.manifest.Registry != test.want {
			t.Fatalf("manifest registry = %s, want %s", o.manifest.Registry, test.want)
		}
	}
}

func TestLocalManifestUsesSavedOfflineRegistry(t *testing.T) {
	t.Setenv("KCZONE", "cn")
	file := filepath.Join(t.TempDir(), "release-manifest.yaml")
	if err := os.WriteFile(file, []byte(testReleaseManifest), 0600); err != nil {
		t.Fatal(err)
	}
	for _, explicit := range []string{"", "docker.io/kubeclipper"} {
		saved := "offline.local:5000/kubeclipper"
		o := &UpgradeOptions{manifestPath: file, packageRegistry: explicit,
			deployConfig: &cmdoptions.DeployConfig{PackageRegistry: saved}}
		if err := o.loadManifest(); err != nil {
			t.Fatal(err)
		}
		want := saved
		if explicit != "" {
			want = explicit
		}
		if got := o.manifest.Registry; got != want {
			t.Fatalf("local manifest registry = %s, want %s", got, want)
		}
	}
}

func TestFetchConsoleFromSingleArchitectureMirrorUsesTag(t *testing.T) {
	reg := registryserver.New()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/tags/list") {
			t.Errorf("unexpected tag discovery: %s", r.URL.Path)
		}
		reg.ServeHTTP(w, r)
	}))
	defer server.Close()
	registry := strings.TrimPrefix(server.URL, "http://") + "/mirror"
	version := "v1.6.1"
	payload := []byte("console binary fixture")
	manifest := deliveryapis.PackageManifest{
		SchemaVersion: 2, Kind: "bootstrap", Name: "console", Version: version,
		SourceRevision: strings.Repeat("a", 40), ContentProfile: "binary",
		Platform: deliveryapis.PackageManifestPlatform{OS: "linux", Arch: "amd64"},
		Contents: []deliveryapis.PackageManifestFile{{Name: "caddy", File: "caddy",
			Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(payload))}},
	}
	image := imagetest.Build(t, manifest, map[string][]byte{"caddy": payload})
	target := "package-console:" + version
	require.NoError(t, crane.Push(image, registry+"/"+target, crane.Insecure))
	o := &UpgradeOptions{registry: registry, targetVersion: "v2.0.11",
		registryConfig: &deliveryregistry.Config{Registry: registry, Scheme: deliveryregistry.SchemeHTTP}}
	artifact := &releasemanifest.Artifact{Type: releasemanifest.ArtifactTypePackage,
		Component: releasemanifest.Component{Kind: "bootstrap", Name: "console", Version: version},
		Target:    target, Platforms: []string{"linux/amd64", "linux/arm64"}}
	for _, tc := range []struct{ platform, revision, want string }{
		{"linux/arm64", "", "does not declare linux/amd64"},
		{"linux/amd64", strings.Repeat("b", 40), "sourceRevision mismatch"},
	} {
		invalid := *artifact
		invalid.Platforms = []string{tc.platform}
		invalid.SourceRevision = tc.revision
		_, err := o.fetchPackageFiles(t.Context(), &invalid, "amd64")
		require.Error(t, err)
		require.Contains(t, err.Error(), tc.want)
	}
	artifact.SourceRevision = manifest.SourceRevision
	result, err := o.fetchPackageFiles(t.Context(), artifact, "amd64")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, result.Release()) })
	actual, err := os.ReadFile(result.Components[0].Files["caddy"])
	require.NoError(t, err)
	require.Equal(t, payload, actual)
}

func TestPlatformVersionVerificationMatchesUpgradeComponent(t *testing.T) {
	for _, test := range []struct {
		component string
		want      bool
	}{
		{"server", true}, {"all", true}, {"agent", false}, {"console", false}, {"kcctl", false},
	} {
		if got := (&UpgradeOptions{component: test.component}).verifiesPlatform(); got != test.want {
			t.Errorf("%s platform verification = %v, want %v", test.component, got, test.want)
		}
	}
}

func TestUpgradeChecksOnlySelectedHostsBeforeFetching(t *testing.T) {
	dir := t.TempDir()
	old := cmdoptions.DefaultDeployConfigPath
	cmdoptions.DefaultDeployConfigPath = filepath.Join(dir, "deploy-config.yaml")
	t.Cleanup(func() { cmdoptions.DefaultDeployConfigPath = old })
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ssh.yaml"), []byte("hosts: {127.0.0.1: {connection: local}}"), 0600))

	o := NewUpgradeOptions(cmdoptions.IOStreams{})
	o.deployConfig = &cmdoptions.DeployConfig{ServerIPs: []string{"127.0.0.1"}, Agents: cmdoptions.Agents{"127.0.0.1": {}, "192.0.2.20": {}}}
	o.manifestPath = filepath.Join(t.TempDir(), "missing.yaml")
	cmd := NewCmdUpgrade(cmdoptions.IOStreams{})
	check := func(role, want string) {
		t.Helper()
		err := o.Validate(cmd, []string{role})
		require.Error(t, err)
		require.Contains(t, err.Error(), want)
	}
	check("server", "missing.yaml")
	check("all", "192.0.2.20 requires SSH credentials")
	o.sshFlags.AddFlags(cmd.PersistentFlags())
	require.NoError(t, cmd.PersistentFlags().Set("passwd", "temporary"))
	check("all", "missing.yaml")
	require.False(t, o.access("127.0.0.1").HasCredentials())
	require.Equal(t, "temporary", o.access("192.0.2.20").Password)
	o.deployConfig.ServerIPs = nil
	check("all", "servers")
}

func TestUpgradePreparationFailureDoesNotRunReplacement(t *testing.T) {
	o := NewUpgradeOptions(cmdoptions.IOStreams{})
	require.NotEqual(t, o.stagingDir, NewUpgradeOptions(cmdoptions.IOStreams{}).stagingDir)
	marker := filepath.Join(t.TempDir(), "started")
	err := o.uploadAndRun("127.0.0.1", nil, []string{"exit 19"}, []string{"touch " + marker})
	var prep *prepareError
	require.ErrorAs(t, err, &prep)
	require.NoFileExists(t, marker)
	err = o.uploadAndRun("127.0.0.1", nil, nil, []string{"exit 19"})
	require.Error(t, err)
	if errors.As(err, &prep) {
		t.Fatal("execution error classified as preparation failure")
	}
}
