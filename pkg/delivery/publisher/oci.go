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

package publisher

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/compression"
	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"

	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/packageimage"
	deliveryregistry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
)

type PublishRequest struct {
	// StagingTag changes only the registry reference, preserving package metadata.
	StagingTag       string
	PackagePath      string
	Kind             string
	Name             string
	Version          string
	Arch             string
	Registry         string
	ContentProfile   string
	SourceURL        string
	SourceRevision   string
	ExternalContents []deliveryapis.ArtifactContent
	RegistryConfig   *deliveryregistry.Config
}

type PublishResult struct {
	Transport deliveryapis.TransportRef
	Contents  []deliveryapis.ArtifactContent
}

type OCIArtifactPublisher struct{}

const (
	packageWriteAttempts = 3

	// kindBootstrap packages carry the platform's own binaries; without a
	// source revision nothing can prove which commit the binaries were built
	// from, so publishing one without it fails closed.
	kindBootstrap = "bootstrap"
)

func NewOCIArtifactPublisher() *OCIArtifactPublisher {
	return &OCIArtifactPublisher{}
}

func (p *OCIArtifactPublisher) Publish(req PublishRequest) (*PublishResult, error) {
	if req.PackagePath == "" && len(req.ExternalContents) == 0 {
		return nil, fmt.Errorf("package path or external content is required")
	}
	if req.Kind == "" || req.Name == "" || req.Version == "" || req.Arch == "" {
		return nil, fmt.Errorf("kind, name, version and arch are required")
	}
	if req.Registry == "" {
		return nil, fmt.Errorf("registry is required")
	}
	if req.Kind == kindBootstrap && req.SourceRevision == "" {
		return nil, fmt.Errorf("source revision is required for bootstrap packages; the upgrade path verifies platform binaries against it (set KC_SOURCE_REVISION)")
	}
	profile := req.ContentProfile
	if profile == "" {
		profile = deliveryapis.ContentProfileForKind(req.Kind)
	}

	workdir, err := os.MkdirTemp("", "kc-oci-publisher-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(workdir)

	var payloads []payloadFile
	if req.PackagePath != "" {
		extractedDir := filepath.Join(workdir, "pkg")
		if err = extractTarGz(req.PackagePath, extractedDir); err != nil {
			return nil, err
		}
		payloads, err = inspectPackageContents(extractedDir, req.Name, req.Version, req.Arch, profile)
		if err != nil {
			return nil, err
		}
	}
	contents := append(buildContents(payloads), req.ExternalContents...)
	if err = validatePublishContents(profile, contents); err != nil {
		return nil, err
	}

	req.ContentProfile = profile
	img, err := buildArtifactImage(workdir, payloads, req)
	if err != nil {
		return nil, err
	}
	if _, err = packageimage.Read(img); err != nil {
		return nil, err
	}
	tag := req.Version
	if req.StagingTag != "" {
		tag = req.StagingTag
	}
	target := repositoryRef(req.Registry, req.Kind, req.Name, tag)
	digest, err := img.Digest()
	if err != nil {
		return nil, err
	}
	registryConfig := req.RegistryConfig
	if registryConfig == nil {
		registryConfig, err = deliveryregistry.Resolve(req.Registry)
		if err != nil {
			return nil, err
		}
	}
	registryConfigCopy := *registryConfig
	registryConfig = &registryConfigCopy
	if err := registryConfig.ValidateRegistry(req.Registry); err != nil {
		return nil, err
	}
	if err := pushPackageIndex(context.Background(), target, img, req.Arch, registryConfig); err != nil {
		return nil, err
	}

	return &PublishResult{
		Transport: deliveryapis.TransportRef{
			Type:   deliveryapis.TransportOCI,
			Ref:    target,
			Digest: digest.String(),
		},
		Contents: contents,
	}, nil
}

type payloadFile struct {
	name      string
	path      string
	file      string
	mediaType string
	digest    string
}

func buildContents(payloads []payloadFile) []deliveryapis.ArtifactContent {
	contents := make([]deliveryapis.ArtifactContent, 0, len(payloads))
	for _, payload := range payloads {
		contents = append(contents, deliveryapis.ArtifactContent{
			Name:      payload.name,
			File:      payload.file,
			Digest:    payload.digest,
			MediaType: payload.mediaType,
		})
	}
	return contents
}

func validatePublishContents(profile string, contents []deliveryapis.ArtifactContent) error {
	inventory := deliveryapis.NewPackageInventory("validation")
	inventory.Spec.Packages = append(inventory.Spec.Packages, deliveryapis.PackageEntry{
		Kind:           "validation",
		Name:           "validation",
		Version:        "v0.0.0",
		OS:             deliveryapis.DefaultPackageOS,
		Arch:           "amd64",
		ContentProfile: profile,
		Transport: deliveryapis.TransportRef{
			Type:   deliveryapis.TransportOCI,
			Ref:    "registry.local/package-validation:v0.0.0",
			Digest: "sha256:1111111111111111111111111111111111111111111111111111111111111111",
		},
		Contents: contents,
	})
	return inventory.Validate()
}

func packageManifest(req PublishRequest, profile string, payloads []payloadFile, externalContents []deliveryapis.ArtifactContent) deliveryapis.PackageManifest {
	manifest := deliveryapis.PackageManifest{
		SchemaVersion:  deliveryapis.PackageSchemaVersion,
		Kind:           req.Kind,
		Name:           req.Name,
		Version:        req.Version,
		SourceRevision: req.SourceRevision,
		ContentProfile: profile,
		Platform: deliveryapis.PackageManifestPlatform{
			OS:   "linux",
			Arch: req.Arch,
		},
		Contents: make([]deliveryapis.PackageManifestFile, 0, len(payloads)),
	}
	for _, payload := range payloads {
		mediaType := payload.mediaType
		if mediaType == "" {
			mediaType = mediaTypeForPayloadContent(payload.name, profile)
		}
		manifest.Contents = append(manifest.Contents, deliveryapis.PackageManifestFile{
			Name:      payload.name,
			File:      payload.file,
			MediaType: mediaType,
			Digest:    payload.digest,
		})
	}
	for _, content := range externalContents {
		mediaType := content.MediaType
		if mediaType == "" {
			mediaType = deliveryapis.MediaTypeForContent(content.Name)
		}
		manifest.Contents = append(manifest.Contents, deliveryapis.PackageManifestFile{
			Name:      content.Name,
			File:      content.File,
			MediaType: mediaType,
			Digest:    content.Digest,
			Transport: content.Transport,
		})
	}
	return manifest
}

func buildArtifactImage(workdir string, payloads []payloadFile, req PublishRequest) (v1.Image, error) {
	pkg := packageManifest(req, req.ContentProfile, payloads, req.ExternalContents)
	layers := make([]v1.Layer, 0, len(payloads))
	for i, payload := range payloads {
		if !isBinaryPayloadContent(payload.name) {
			sum, err := fileDigest(payload.path)
			if err != nil {
				return nil, err
			}
			pkg.Contents[i].FileDigest = sum
		}
		target := filepath.Join(workdir, fmt.Sprintf("layer-%d.tar", i))
		if err := writePackageLayer(target, payload); err != nil {
			return nil, err
		}
		layer, err := tarball.LayerFromFile(target, tarball.WithMediaType(types.OCILayer), tarball.WithCompression(compression.GZip))
		if err != nil {
			return nil, err
		}
		layers = append(layers, layer)
	}
	return packageimage.Build(pkg, layers, req.SourceURL)
}

func writePackageLayer(target string, payload payloadFile) error {
	if err := deliveryapis.ValidateContentFileName(payload.file); err != nil {
		return err
	}
	file, err := os.Create(target)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(file)
	mode := int64(0644)
	if isBinaryPayloadContent(payload.name) {
		mode = 0755
	}
	err = addFileToRootFSTar(tw, payload.path, packageimage.Root+payload.file, mode)
	return errors.Join(err, tw.Close(), file.Close())
}

func addFileToRootFSTar(tw *tar.Writer, src, name string, mode int64) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", src)
	}
	file, err := os.Open(src)
	if err != nil {
		return err
	}
	defer file.Close()
	if err = tw.WriteHeader(&tar.Header{
		Name: name,
		Mode: mode,
		Size: info.Size(),
	}); err != nil {
		return err
	}
	_, err = io.Copy(tw, file)
	return err
}

