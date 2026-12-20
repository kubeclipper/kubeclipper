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
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/indexer"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
)

func (m *Manifest) Locked() bool { return m != nil && m.lock != nil }

func (m *Manifest) ServerLockPath() string {
	return filepath.Join(filepath.Dir(registry.ServerConfigPath), "release-lock-"+m.Metadata.Version+".yaml")
}

// StageLock keeps the approved bytes and the old server's versioned lock separate.
func (m *Manifest) StageLock(copyFile func(local, remote string) error) error {
	if !m.Locked() {
		return nil
	}
	dir, err := os.MkdirTemp("", "kc-release-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, filepath.Base(m.ServerLockPath()))
	if err = os.WriteFile(path, m.lockData, 0600); err != nil {
		return err
	}
	return copyFile(path, m.ServerLockPath())
}

// BootstrapManifest never downloads a lock for a private or disconnected source.
func BootstrapManifest(ctx context.Context, version, location, lockPath string) (*Manifest, error) {
	m, err := Load("")
	if err != nil {
		return nil, err
	}
	if !m.Metadata.LockRequired && lockPath == "" {
		return m, nil
	}
	if version != "" && version != m.Metadata.Version {
		return nil, fmt.Errorf("bootstrap release %s does not match embedded release %s", version, m.Metadata.Version)
	}
	if err = m.LoadLock(ctx, lockPath, Downloader{}, location == m.Registries.Package); err != nil {
		return nil, err
	}
	return m.WithRegistry(location)
}

// LockedInventory reads only approved logical repositories, without a catalog
// or tag listing. An empty arch requests all locally mirrored platforms.
func (m *Manifest) LockedInventory(ctx context.Context, cfg *registry.Config, arch string, repositories []string) (*apis.PackageInventory, error) {
	if !m.Locked() {
		return nil, fmt.Errorf("release lock required")
	}
	if err := m.checkLock(); err != nil {
		return nil, err
	}
	location := m.Registries.Package
	if err := cfg.ValidateRegistry(location); err != nil {
		return nil, err
	}
	opts, err := cfg.CraneOptions(ctx)
	if err != nil {
		return nil, err
	}
	inv := apis.NewPackageInventory("release")
	inv.Spec.Registry = location
	for _, g := range groupArtifacts(m.Artifacts) {
		a := g.Artifacts[0]
		repo, tag, _ := strings.Cut(g.Target, ":")
		if a.Type == ArtifactTypeRuntime || !slices.Contains(repositories, repo) {
			continue
		}
		root, err := m.readSource(g, arch, opts, nil)
		if err != nil {
			return nil, fmt.Errorf("locked inventory %s: %w", g.Target, err)
		}
		ref := apis.PackageRef{Registry: location, Repository: repo, Tag: tag, Digest: root.Digest.String()}
		if a.Type == ArtifactTypeChart {
			chart, ok := apis.ResolveHelmChartComponent(repo)
			if !ok {
				return nil, fmt.Errorf("unknown locked chart %s", repo)
			}
			entries, err := apis.DerivePackageEntriesFromHelmChart(ref, chart, []string{ArchAMD64, ArchARM64})
			if err != nil {
				return nil, err
			}
			inv.Spec.Packages = append(inv.Spec.Packages, entries...)
			continue
		}
		for _, p := range m.locked(g.Target).Platforms {
			if arch != "" && p.Platform != "linux/"+arch || root.index == nil && root.Digest.String() != p.Digest {
				continue
			}
			_, image, err := root.platformImage(p.Platform)
			if err != nil {
				return nil, err
			}
			payload, err := indexer.ReadPackageManifest(image)
			if err != nil {
				return nil, fmt.Errorf("%s %s: %w", g.Target, p.Platform, err)
			}
			if payload.Platform.OS+"/"+payload.Platform.Arch != p.Platform || (Component{payload.Kind, payload.Name, payload.Version}) != a.Component {
				return nil, fmt.Errorf("%s expected %s %+v, got %s/%s %s/%s:%s", g.Target, p.Platform, a.Component, payload.Platform.OS, payload.Platform.Arch, payload.Kind, payload.Name, payload.Version)
			}
			ref.Digest = p.Digest
			entry, err := apis.DerivePackageEntryFromManifest(ref, payload)
			if err != nil {
				return nil, err
			}
			inv.Spec.Packages = append(inv.Spec.Packages, entry)
		}
	}
	return inv, inv.Validate()
}
