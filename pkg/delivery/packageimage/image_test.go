// Copyright 2026 KubeClipper Authors.
// SPDX-License-Identifier: Apache-2.0

package packageimage_test

import (
	"bytes"
	"encoding/json"
	"io"
	"testing"

	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/stretchr/testify/require"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/packageimage"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/packageimage/imagetest"
)

func TestPackageMappings(t *testing.T) {
	img := imagetest.Build(t, apis.PackageManifest{
		SchemaVersion: 2, Kind: "bootstrap", Name: "kubeclipper", Version: "v2.0.13",
		Platform: apis.PackageManifestPlatform{OS: "linux", Arch: "amd64"},
		Contents: []apis.PackageManifestFile{{Name: "server", File: "server"}, {Name: "agent", File: "agent"}},
	}, map[string][]byte{"agent": []byte("a"), "server": []byte("s")})
	for _, mode := range []string{"legacy", "platform", "path", "duplicate path", "reused layer", "unmapped", "unknown type", "reordered"} {
		t.Run(mode, func(t *testing.T) {
			cfg, err := img.ConfigFile()
			require.NoError(t, err)
			labels := cfg.Config.Labels
			var pkg apis.PackageManifest
			require.NoError(t, json.Unmarshal([]byte(labels[packageimage.ManifestLabel]), &pkg))
			a, b := &pkg.Contents[0], &pkg.Contents[1]
			switch mode {
			case "legacy":
				pkg.SchemaVersion = 1
			case "platform":
				cfg.Architecture = "arm64"
			case "path":
				b.File = "../agent"
			case "duplicate path":
				b.File = a.File
			case "reused layer":
				b.LayerDigest = a.LayerDigest
			case "unmapped":
				pkg.Contents = pkg.Contents[:1]
			case "unknown type":
				b.MediaType = "application/unknown"
			case "reordered":
				*a, *b = *b, *a
			}
			raw, err := json.Marshal(pkg)
			require.NoError(t, err)
			labels[packageimage.ManifestLabel] = string(raw)
			changed, err := mutate.ConfigFile(img, cfg)
			require.NoError(t, err)
			parsed, err := packageimage.Read(changed)
			if mode != "reordered" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			agent := parsed.Layers["agent"]
			require.Equal(t, types.OCILayer, agent.MediaType)
			layer, err := img.LayerByDigest(agent.Digest)
			require.NoError(t, err)
			r, err := layer.Compressed()
			require.NoError(t, err)
			data, err := io.ReadAll(r)
			require.NoError(t, err)
			require.NoError(t, r.Close())
			var out bytes.Buffer
			require.NoError(t, agent.Extract(bytes.NewReader(data), "agent", &out, 10))
			require.Equal(t, "a", out.String())
			require.Error(t, agent.Extract(bytes.NewReader(data), "server", io.Discard, 10))
			bad := agent
			bad.DiffID = parsed.Layers["server"].DiffID
			require.Error(t, bad.Extract(bytes.NewReader(data), "agent", io.Discard, 10))
			bad = agent
			bad.Digest = parsed.Layers["server"].Digest
			require.Error(t, bad.Extract(bytes.NewReader(data), "agent", io.Discard, 10))
		})
	}
}

func TestRejectNonGzipLayer(t *testing.T) {
	img := imagetest.Bootstrap(t, "registry", "3.1.1", "amd64", "revision", []byte("binary"))
	manifest, err := img.Manifest()
	require.NoError(t, err)
	config, err := img.RawConfigFile()
	require.NoError(t, err)
	manifest.Layers[0].MediaType = types.OCIUncompressedLayer
	_, err = packageimage.Parse(manifest, config)
	require.EqualError(t, err, "invalid package layer 0")
}
