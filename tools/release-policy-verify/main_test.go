package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
)

func supportedManifest() buildManifest {
	var manifest buildManifest
	for _, slot := range deliveryapis.DefaultSupportPolicy().Spec.Policies[0].ComponentSlots {
		if slot.Slot == "bootstrap-kubeclipper" {
			manifest.Release = slot.Default.Version
		}
	}
	manifest.Architectures = []string{"amd64", "arm64"}
	manifest.Registries.Package = officialRegistryPrefix
	manifest.Registries.Image = officialRegistryPrefix
	manifest.Bootstrap.KubeClipperVersion = manifest.Release
	manifest.Bootstrap.ConsoleVersion = "v1.6.0"
	manifest.Bootstrap.RegistryVersion = "3.1.1"
	manifest.Bootstrap.EtcdVersion = "3.6.18"
	manifest.Resources.K8sExtension.EtcdVersion = manifest.Bootstrap.EtcdVersion
	manifest.Resources.K8s.Versions = []string{"v1.38.0", "v1.37.4", "v1.36.8"}
	manifest.Resources.K8sExtension.Versions = []string{"v2"}
	manifest.Resources.CRI.Containerd.Versions = []string{"2.3.8"}
	manifest.Resources.CNI.Calico.Versions = []string{"v3.33.1"}
	manifest.Resources.KCRuntime.Versions = []string{"v2.0.0"}
	manifest.Resources.RuntimeImageSets = map[string]struct {
		Versions []string `json:"versions"`
	}{
		"nfs": {Versions: []string{"v4.0.2", "v4.1.0"}},
	}
	return manifest
}

func TestBuildPublishMatrixIncludesEveryReleaseComponent(t *testing.T) {
	manifest := supportedManifest()
	matrix := buildPublishMatrix(&manifest)
	if len(matrix) != 13 {
		t.Fatalf("buildPublishMatrix() produced %d entries, want 13: %+v", len(matrix), matrix)
	}
	wanted := map[publishMatrixEntry]bool{
		{Component: "bootstrap-kubeclipper", Version: manifest.Release, Architecture: "all"}: false,
		{Component: "resource-kc-runtime", Version: "v2.0.0", Architecture: "all"}:           false,
		{Component: "resource-nfs", Version: "v4.1.0", Architecture: "all"}:                  false,
	}
	for _, entry := range matrix {
		if _, ok := wanted[entry]; ok {
			wanted[entry] = true
		}
	}
	for entry, found := range wanted {
		if !found {
			t.Errorf("publish matrix missing %+v", entry)
		}
	}
}

func TestVerifyPolicyCoverageAcceptsReleaseManifest(t *testing.T) {
	manifest := supportedManifest()
	if err := verifyPolicyCoverage(&manifest, deliveryapis.DefaultSupportPolicy()); err != nil {
		t.Fatalf("verifyPolicyCoverage() error: %v", err)
	}
}

func TestVerifyPolicyCoverageRejectsMismatchedReleaseAndBootstrapVersions(t *testing.T) {
	manifest := supportedManifest()
	mismatchedVersion := manifest.Release + "-test"
	manifest.Bootstrap.KubeClipperVersion = mismatchedVersion
	err := verifyPolicyCoverage(&manifest, deliveryapis.DefaultSupportPolicy())
	if err == nil || !strings.Contains(err.Error(), "release version "+manifest.Release+" does not match bootstrap/kubeclipper version "+mismatchedVersion) {
		t.Fatalf("verifyPolicyCoverage() error = %v", err)
	}
}

func TestVerifyPolicyCoverageRejectsUnreferencedArtifact(t *testing.T) {
	manifest := supportedManifest()
	manifest.Resources.CNI.Calico.Versions = append(manifest.Resources.CNI.Calico.Versions, "v9.9.9")
	err := verifyPolicyCoverage(&manifest, deliveryapis.DefaultSupportPolicy())
	if err == nil || !strings.Contains(err.Error(), "v9.9.9 is not referenced") {
		t.Fatalf("verifyPolicyCoverage() error = %v", err)
	}
}

