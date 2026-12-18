/*
 * Copyright 2026 KubeClipper Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 */

package releasemanifest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"golang.org/x/sync/errgroup"

	deliveryindexer "github.com/kubeclipper/kubeclipper/pkg/delivery/indexer"
	registryconfig "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
)

type SyncOptions struct {
	Jobs          int // Zero retains serial execution for existing callers.
	Registry      string
	Arch          string
	Config        *registryconfig.Config
	ImageConfig   *registryconfig.Config
	Out           io.Writer
	SourceOptions []crane.Option
	Bundle        *Bundle
}

type SyncResult struct {
	Copied  int
	Skipped int
}

type artifactGroup struct {
	Source    string
	Target    string
	Artifacts []Artifact
}

// Destination preserves the inventory path when runtime images use a separate mirror.
func (a Artifact) Destination(packages, images string) string {
	if a.Type == ArtifactTypeRuntime && images != "" {
		packages = images
	}
	return strings.TrimRight(strings.TrimSpace(packages), "/") + "/" + a.Target
}

// ValidateDestinations rejects collisions introduced by overlapping mirror prefixes.
func (m *Manifest) ValidateDestinations(packages, images string) error {
	seen := make(map[string]string)
	for _, a := range m.Artifacts {
		target := a.Destination(packages, images)
		ref, err := name.ParseReference(target)
		if err != nil {
			return fmt.Errorf("invalid mirror target %q: %w", target, err)
		}
		if previous, ok := seen[ref.Name()]; ok && previous != a.Target {
			return fmt.Errorf("%s and %s map to the same destination %s", previous, a.Target, target)
		}
		seen[ref.Name()] = a.Target
	}
	return nil
}

type mirrorTargets struct {
	packages, images       string
	packageOpts, imageOpts []crane.Option
}

func (m *Manifest) mirrorTargets(ctx context.Context, packages, images *registryconfig.Config) (mirrorTargets, error) {
	var targets mirrorTargets
	if packages == nil {
		return targets, fmt.Errorf("target Registry config is required")
	}
	opts, err := packages.CraneOptions(ctx)
	if err != nil {
		return targets, err
	}
	targets.packageOpts = opts
	targets.packages = packages.Registry
	if images != nil {
		targets.imageOpts, err = images.CraneOptions(ctx)
		if err != nil {
			return targets, err
		}
		targets.images = images.Registry
	}
	return targets, m.ValidateDestinations(targets.packages, targets.images)
}

func (t mirrorTargets) destination(a Artifact) (string, []crane.Option) {
	opts := t.packageOpts
	if a.Type == ArtifactTypeRuntime && t.images != "" {
		opts = t.imageOpts
	}
	return a.Destination(t.packages, t.images), opts
}

type syncTarget struct {
	group       artifactGroup
	destination string
	opts        []crane.Option
	expected    string
	content     any
	status      string
}

func (t *syncTarget) resolve(m *Manifest, options *SyncOptions, sourceOpts []crane.Option) error {
	source, err := m.readSource(t.group, options.Arch, sourceOpts, options.Bundle)
	if err == nil {
		t.expected, t.content, err = validateSource(source, t.group.Artifacts, options.Arch)
	}
	if err != nil {
		return fmt.Errorf("validate source %s: %w", t.group.Source, err)
	}
	return nil
}

