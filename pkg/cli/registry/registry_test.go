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
	"crypto/sha256"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	registryserver "github.com/google/go-containerregistry/pkg/registry"
	containerv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/stretchr/testify/require"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/packageimage/imagetest"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
	"github.com/kubeclipper/kubeclipper/pkg/simple/downloader"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

func TestRegistryCommandsUseUnifiedDelivery(t *testing.T) {
	cmd := NewCmdRegistryDeploy(NewRegistryOptions(options.IOStreams{}))
	for _, name := range []string{"pkg", "registry-image", "registry-image-archive", "registry-binary", "component-registry", "version"} {
		if cmd.Flags().Lookup(name) != nil {
			t.Fatalf("obsolete flag --%s remains", name)
		}
	}
	for _, name := range []string{"bundle", "package-registry"} {
		if cmd.Flags().Lookup(name) == nil {
			t.Fatalf("missing --%s", name)
		}
	}
	root := NewCmdRegistry(options.IOStreams{})
	commands := make(map[string]bool)
	for _, child := range root.Commands() {
		commands[child.Name()] = true
		for _, alias := range child.Aliases {
			if alias == "sync" || alias == "push" {
				t.Fatalf("obsolete registry alias %s remains", alias)
			}
		}
	}
	if !commands["export"] || !commands["import"] || !commands["sync"] || commands["push"] {
		t.Fatalf("unexpected registry commands: %v", commands)
	}
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	for _, name := range []string{"push"} {
		root.SetArgs([]string{name})
		if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "unknown command") {
			t.Fatalf("removed command %s returned %v", name, err)
		}
	}
	root.SetArgs([]string{})
	if err := root.Execute(); err != nil {
		t.Fatalf("registry help returned %v", err)
	}
}

func TestValidateRegistryDeploySources(t *testing.T) {
	o := NewRegistryOptions(options.IOStreams{})
	o.Node = "10.0.0.1"
	o.SSHConfig.PkFile = "/tmp/id_rsa"
	if err := o.ValidateArgsDeploy(); err != nil {
		t.Fatal(err)
	}
	o.BundlePath = "registry.tar.gz"
	if err := o.ValidateArgsDeploy(); err != nil {
		t.Fatal(err)
	}
	o.PackageRegistry = "registry.example/kubeclipper"
	if err := o.ValidateArgsDeploy(); err == nil {
		t.Fatal("mixed online and offline sources accepted")
	}
	o.PackageRegistry = ""
	o.Arch = "riscv64"
	if err := o.ValidateArgsDeploy(); err == nil {
		t.Fatal("unsupported target architecture accepted")
	}
}

func TestRegistryRejectsLegacyImage(t *testing.T) {
	_, _, err := extractRegistryPackageBinary(empty.Image, "amd64")
	require.Error(t, err)
}

func testRegistryPackage(t *testing.T, arch, digest string) containerv1.Image {
	t.Helper()
	manifest := deliveryapis.PackageManifest{SchemaVersion: 2, Kind: "bootstrap", Name: "registry", Version: "3.1.1",
		Platform: deliveryapis.PackageManifestPlatform{OS: "linux", Arch: arch},
		Contents: []deliveryapis.PackageManifestFile{{Name: "registry", File: "registry", Digest: digest}},
	}
	return imagetest.Build(t, manifest, map[string][]byte{"registry": []byte("binary")})
}

func TestRegistryBinaryColdStartFromBundle(t *testing.T) {
	source := httptest.NewServer(registryserver.New())
	t.Cleanup(source.Close)
	prefix := strings.TrimPrefix(source.URL, "http://") + "/kc"
	manifest := &releasemanifest.Manifest{
		APIVersion: releasemanifest.APIVersion, Kind: releasemanifest.Kind,
		Metadata: releasemanifest.Metadata{Name: "offline", Version: "v2.0.11"},
		Registry: prefix,
	}
	for _, component := range []releasemanifest.Component{
		{Kind: "bootstrap", Name: "kubeclipper", Version: manifest.Metadata.Version},
		{Kind: "bootstrap", Name: "registry", Version: "3.1.1"},
	} {
		target := "package-" + component.Name + ":" + component.Version
		image := imagetest.Bootstrap(t, component.Name, component.Version, "amd64", "", []byte("binary"))
		require.NoError(t, crane.Push(image, prefix+"/"+target, crane.Insecure))
		manifest.Artifacts = append(manifest.Artifacts, releasemanifest.Artifact{
			Type: releasemanifest.ArtifactTypePackage, Component: component,
			Target: target, Platforms: []string{releasemanifest.PlatformAMD64},
		})
	}
	files, err := releasemanifest.Export(t.Context(), manifest, releasemanifest.ExportOptions{
		Output: t.TempDir(), SourceOptions: []crane.Option{crane.Insecure},
	})
	require.NoError(t, err)
	source.Close()
	require.NoError(t, os.Remove(files.Bundle))
	t.Setenv(downloader.CacheDirEnv, t.TempDir())
	opts := RegistryOptions{BundlePath: files.RegistryBundle, Arch: "amd64"}
	path, cleanup, err := opts.obtainRegistryBinary()
	if cleanup != nil {
		defer cleanup()
	}
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "binary", string(data))
}

func TestRegistryPackageChecksPlatformAndBinaryDigest(t *testing.T) {
	for _, test := range []struct {
		name, arch, digest string
		valid              bool
	}{
		{"valid", "amd64", fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("binary"))), true},
		{"wrong architecture", "arm64", fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("binary"))), false},
		{"wrong payload", "amd64", "sha256:" + strings.Repeat("0", 64), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			image := testRegistryPackage(t, test.arch, test.digest)
			_, cleanup, err := extractRegistryPackageBinary(image, "amd64")
			if cleanup != nil {
				defer cleanup()
			}
			if (err == nil) != test.valid {
				t.Fatalf("extract package error=%v, valid=%v", err, test.valid)
			}
		})
	}
}

func TestRegistryCleanupReadsDataRootBeforeStopping(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		ok           bool
	}{
		{"unreachable", "", false},
		{"invalid", "storage: [", false},
		{"missing", "storage: {}", false},
		{"unsafe", "storage: {filesystem: {rootdirectory: /}}", false},
		{"valid", "storage: {filesystem: {rootdirectory: /srv/registry}}", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := &RegistryOptions{DataRoot: "/var/lib/registry"}
			var commands []string
			err := o.cleanRegistry(func(_ *sshutils.SSH, _, cmd string) (sshutils.Result, error) {
				commands = append(commands, cmd)
				if tc.config == "" {
					return sshutils.Result{}, fmt.Errorf("unreachable")
				}
				return sshutils.Result{Stdout: tc.config}, nil
			})
			require.NotEmpty(t, commands)
			require.True(t, strings.HasPrefix(commands[0], "cat "))
			if !tc.ok {
				require.Error(t, err)
				require.Len(t, commands, 1)
				return
			}
			require.NoError(t, err)
			require.Contains(t, commands, "rm -rf -- "+sshutils.ShellArg("/srv/registry"))
			require.NotContains(t, strings.Join(commands, " "), o.DataRoot)
		})
	}
}
