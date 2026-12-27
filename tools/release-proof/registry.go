// Copyright 2026 KubeClipper Authors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/packageimage"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
)

func readTag(ref string, opts []remote.Option) (*remote.Descriptor, error) {
	tag, err := name.NewTag(ref, name.StrictValidation)
	if err != nil {
		return nil, err
	}
	return remote.Get(tag, opts...)
}

func readImage(repo name.Repository, desc *v1.Descriptor, opts []remote.Option) (v1.Image, error) {
	child, err := remote.Get(repo.Digest(desc.Digest.String()), opts...)
	if err != nil {
		return nil, err
	}
	if !desc.MediaType.IsImage() || child.Size != desc.Size || child.MediaType != desc.MediaType {
		return nil, fmt.Errorf("child descriptor mismatch for %s@%s", repo, desc.Digest)
	}
	return child.Image()
}

func platformImage(root *remote.Descriptor, repo name.Repository, wanted string, opts []remote.Option) (v1.Image, string, error) {
	if !root.MediaType.IsIndex() {
		img, err := root.Image()
		return img, root.Digest.String(), err
	}
	var index v1.IndexManifest
	if err := json.Unmarshal(root.Manifest, &index); err != nil {
		return nil, "", err
	}
	if index.SchemaVersion != 2 {
		return nil, "", fmt.Errorf("invalid image index schema")
	}
	var match *v1.Descriptor
	for i := range index.Manifests {
		child := &index.Manifests[i]
		if child.Platform == nil || child.Platform.OS+"/"+child.Platform.Architecture != wanted {
			continue
		}
		if match != nil {
			return nil, "", fmt.Errorf("duplicate %s in %s@%s", wanted, repo, root.Digest)
		}
		match = child
	}
	if match == nil {
		return nil, "", fmt.Errorf("missing %s in %s@%s", wanted, repo, root.Digest)
	}
	img, err := readImage(repo, match, opts)
	return img, match.Digest.String(), err
}

func inspect(ref string, a *releasemanifest.Artifact, opts []remote.Option) (artifact, error) {
	tag, err := name.NewTag(ref, name.StrictValidation)
	if err != nil {
		return artifact{}, err
	}
	root, err := remote.Get(tag, opts...)
	if err != nil {
		return artifact{}, err
	}
	if (!root.MediaType.IsIndex() && len(a.Platforms) > 1) || (root.MediaType.IsIndex() && len(a.Platforms) == 0) {
		return artifact{}, fmt.Errorf("unexpected root media type for %s", ref)
	}
	entry := artifact{Root: root.Digest.String(), Platforms: make(map[string]platform)}
	for _, arch := range a.Platforms {
		img, digest, err := platformImage(root, tag.Context(), arch, opts)
		if err != nil {
			return artifact{}, err
		}
		meta, err := inspectPlatform(img, a, arch, digest)
		if err != nil {
			return artifact{}, fmt.Errorf("%s: %w", ref, err)
		}
		entry.Platforms[arch] = meta
	}
	if a.Component.Kind == bootstrapKind && a.Component.Name == "console" {
		if !sameConsoleSource(entry.Platforms["linux/amd64"], entry.Platforms["linux/arm64"]) {
			return artifact{}, fmt.Errorf("%s has missing or inconsistent Console provenance", ref)
		}
	}
	return entry, nil
}

func sameConsoleSource(amd, arm platform) bool {
	return revisionPattern.MatchString(amd.Revision) && amd.Revision == arm.Revision && amd.Source != "" && amd.Source == arm.Source
}

