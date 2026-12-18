/*
 *
 *  * Copyright 2024 KubeClipper Authors.
 *  *
 *  * Licensed under the Apache License, Version 2.0 (the "License");
 *  * you may not use this file except in compliance with the License.
 *  * You may obtain a copy of the License at
 *  *
 *  *     http://www.apache.org/licenses/LICENSE-2.0
 *
 *  * Unless required by applicable law or agreed to in writing, software
 *  * distributed under the License is distributed on an "AS IS" BASIS,
 *  * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *  * See the License for the specific language governing permissions and
 *  * limitations under the License.
 *
 */

package apis

import (
	"reflect"
	"testing"
)

const testDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

func TestHelmChartVersionMapping(t *testing.T) {
	for tag, version := range map[string]string{
		"3.31.5":           "3.31.5",
		"3.31.5_build.7":   "3.31.5+build.7",
		"3.31.5_build.8":   "3.31.5+build.8",
		"v1.0.0-rc.1_ci-2": "v1.0.0-rc.1+ci-2",
		"custom_tag":       "custom_tag",
		"1.2.3_a_b":        "1.2.3_a_b",
		"1.2.3_":           "1.2.3_",
		"1.2.3_a..b":       "1.2.3_a..b",
	} {
		if got := helmChartVersion(tag); got != version {
			t.Errorf("decoded %q as %q, want %q", tag, got, version)
		}
		if got, err := HelmChartTag(version); err != nil || got != tag {
			t.Errorf("encoded %q as %q, %v; want %q", version, got, err, tag)
		}
	}
	if _, err := HelmChartTag("1.2.3+bad_tag"); err == nil {
		t.Fatal("accepted invalid build metadata")
	}
}

func TestPackageRepository(t *testing.T) {
	for _, tc := range []struct{ kind, name, want string }{
		{"bootstrap", "kubeclipper", "package-v2-bootstrap-kubeclipper"},
		{"cri", "containerd", "package-v2-containerd"},
		{"cni", "calico", "package-v2-calico"},
		{"k8s", "k8s", "package-v2-k8s"},
	} {
		if got := PackageRepository(tc.kind, tc.name); got != tc.want || !IsPackageRepository(got) {
			t.Fatalf("PackageRepository(%q, %q) = %q, want %q", tc.kind, tc.name, got, tc.want)
		}
	}
	for _, repository := range []string{"library/nginx", "package-", "package-v2-bootstrap-", "package-cri/containerd", "kubeclipper/packages/cri/containerd"} {
		if IsPackageRepository(repository) {
			t.Fatalf("accepted invalid package repository %q", repository)
		}
	}
}

func TestSupportPolicyRepositories(t *testing.T) {
	policy := NewSupportPolicy("default")
	policy.Spec.Policies = []KubernetesSupportPolicy{{
		ComponentSlots: []ComponentSlotRule{
			{Options: []ComponentOption{{Kind: "cri", Name: "containerd"}, {Kind: "cni", Name: "calico"}}},
			{Options: []ComponentOption{{Kind: "cri", Name: "containerd"}, {Kind: "extension", Name: "kubectl-terminal"}}},
		},
	}}
	want := []string{
		"package-v2-calico",
		"package-v2-containerd",
		"package-v2-k8s",
		"package-v2-kubectl-terminal",
	}
	if got := SupportPolicyRepositories(policy); !reflect.DeepEqual(got, want) {
		t.Fatalf("SupportPolicyRepositories() = %v, want %v", got, want)
	}
}

func TestDerivePackageEntryFromManifest(t *testing.T) {
	entry, err := DerivePackageEntryFromManifest(PackageRef{
		Registry:   "registry.local:5000",
		Repository: "package-v2-containerd",
		Tag:        "2.1.0",
		Digest:     testDigest,
	}, PackageManifest{
		SchemaVersion:  2,
		Kind:           "cri",
		Name:           "containerd",
		Version:        "2.1.0",
		SourceRevision: "abc123",
		ContentProfile: ContentProfileRuntime,
		Platform: PackageManifestPlatform{
			OS:   "linux",
			Arch: "amd64",
		},
		Contents: []PackageManifestFile{
			{Name: ContentConfigs, File: "configs.tar.gz", Digest: testDigest},
		},
	})
	if err != nil {
		t.Fatalf("DerivePackageEntryFromManifest() error: %+v", err)
	}
	if entry.Kind != "cri" || entry.Name != "containerd" || entry.Version != "2.1.0" {
		t.Fatalf("entry identity = %+v", entry)
	}
	if entry.SourceRevision != "abc123" {
		t.Fatalf("source revision = %q", entry.SourceRevision)
	}
	if entry.OS != "linux" || entry.Arch != "amd64" {
		t.Fatalf("entry platform = %s/%s", entry.OS, entry.Arch)
	}
	if entry.Transport.Ref != "registry.local:5000/package-v2-containerd:2.1.0" {
		t.Fatalf("transport ref = %q", entry.Transport.Ref)
	}
	if entry.Transport.Digest != testDigest {
		t.Fatalf("transport digest = %q", entry.Transport.Digest)
	}
	if len(entry.Contents) != 1 {
		t.Fatalf("content count = %d, want 1", len(entry.Contents))
	}
	if entry.Contents[0].MediaType != MediaTypeConfigsLayer {
		t.Fatalf("content mediaType = %q", entry.Contents[0].MediaType)
	}
	if entry.Contents[0].Digest != testDigest {
		t.Fatalf("content digest = %q", entry.Contents[0].Digest)
	}
}

func TestDerivePackageEntryFromManifestRejectsIdentityMismatch(t *testing.T) {
	_, err := DerivePackageEntryFromManifest(PackageRef{
		Registry:   "registry.local",
		Repository: "package-v2-containerd",
		Tag:        "2.1.0",
		Digest:     testDigest,
	}, PackageManifest{
		SchemaVersion: 2,
		Kind:          "cri",
		Name:          "docker",
		Version:       "2.1.0",
		Platform:      PackageManifestPlatform{Arch: "amd64"},
		Contents: []PackageManifestFile{
			{Name: ContentConfigs, File: "configs.tar.gz", Digest: testDigest},
			{Name: ContentConfigs, File: "configs.tar.gz", Digest: testDigest},
		},
	})
	if err == nil {
		t.Fatalf("DerivePackageEntryFromManifest() expected identity mismatch error")
	}
}

func TestDerivePackageEntryFromManifestRejectsMissingArch(t *testing.T) {
	_, err := DerivePackageEntryFromManifest(PackageRef{
		Registry:   "registry.local",
		Repository: "package-v2-containerd",
		Tag:        "2.1.0",
		Digest:     testDigest,
	}, PackageManifest{
		SchemaVersion: 2,
		Kind:          "cri",
		Name:          "containerd",
		Version:       "2.1.0",
		Contents: []PackageManifestFile{
			{Name: ContentConfigs, File: "configs.tar.gz", Digest: testDigest},
			{Name: ContentConfigs, File: "configs.tar.gz", Digest: testDigest},
		},
	})
	if err == nil {
		t.Fatalf("DerivePackageEntryFromManifest() expected missing arch error")
	}
}