func pushPackageIndex(ctx context.Context, target string, img v1.Image, arch string, config *deliveryregistry.Config) error {
	configCopy := *config
	craneOpts, err := configCopy.CraneOptions(ctx)
	if err != nil {
		return err
	}
	opts := crane.GetOptions(craneOpts...)
	ref, err := name.ParseReference(target, opts.Name...)
	if err != nil {
		return err
	}
	digest, err := img.Digest()
	if err != nil {
		return fmt.Errorf("calculate package image digest: %w", err)
	}

	// The Distribution API has no portable compare-and-swap operation for tags.
	// Serialize writers in this process, verify every write, and let the release
	// workflow's component concurrency group serialize separate publisher processes.
	unlock, err := lockPublishReference(ctx, ref.Name())
	if err != nil {
		return fmt.Errorf("lock package reference %s: %w", ref.Name(), err)
	}
	defer unlock()

	platform := v1.Platform{OS: "linux", Architecture: arch}
	var verificationErr error
	for attempt := range packageWriteAttempts {
		index, readErr := existingPackageIndex(ref, opts.Remote...)
		if readErr != nil {
			return fmt.Errorf("inspect existing package index %s: %w", ref.Name(), readErr)
		}
		existingDigest, found, inspectErr := packagePlatformDigest(index, platform.OS, platform.Architecture)
		if inspectErr != nil {
			return fmt.Errorf("inspect package platform %s in %s: %w", platform, ref.Name(), inspectErr)
		}
		if found && existingDigest == digest {
			return nil
		}
		next := buildPackageIndex(index, img, arch)
		if writeErr := remote.WriteIndex(ref, next, opts.Remote...); writeErr != nil {
			return fmt.Errorf("write package index %s: %w", ref.Name(), writeErr)
		}
		written, readErr := existingPackageIndex(ref, opts.Remote...)
		if readErr != nil {
			return fmt.Errorf("verify package index %s after write: %w", ref.Name(), readErr)
		}
		verificationErr = verifyPackageIndex(written, next)
		if verificationErr == nil {
			writtenDigest, writtenFound, inspectErr := packagePlatformDigest(written, platform.OS, platform.Architecture)
			switch {
			case inspectErr != nil:
				verificationErr = inspectErr
			case !writtenFound:
				verificationErr = fmt.Errorf("written index has no %s descriptor", platform)
			case writtenDigest != digest:
				verificationErr = fmt.Errorf("written index %s digest is %s, want %s", platform, writtenDigest, digest)
			}
		}
		if verificationErr == nil {
			return nil
		}
		if attempt+1 < packageWriteAttempts {
			if waitErr := waitPackageWriteRetry(ctx, attempt); waitErr != nil {
				return waitErr
			}
		}
	}
	return fmt.Errorf("verify package index %s after %d attempts: %w", ref.Name(), packageWriteAttempts, verificationErr)
}

