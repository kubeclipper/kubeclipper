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
	"fmt"
	"sort"
	"strings"

	utilversion "k8s.io/apimachinery/pkg/util/version"
)

const (
	PackageRepositoryPrefix = "package-v2-"
	PackageSchemaVersion    = 2
	ChartRepositoryPrefix   = "kubeclipper/charts"
)

type HelmChartComponent struct {
	ChartName string
	Kind      string
	Name      string
	Profile   string
}

var helmChartComponents = []HelmChartComponent{
	{
		ChartName: "tigera-operator",
		Kind:      "cni",
		Name:      "calico",
		Profile:   ContentProfileAddon,
	},
}

type PackageManifestFile struct {
	LayerDigest string `json:"layerDigest,omitempty"`
	// FileDigest pins the original archive bytes; Digest pins the unpacked payload.
	FileDigest string       `json:"fileDigest,omitempty"`
	Name       string       `json:"name"`
	File       string       `json:"file"`
	MediaType  string       `json:"mediaType,omitempty"`
	Digest     string       `json:"digest,omitempty"`
	Transport  TransportRef `json:"transport,omitempty"`
}

type PackageManifestPlatform struct {
	OS   string `json:"os"`
	Arch string `json:"arch"`
}

type PackageManifest struct {
	SchemaVersion  int                     `json:"schemaVersion"`
	Kind           string                  `json:"kind"`
	Name           string                  `json:"name"`
	Version        string                  `json:"version"`
	SourceRevision string                  `json:"sourceRevision,omitempty"`
	ContentProfile string                  `json:"contentProfile,omitempty"`
	Platform       PackageManifestPlatform `json:"platform"`
	Contents       []PackageManifestFile   `json:"contents"`
}

type PackageRef struct {
	Registry   string
	Repository string
	Tag        string
	Digest     string
}

// PackageRepository returns the flat repository used by all package producers and consumers.
func PackageRepository(kind, name string) string {
	if kind == "bootstrap" {
		return PackageRepositoryPrefix + "bootstrap-" + name
	}
	return PackageRepositoryPrefix + name
}

func IsPackageRepository(repository string) bool {
	suffix, ok := strings.CutPrefix(repository, PackageRepositoryPrefix)
	return ok && suffix != "" && !strings.Contains(suffix, "/") &&
		suffix != "bootstrap-" && !strings.HasPrefix(suffix, "-")
}

func ResolveHelmChartComponent(repository string) (HelmChartComponent, bool) {
	repository = strings.Trim(repository, "/")
	prefix := ChartRepositoryPrefix + "/"
	if !strings.HasPrefix(repository, prefix) {
		return HelmChartComponent{}, false
	}
	chartName := strings.TrimPrefix(repository, prefix)
	if chartName == "" || strings.Contains(chartName, "/") {
		return HelmChartComponent{}, false
	}
	for _, component := range helmChartComponents {
		if component.ChartName == chartName {
			return component, true
		}
	}
	return HelmChartComponent{}, false
}

// SupportPolicyRepositories returns the fixed OCI repositories needed to
// resolve artifacts allowed by a support policy. This avoids requiring
// registry-wide catalog permission for normal cluster operations.
func SupportPolicyRepositories(policy *SupportPolicy) []string {
	repositories := map[string]struct{}{
		PackageRepository("k8s", "k8s"): {},
	}
	if policy == nil {
		return sortedRepositoryKeys(repositories)
	}
	for _, supported := range policy.Spec.Policies {
		for _, slot := range supported.ComponentSlots {
			for _, option := range slot.Options {
				if option.Kind == "" || option.Name == "" {
					continue
				}
				repositories[PackageRepository(option.Kind, option.Name)] = struct{}{}
			}
		}
	}
	return sortedRepositoryKeys(repositories)
}

func sortedRepositoryKeys(repositories map[string]struct{}) []string {
	result := make([]string, 0, len(repositories))
	for repository := range repositories {
		result = append(result, repository)
	}
	sort.Strings(result)
	return result
}

// HelmChartTag encodes SemVer build metadata because OCI tags cannot contain '+'.
func HelmChartTag(version string) (string, error) {
	if !strings.Contains(version, "+") {
		return version, nil
	}
	if _, err := utilversion.ParseSemantic(version); err != nil {
		return "", fmt.Errorf("invalid Helm chart version %q: %w", version, err)
	}
	return strings.Replace(version, "+", "_", 1), nil
}

func helmChartVersion(tag string) string {
	if !strings.Contains(tag, "_") {
		return tag
	}
	version := strings.Replace(tag, "_", "+", 1)
	if _, err := utilversion.ParseSemantic(version); err != nil {
		return tag
	}
	return version
}