func Sync(ctx context.Context, manifest *Manifest, opts *SyncOptions) (SyncResult, error) {
	var result SyncResult
	if manifest == nil {
		return result, fmt.Errorf("release manifest is required")
	}
	if opts == nil {
		return result, fmt.Errorf("sync options are required")
	}
	options := *opts
	if options.Jobs < 0 {
		return result, fmt.Errorf("jobs cannot be negative")
	}
	if err := manifest.Validate(); err != nil {
		return result, err
	}
	if err := manifest.checkLock(); err != nil {
		return result, err
	}
	options.Registry = strings.TrimRight(strings.TrimSpace(options.Registry), "/")
	if options.Registry == "" {
		return result, fmt.Errorf("target Registry is required")
	}
	if options.Arch == "" {
		options.Arch = ArchAll
	}
	if options.Arch != ArchAll && options.Arch != ArchAMD64 && options.Arch != ArchARM64 {
		return result, fmt.Errorf("architecture must be amd64, arm64, or all")
	}
	if options.Config == nil {
		return result, fmt.Errorf("target Registry config is required")
	}
	if err := options.Config.ValidateRegistry(options.Registry); err != nil {
		return result, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	workers, workCtx := errgroup.WithContext(ctx)
	targets, err := manifest.mirrorTargets(workCtx, options.Config, options.ImageConfig)
	if err != nil {
		return result, err
	}
	sourceOptions := options.SourceOptions
	if len(sourceOptions) == 0 {
		sourceOptions = []crane.Option{crane.WithAuth(authn.Anonymous)}
	}
	sourceOptions = append(slices.Clone(sourceOptions), crane.WithContext(workCtx))

	var plan []syncTarget
	for _, group := range groupArtifacts(manifest.Artifacts) {
		group.Artifacts = selectedArtifacts(group.Artifacts, options.Arch)
		if len(group.Artifacts) == 0 {
			if manifest.Locked() || options.Bundle != nil {
				return result, fmt.Errorf("%s missing requested platform linux/%s", group.Target, options.Arch)
			}
			continue
		}
		dest, opts := targets.destination(group.Artifacts[0])
		item := syncTarget{group: group, destination: dest, opts: opts, status: "not-run"}
		// Freeze the entire locked selection before any worker can write.
		if manifest.Locked() {
			if err := item.resolve(manifest, &options, sourceOptions); err != nil {
				return result, err
			}
		}
		plan = append(plan, item)
	}

	workers.SetLimit(min(max(options.Jobs, 1), len(plan)))
	for i := range plan {
		if workCtx.Err() != nil {
			break
		}
		item := &plan[i]
		workers.Go(func() error {
			// Go may have waited for a slot released by a failing worker.
			if err := workCtx.Err(); err != nil {
				return err
			}
			err := item.run(workCtx, manifest, &options, sourceOptions)
			item.content = nil
			if options.Jobs <= 1 {
				writeStatus(options.Out, item.status, item.destination, item.expected)
			}
			return err
		})
	}
	err = workers.Wait()
	for _, item := range plan {
		switch item.status {
		case "copy":
			result.Copied++
		case "skip":
			result.Skipped++
		}
		if options.Jobs > 1 || item.status == "not-run" {
			writeStatus(options.Out, item.status, item.destination, item.expected)
		}
	}
	if err != nil {
		return result, err
	}
	return result, ctx.Err()
}

func (t *syncTarget) run(ctx context.Context, m *Manifest, options *SyncOptions, sourceOpts []crane.Option) error {
	t.status = "failed"
	if t.content == nil {
		if err := t.resolve(m, options, sourceOpts); err != nil {
			return err
		}
	}
	actual, exists, err := destinationDigest(t.destination, t.opts)
	if err != nil {
		return fmt.Errorf("inspect target %s: %w", t.destination, err)
	}
	matches := exists && actual == t.expected
	if exists && !matches && options.Arch != ArchAll && len(t.group.Artifacts[0].Platforms) != 0 {
		matches, err = t.matchesPlatform(m, options.Arch, actual)
		if err != nil {
			return err
		}
	}
	if matches {
		if err := t.checkExisting(ctx, actual, options.Arch); err != nil {
			return fmt.Errorf("incomplete target %s: %w", t.destination, err)
		}
		t.status = "skip"
		return nil
	}
	// A canceled request can have committed. Reconcile on the next import.
	t.status = "unknown"
	if err = writeContent(t.destination, t.content, t.opts); err != nil {
		return fmt.Errorf("copy %s to %s: %w", t.group.Source, t.destination, err)
	}
	actual, exists, err = destinationDigest(t.destination, t.opts)
	if err != nil {
		return fmt.Errorf("verify target %s after copy: %w", t.destination, err)
	}
	if !exists || actual != t.expected {
		t.status = "failed"
		return fmt.Errorf("target digest mismatch after copy: %s expected=%s actual=%s", t.destination, t.expected, actual)
	}
	t.status = "copy"
	return nil
}

// A matching tag does not imply that its referenced manifests and blobs survived.
func (t *syncTarget) checkExisting(ctx context.Context, actual, arch string) error {
	opts := crane.GetOptions(t.opts...)
	ref, err := name.ParseReference(t.destination, opts.Name...)
	if err != nil {
		return err
	}
	puller, err := remote.NewPuller(opts.Remote...)
	if err != nil {
		return err
	}
	target := verifyTarget{ref: ref, target: t.destination, puller: puller, evidence: expectedContent{root: actual}}
	if arch != ArchAll && len(t.group.Artifacts[0].Platforms) != 0 {
		target.platforms = []string{"linux/" + arch}
		target.evidence.children = map[string]string{target.platforms[0]: t.expected}
	} else {
		for _, a := range t.group.Artifacts {
			target.platforms = append(target.platforms, a.Platforms...)
		}
		if len(target.platforms) == 0 {
			target.platforms = []string{""}
		}
	}
	for _, item := range target.check(ctx, VerifyOptions{Arch: arch}, make(map[name.Digest]blobCheck)) {
		if len(item.Issues) != 0 {
			return fmt.Errorf("%s %s: %s", item.Platform, item.Issues[0].Digest, item.Issues[0].Detail)
		}
	}
	return nil
}

// Preserve a complete index when it already satisfies a single-platform request.
// A locked mirror must match either the approved root or the selected image.
func (t *syncTarget) matchesPlatform(m *Manifest, arch, actual string) (bool, error) {
	if entry := m.locked(t.group.Target); entry != nil {
		return actual == entry.RootDigest, nil
	}
	root, err := byDigest(t.destination, actual, t.opts)
	if err != nil {
		return false, fmt.Errorf("inspect target %s@%s: %w", t.destination, actual, err)
	}
	if root.index == nil {
		return false, nil
	}
	child, err := platformDescriptor(root.index, "linux/"+arch)
	if errors.Is(err, errMissingPlatform) || errors.Is(err, errDuplicatePlatform) {
		return false, nil
	}
	return child.Digest.String() == t.expected, err
}

func byDigest(ref, digest string, opts []crane.Option) (*artifactSource, error) {
	parsed, err := name.ParseReference(ref, crane.GetOptions(opts...).Name...)
	if err != nil {
		return nil, err
	}
	return remoteSource(parsed.Context().Digest(digest).Name(), opts)
}

func groupArtifacts(artifacts []Artifact) []artifactGroup {
	groups := make(map[string]*artifactGroup)
	for i := range artifacts {
		artifact := &artifacts[i]
		key := artifact.Source + "\x00" + artifact.Target
		group := groups[key]
		if group == nil {
			group = &artifactGroup{Source: artifact.Source, Target: artifact.Target}
			groups[key] = group
		}
		group.Artifacts = append(group.Artifacts, *artifact)
	}
	result := make([]artifactGroup, 0, len(groups))
	for _, group := range groups {
		result = append(result, *group)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Target < result[j].Target })
	return result
}

