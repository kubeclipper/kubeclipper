// Copyright 2026 KubeClipper Authors.
// SPDX-License-Identifier: Apache-2.0

// Package packageimage defines the shared on-registry contract for KC package images.
package packageimage

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
)

const (
	ManifestLabel = "io.kubeclipper.package.manifest"
	Root          = "opt/kubeclipper/resource/"
	MaxConfigSize = 4 << 20
)

type Layer struct {
	v1.Descriptor
	DiffID v1.Hash
}

type Package struct {
	apis.PackageManifest
	Layers map[string]Layer
}

// Build binds each local file to its compressed layer. External references have no layer.
func Build(pkg apis.PackageManifest, layers []v1.Layer, source string) (v1.Image, error) {
	img := mutate.ConfigMediaType(mutate.MediaType(empty.Image, types.OCIManifestSchema1), types.OCIConfigJSON)
	img, err := mutate.AppendLayers(img, layers...)
	if err != nil {
		return nil, err
	}
	config, err := img.ConfigFile()
	if err != nil {
		return nil, err
	}
	pkg.Contents = append([]apis.PackageManifestFile(nil), pkg.Contents...)
	for i, file := range pkg.Contents {
		if file.Transport.Type != "" {
			continue
		}
		if len(layers) == 0 {
			return nil, fmt.Errorf("missing layer for %s", file.Name)
		}
		hash, err := layers[0].Digest()
		if err != nil {
			return nil, err
		}
		pkg.Contents[i].LayerDigest = hash.String()
		layers = layers[1:]
	}
	if len(layers) != 0 {
		return nil, fmt.Errorf("unexpected package layers")
	}
	data, err := json.Marshal(pkg)
	if err != nil {
		return nil, err
	}
	config.OS, config.Architecture = pkg.Platform.OS, pkg.Platform.Arch
	config.Config.Labels = map[string]string{
		ManifestLabel:                      string(data),
		"org.opencontainers.image.title":   pkg.Kind + "/" + pkg.Name,
		"org.opencontainers.image.version": pkg.Version,
	}
	if source != "" {
		config.Config.Labels["org.opencontainers.image.source"] = source
	}
	if pkg.SourceRevision != "" {
		config.Config.Labels["org.opencontainers.image.revision"] = pkg.SourceRevision
	}
	return mutate.ConfigFile(img, config)
}

func Read(img v1.Image) (Package, error) {
	data, err := img.RawManifest()
	if err != nil {
		return Package{}, err
	}
	m, err := Manifest(data)
	if err != nil {
		return Package{}, err
	}
	if m.Config.Size <= 0 || m.Config.Size > MaxConfigSize {
		return Package{}, fmt.Errorf("invalid package config size: %d", m.Config.Size)
	}
	raw, err := img.RawConfigFile()
	if err != nil {
		return Package{}, err
	}
	return Parse(m, raw)
}