func DerivePackageEntriesFromHelmChart(ref PackageRef, component HelmChartComponent, archs []string) ([]PackageEntry, error) {
	if ref.Registry == "" {
		return nil, fmt.Errorf("registry is required")
	}
	if ref.Repository == "" {
		return nil, fmt.Errorf("repository is required")
	}
	if ref.Tag == "" {
		return nil, fmt.Errorf("tag is required")
	}
	if !digestRegexp.MatchString(ref.Digest) {
		return nil, fmt.Errorf("digest must be sha256:<64 hex>")
	}
	if component.Kind == "" || component.Name == "" || component.ChartName == "" {
		return nil, fmt.Errorf("helm chart component mapping is incomplete")
	}
	if len(archs) == 0 {
		return nil, fmt.Errorf("archs are required")
	}
	refString := packageRef(ref.Registry, ref.Repository, ref.Tag)
	version := helmChartVersion(ref.Tag)
	entries := make([]PackageEntry, 0, len(archs))
	for _, arch := range archs {
		entry := PackageEntry{
			Kind:           component.Kind,
			Name:           component.Name,
			Version:        version,
			OS:             DefaultPackageOS,
			Arch:           arch,
			ContentProfile: component.Profile,
			Transport: TransportRef{
				Type:   TransportOCI,
				Ref:    refString,
				Digest: ref.Digest,
			},
			Contents: []ArtifactContent{
				{
					Name:      ContentCharts,
					File:      "charts.tgz",
					MediaType: MediaTypeHelmChartLayer,
					Transport: TransportRef{
						Type:   TransportHelmOCI,
						Ref:    repositoryRef(ref.Registry, ref.Repository),
						Digest: ref.Digest,
					},
				},
			},
		}
		if err := validatePackageEntry(entry); err != nil {
			return nil, fmt.Errorf("derived helm chart package %s/%s:%s/%s/%s: %w", entry.Kind, entry.Name, entry.Version, entry.OS, entry.Arch, err)
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func DerivePackageEntryFromManifest(ref PackageRef, manifest PackageManifest) (PackageEntry, error) {
	if ref.Registry == "" {
		return PackageEntry{}, fmt.Errorf("registry is required")
	}
	if ref.Repository == "" {
		return PackageEntry{}, fmt.Errorf("repository is required")
	}
	if ref.Tag == "" {
		return PackageEntry{}, fmt.Errorf("tag is required")
	}
	if !digestRegexp.MatchString(ref.Digest) {
		return PackageEntry{}, fmt.Errorf("digest must be sha256:<64 hex>")
	}
	kind, name := manifest.Kind, manifest.Name
	if !IsPackageRepository(ref.Repository) || ref.Repository != PackageRepository(kind, name) {
		return PackageEntry{}, fmt.Errorf("manifest identity %s/%s does not match package repository %q", kind, name, ref.Repository)
	}
	if manifest.SchemaVersion != PackageSchemaVersion {
		return PackageEntry{}, fmt.Errorf("unsupported package manifest schemaVersion %d", manifest.SchemaVersion)
	}
	if manifest.Version != ref.Tag {
		return PackageEntry{}, fmt.Errorf("manifest identity %s/%s:%s does not match repository %s/%s:%s", manifest.Kind, manifest.Name, manifest.Version, kind, name, ref.Tag)
	}
	profile := manifest.ContentProfile
	if profile == "" {
		profile = ContentProfileForKind(kind)
	}
	if manifest.Platform.Arch == "" {
		return PackageEntry{}, fmt.Errorf("platform arch is required")
	}
	if manifest.Platform.OS == "" {
		return PackageEntry{}, fmt.Errorf("platform os is required")
	}
	contents, err := contentsFromManifestFiles(manifest.Contents)
	if err != nil {
		return PackageEntry{}, fmt.Errorf("platform[%s/%s]: %w", manifest.Platform.OS, manifest.Platform.Arch, err)
	}
	entry := PackageEntry{
		Kind:           kind,
		Name:           name,
		Version:        ref.Tag,
		SourceRevision: manifest.SourceRevision,
		OS:             manifest.Platform.OS,
		Arch:           manifest.Platform.Arch,
		ContentProfile: profile,
		Transport: TransportRef{
			Type:   TransportOCI,
			Ref:    packageRef(ref.Registry, ref.Repository, ref.Tag),
			Digest: ref.Digest,
		},
		Contents: contents,
	}
	if err = validatePackageEntry(entry); err != nil {
		return PackageEntry{}, fmt.Errorf("derived package %s/%s:%s/%s/%s: %w", kind, name, ref.Tag, manifest.Platform.OS, manifest.Platform.Arch, err)
	}
	return entry, nil
}

func contentsFromManifestFiles(files []PackageManifestFile) ([]ArtifactContent, error) {
	if len(files) == 0 {
		return nil, fmt.Errorf("files are required")
	}
	contents := make([]ArtifactContent, 0, len(files))
	seen := make(map[string]struct{}, len(files))
	for i, file := range files {
		if file.Name == "" {
			return nil, fmt.Errorf("files[%d] name is required", i)
		}
		if file.File == "" {
			return nil, fmt.Errorf("files[%d] file is required", i)
		}
		if file.Transport.Type == "" && !digestRegexp.MatchString(file.Digest) {
			return nil, fmt.Errorf("files[%d] digest must be sha256:<64 hex>", i)
		}
		if _, exists := seen[file.Name]; exists {
			return nil, fmt.Errorf("duplicate file content %q", file.Name)
		}
		seen[file.Name] = struct{}{}
		mediaType := file.MediaType
		if mediaType == "" {
			mediaType = MediaTypeForContent(file.Name)
		}
		contents = append(contents, ArtifactContent{
			Name:      file.Name,
			File:      file.File,
			Digest:    file.Digest,
			MediaType: mediaType,
			Transport: file.Transport,
		})
	}
	return contents, nil
}

func packageRef(registry, repository, tag string) string {
	return fmt.Sprintf("%s/%s:%s", strings.TrimRight(registry, "/"), strings.Trim(repository, "/"), tag)
}

func repositoryRef(registry, repository string) string {
	return fmt.Sprintf("%s/%s", strings.TrimRight(registry, "/"), strings.Trim(repository, "/"))
}
