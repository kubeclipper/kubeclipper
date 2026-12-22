/*
 * Copyright 2026 KubeClipper Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package releasemanifest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"

	imagename "github.com/google/go-containerregistry/pkg/name"
	"gopkg.in/yaml.v2"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
)

const (
	maxManifestBytes     = 16 << 20
	APIVersion           = "delivery.kubeclipper.io/v1alpha1"
	Kind                 = "ReleaseManifest"
	OfficialSourcePrefix = "ghcr.io/kubeclipper"

	bootstrapKind       = "bootstrap"
	ArtifactTypePackage = "package-image"
	ArtifactTypeChart   = "helm-chart"
	ArtifactTypeRuntime = "runtime-image"
	ArchAMD64           = "amd64"
	ArchARM64           = "arm64"
	ArchAll             = "all"
	PlatformAMD64       = "linux/amd64"
	PlatformARM64       = "linux/arm64"
)

var stableVersionPattern = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)

type Manifest struct {
	APIVersion string     `json:"apiVersion" yaml:"apiVersion"`
	Kind       string     `json:"kind"`
	Metadata   Metadata   `json:"metadata"`
	Registry   string     `json:"registry"`
	Artifacts  []Artifact `json:"artifacts"`
}

type Metadata struct {
	Name           string `json:"name"`
	Version        string `json:"version"`
	SourceRevision string `json:"sourceRevision,omitempty" yaml:"sourceRevision,omitempty"`
}

type Artifact struct {
	Type      string    `json:"type"`
	Component Component `json:"component"`
	Target    string    `json:"target"`
	Platforms []string  `json:"platforms,omitempty"`

	SourceRevision string `json:"sourceRevision,omitempty" yaml:"sourceRevision,omitempty"`
}

type Component struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Version string `json:"version"`
}

func IsStableVersion(version string) bool {
	return stableVersionPattern.MatchString(version)
}

// BootstrapArtifact returns the unique bootstrap package for name, or nil if absent.
func (m *Manifest) BootstrapArtifact(name string) *Artifact {
	for i := range m.Artifacts {
		a := &m.Artifacts[i]
		if a.Type == ArtifactTypePackage && a.Component.Kind == bootstrapKind && a.Component.Name == name {
			return a
		}
	}
	return nil
}

func Parse(data []byte) (*Manifest, error) {
	if len(data) > maxManifestBytes {
		return nil, fmt.Errorf("release manifest exceeds 16 MiB")
	}
	decoder := yaml.NewDecoder(io.LimitReader(bytes.NewReader(data), maxManifestBytes))
	decoder.SetStrict(true)
	var manifest Manifest
	if err := decoder.Decode(&manifest); err != nil {
		return nil, fmt.Errorf("decode release manifest: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, fmt.Errorf("decode release manifest: multiple documents are not supported")
		}
		return nil, fmt.Errorf("decode release manifest: %w", err)
	}
	if err := manifest.Validate(); err != nil {
		return nil, err
	}
	return &manifest, nil
}

func (m *Manifest) Validate() error {
	return m.ValidateSources("")
}

// ValidateSources checks the manifest with the optional runtime image prefix applied.
func (m *Manifest) ValidateSources(images string) error { //nolint:gocyclo // Report each invalid field separately.
	if m == nil {
		return fmt.Errorf("release manifest is required")
	}
	if m.APIVersion != APIVersion {
		return fmt.Errorf("release manifest apiVersion must be %s", APIVersion)
	}
	if m.Kind != Kind {
		return fmt.Errorf("release manifest kind must be %s", Kind)
	}
	if strings.TrimSpace(m.Metadata.Name) == "" {
		return fmt.Errorf("release manifest metadata.name is required")
	}
	if !IsStableVersion(m.Metadata.Version) {
		return fmt.Errorf("release manifest metadata.version must be a stable vX.Y.Z version")
	}
	if len(m.Artifacts) == 0 {
		return fmt.Errorf("release manifest artifacts must not be empty")
	}
	m.Registry = strings.TrimRight(strings.TrimSpace(m.Registry), "/")
	if m.Registry == "" || strings.Contains(m.Registry, "://") {
		return fmt.Errorf("release manifest registry must be a registry prefix without a scheme")
	}
	seen := make(map[string]bool, len(m.Artifacts))
	bootstrap := make(map[string]*Artifact)
	for i := range m.Artifacts {
		artifact := &m.Artifacts[i]
		if err := artifact.validate(i); err != nil {
			return err
		}
		if _, err := imagename.NewTag(artifact.Destination(m.Registry, images), imagename.StrictValidation); err != nil {
			if images != "" && artifact.Type == ArtifactTypeRuntime {
				return fmt.Errorf("invalid --image-registry for %s: %w", artifact.Target, err)
			}
			return fmt.Errorf("invalid release registry or artifact[%d].target: %w", i, err)
		}
		if seen[artifact.Target] {
			return fmt.Errorf("artifact[%d] duplicates target %q; list all platforms together", i, artifact.Target)
		}
		seen[artifact.Target] = true
		if artifact.Type == ArtifactTypePackage && artifact.Component.Kind == bootstrapKind {
			name := artifact.Component.Name
			if bootstrap[name] != nil {
				return fmt.Errorf("release manifest contains multiple bootstrap/%s artifacts", name)
			}
			bootstrap[name] = artifact
		}
	}
	core := bootstrap["kubeclipper"]
	if core == nil {
		return fmt.Errorf("release manifest bootstrap/kubeclipper artifact is required")
	}
	if m.Metadata.SourceRevision != "" && core.SourceRevision != m.Metadata.SourceRevision {
		return fmt.Errorf("release manifest sourceRevision does not match bootstrap/kubeclipper sourceRevision")
	}
	return nil
}

func (a *Artifact) validate(index int) error { //nolint:gocyclo // Artifact validation keeps field-specific errors for release diagnostics.
	switch a.Type {
	case ArtifactTypeChart:
		if len(a.Platforms) != 0 {
			return fmt.Errorf("artifact[%d] helm-chart must not specify platforms", index)
		}
	case ArtifactTypePackage, ArtifactTypeRuntime:
	default:
		return fmt.Errorf("artifact[%d].type is unsupported: %q", index, a.Type)
	}
	if strings.TrimSpace(a.Component.Kind) == "" || strings.TrimSpace(a.Component.Name) == "" || strings.TrimSpace(a.Component.Version) == "" {
		return fmt.Errorf("artifact[%d].component kind, name, and version are required", index)
	}
	a.Target = strings.TrimSpace(a.Target)
	cleanTarget := path.Clean(a.Target)
	unsafeTarget := a.Target == "" || strings.HasPrefix(a.Target, "/") || cleanTarget == "." ||
		cleanTarget != a.Target || strings.HasPrefix(cleanTarget, "../")
	if unsafeTarget {
		return fmt.Errorf("artifact[%d].target must be a clean relative Registry path", index)
	}
	if !taggedReference(a.Target) {
		return fmt.Errorf("artifact[%d].target must include a tag", index)
	}
	platforms := make(map[string]struct{}, len(a.Platforms))
	for _, platform := range a.Platforms {
		if platform != PlatformAMD64 && platform != PlatformARM64 {
			return fmt.Errorf("artifact[%d].platforms contains unsupported platform %q", index, platform)
		}
		if _, ok := platforms[platform]; ok {
			return fmt.Errorf("artifact[%d].platforms contains duplicate platform %q", index, platform)
		}
		platforms[platform] = struct{}{}
	}
	if a.Type == ArtifactTypeRuntime && len(a.Platforms) == 0 {
		return fmt.Errorf("artifact[%d] runtime-image platforms are required", index)
	}
	if a.Type == ArtifactTypePackage {
		if apis.IsLegacyPackageReference(a.Target) {
			return fmt.Errorf("artifact[%d] legacy package repository: regenerate the release with v2 packages", index)
		}
		if err := a.validatePackageTarget(); err != nil {
			return fmt.Errorf("artifact[%d] %w", index, err)
		}
		if len(a.Platforms) == 0 {
			return fmt.Errorf("artifact[%d] package-image platforms are required", index)
		}
	}
	return nil
}

func (a *Artifact) validatePackageTarget() error {
	repo, tag, _ := strings.Cut(a.Target, ":")
	expected := apis.PackageRepository(a.Component.Kind, a.Component.Name)
	if repo != expected || !apis.IsPackageRepository(repo) {
		return fmt.Errorf("package target repository %q does not match expected repository %q", repo, expected)
	}
	if tag != a.Component.Version {
		return fmt.Errorf("package target tag %q does not match component version %q", tag, a.Component.Version)
	}
	return nil
}

func taggedReference(ref string) bool {
	repo, tag, ok := strings.Cut(path.Base(ref), ":")
	return ok && repo != "" && tag != "" && !strings.ContainsAny(tag, ":/") && !strings.Contains(ref, "@")
}