func inspectPlatform(img v1.Image, a *releasemanifest.Artifact, arch, digest string) (platform, error) {
	cfg, err := img.ConfigFile()
	if err != nil {
		return platform{}, err
	}
	if cfg.OS+"/"+cfg.Architecture != arch {
		return platform{}, fmt.Errorf("%s config platform mismatch", arch)
	}
	labels := cfg.Config.Labels
	meta := platform{
		Digest:   digest,
		Revision: labels["org.opencontainers.image.revision"],
		Source:   labels["org.opencontainers.image.source"],
	}
	if a.Type == releasemanifest.ArtifactTypePackage {
		pkg, err := packageimage.Read(img)
		if err != nil {
			return platform{}, err
		}
		if pkg.Kind != a.Component.Kind || pkg.Name != a.Component.Name || pkg.Version != a.Component.Version ||
			(a.SourceRevision != "" && pkg.SourceRevision != a.SourceRevision) {
			return platform{}, fmt.Errorf("%s package identity mismatch", arch)
		}
	}
	return meta, nil
}

func (p *proof) checkTags(m *releasemanifest.Manifest, prefix string, candidate bool, opts []remote.Option) error {
	if prefix == "" {
		prefix = p.Registry
	}
	for i := range m.Artifacts {
		a := &m.Artifacts[i]
		ref := p.reference(a, prefix, candidate)
		root, err := readTag(ref, opts)
		if err != nil {
			return err
		}
		if want := p.Artifacts[a.Target].Root; root.Digest.String() != want {
			return fmt.Errorf("%s drifted: expected %s, got %s", ref, want, root.Digest)
		}
	}
	return nil
}

// A missing tag can be created only after an explicit Registry API response.
func absent(err error) bool {
	var reply *transport.Error
	if !errors.As(err, &reply) || reply.StatusCode != http.StatusNotFound || len(reply.Errors) != 1 {
		return false
	}
	code := reply.Errors[0].Code
	return code == transport.ManifestUnknownErrorCode || code == transport.NameUnknownErrorCode
}

type transfer struct {
	source *remote.Descriptor
	target name.Tag
}

func (t *transfer) checkTarget(opts []remote.Option) (bool, error) {
	old, err := remote.Get(t.target, opts...)
	if absent(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect %s: %w", t.target, err)
	}
	if old.Digest != t.source.Digest {
		return false, fmt.Errorf("immutable release conflict at %s: existing %s, approved %s", t.target, old.Digest, t.source.Digest)
	}
	if err := checkGraph(t.target.Context(), old, opts, make(map[v1.Hash]bool)); err != nil {
		return false, fmt.Errorf("incomplete existing release %s: %w", t.target, err)
	}
	return true, nil
}

// Read nested manifests by digest and check the presence and size of each blob.
func checkGraph(repo name.Repository, root *remote.Descriptor, opts []remote.Option, seen map[v1.Hash]bool) error {
	if seen[root.Digest] {
		return nil
	}
	seen[root.Digest] = true
	if root.MediaType.IsIndex() {
		return checkChildren(repo, root, opts, seen)
	}
	img, err := root.Image()
	if err != nil {
		return err
	}
	m, err := img.Manifest()
	if err != nil {
		return err
	}
	blobs := slices.Clone(m.Layers)
	blobs = append(blobs, m.Config)
	for i := range blobs {
		blob := &blobs[i]
		layer, err := remote.Layer(repo.Digest(blob.Digest.String()), opts...)
		if err != nil {
			return err
		}
		size, err := layer.Size()
		if err != nil {
			return err
		}
		if size != blob.Size {
			return fmt.Errorf("unexpected blob size for %s", blob.Digest)
		}
	}
	return nil
}

func checkChildren(repo name.Repository, root *remote.Descriptor, opts []remote.Option, seen map[v1.Hash]bool) error {
	var index v1.IndexManifest
	if err := json.Unmarshal(root.Manifest, &index); err != nil {
		return err
	}
	for i := range index.Manifests {
		child := &index.Manifests[i]
		desc, err := remote.Get(repo.Digest(child.Digest.String()), opts...)
		if err != nil {
			return err
		}
		if desc.Size != child.Size || desc.MediaType != child.MediaType {
			return fmt.Errorf("child descriptor mismatch for %s", child.Digest)
		}
		if err := checkGraph(repo, desc, opts, seen); err != nil {
			return err
		}
	}
	return nil
}

