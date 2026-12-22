/*
 * Copyright 2026 KubeClipper Authors.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *     http://www.apache.org/licenses/LICENSE-2.0
 */

package releasemanifest

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/crane"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/indexer"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
)

// artifactSource lets online and local content share selection and validation.
type artifactSource struct {
	v1.Descriptor
	image v1.Image
	index v1.ImageIndex
}

func remoteSource(ref string, options []crane.Option) (*artifactSource, error) {
	descriptor, err := crane.Get(ref, options...)
	if err != nil {
		return nil, err
	}
	source := &artifactSource{Descriptor: descriptor.Descriptor}
	if descriptor.MediaType.IsIndex() {
		source.index, err = descriptor.ImageIndex()
	} else {
		source.image, err = descriptor.Image()
	}
	return source, err
}

func (s *artifactSource) Image() (v1.Image, error) {
	if s.image == nil {
		return nil, fmt.Errorf("source %s is not an image", s.Digest)
	}
	return s.image, nil
}

func (s *artifactSource) ImageIndex() (v1.ImageIndex, error) {
	if s.index == nil {
		return nil, fmt.Errorf("source %s is not an image index", s.Digest)
	}
	return s.index, nil
}

func (s *artifactSource) content() any {
	if s.MediaType == types.OCIImageIndex || s.MediaType == types.DockerManifestList {
		return s.index
	}
	return s.image
}

// Only qualification binaries set this via -ldflags. The approved inventory,
// mirror destinations and stable clients always retain the release tag.
var candidateCoreRef string

// SourceRef identifies the bundle entry or remote tag used to read this artifact.
func (a Artifact) SourceRef(registry, images string, bundle *Bundle) string {
	if bundle != nil {
		return "bundle:" + a.Target
	}
	ref := a.Destination(registry, images)
	repo, _, staged := strings.Cut(candidateCoreRef, ":candidate-")
	if staged && strings.HasPrefix(ref, repo+":") && strings.HasPrefix(a.Target, "package-kubeclipper:") {
		return candidateCoreRef
	}
	return ref
}

// ResolvePackage reads only the declared tag at the configured mirror and
// binds subsequent payload fetches to the validated platform image.
func (a *Artifact) ResolvePackage(ctx context.Context, cfg *registry.Config, arch string) (apis.PackageEntry, error) {
	platform := "linux/" + arch
	if a.Type != ArtifactTypePackage {
		return apis.PackageEntry{}, fmt.Errorf("%s is not a package image", a.Target)
	}
	if err := a.validatePackageTarget(); err != nil {
		return apis.PackageEntry{}, err
	}
	if !slices.Contains(a.Platforms, platform) {
		return apis.PackageEntry{}, fmt.Errorf("release manifest does not declare %s for %s", platform, a.Target)
	}
	opts, err := cfg.CraneOptions(ctx)
	if err != nil {
		return apis.PackageEntry{}, err
	}
	ref := cfg.Registry + "/" + a.Target
	img, err := crane.Pull(ref, append(opts, crane.WithPlatform(&v1.Platform{OS: "linux", Architecture: arch}))...)
	if err != nil {
		return apis.PackageEntry{}, fmt.Errorf("resolve %s for %s: %w", ref, platform, err)
	}
	pkg, err := indexer.ReadPackageManifest(img)
	if err != nil {
		return apis.PackageEntry{}, fmt.Errorf("read %s: %w", ref, err)
	}
	if err := a.validatePackageIdentity(pkg, platform); err != nil {
		return apis.PackageEntry{}, fmt.Errorf("%s: %w", ref, err)
	}
	digest, err := img.Digest()
	if err != nil {
		return apis.PackageEntry{}, err
	}
	return apis.DerivePackageEntryFromManifest(apis.PackageRef{
		Registry: cfg.Registry, Repository: apis.PackageRepository(a.Component.Kind, a.Component.Name), Tag: a.Component.Version, Digest: digest.String(),
	}, pkg)
}
