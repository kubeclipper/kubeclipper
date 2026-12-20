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
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/crane"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"sigs.k8s.io/yaml"
)

const LockFile = "release-lock.yaml"

// Only qualification binaries set this via -ldflags. The approved inventory,
// mirror destinations and stable clients always retain the release tag.
var candidateCoreRef string

func (g artifactGroup) readRef() string {
	repo, _, staged := strings.Cut(candidateCoreRef, ":candidate-")
	if staged && strings.HasPrefix(g.Source, repo+":") && strings.HasPrefix(g.Target, "package-v2-bootstrap-kubeclipper:") {
		return candidateCoreRef
	}
	return g.Source
}

type ReleaseLock struct {
	SchemaVersion   string           `json:"schemaVersion"`
	Release         string           `json:"release"`
	InventorySHA256 string           `json:"inventorySHA256"`
	Artifacts       []LockedArtifact `json:"artifacts"`
}

type LockedArtifact struct {
	Type           string           `json:"type"`
	Target         string           `json:"target"`
	Component      Component        `json:"component"`
	RootDigest     string           `json:"rootDigest"`
	MediaType      types.MediaType  `json:"mediaType"`
	Platforms      []LockedPlatform `json:"platforms,omitempty"`
	SourceRevision string           `json:"sourceRevision,omitempty"`
}

type LockedPlatform struct {
	Platform string `json:"platform"`
	Digest   string `json:"digest"`
}

// Registry locations may change between qualification and a private mirror.
// Hash all logical inventory fields, including the path relative to the registry.
func (m *Manifest) inventoryHash() (string, error) {
	if err := m.Validate(); err != nil {
		return "", err
	}
	canonical := *m
	canonical.Registries = Registries{}
	canonical.Artifacts = slices.Clone(m.Artifacts)
	for i := range canonical.Artifacts {
		a := &canonical.Artifacts[i]
		prefix := m.Registries.Package
		if a.Type == ArtifactTypeRuntime {
			prefix = m.Registries.Image
		}
		if a.Source != strings.TrimSuffix(prefix, "/")+"/"+a.Target {
			return "", fmt.Errorf("locked source path must match %s", a.Target)
		}
		a.Source = a.Target
	}
	data, err := json.Marshal(canonical)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// Qualify records the same descriptors used for provenance and platform checks.
func (m *Manifest) Qualify(opts []crane.Option) (*ReleaseLock, error) {
	hash, err := m.inventoryHash()
	if err != nil {
		return nil, err
	}
	l := &ReleaseLock{SchemaVersion: "v1", Release: m.Metadata.Version, InventorySHA256: hash}
	for _, g := range groupArtifacts(m.Artifacts) {
		root, err := remoteSource(g.readRef(), opts)
		if err != nil {
			return nil, err
		}
		if _, _, err = validateSource(root, g.Artifacts, ArchAll); err != nil {
			return nil, fmt.Errorf("qualify %s: %w", g.Target, err)
		}
		first := g.Artifacts[0]
		entry := LockedArtifact{Type: first.Type, Target: g.Target, Component: first.Component, SourceRevision: first.SourceRevision, RootDigest: root.Digest.String(), MediaType: root.MediaType}
		for _, a := range g.Artifacts {
			for _, platform := range a.Platforms {
				digest, image, err := root.platformImage(platform)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", g.Target, err)
				}
				if a.Type == ArtifactTypePackage {
					cfg, err := image.ConfigFile()
					if err != nil {
						return nil, err
					}
					revision := cfg.Config.Labels["org.opencontainers.image.revision"]
					if entry.SourceRevision != "" && revision != entry.SourceRevision {
						return nil, fmt.Errorf("%s: inconsistent source revision for %s", g.Target, platform)
					}
					entry.SourceRevision = revision
				}
				entry.Platforms = append(entry.Platforms, LockedPlatform{platform, digest})
			}
		}
		l.Artifacts = append(l.Artifacts, entry)
	}
	return l, l.validate(m)
}

func (s *artifactSource) platformImage(platform string) (string, v1.Image, error) {
	if s.index == nil {
		return s.Digest.String(), s.image, nil
	}
	desc, err := platformDescriptor(s.index, platform)
	if err != nil {
		return "", nil, err
	}
	image, err := s.index.Image(desc.Digest)
	return desc.Digest.String(), image, err
}

func validHash(value string) bool {
	h, err := v1.NewHash(value)
	return err == nil && h.Algorithm == "sha256"
}

