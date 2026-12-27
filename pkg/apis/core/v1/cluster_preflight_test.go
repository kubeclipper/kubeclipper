/*
 * Copyright KubeClipper Authors.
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

package v1

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emicklei/go-restful"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kubeclipper/kubeclipper/pkg/component"
	delivery "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	deliveryregistry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	mock "github.com/kubeclipper/kubeclipper/pkg/models/cluster/mock"
	"github.com/kubeclipper/kubeclipper/pkg/models/core"

	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	agentclient "github.com/kubeclipper/kubeclipper/pkg/simple/client/agent"
	"github.com/kubeclipper/kubeclipper/pkg/simple/generic"
)

func TestClusterCreateRechecksOCIPlanBeforeWriting(t *testing.T) {
	const registryHost, kubeVersion, criVersion = "registry.example.invalid", "v1.36.4", "2.2.4"
	node := checkNodeFixture("node-a", "192.168.4.11")
	node.UID = "node-uid"
	node.Status.Ipv4DefaultIP = node.Status.NodeIpv4DefaultIP
	node.Status.NodeInfo.Arch = "amd64"
	node.Status.NodeInfo.Hostname = node.Name
	worker := node
	worker.Name = "node-b"
	worker.UID = "worker-uid"
	worker.Status.NodeInfo.Hostname = worker.Name
	worker.Status.Ipv4DefaultIP = "192.168.4.12"
	worker.Status.NodeIpv4DefaultIP = worker.Status.Ipv4DefaultIP
	operator := mock.NewMockOperator(gomock.NewController(t))
	var stored *v1.Cluster
	operator.EXPECT().GetClusterEx(gomock.Any(), gomock.Any(), "0").DoAndReturn(
		func(context.Context, string, string) (*v1.Cluster, error) {
			return stored.DeepCopy(), nil
		},
	).AnyTimes()
	operator.EXPECT().ListNodes(gomock.Any(), gomock.Any()).Return(&v1.NodeList{Items: []v1.Node{node, worker}}, nil).AnyTimes()
	h := newHandler(nil, operator, nil, nil, nil, nil, nil)
	operator.EXPECT().GetNodeEx(gomock.Any(), worker.Name, gomock.Any()).Return(&worker, nil).AnyTimes()
	h.genericConfig = &generic.ServerRunOptions{}
	operator.EXPECT().GetRegistry(gomock.Any(), "kc-package-registry").Return(&v1.Registry{
		RegistrySpec: v1.RegistrySpec{Host: registryHost, Scheme: "https"},
	}, nil).AnyTimes()
	operator.EXPECT().GetNodeEx(gomock.Any(), node.Name, "0").Return(&node, nil).AnyTimes()

	cri := configurePreflightTestDelivery(t, h, registryHost, kubeVersion, criVersion)
	writes := newPreflightOperationStore(t)
	h.operationV2Store = writes

	cluster := checkClusterFixture([]string{"172.25.0.0/16"}, []string{"10.96.0.0/12"}, node.Name)
	cluster.KubernetesVersion = kubeVersion
	cluster.Annotations = map[string]string{common.AnnotationOnlyInstallKubernetesComp: "true"}
	cluster.ContainerRuntime.DataRootDir = "/srv/containerd"
	cluster.Workers = v1.WorkerNodeList{{ID: worker.Name}}
	cluster.Etcd.DataDir = "/srv/etcd"
	body, err := json.Marshal(cluster)
	require.NoError(t, err)
	api := restful.NewContainer()
	api.Add(SetupWebService(h))

	const accept = "?acceptPreflightWarnings=true"
	var original string
	indexer := h.deliveryIndexer.(*preflightInventory)
	packages := indexer.inventory.Spec.Packages
	initial := packages[0].Transport.Digest
	tests := []struct {
		change, query string
		status        v1.PreflightStatus
		http          int
	}{
		{"preview", "?dryRun=true", v1.PreflightWarning, 200},
		{"invalid", accept, v1.PreflightWarning, 400},
		{"duplicate", accept, v1.PreflightWarning, 400},
		{"direct", accept, v1.PreflightFailed, 422},
		{"direct", accept, v1.PreflightUnverified, 422},
		{"direct", "", v1.PreflightWarning, 422},
		{"direct", accept, v1.PreflightWarning, 422},
		{"direct", accept, v1.PreflightPassed, 422},
		{"unchanged", "", v1.PreflightWarning, 422},
		{"tag", accept, v1.PreflightFailed, 422},
		{"tag", accept, v1.PreflightUnverified, 422},
		{"tag", accept, v1.PreflightWarning, 409},
		{"uid", accept, v1.PreflightWarning, 409},
		{"disk", accept, v1.PreflightWarning, 409},
		{"input", accept + "&timeout=600", v1.PreflightWarning, 409},
		{"resolved", "", v1.PreflightPassed, 409},
		{"noise", accept, v1.PreflightWarning, 200},
		{"direct", "", v1.PreflightPassed, 200},
	}
	var probes atomic.Int32
	for _, tc := range tests {
		node.UID = "node-uid"
		packages[0].Transport.Digest = initial
		if tc.change == "tag" {
			packages[0].Transport.Digest = "sha256:" + strings.Repeat("d", 64)
		}
		if tc.change == "uid" {
			node.UID = "replacement"
		}
		before := writes.created
		indexer.calls = 0
		probes.Store(0)
		h.preflightClient = &http.Client{Transport: preflightRoundTripper(func(request *http.Request) (*http.Response, error) {
			probes.Add(1)
			var input agentclient.NodePreflightRequest
			assert.Equal(t, v1.AgentClusterPreflightPath, request.URL.Path)
			if err := json.NewDecoder(request.Body).Decode(&input); err != nil {
				return nil, err
			}
			if input.Containerd == nil {
				return nil, fmt.Errorf("missing containerd selection")
			}
			assert.Equal(t, cri.Transport, input.Containerd.Transport)
			assert.Equal(t, criVersion, input.Containerd.Version)
			assert.Equal(t, node.Status.Ipv4DefaultIP == request.URL.Hostname(), input.ControlPlane)
			if input.ControlPlane {
				assert.Contains(t, input.DataPaths, cluster.Etcd.DataDir)
			} else {
				assert.NotContains(t, input.DataPaths, cluster.Etcd.DataDir)
			}
			assert.Contains(t, input.DataPaths, "/srv/containerd")
			checks := []v1.PreflightCheck{
				{Name: "cpu", Status: v1.PreflightPassed}, {Name: "memory", Status: tc.status},
				{Name: "ports", Status: v1.PreflightPassed}, {Name: "glibc", Status: v1.PreflightPassed, Reason: "containerd compatibility"},
			}
			for _, path := range input.DataPaths {
				checks = append(checks, v1.PreflightCheck{Name: "disk", Path: path, Status: v1.PreflightPassed})
			}
			if tc.change == "disk" {
				checks[1].Status = v1.PreflightPassed
				checks[4].Status = v1.PreflightWarning
			}
			if tc.change == "noise" {
				checks[1].Actual = "1.9 GiB"
				checks[1].Reason = "translated reason"
			}
			data, err := json.Marshal(checks)
			if err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(data))}, nil
		})}

		creates := 0
		if tc.http == 200 && tc.change != "preview" {
			operator.EXPECT().GetNodeEx(gomock.Any(), node.Name, "").Return(&node, nil)
			operator.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, c *v1.Cluster) (*v1.Cluster, error) {
				creates++
				require.Equal(t, int32(2), probes.Load(), "a fresh probe must precede persistence")
				c.UID = "cluster-uid"
				return c, nil
			})
		}
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/core.kubeclipper.io/v1/clusters"+tc.query, bytes.NewReader(body))
		request.Header.Set("Content-Type", restful.MIME_JSON)
		switch tc.change {
		case "preview", "direct":
		case "invalid":
			request.Header.Set(v1.PreflightConfirmationHeader, "v1:zz:zz")
		case "duplicate":
			request.Header.Add(v1.PreflightConfirmationHeader, original)
			request.Header.Add(v1.PreflightConfirmationHeader, original)
		default:
			request.Header.Set(v1.PreflightConfirmationHeader, original)
		}
		response := httptest.NewRecorder()
		api.ServeHTTP(response, request)
		require.Equal(t, tc.http, response.Code, response.Body.String())
		require.Equal(t, creates, writes.created-before)
		if tc.http == 400 {
			require.Zero(t, indexer.calls)
			require.Zero(t, probes.Load())
			continue
		}
		require.Equal(t, 1, indexer.calls, "one inventory resolution per preview or create")
		require.Equal(t, int32(2), probes.Load())
		if creates == 0 {
			var preview v1.ClusterCreatePreview
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &preview))
			require.NotNil(t, preview.Confirmation)
			if tc.change == "preview" {
				original = preview.Confirmation.HeaderValue()
				require.True(t, v1.ValidPreflightConfirmation(original))
			}
			if tc.http == 409 {
				require.NotEqual(t, original, preview.Confirmation.HeaderValue())
				var rejection clusterPreflightRejection
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &rejection))
				require.Equal(t, "PreflightChanged", rejection.Reason)
				require.Contains(t, string(rejection.PackagePlan.Raw), packages[0].Transport.Digest)
			}
			require.NotNil(t, preview.Preflight)
			require.Equal(t, tc.status, preview.Preflight.Status)
			require.Contains(t, response.Body.String(), cri.Transport.Digest)
		} else {
			require.Contains(t, response.Body.String(), string(v1.ClusterInstalling))
		}
	}
	require.Equal(t, 2, writes.created)
	require.Equal(t, 5400*time.Second, writes.last.Spec.Timeout.Duration)

	operator.EXPECT().GetNodeEx(gomock.Any(), node.Name, "").Return(&node, nil).AnyTimes()
	clusterCreates, clusterUpdates := 0, 0
	operator.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, c *v1.Cluster) (*v1.Cluster, error) {
		clusterCreates++
		c.UID = "cluster-uid"
		stored = c.DeepCopy()
		return c, nil
	}).AnyTimes()
	operator.EXPECT().UpdateCluster(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, c *v1.Cluster) (*v1.Cluster, error) {
		clusterUpdates++
		stored = c.DeepCopy()
		return c, nil
	}).AnyTimes()
	for _, raw := range []string{"0", "59", "86401", "oops", "9223372036854775808"} {
		for _, dryRun := range []bool{false, true} {
			t.Run(fmt.Sprintf("invalid-timeout-%s/dryRun=%t", raw, dryRun), func(t *testing.T) {
				stored = nil
				creates, updates, attempts := clusterCreates, clusterUpdates, writes.attempts
				indexer.calls = 0
				response := requestClusterCreateTimeout(t, api, body, raw, "", dryRun)
				assert.Zero(t, clusterCreates-creates)
				assert.Zero(t, clusterUpdates-updates)
				assert.Nil(t, stored)
				assert.Zero(t, writes.attempts-attempts)
				assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
				assert.Contains(t, response.Body.String(), "invalid operation timeout")
				assert.Zero(t, indexer.calls, "must reject before building the preview or plan")
			})
		}
	}
	for _, spelling := range operationTimeoutSpellings() {
		t.Run("valid-timeout-"+spelling.name, func(t *testing.T) {
			stored = nil
			creates, updates, attempts := clusterCreates, clusterUpdates, writes.attempts
			commits := writes.backend.created
			indexer.calls = 0
			probes.Store(0)
			confirm := previewClusterTimeout(t, api, body, spelling.raw)
			canonical := previewClusterTimeout(t, api, body, spelling.canonical)
			assert.Equal(t, canonical, confirm, "equivalent timeout values must confirm the same plan")
			require.Equal(t, 2, indexer.calls)
			require.Equal(t, int32(4), probes.Load())
			require.Nil(t, stored)
			require.Equal(t, creates, clusterCreates)
			require.Equal(t, updates, clusterUpdates)
			require.Equal(t, attempts, writes.attempts)
			require.Equal(t, commits, writes.backend.created)

			response := requestClusterCreateTimeout(t, api, body, spelling.raw, confirm, false)
			assert.Equal(t, 1, clusterCreates-creates)
			assert.Zero(t, clusterUpdates-updates)
			assert.Equal(t, 1, writes.attempts-attempts)
			assert.Equal(t, 1, writes.backend.created-commits)
			assert.Equal(t, 3, indexer.calls, "create rechecks the preflight plan")
			assert.Equal(t, int32(6), probes.Load(), "both nodes must be checked again")
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			require.NotNil(t, writes.last)
			seconds, err := strconv.Atoi(spelling.canonical)
			require.NoError(t, err)
			assert.Equal(t, time.Duration(seconds)*time.Second, writes.last.Spec.Timeout.Duration)
			assert.Equal(t, spelling.canonical, writes.last.Labels[common.LabelTimeoutSeconds])
		})
	}
}

func requestClusterCreateTimeout(t *testing.T, api *restful.Container, body []byte, raw, confirmation string, dryRun bool) *httptest.ResponseRecorder {
	t.Helper()
	path := fmt.Sprintf("/api/core.kubeclipper.io/v1/clusters?dryRun=%t", dryRun)
	if raw != "" {
		path += "&timeout=" + url.QueryEscape(raw)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", restful.MIME_JSON)
	if confirmation != "" {
		req.Header.Set(v1.PreflightConfirmationHeader, confirmation)
	}
	res := httptest.NewRecorder()
	api.ServeHTTP(res, req)
	return res
}

func previewClusterTimeout(t *testing.T, api *restful.Container, body []byte, raw string) string {
	t.Helper()
	res := requestClusterCreateTimeout(t, api, body, raw, "", true)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	var preview v1.ClusterCreatePreview
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &preview))
	require.NotNil(t, preview.Confirmation)
	require.NotNil(t, preview.Preflight)
	require.Equal(t, v1.PreflightPassed, preview.Preflight.Status)
	return preview.Confirmation.HeaderValue()
}

func configurePreflightTestDelivery(t *testing.T, h *handler, registryHost, kubeVersion, criVersion string) delivery.PackageEntry {
	t.Helper()
	path := filepath.Join(t.TempDir(), "package-registry.json")
	t.Setenv(deliveryregistry.ConfigPathEnv, path)
	require.NoError(t, deliveryregistry.Write(path, &deliveryregistry.Config{Registry: registryHost, Scheme: "https"}))
	policy := delivery.NewSupportPolicy("test")
	policy.Spec.Policies = []delivery.KubernetesSupportPolicy{{
		Name: "test", Match: delivery.PolicyMatch{KubernetesVersion: "v1.36.*"},
		ComponentSlots: []delivery.ComponentSlotRule{{
			Slot: "cri", Selection: delivery.SelectionOneOf, Required: true,
			Default: delivery.ComponentChoice{Name: "containerd", Version: criVersion},
			Options: []delivery.ComponentOption{{Name: "containerd", Kind: "cri", AllowedVersions: []string{criVersion}}},
		}, {
			Slot: "k8s-extension", Selection: delivery.SelectionOneOf, Required: true,
			Default: delivery.ComponentChoice{Name: "k8s-extension", Version: "v1"},
			Options: []delivery.ComponentOption{{Name: "k8s-extension", Kind: "k8s-extension", AllowedVersions: []string{"v1"}}},
		}},
	}}
	policyData, err := json.Marshal(policy)
	require.NoError(t, err)
	h.coreOperator = preflightConfigMaps{
		configs: map[string]v1.ConfigMap{

			delivery.DeliveryPolicyConfigMapName: {Data: map[string]string{delivery.DeliveryPolicyConfigMapKey: string(policyData)}},
		},
	}
	inventory := delivery.NewPackageInventory("test")
	component := func(kind, name, version, profile, hexDigit string) delivery.PackageEntry {
		return delivery.PackageEntry{
			Kind: kind, Name: name, Version: version, Arch: "amd64", OS: "linux", ContentProfile: profile,
			Transport: delivery.TransportRef{Type: delivery.TransportOCI,
				Ref:    registryHost + "/" + delivery.PackageRepository(kind, name) + ":" + version,
				Digest: "sha256:" + strings.Repeat(hexDigit, 64)},
			Contents: delivery.ContentsForProfile(profile),
		}
	}
	cri := component("cri", "containerd", criVersion, delivery.ContentProfileRuntime, "c")
	inventory.Spec.Packages = []delivery.PackageEntry{
		component("k8s", "k8s", kubeVersion, delivery.ContentProfileK8s, "a"), cri,
		component("k8s-extension", "k8s-extension", "v1", delivery.ContentProfileExtension, "b"),
	}
	h.deliveryIndexer = &preflightInventory{inventory: inventory}
	return cri
}

type preflightConfigMaps struct {
	core.Operator
	configs map[string]v1.ConfigMap
}

func (s preflightConfigMaps) GetConfigMap(_ context.Context, name string) (*v1.ConfigMap, error) {
	cm := s.configs[name]
	return &cm, nil
}

type preflightInventory struct {
	inventory *delivery.PackageInventory
	calls     int
}

func (s *preflightInventory) Index(context.Context, string) (*delivery.PackageInventory, error) {
	s.calls++
	return s.inventory, nil
}

type preflightRoundTripper func(*http.Request) (*http.Response, error)

func (f preflightRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestClusterConfirmationCORS(t *testing.T) {
	api := restful.NewContainer()
	api.Filter(ClusterConfirmationCORS)
	api.Add(SetupWebService(nil))
	req := httptest.NewRequest(http.MethodOptions, "/api/core.kubeclipper.io/v1/clusters", nil)
	req.Header.Set("Origin", "https://console.example")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "content-type,x-kc-preflight-confirmation")
	res := httptest.NewRecorder()
	api.ServeHTTP(res, req)
	require.Equal(t, 204, res.Code)
	require.Contains(t, res.Header().Get("Access-Control-Allow-Headers"), v1.PreflightConfirmationHeader)
	require.Empty(t, res.Header().Get("Access-Control-Allow-Origin"))
}

func TestConfirmationIgnoresNoiseAndPreservesMasterOrder(t *testing.T) {
	c := &v1.Cluster{CertSANs: []string{"a", "b"}, Masters: v1.WorkerNodeList{{ID: "first"}, {ID: "second"}}}
	c.Status.Registries = []v1.RegistrySpec{{Host: "registry", RegistryAuth: &v1.RegistryAuth{Password: "one"}}}
	meta := &component.ExtraMetadata{Masters: component.NodeList{{ID: "first", UID: "uid"}}}
	report := v1.ClusterPreflightReport{Nodes: []v1.NodePreflightResult{{ID: "first", Checks: []v1.PreflightCheck{
		{Name: "disk", Path: "/data", Status: v1.PreflightWarning, ReasonCode: "BelowRecommended", ThresholdBytes: 42},
		{Name: "memory", Status: v1.PreflightWarning},
	}}}}
	digest := func() v1.PreflightConfirmation {
		visible, err := previewCluster(c)
		require.NoError(t, err)
		require.Nil(t, visible.Status.Registries[0].RegistryAuth)
		confirm, err := createConfirmation(visible, meta, report, "5400")
		require.NoError(t, err)
		return *confirm
	}
	a, b := "a", "b"
	c.ContainerRuntime.Registries = []v1.CRIRegistry{{RegistryRef: &a}, {RegistryRef: &b}}
	initial := digest()
	slices.Reverse(c.ContainerRuntime.Registries)
	c.CreationTimestamp = metav1.Now()
	c.Status.Registries[0].RegistryAuth.Password = "two"
	slices.Reverse(c.CertSANs)
	checks := report.Nodes[0].Checks
	checks[0].Actual = "10 GiB"
	checks[0].Expected = "translated"
	slices.Reverse(checks)
	require.Equal(t, initial, digest())
	checks[1].ThresholdBytes++
	require.NotEqual(t, initial.WarningDigest, digest().WarningDigest)
	checks[1].ThresholdBytes--
	checks[1].ReasonCode = "Changed"
	require.NotEqual(t, initial.WarningDigest, digest().WarningDigest)
	slices.Reverse(c.Masters)
	require.NotEqual(t, initial.PlanDigest, digest().PlanDigest)
	slices.Reverse(c.Masters)
	c.ResolvedImageRegistry = "registry/team"
	require.NotEqual(t, initial.PlanDigest, digest().PlanDigest)
}