func buildPackageIndex(base v1.ImageIndex, img v1.Image, arch string) v1.ImageIndex {
	platform := v1.Platform{OS: "linux", Architecture: arch}
	index := mutate.RemoveManifests(base, func(desc v1.Descriptor) bool {
		return desc.Platform != nil && desc.Platform.OS == platform.OS && desc.Platform.Architecture == platform.Architecture
	})
	index = mutate.AppendManifests(index, mutate.IndexAddendum{
		Add: img,
		Descriptor: v1.Descriptor{
			MediaType: types.OCIManifestSchema1,
			Platform:  &platform,
		},
	})
	return mutate.IndexMediaType(index, types.OCIImageIndex)
}

func existingPackageIndex(ref name.Reference, options ...remote.Option) (v1.ImageIndex, error) {
	desc, exists, err := remoteDescriptor(ref, options...)
	if err != nil {
		return nil, err
	}
	if !exists {
		return empty.Index, nil
	}
	switch desc.MediaType {
	case types.OCIImageIndex, types.DockerManifestList:
		index, err := desc.ImageIndex()
		if err != nil {
			return nil, fmt.Errorf("decode existing image index: %w", err)
		}
		if _, err = index.IndexManifest(); err != nil {
			return nil, fmt.Errorf("parse existing image index: %w", err)
		}
		return index, nil
	case types.OCIManifestSchema1, types.DockerManifestSchema2:
		image, err := desc.Image()
		if err != nil {
			return nil, fmt.Errorf("decode existing package image: %w", err)
		}
		manifest, err := packageimage.Read(image)
		if err != nil {
			return nil, fmt.Errorf("read existing package manifest: %w", err)
		}
		platform := v1.Platform{OS: manifest.Platform.OS, Architecture: manifest.Platform.Arch}
		if platform.OS == "" {
			platform.OS = "linux"
		}
		if platform.Architecture == "" {
			return nil, fmt.Errorf("existing package image has no architecture")
		}
		return mutate.AppendManifests(empty.Index, mutate.IndexAddendum{
			Add: image,
			Descriptor: v1.Descriptor{
				MediaType: desc.MediaType,
				Platform:  &platform,
			},
		}), nil
	default:
		return nil, fmt.Errorf("existing reference has unsupported media type %q", desc.MediaType)
	}
}

