/*
 * Copyright 2026 KubeClipper Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package bootstrap

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	registryserver "github.com/google/go-containerregistry/pkg/registry"
	"github.com/stretchr/testify/require"

	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/packageimage/imagetest"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
)

func TestBootstrapSelectsOnlyConsumedAssets(t *testing.T) {
	all := []deliveryapis.ArtifactContent{{Name: "kubeclipper-server"}, {Name: "kubeclipper-agent"}, {Name: "kcctl"}}
	deploy := selectedBootstrapContents(all, deployBootstrapAssets)
	if len(deploy) != 2 {
		t.Fatalf("deploy selected %v", deploy)
	}
	for _, x := range deploy {
		if x.Name == "kcctl" {
			t.Fatal("deploy selected kcctl")
		}
	}
	join := selectedBootstrapContents(all, joinBootstrapAssets)
	if len(join) != 1 || join[0].Name != "kubeclipper-agent" {
		t.Fatalf("join selected %v", join)
	}
}

func TestBootstrapUsesReleaseTags(t *testing.T) {
	m, err := releasemanifest.Load("")
	require.NoError(t, err)
	reg := registryserver.New()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/_catalog") || strings.HasSuffix(r.URL.Path, "/tags/list") {
			t.Errorf("unexpected discovery request %s", r.URL.Path)
		}
		reg.ServeHTTP(w, r)
	}))
	defer server.Close()
	prefix := strings.TrimPrefix(server.URL, "http://") + "/kc"
	cfg := &registry.Config{Registry: prefix, Scheme: "http"}
	for _, a := range m.Artifacts {
		if a.Component.Kind != "bootstrap" {
			continue
		}
		name, version := a.Component.Name, a.Component.Version
		if name == bootstrapPackageKubeClipper {
			_, err := bootstrapArtifact(m, name, "amd64", "v99.0.0")
			require.Error(t, err)
			require.Contains(t, err.Error(), "does not match server version")
			artifact, err := bootstrapArtifact(m, name, "amd64", version)
			require.NoError(t, err)
			require.Equal(t, version, artifact.Component.Version)
		}
		assets := []bootstrapAsset{{PackageName: name, Name: name}}
		push := func(tag string) {
			img := imagetest.Bootstrap(t, name, tag, "amd64", "", []byte("payload"))
			require.NoError(t, crane.Push(img, prefix+"/package-"+name+":"+tag, crane.Insecure))
		}
		push("v99.0.0")
		resolve := func() ([]deliveryapis.ResolvedComponent, error) {
			return resolveBootstrapAssetComponents(t.Context(), prefix, cfg, assets, "amd64", "")
		}
		_, err := resolve()
		require.Error(t, err)
		require.Contains(t, err.Error(), "package-"+name+":"+version)
		push(version)
		components, err := resolve()
		require.NoError(t, err)
		require.Len(t, components, 1)
		require.Equal(t, version, components[0].Version)
	}
}
