// Copyright 2026 KubeClipper Authors.
// SPDX-License-Identifier: Apache-2.0

// Package imagetest creates small package images for delivery tests.
package imagetest

import (
	"archive/tar"
	"bytes"
	"io"
	"testing"

	"github.com/google/go-containerregistry/pkg/compression"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/packageimage"
)

func Layer(t testing.TB, raw []byte) v1.Layer {
	t.Helper()
	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(raw)), nil
	}, tarball.WithMediaType(types.OCILayer), tarball.WithCompression(compression.GZip), tarball.WithCompressedCaching)
	require.NoError(t, err)
	return layer
}

func Build(t testing.TB, pkg apis.PackageManifest, files map[string][]byte) v1.Image {
	t.Helper()
	var layers []v1.Layer
	for i, x := range pkg.Contents {
		if x.Transport.Type != "" {
			continue
		}
		data, ok := files[x.File]
		require.True(t, ok, "missing fixture file %s", x.File)
		if x.Digest == "" {
			pkg.Contents[i].Digest = digest.FromBytes(data).String()
		}
		if x.Name == apis.ContentConfigs || x.Name == apis.ContentCharts {
			pkg.Contents[i].FileDigest = digest.FromBytes(data).String()
		}
		if x.MediaType == "" {
			pkg.Contents[i].MediaType = apis.MediaTypeForContent(x.Name)
			if pkg.Contents[i].MediaType == "" {
				pkg.Contents[i].MediaType = apis.MediaTypeBinaryLayer
			}
		}
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: packageimage.Root + x.File, Mode: 0644, Size: int64(len(data))}))
		_, err := tw.Write(data)
		require.NoError(t, err)
		require.NoError(t, tw.Close())
		layers = append(layers, Layer(t, buf.Bytes()))
	}
	img, err := packageimage.Build(pkg, layers, "")
	require.NoError(t, err)
	return img
}

func Bootstrap(t testing.TB, name, version, arch, revision string, data []byte) v1.Image {
	t.Helper()
	return Build(t, apis.PackageManifest{
		SchemaVersion: apis.PackageSchemaVersion, Kind: "bootstrap", Name: name, Version: version, SourceRevision: revision,
		Platform: apis.PackageManifestPlatform{OS: "linux", Arch: arch},
		Contents: []apis.PackageManifestFile{{Name: name, File: name}},
	}, map[string][]byte{name: data})
}