func remoteDescriptor(ref name.Reference, options ...remote.Option) (*remote.Descriptor, bool, error) {
	desc, err := remote.Get(ref, options...)
	if err == nil {
		return desc, true, nil
	}
	var transportErr *transport.Error
	if errors.As(err, &transportErr) && transportErr.StatusCode == http.StatusNotFound {
		return nil, false, nil
	}
	return nil, false, err
}

func packagePlatformDigest(index v1.ImageIndex, osName, architecture string) (v1.Hash, bool, error) {
	manifest, err := index.IndexManifest()
	if err != nil {
		return v1.Hash{}, false, err
	}
	var digest v1.Hash
	found := false
	for i := range manifest.Manifests {
		descriptor := &manifest.Manifests[i]
		if descriptor.Platform == nil || descriptor.Platform.OS != osName || descriptor.Platform.Architecture != architecture {
			continue
		}
		if found {
			return v1.Hash{}, false, fmt.Errorf("multiple descriptors found for %s/%s", osName, architecture)
		}
		digest = descriptor.Digest
		found = true
	}
	return digest, found, nil
}

func verifyPackageIndex(actual, expected v1.ImageIndex) error {
	expectedManifest, err := expected.IndexManifest()
	if err != nil {
		return fmt.Errorf("read expected index: %w", err)
	}
	actualManifest, err := actual.IndexManifest()
	if err != nil {
		return fmt.Errorf("read written index: %w", err)
	}
	actualDescriptors := make(map[string]int, len(actualManifest.Manifests))
	for i := range actualManifest.Manifests {
		actualDescriptors[packageDescriptorKey(&actualManifest.Manifests[i])]++
	}
	for i := range expectedManifest.Manifests {
		key := packageDescriptorKey(&expectedManifest.Manifests[i])
		if actualDescriptors[key] == 0 {
			return fmt.Errorf("written index is missing descriptor %s", key)
		}
		actualDescriptors[key]--
	}
	return nil
}

func packageDescriptorKey(descriptor *v1.Descriptor) string {
	platform := "<none>"
	if descriptor.Platform != nil {
		platform = strings.Join([]string{
			descriptor.Platform.OS,
			descriptor.Platform.Architecture,
			descriptor.Platform.Variant,
		}, "/")
	}
	return fmt.Sprintf("%s|%s|%s", platform, descriptor.MediaType, descriptor.Digest)
}