func selectedArtifacts(artifacts []Artifact, arch string) []Artifact {
	if arch == ArchAll {
		return artifacts
	}
	platform := "linux/" + arch
	result := make([]Artifact, 0, len(artifacts))
	for i := range artifacts {
		artifact := &artifacts[i]
		if len(artifact.Platforms) == 0 || containsString(artifact.Platforms, platform) {
			result = append(result, *artifact)
		}
	}
	return result
}

//nolint:gocyclo // OCI indexes and manifests require distinct digest and provenance paths.
func validateSource(descriptor *artifactSource, artifacts []Artifact, arch string) (digest string, content any, err error) {
	isIndex := descriptor.MediaType == types.OCIImageIndex || descriptor.MediaType == types.DockerManifestList
	if arch == ArchAll || len(artifacts[0].Platforms) == 0 {
		if artifacts[0].Type != ArtifactTypeRuntime && artifacts[0].Digest != "" && descriptor.Digest.String() != artifacts[0].Digest {
			return "", nil, fmt.Errorf("digest mismatch: manifest=%s source=%s", artifacts[0].Digest, descriptor.Digest)
		}
		if artifacts[0].Type == ArtifactTypeRuntime {
			if validationErr := validateRuntimeDigests(descriptor, artifacts); validationErr != nil {
				return "", nil, validationErr
			}
		}
		if artifacts[0].Type == ArtifactTypePackage {
			if validationErr := validatePackageProvenance(descriptor, &artifacts[0]); validationErr != nil {
				return "", nil, validationErr
			}
		}
		if isIndex {
			index, indexErr := descriptor.ImageIndex()
			return descriptor.Digest.String(), index, indexErr
		}
		image, imageErr := descriptor.Image()
		return descriptor.Digest.String(), image, imageErr
	}

	platform := "linux/" + arch
	if !isIndex {
		if artifacts[0].Digest != "" && descriptor.Digest.String() != artifacts[0].Digest {
			return "", nil, fmt.Errorf("digest mismatch: manifest=%s source=%s", artifacts[0].Digest, descriptor.Digest)
		}
		image, imageErr := descriptor.Image()
		if imageErr == nil && artifacts[0].Type == ArtifactTypePackage {
			imageErr = validateImageIdentity(image, &artifacts[0], platform)
		} else if imageErr == nil && artifacts[0].Type == ArtifactTypeRuntime && artifacts[0].Digest == "" {
			imageErr = validateImagePlatform(image, &artifacts[0], platform)
		}
		return descriptor.Digest.String(), image, imageErr
	}
	index, err := descriptor.ImageIndex()
	if err != nil {
		return "", nil, err
	}
	child, err := platformDescriptor(index, platform)
	if err != nil {
		return "", nil, err
	}
	if artifacts[0].Type == ArtifactTypeRuntime && artifacts[0].Digest != "" && child.Digest.String() != artifacts[0].Digest {
		return "", nil, fmt.Errorf("platform %s digest mismatch: manifest=%s source=%s", platform, artifacts[0].Digest, child.Digest)
	}
	image, err := index.Image(child.Digest)
	if err != nil {
		return "", nil, err
	}
	if artifacts[0].Type == ArtifactTypeRuntime && artifacts[0].Digest == "" {
		if err := validateImagePlatform(image, &artifacts[0], platform); err != nil {
			return "", nil, err
		}
	}
	if artifacts[0].Type == ArtifactTypePackage {
		if artifacts[0].Digest != "" && descriptor.Digest.String() != artifacts[0].Digest {
			return "", nil, fmt.Errorf("index digest mismatch: manifest=%s source=%s", artifacts[0].Digest, descriptor.Digest)
		}
		if err := validateImageIdentity(image, &artifacts[0], platform); err != nil {
			return "", nil, err
		}
	}
	return child.Digest.String(), image, nil
}