func Manifest(data []byte) (*v1.Manifest, error) {
	var doc struct {
		v1.Manifest
		ArtifactType string `json:"artifactType"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if doc.ArtifactType != "" {
		return nil, fmt.Errorf("custom artifacts are not KC package images")
	}
	return &doc.Manifest, nil
}

func Parse(m *v1.Manifest, raw []byte) (Package, error) {
	var pkg Package
	if m.SchemaVersion != 2 || m.MediaType != types.OCIManifestSchema1 || m.Config.MediaType != types.OCIConfigJSON {
		return pkg, fmt.Errorf("expected a standard OCI package image")
	}
	if len(raw) > MaxConfigSize || int64(len(raw)) != m.Config.Size || fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) != m.Config.Digest.String() {
		return pkg, fmt.Errorf("package config digest or size mismatch")
	}
	var cfg v1.ConfigFile
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return pkg, err
	}
	labels := cfg.Config.Labels
	if err := json.Unmarshal([]byte(labels[ManifestLabel]), &pkg.PackageManifest); err != nil {
		return pkg, fmt.Errorf("missing or invalid KC package label: %w", err)
	}
	if pkg.SchemaVersion != apis.PackageSchemaVersion || pkg.Name == "" || pkg.Kind == "" || pkg.Version == "" || len(pkg.Contents) == 0 ||
		labels["org.opencontainers.image.title"] != pkg.Kind+"/"+pkg.Name || labels["org.opencontainers.image.version"] != pkg.Version ||
		labels["org.opencontainers.image.revision"] != pkg.SourceRevision {
		return pkg, fmt.Errorf("unsupported package format or inconsistent identity")
	}
	if cfg.OS != "linux" || (cfg.Architecture != "amd64" && cfg.Architecture != "arm64") || cfg.OS != pkg.Platform.OS || cfg.Architecture != pkg.Platform.Arch {
		return pkg, fmt.Errorf("inconsistent package platform")
	}
	if cfg.RootFS.Type != "layers" || len(cfg.RootFS.DiffIDs) != len(m.Layers) {
		return pkg, fmt.Errorf("package diff ID count mismatch")
	}
	available := make(map[string]Layer, len(m.Layers))
	for i, l := range m.Layers {
		if l.MediaType != types.OCILayer || l.Size <= 0 || l.Digest.Algorithm != "sha256" || cfg.RootFS.DiffIDs[i].Algorithm != "sha256" {
			return pkg, fmt.Errorf("invalid package layer %d", i)
		}
		if _, ok := available[l.Digest.String()]; ok {
			return pkg, fmt.Errorf("duplicate package layer %d", i)
		}
		available[l.Digest.String()] = Layer{l, cfg.RootFS.DiffIDs[i]}
	}
	names, paths := map[string]bool{}, map[string]bool{}
	pkg.Layers = make(map[string]Layer, len(m.Layers))
	for _, f := range pkg.Contents {
		if f.Name == "" || names[f.Name] || paths[f.File] || strings.HasPrefix(f.File, ".wh.") || strings.ContainsRune(f.File, 0) {
			return pkg, fmt.Errorf("empty or duplicate package content %q", f.Name)
		}
		if err := apis.ValidateContentFileName(f.File); err != nil {
			return pkg, err
		}
		names[f.Name], paths[f.File] = true, true
		if f.Transport.Type != "" {
			if _, err := v1.NewHash(f.Transport.Digest); err != nil || f.Transport.Ref == "" || f.LayerDigest != "" || f.FileDigest != "" ||
				(f.Transport.Type != apis.TransportHelmOCI && f.Transport.Type != apis.TransportOCI) {
				return pkg, fmt.Errorf("invalid external content %q", f.Name)
			}
			continue
		}
		wantType := apis.MediaTypeForContent(f.Name)
		if wantType == "" {
			wantType = apis.MediaTypeBinaryLayer
		}
		if f.MediaType != wantType || f.Transport.Ref != "" || f.Transport.Digest != "" {
			return pkg, fmt.Errorf("invalid local content %q", f.Name)
		}
		l, ok := available[f.LayerDigest]
		if !ok {
			return pkg, fmt.Errorf("missing or reused layer for %q", f.Name)
		}
		if _, err := v1.NewHash(f.Digest); err != nil {
			return pkg, fmt.Errorf("invalid %s payload digest: %w", f.Name, err)
		}
		if f.Name == apis.ContentConfigs || f.Name == apis.ContentCharts {
			if _, err := v1.NewHash(f.FileDigest); err != nil {
				return pkg, fmt.Errorf("invalid %s archive digest: %w", f.Name, err)
			}
		} else if f.FileDigest != "" {
			return pkg, fmt.Errorf("unexpected archive digest for %q", f.Name)
		}
		pkg.Layers[f.Name] = l
		delete(available, f.LayerDigest)
	}
	if len(available) > 0 {
		return pkg, fmt.Errorf("unmapped package layer")
	}
	return pkg, nil
}

// Extract reads exactly one file. Hash the complete tar, including its end padding.
func (l Layer) Extract(src io.Reader, file string, dst io.Writer, limit int64) error {
	compressed := sha256.New()
	input := &io.LimitedReader{R: src, N: l.Size + 1}
	zr, err := gzip.NewReader(io.TeeReader(input, compressed))
	if err != nil {
		return err
	}
	defer zr.Close()
	diff := sha256.New()
	raw := io.TeeReader(zr, diff)
	tr := tar.NewReader(raw)
	header, err := tr.Next()
	if err != nil {
		return err
	}
	if header.Name != Root+file || header.Typeflag != tar.TypeReg || header.Size < 0 || header.Size > limit {
		return fmt.Errorf("invalid package target %q for %q", header.Name, file)
	}
	if _, err = io.CopyN(dst, tr, header.Size); err != nil {
		return err
	}
	if _, err = tr.Next(); err != io.EOF {
		return fmt.Errorf("unexpected extra entry or invalid tar for %s", file)
	}
	trailing, err := io.ReadAll(io.LimitReader(raw, 1025))
	if err != nil {
		return err
	}
	if len(trailing) > 1024 || len(bytes.Trim(trailing, "\x00")) != 0 ||
		input.N != 1 || fmt.Sprintf("sha256:%x", compressed.Sum(nil)) != l.Digest.String() ||
		fmt.Sprintf("sha256:%x", diff.Sum(nil)) != l.DiffID.String() {
		return fmt.Errorf("package layer size, digest or diff ID mismatch for %s", file)
	}
	return nil
}