func waitPackageWriteRetry(ctx context.Context, attempt int) error {
	timer := time.NewTimer(time.Duration(attempt+1) * 100 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func inspectPackageContents(root, name, version, arch, profile string) ([]payloadFile, error) {
	expected := expectedPayloadContents(profile)
	found := make(map[string]payloadFile, len(expected))
	err := filepath.Walk(root, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.IsDir() {
			return nil
		}
		if isMetadataFile(info.Name()) {
			return nil
		}
		if info.Name() == "images.tar.gz" {
			return fmt.Errorf("embedded runtime image archive %q is not supported; publish runtime images as standard images", path)
		}
		contentName, ok := contentNameFromFile(info.Name(), profile)
		if !ok {
			return nil
		}
		if !pathMatchesPackage(path, name, version, arch) {
			return nil
		}
		if _, exists := found[contentName]; exists {
			return fmt.Errorf("duplicate payload %q in package", contentName)
		}
		if err := validatePayloadFile(path, contentName); err != nil {
			return err
		}
		digest, err := payloadDigest(path, contentName)
		if err != nil {
			return err
		}
		found[contentName] = payloadFile{
			name:      contentName,
			path:      path,
			file:      info.Name(),
			mediaType: mediaTypeForPayloadContent(contentName, profile),
			digest:    digest,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var payloads []payloadFile
	if profile == deliveryapis.ContentProfileBinary {
		for _, payload := range found {
			payloads = append(payloads, payload)
		}
		sort.Slice(payloads, func(i, j int) bool {
			return payloads[i].name < payloads[j].name
		})
	} else {
		for _, name := range expected {
			if payload, ok := found[name]; ok {
				payloads = append(payloads, payload)
			}
		}
	}
	if len(payloads) == 0 {
		return nil, fmt.Errorf("no supported payloads found in package")
	}
	return payloads, nil
}

func repositoryRef(registry, kind, name, version string) string {
	return fmt.Sprintf("%s/%s:%s", strings.TrimRight(registry, "/"), deliveryapis.PackageRepository(kind, name), version)
}

func expectedPayloadContents(profile string) []string {
	switch profile {
	case deliveryapis.ContentProfileK8s:
		return []string{
			deliveryapis.ContentConfigs,
		}
	case deliveryapis.ContentProfileRuntime:
		return []string{
			deliveryapis.ContentConfigs,
		}
	case deliveryapis.ContentProfileAddon:
		return []string{
			deliveryapis.ContentConfigs,
			deliveryapis.ContentCharts,
		}
	case deliveryapis.ContentProfileExtension:
		return []string{deliveryapis.ContentConfigs}
	case deliveryapis.ContentProfileBinary:
		return []string{deliveryapis.ContentBinary}
	default:
		return []string{
			deliveryapis.ContentConfigs,
			deliveryapis.ContentCharts,
		}
	}
}

func pathMatchesPackage(path, name, version, arch string) bool {
	slashed := filepath.ToSlash(path)
	versionArch := "/" + version + "/" + arch + "/"
	nameVersionArch := "/" + name + "/" + version + "/" + arch + "/"
	return strings.Contains(slashed, versionArch) || strings.Contains(slashed, nameVersionArch)
}

func validatePayloadFile(path, contentName string) error {
	if isBinaryPayloadContent(contentName) {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if info.Size() == 0 {
			return fmt.Errorf("payload %q is empty", filepath.Base(path))
		}
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	gzr, err := gzip.NewReader(file)
	if err != nil {
		return fmt.Errorf("payload %q is not gzip/tgz: %w", filepath.Base(path), err)
	}
	defer gzr.Close()
	tr := tar.NewReader(gzr)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			return fmt.Errorf("payload %q archive is empty", filepath.Base(path))
		}
		if err != nil {
			return fmt.Errorf("payload %q is not a readable tar archive: %w", filepath.Base(path), err)
		}
		if header.Typeflag == tar.TypeReg {
			return nil
		}
	}
}

func contentNameFromFile(file, profile string) (string, bool) {
	if profile == deliveryapis.ContentProfileBinary {
		return file, true
	}
	switch file {
	case deliveryapis.ContentFile(deliveryapis.ContentConfigs):
		return deliveryapis.ContentConfigs, true
	case deliveryapis.ContentFile(deliveryapis.ContentCharts):
		return deliveryapis.ContentCharts, true
	default:
		return "", false
	}
}

func isMetadataFile(file string) bool {
	return file == ".DS_Store" || strings.HasPrefix(file, "._")
}

func payloadDigest(path, contentName string) (string, error) {
	if isBinaryPayloadContent(contentName) {
		return fileDigest(path)
	}
	return gzipUncompressedDigest(path)
}

func mediaTypeForPayloadContent(contentName, profile string) string {
	if profile == deliveryapis.ContentProfileBinary || isBinaryPayloadContent(contentName) {
		return deliveryapis.MediaTypeBinaryLayer
	}
	return deliveryapis.MediaTypeForContent(contentName)
}

func isBinaryPayloadContent(contentName string) bool {
	switch contentName {
	case deliveryapis.ContentConfigs, deliveryapis.ContentCharts:
		return false
	default:
		return true
	}
}

func gzipUncompressedDigest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	gzr, err := gzip.NewReader(f)
	if err != nil {
		return "", err
	}
	defer gzr.Close()
	h := sha256.New()
	if _, err = io.Copy(h, gzr); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

func fileDigest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

func extractTarGz(src, dst string) error {
	file, err := os.Open(src)
	if err != nil {
		return err
	}
	defer file.Close()
	gzr, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer gzr.Close()
	tr := tar.NewReader(gzr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		target := filepath.Join(dst, filepath.Clean(hdr.Name))
		if !strings.HasPrefix(target, filepath.Clean(dst)+string(filepath.Separator)) && filepath.Clean(target) != filepath.Clean(dst) {
			return fmt.Errorf("tar entry %q escapes destination", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err = os.MkdirAll(target, 0755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err = os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return err
			}
			w, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, os.FileMode(hdr.Mode))
			if err != nil {
				return err
			}
			if _, err = io.Copy(w, tr); err != nil {
				w.Close()
				return err
			}
			if err = w.Close(); err != nil {
				return err
			}
		}
	}
}