func (l *ReleaseLock) validate(m *Manifest) error {
	hash, err := m.inventoryHash()
	if err != nil {
		return err
	}
	if l.SchemaVersion != "v1" || l.Release != m.Metadata.Version || l.InventorySHA256 != hash {
		return fmt.Errorf("release lock mismatch: expected schema v1 release %s inventorySHA256=%s", m.Metadata.Version, hash)
	}
	groups := groupArtifacts(m.Artifacts)
	if len(groups) != len(l.Artifacts) {
		return fmt.Errorf("release lock expected %d targets", len(groups))
	}
	for i, g := range groups {
		e := l.Artifacts[i]
		first := g.Artifacts[0]
		if e.Target != g.Target || e.Type != first.Type || e.Component != first.Component || !validHash(e.RootDigest) || (!e.MediaType.IsIndex() && !e.MediaType.IsImage()) || (first.SourceRevision != "" && first.SourceRevision != e.SourceRevision) {
			return fmt.Errorf("invalid release lock entry for %s", g.Target)
		}
		n := 0
		for _, a := range g.Artifacts {
			if a.Type != ArtifactTypeRuntime && a.Digest != "" && a.Digest != e.RootDigest {
				return fmt.Errorf("%s expected=%s actual=%s", a.Target, a.Digest, e.RootDigest)
			}
			for _, platform := range a.Platforms {
				if n >= len(e.Platforms) || e.Platforms[n].Platform != platform {
					return fmt.Errorf("%s missing locked platform %s", a.Target, platform)
				}
				digest := e.Platforms[n].Digest
				if !validHash(digest) || (!e.MediaType.IsIndex() && digest != e.RootDigest) || (a.Type == ArtifactTypeRuntime && a.Digest != "" && a.Digest != digest) {
					return fmt.Errorf("invalid locked digest for %s %s: %s", a.Target, platform, digest)
				}
				n++
			}
		}
		if n != len(e.Platforms) || n > 1 && !e.MediaType.IsIndex() {
			return fmt.Errorf("%s invalid locked platforms", g.Target)
		}
	}
	return nil
}

func (m *Manifest) BindLock(data []byte) error {
	var l ReleaseLock
	if err := yaml.UnmarshalStrict(data, &l); err != nil {
		return fmt.Errorf("decode release lock: %w", err)
	}
	if err := l.validate(m); err != nil {
		return err
	}
	m.lock = &l
	m.lockData = slices.Clone(data)
	return nil
}

func (m *Manifest) checkLock() error {
	if m.lock != nil {
		return m.lock.validate(m)
	}
	if m.Metadata.LockRequired {
		return fmt.Errorf("release %s requires %s", m.Metadata.Version, LockFile)
	}
	return nil
}

func (m *Manifest) LoadLock(ctx context.Context, path string, d Downloader, online bool) error {
	var data []byte
	var err error
	switch {
	case path != "":
		data, err = os.ReadFile(path)
	case m.Metadata.LockRequired && online:
		data, err = d.asset(ctx, m.Metadata.Version, "release-lock")
	default:
		return m.checkLock()
	}
	if err != nil {
		return fmt.Errorf("release lock for %s: %w", m.Metadata.Version, err)
	}
	if m.lock != nil && !slices.Equal(m.lockData, data) {
		return fmt.Errorf("bundle lock differs from supplied release lock")
	}
	return m.BindLock(data)
}

func (m *Manifest) locked(target string) *LockedArtifact {
	if m.lock == nil {
		return nil
	}
	for i := range m.lock.Artifacts {
		if m.lock.Artifacts[i].Target == target {
			return &m.lock.Artifacts[i]
		}
	}
	return nil
}

func (e *LockedArtifact) verify(root *artifactSource, arch string) error {
	if e == nil {
		return nil
	}
	if root.Digest.String() != e.RootDigest || root.MediaType != e.MediaType {
		if e.MediaType.IsIndex() && root.MediaType.IsImage() && arch != ArchAll {
			for _, p := range e.Platforms {
				if (arch == "" || p.Platform == "linux/"+arch) && root.Digest.String() == p.Digest {
					return nil
				}
			}
		}
		return fmt.Errorf("%s platform=%s expected=%s (%s) actual=%s (%s)", e.Target, arch, e.RootDigest, e.MediaType, root.Digest, root.MediaType)
	}
	for _, p := range e.Platforms {
		actual := root.Digest.String()
		if root.index != nil {
			child, err := platformDescriptor(root.index, p.Platform)
			if err != nil {
				return fmt.Errorf("%s %s expected=%s: %w", e.Target, p.Platform, p.Digest, err)
			}
			actual = child.Digest.String()
		}
		if actual != p.Digest {
			return fmt.Errorf("%s %s expected=%s actual=%s", e.Target, p.Platform, p.Digest, actual)
		}
	}
	return nil
}

func (m *Manifest) readSource(group artifactGroup, arch string, opts []crane.Option, bundle *Bundle) (*artifactSource, error) {
	entry := m.locked(group.Target)
	var root *artifactSource
	var err error
	switch {
	case bundle != nil:
		root, err = bundle.source(group.Target)
	case entry != nil:
		var head *v1.Descriptor
		head, err = crane.Head(group.readRef(), opts...)
		if err == nil {
			if head.Digest.String() != entry.RootDigest {
				if err = entry.verify(&artifactSource{Descriptor: *head}, arch); err != nil {
					return nil, err
				}
			}
			root, err = byDigest(group.readRef(), head.Digest.String(), opts)
		}
	default:
		root, err = remoteSource(group.Source, opts)
	}
	if err != nil {
		return nil, err
	}
	if err = entry.verify(root, arch); err != nil {
		return nil, err
	}
	return root, nil
}