func validateRuntimeDigests(descriptor *artifactSource, artifacts []Artifact) error {
	if descriptor.MediaType != types.OCIImageIndex && descriptor.MediaType != types.DockerManifestList {
		if len(artifacts) != 1 || (artifacts[0].Digest != "" && descriptor.Digest.String() != artifacts[0].Digest) {
			return fmt.Errorf("runtime image digest mismatch")
		}
		if artifacts[0].Digest == "" {
			image, err := descriptor.Image()
			if err != nil {
				return err
			}
			return validateImagePlatform(image, &artifacts[0], artifacts[0].Platforms[0])
		}
		return nil
	}
	index, err := descriptor.ImageIndex()
	if err != nil {
		return err
	}
	for i := range artifacts {
		artifact := &artifacts[i]
		child, err := platformDescriptor(index, artifact.Platforms[0])
		if err != nil {
			return err
		}
		if artifact.Digest != "" && child.Digest.String() != artifact.Digest {
			return fmt.Errorf("platform %s digest mismatch: manifest=%s source=%s", artifact.Platforms[0], artifact.Digest, child.Digest)
		}
		if artifact.Digest == "" {
			image, err := index.Image(child.Digest)
			if err != nil {
				return err
			}
			if err := validateImagePlatform(image, artifact, artifact.Platforms[0]); err != nil {
				return err
			}
		}
	}
	return nil
}

func validatePackageProvenance(descriptor *artifactSource, artifact *Artifact) error {
	if descriptor.MediaType != types.OCIImageIndex && descriptor.MediaType != types.DockerManifestList {
		if len(artifact.Platforms) != 1 {
			return fmt.Errorf("source package image does not contain all requested platforms")
		}
		image, err := descriptor.Image()
		if err != nil {
			return err
		}
		return validateImageIdentity(image, artifact, artifact.Platforms[0])
	}
	index, err := descriptor.ImageIndex()
	if err != nil {
		return err
	}
	for _, platform := range artifact.Platforms {
		child, err := platformDescriptor(index, platform)
		if err != nil {
			return err
		}
		image, err := index.Image(child.Digest)
		if err != nil {
			return err
		}
		if err := validateImageIdentity(image, artifact, platform); err != nil {
			return err
		}
	}
	return nil
}

