/*
 *
 *  * Copyright 2024 KubeClipper Authors.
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

package registry

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
)

const importTestManifest = `apiVersion: delivery.kubeclipper.io/v1alpha1
kind: ReleaseManifest
metadata:
  name: kubeclipper-resources
  version: v2.0.0
  sourceRevision: 72589807386d3a8919e26e68782a02d717d17f4c
registries:
  package: ghcr.io/kubeclipper/kubeclipper
  image: ghcr.io/kubeclipper/kubeclipper
artifacts:
- type: package-image
  component: {kind: bootstrap, name: kubeclipper, version: v2.0.0}
  source: ghcr.io/kubeclipper/kubeclipper/package-v2-bootstrap-kubeclipper:v2.0.0
  target: package-v2-bootstrap-kubeclipper:v2.0.0
  sourceRevision: 72589807386d3a8919e26e68782a02d717d17f4c
  digest: sha256:ca1f23cd9cfc48c0d594431d1b570148cd6a0178985c7050f1fb7cd980a946da
  platforms: ["linux/amd64"]
- type: package-image
  component: {kind: bootstrap, name: etcd, version: 3.5.21}
  source: ghcr.io/kubeclipper/kubeclipper/package-v2-bootstrap-etcd:3.5.21
  target: package-v2-bootstrap-etcd:3.5.21
  sourceRevision: 72589807386d3a8919e26e68782a02d717d17f4c
  digest: sha256:ca1f23cd9cfc48c0d594431d1b570148cd6a0178985c7050f1fb7cd980a946db
  platforms: ["linux/amd64"]
- type: package-image
  component: {kind: bootstrap, name: console, version: v1.6.0}
  source: ghcr.io/kubeclipper/kubeclipper/package-v2-bootstrap-console:v1.6.0
  target: package-v2-bootstrap-console:v1.6.0
  sourceRevision: 72589807386d3a8919e26e68782a02d717d17f4c
  digest: sha256:ca1f23cd9cfc48c0d594431d1b570148cd6a0178985c7050f1fb7cd980a946dc
  platforms: ["linux/amd64"]
- type: package-image
  component: {kind: bootstrap, name: registry, version: 3.1.1}
  source: ghcr.io/kubeclipper/kubeclipper/package-v2-bootstrap-registry:3.1.1
  target: package-v2-bootstrap-registry:3.1.1
  sourceRevision: 72589807386d3a8919e26e68782a02d717d17f4c
  digest: sha256:ca1f23cd9cfc48c0d594431d1b570148cd6a0178985c7050f1fb7cd980a946dd
  platforms: ["linux/amd64"]
- type: package-image
  component: {kind: k8s, name: k8s, version: v1.37.0}
  source: ghcr.io/kubeclipper/kubeclipper/package-v2-k8s:v1.37.0
  target: package-v2-k8s:v1.37.0
  sourceRevision: 72589807386d3a8919e26e68782a02d717d17f4c
  digest: sha256:e2ab0e717011d1a2906cec37da949756b368904e4c30a49cf2e2f5704d466468
  platforms: ["linux/amd64"]
`

func TestImportJobs(t *testing.T) {
	cmd := NewCmdRegistryImport(&RegistryOptions{})
	if got := cmd.Flag("jobs"); got == nil || got.DefValue != "1" {
		t.Fatalf("expected serial default, got %v", got)
	}
	for _, jobs := range []string{"-1", "0"} {
		cmd.SetArgs([]string{"--target", "localhost:5000/test", "--jobs", jobs, "--dry-run"})
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--jobs must be positive") {
			t.Fatalf("jobs=%s: %v", jobs, err)
		}
	}
}

func TestImportValidateArgs(t *testing.T) {
	cases := []struct {
		name string
		o    ImportOptions
		want string
	}{
		{"both sources", ImportOptions{ManifestPath: "x", BundlePath: "y", Target: "harbor.local/kc"}, "mutually exclusive"},
		{"no target", ImportOptions{ManifestPath: "x"}, "--target is required"},
		{"bad arch", ImportOptions{ManifestPath: "x", Target: "t", Arch: "riscv"}, "--arch must be"},
		{"bundle source override", ImportOptions{BundlePath: "x", Target: "t", PackageRegistry: "docker.io/kubeclipper"}, "source registry options"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.o.ValidateArgs()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ValidateArgs() = %v, want error containing %q", err, tt.want)
			}
		})
	}
	if err := (&ImportOptions{Target: "harbor.local/kc", Arch: "all"}).ValidateArgs(); err != nil {
		t.Fatalf("embedded manifest arguments: %v", err)
	}
}

func TestImportDryRunUsesZoneAndExplicitRegistry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manifest.yaml")
	if err := os.WriteFile(path, []byte(importTestManifest), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KCZONE", "cn")
	for _, registry := range []string{"", "harbor.example.com/custom"} {
		out := &bytes.Buffer{}
		o := &ImportOptions{IOStreams: options.IOStreams{Out: out}, ManifestPath: path,
			Target: "target.example.com/kc", Arch: "all", DryRun: true, PackageRegistry: registry}
		if err := o.Run(nil); err != nil {
			t.Fatal(err)
		}
		if registry == "" {
			registry = "registry.cn-hangzhou.aliyuncs.com/kubeclipper-release"
		}
		if !strings.Contains(out.String(), "would copy "+registry+"/package-v2-k8s:v1.37.0") {
			t.Fatalf("unexpected source plan: %s", out.String())
		}
	}
}

func TestImportDryRunPlan(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "manifest.yaml")
	if err := os.WriteFile(path, []byte(importTestManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	out := &bytes.Buffer{}
	o := &ImportOptions{
		IOStreams:    options.IOStreams{Out: out},
		ManifestPath: path,
		Target:       "harbor.local/kubeclipper",
		Arch:         "amd64",
		DryRun:       true,
	}
	if err := o.ValidateArgs(); err != nil {
		t.Fatal(err)
	}
	if err := o.Run(nil); err != nil {
		t.Fatalf("dry-run import: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"would copy ghcr.io/kubeclipper/kubeclipper/package-v2-k8s:v1.37.0",
		"-> harbor.local/kubeclipper/package-v2-k8s:v1.37.0",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("dry-run output %q missing %q", got, want)
		}
	}
}

func TestImportLockedManifestCannotUseTagsOnMissingLock(t *testing.T) {
	t.Setenv("KC_DOWNLOAD_URL", "invalid")
	path := filepath.Join(t.TempDir(), "manifest.yaml")
	data := strings.Replace(importTestManifest, "metadata:", "metadata:\n  lockRequired: true", 1)
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	opts := ImportOptions{ManifestPath: path, Target: "mirror.local/kc", DryRun: true}
	if err := opts.Run(nil); err == nil || !strings.Contains(err.Error(), "requires release-lock.yaml") {
		t.Fatalf("expected local lock error, got %v", err)
	}
}