func TestVerifyPolicyCoverageRejectsMissingPolicyDefault(t *testing.T) {
	manifest := supportedManifest()
	manifest.Resources.CRI.Containerd.Versions = []string{"2.2.4"}
	err := verifyPolicyCoverage(&manifest, deliveryapis.DefaultSupportPolicy())
	if err == nil || !strings.Contains(err.Error(), "2.3.8 is not advertised") {
		t.Fatalf("verifyPolicyCoverage() error = %v", err)
	}
}

func TestVerifyPolicyCoverageRejectsIncompleteReleaseArchitectures(t *testing.T) {
	manifest := supportedManifest()
	manifest.Architectures = []string{"amd64"}
	err := verifyPolicyCoverage(&manifest, deliveryapis.DefaultSupportPolicy())
	if err == nil || !strings.Contains(err.Error(), "must include amd64 and arm64") {
		t.Fatalf("verifyPolicyCoverage() error = %v", err)
	}
}

func TestVerifyPolicyCoverageRejectsUnsupportedReleaseArchitecture(t *testing.T) {
	manifest := supportedManifest()
	manifest.Architectures = []string{"amd64", "s390x"}
	err := verifyPolicyCoverage(&manifest, deliveryapis.DefaultSupportPolicy())
	if err == nil || !strings.Contains(err.Error(), "s390x") {
		t.Fatalf("verifyPolicyCoverage() error = %v", err)
	}
}

func TestVerifyPolicyCoverageRejectsNonOfficialReleaseRegistry(t *testing.T) {
	manifest := supportedManifest()
	manifest.Registries.Package = "ghcr.io/example/kubeclipper"
	err := verifyPolicyCoverage(&manifest, deliveryapis.DefaultSupportPolicy())
	if err == nil || !strings.Contains(err.Error(), officialRegistryPrefix) {
		t.Fatalf("verifyPolicyCoverage() error = %v", err)
	}
}

func TestVerifyPolicyCoverageRejectsInvalidPublishVersions(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*buildManifest)
		message string
	}{
		{
			name:    "extension would replace the bootstrap etcd tools",
			mutate:  func(manifest *buildManifest) { manifest.Resources.K8sExtension.EtcdVersion = "3.5.21" },
			message: "must match bootstrap.etcdVersion",
		}, {
			name: "missing optional runtime set",
			mutate: func(manifest *buildManifest) {
				delete(manifest.Resources.RuntimeImageSets, "nfs")
			},
			message: "addon/nfs must advertise at least one version",
		},
		{
			name: "empty bootstrap version",
			mutate: func(manifest *buildManifest) {
				manifest.Bootstrap.ConsoleVersion = ""
			},
			message: "bootstrap/console contains an empty version",
		},
		{
			name: "duplicate resource version",
			mutate: func(manifest *buildManifest) {
				manifest.Resources.K8s.Versions = append(manifest.Resources.K8s.Versions, "v1.36.8")
			},
			message: "k8s/k8s contains duplicate version v1.36.8",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			manifest := supportedManifest()
			test.mutate(&manifest)
			err := verifyPolicyCoverage(&manifest, deliveryapis.DefaultSupportPolicy())
			if err == nil || !strings.Contains(err.Error(), test.message) {
				t.Fatalf("verifyPolicyCoverage() error = %v, want %q", err, test.message)
			}
		})
	}
}

func TestVerifyEmbeddedInventoryMatchesAssembledRelease(t *testing.T) {
	data, err := os.ReadFile("../../packaging/resources.yaml")
	require.NoError(t, err)
	var build buildManifest
	require.NoError(t, yaml.Unmarshal(data, &build))
	inventory, err := releasemanifest.Load("")
	require.NoError(t, err)
	inventory, err = inventory.WithRegistry("mirror.example.com/kubeclipper")
	require.NoError(t, err)
	data, err = yaml.Marshal(inventory)
	require.NoError(t, err)
	file := filepath.Join(t.TempDir(), "assembled.yaml")
	require.NoError(t, os.WriteFile(file, data, 0600))
	require.NoError(t, verifyEmbeddedInventory(&build, file))
	inventory.Artifacts = inventory.Artifacts[:len(inventory.Artifacts)-1]
	data, err = yaml.Marshal(inventory)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, data, 0600))
	err = verifyEmbeddedInventory(&build, file)
	require.Error(t, err)
	require.Contains(t, err.Error(), "differs")
}