func validateImageIdentity(image v1.Image, artifact *Artifact, platform string) error {
	pkg, err := deliveryindexer.ReadPackageManifest(image)
	if err != nil {
		return fmt.Errorf("read package identity for %s: %w", platform, err)
	}
	if artifact.SourceRevision != "" && pkg.SourceRevision != artifact.SourceRevision {
		return fmt.Errorf("package sourceRevision mismatch for %s: expected=%s actual=%s",
			platform, artifact.SourceRevision, pkg.SourceRevision)
	}
	if pkg.Version != artifact.Component.Version || pkg.Kind != artifact.Component.Kind || pkg.Name != artifact.Component.Name {
		return fmt.Errorf("package identity mismatch for %s: expected %s/%s:%s", platform,
			artifact.Component.Kind, artifact.Component.Name, artifact.Component.Version)
	}
	if actual := pkg.Platform.OS + "/" + pkg.Platform.Arch; actual != platform {
		return fmt.Errorf("source platform mismatch: expected=%s actual=%s", platform, actual)
	}
	return nil
}

func validateImagePlatform(image v1.Image, artifact *Artifact, platform string) error {
	config, err := image.ConfigFile()
	if err != nil {
		return err
	}
	actual := config.OS + "/" + config.Architecture
	if actual != platform {
		return fmt.Errorf("source platform mismatch: expected=%s actual=%s", platform, actual)
	}
	return nil
}

var (
	errDuplicatePlatform = errors.New("duplicate platform")
	errMissingPlatform   = errors.New("source index does not contain platform")
)

func platformDescriptor(index v1.ImageIndex, platform string) (v1.Descriptor, error) {
	manifest, err := index.IndexManifest()
	if err != nil {
		return v1.Descriptor{}, err
	}
	parts := strings.Split(platform, "/")
	var match *v1.Descriptor
	for i := range manifest.Manifests {
		descriptor := &manifest.Manifests[i]
		if descriptor.Platform != nil && descriptor.Platform.OS == parts[0] && descriptor.Platform.Architecture == parts[1] {
			variant := descriptor.Platform.Variant
			if len(parts) == 3 && variant != parts[2] {
				continue
			}
			if len(parts) == 2 && variant != "" && !(parts[1] == "arm64" && variant == "v8") && !(parts[1] == "amd64" && variant == "v1") {
				continue
			}
			if match != nil {
				return v1.Descriptor{}, fmt.Errorf("%w %s: %s and %s", errDuplicatePlatform, platform, match.Digest, descriptor.Digest)
			}
			match = descriptor
		}
	}
	if match != nil {
		return *match, nil
	}
	return v1.Descriptor{}, fmt.Errorf("%w %s", errMissingPlatform, platform)
}

func destinationDigest(reference string, options []crane.Option) (digest string, exists bool, err error) {
	descriptor, err := crane.Head(reference, options...)
	if err == nil {
		return descriptor.Digest.String(), true, nil
	}
	var transportError *transport.Error
	if errors.As(err, &transportError) && transportError.StatusCode == http.StatusNotFound {
		return "", false, nil
	}
	return "", false, err
}

func writeContent(reference string, content any, options []crane.Option) error {
	parsed := crane.GetOptions(options...)
	// Air-gapped mirrors must include foreign layers rather than depend on their external URLs.
	parsed.Remote = append(parsed.Remote, remote.WithNondistributable)
	target, err := name.ParseReference(reference, parsed.Name...)
	if err != nil {
		return err
	}
	switch typed := content.(type) {
	case v1.ImageIndex:
		return remote.WriteIndex(target, typed, parsed.Remote...)
	case v1.Image:
		return remote.Write(target, typed, parsed.Remote...)
	default:
		return fmt.Errorf("unsupported source content %T", content)
	}
}

func containsString(values []string, value string) bool {
	return slices.Contains(values, value)
}

func writeStatus(out io.Writer, status, reference, digest string) {
	if out != nil {
		if digest != "" {
			reference += "@" + digest
		}
		_, _ = fmt.Fprintf(out, "%s: %s\n", status, reference)
	}
}