func (t *transfer) commit(opts []remote.Option, copyRepository bool) error {
	// Recheck even when the complete inventory was preflighted. Registry PUT
	// has no compare-and-swap guarantee, so production still needs one writer.
	if exists, err := t.checkTarget(opts); err != nil || exists {
		return err
	}
	oneAttempt := remote.WithRetryBackoff(remote.Backoff{Steps: 1, Duration: time.Millisecond})
	var writeErr error
	writeOpts := append(append([]remote.Option{}, opts...), oneAttempt, remote.WithRetryStatusCodes())
	switch {
	case !copyRepository:
		writeErr = remote.Put(t.target, t.source, writeOpts...)
	case t.source.MediaType.IsIndex():
		idx, err := t.source.ImageIndex()
		if err != nil {
			return err
		}
		writeErr = remote.WriteIndex(t.target, idx, writeOpts...)
	default:
		img, err := t.source.Image()
		if err != nil {
			return err
		}
		writeErr = remote.Write(t.target, img, writeOpts...)
	}
	exists, checkErr := t.checkTarget(opts)
	if checkErr == nil && exists {
		return nil
	}
	return fmt.Errorf("unconfirmed write to %s: %w", t.target, errors.Join(writeErr, checkErr, fmt.Errorf("approved digest is not confirmed")))
}

func planTransfer(source, target string, entry artifact, opts []remote.Option) (transfer, error) {
	tag, err := name.NewTag(source, name.StrictValidation)
	if err != nil {
		return transfer{}, err
	}
	dst, err := name.NewTag(target, name.StrictValidation)
	if err != nil {
		return transfer{}, err
	}
	current, err := remote.Get(tag, opts...)
	if err != nil {
		return transfer{}, err
	}
	if current.Digest.String() != entry.Root {
		return transfer{}, fmt.Errorf("source %s differs from qualification: expected %s, got %s", source, entry.Root, current.Digest)
	}
	fixed, err := remote.Get(tag.Context().Digest(entry.Root), opts...)
	if err != nil {
		return transfer{}, err
	}
	if checkErr := checkGraph(tag.Context(), fixed, opts, make(map[v1.Hash]bool)); checkErr != nil {
		return transfer{}, checkErr
	}
	t := transfer{source: fixed, target: dst}
	_, err = t.checkTarget(opts)
	return t, err
}

func (p *proof) promote(m *releasemanifest.Manifest, opts []remote.Option) error {
	if err := p.checkTags(m, p.Registry, true, opts); err != nil {
		return err
	}
	a := m.BootstrapArtifact(coreName)
	src, dst := p.reference(a, p.Registry, true), p.reference(a, p.Registry, false)
	entry := p.Artifacts[a.Target]
	actual, err := inspect(src, a, opts)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(entry, actual) {
		return fmt.Errorf("core candidate no longer matches qualification")
	}
	for _, pin := range actual.Platforms {
		if pin.Revision != p.Revision || pin.Source != p.SourceURL {
			return fmt.Errorf("unexpected core provenance")
		}
	}
	t, err := planTransfer(src, dst, entry, opts)
	if err != nil {
		return err
	}
	return t.commit(opts, false)
}

func (p *proof) mirror(m *releasemanifest.Manifest, destination string, planOnly, candidate bool, opts []remote.Option) error {
	if destination == "" || destination == p.Registry || strings.HasSuffix(destination, "/") {
		return fmt.Errorf("invalid production mirror registry prefix")
	}
	if candidate && !planOnly {
		return fmt.Errorf("qualification candidates are only allowed in a read-only mirror preflight")
	}
	planned := make([]transfer, 0, len(m.Artifacts))
	for i := range m.Artifacts {
		a := &m.Artifacts[i]
		t, err := planTransfer(p.reference(a, p.Registry, candidate), a.Destination(destination, ""), p.Artifacts[a.Target], opts)
		if err != nil {
			return err
		}
		planned = append(planned, t)
	}
	if planOnly {
		return nil
	}
	for _, t := range planned {
		if err := t.commit(opts, true); err != nil {
			return err
		}
	}
	return nil
}
