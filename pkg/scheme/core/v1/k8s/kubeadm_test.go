/*
 *
 *  * Copyright 2021 KubeClipper Authors.
 *  *
 *  * Licensed under the Apache License, Version 2.0 (the "License");
 *  * you may not use this file except in compliance with the License.
 *  * You may obtain a copy of the License at
 *  *
 *  *     http://www.apache.org/licenses/LICENSE-2.0
 *  *
 *  * Unless required by applicable law or agreed to in writing, software
 *  * distributed under the License is distributed on an "AS IS" BASIS,
 *  * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *  * See the License for the specific language governing permissions and
 *  * limitations under the License.
 *
 */

package k8s

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/yaml"

	"github.com/kubeclipper/kubeclipper/pkg/component"
	"github.com/kubeclipper/kubeclipper/pkg/constatns"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
)

func TestNodeReady(t *testing.T) {
	tests := []struct {
		name string
		node *corev1.Node
		want bool
	}{
		{name: "missing Ready condition", node: &corev1.Node{}, want: false},
		{name: "not ready", node: &corev1.Node{Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}}}, want: false},
		{name: "ready", node: &corev1.Node{Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := nodeReady(tt.node); got != tt.want {
				t.Fatalf("nodeReady() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestClusterAccessStep(t *testing.T) {
	step := ClusterAccessStep([]v1.StepNode{{ID: "master-1"}})
	if step.ID != ClusterAccessStepID || step.Name != ClusterAccessStepID {
		t.Fatalf("unexpected kubeconfig token step: %#v", step)
	}
	if len(step.Nodes) != 1 || step.Nodes[0].ID != "master-1" {
		t.Fatalf("unexpected kubeconfig token targets: %#v", step.Nodes)
	}
}

func TestRegisterServiceAccountStepForKubernetesOnlyCluster(t *testing.T) {
	health := &Health{}
	if err := health.InitStepper("v1.37.0", DefaultKubeConfigPath); err != nil {
		t.Fatal(err)
	}
	step, err := health.registerServiceAccountStep([]v1.StepNode{{ID: "master-1"}})
	if err != nil {
		t.Fatal(err)
	}
	if step.Name != "registerServiceAccount" || len(step.Nodes) != 1 || step.Nodes[0].ID != "master-1" {
		t.Fatalf("unexpected service account registration step: %#v", step)
	}
	if got, want := len(step.Commands), 4; got != want {
		t.Fatalf("service account commands = %d, want %d", got, want)
	}
	wantCommands := []string{
		"kubectl create sa kc-server -n kube-system",
		"kc-server-secret.json",
		"kubectl patch sa kc-server -n kube-system",
		"kubectl create clusterrolebinding kc-server",
	}
	for i, want := range wantCommands {
		command := strings.Join(step.Commands[i].ShellCommand, " ")
		if step.Commands[i].Type != v1.CommandShell || !strings.Contains(command, want) {
			t.Fatalf("command %d = %#v, want to contain %q", i, step.Commands[i], want)
		}
	}
}

func TestKubeConfigTokenFromSecret(t *testing.T) {
	token, err := kubeConfigTokenFromSecret(&corev1.Secret{Data: map[string][]byte{"token": []byte("cluster-token")}})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(token); got != "cluster-token" {
		t.Fatalf("service account token = %q, want cluster-token", got)
	}
	if _, err := kubeConfigTokenFromSecret(&corev1.Secret{}); err == nil {
		t.Fatal("missing token must fail")
	}
}

func TestWaitForKubeConfigToken(t *testing.T) {
	t.Run("waits for token controller", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		calls := 0
		token, err := waitForKubeConfigToken(ctx, func(context.Context) (*corev1.Secret, error) {
			calls++
			if calls == 1 {
				return &corev1.Secret{}, nil
			}
			return &corev1.Secret{Data: map[string][]byte{"token": []byte("cluster-token")}}, nil
		})
		if err != nil || string(token) != "cluster-token" || calls != 2 {
			t.Fatalf("expected the populated token on the second read, got calls=%d error=%v", calls, err)
		}
	})

	t.Run("respects task cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		_, err := waitForKubeConfigToken(ctx, func(context.Context) (*corev1.Secret, error) {
			cancel()
			return &corev1.Secret{}, nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected task cancellation while waiting on the empty secret, got %v", err)
		}
	})
}

func TestAddedNodesReadyStepTargetsOnlyRequestedNodes(t *testing.T) {
	steps, err := (&AddedNodesReady{NodeNames: []string{"worker-1", "worker-2"}}).InstallSteps([]v1.StepNode{{ID: "master-1"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 1 || steps[0].Name != "waitForAddedNodesReady" {
		t.Fatalf("unexpected steps: %#v", steps)
	}
	if len(steps[0].Nodes) != 1 || steps[0].Nodes[0].ID != "master-1" {
		t.Fatalf("readiness check must run on the selected master: %#v", steps[0].Nodes)
	}
	var payload AddedNodesReady
	if err := json.Unmarshal(steps[0].Commands[0].CustomCommand, &payload); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(payload.NodeNames, ","), "worker-1,worker-2"; got != want {
		t.Fatalf("target nodes = %q, want %q", got, want)
	}
}

func TestKubeadmResetIsSafeWhenKubeadmIsAbsent(t *testing.T) {
	steps, err := KubeadmReset([]v1.StepNode{{ID: "node-1"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 1 || len(steps[0].Commands) != 1 {
		t.Fatalf("unexpected reset plan: %#v", steps)
	}
	command := steps[0].Commands[0]
	if command.Type != v1.CommandShell || len(command.ShellCommand) != 3 {
		t.Fatalf("unexpected reset command: %#v", command)
	}
	if !strings.Contains(command.ShellCommand[2], "command -v kubeadm") {
		t.Fatalf("reset command does not guard missing kubeadm: %q", command.ShellCommand[2])
	}
}

func TestDeduplicateProcessIDs(t *testing.T) {
	got := deduplicateProcessIDs([]string{"101", "202", "101", "303", "202"})
	want := []string{"101", "202", "303"}
	if len(got) != len(want) {
		t.Fatalf("deduplicateProcessIDs() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("deduplicateProcessIDs() = %v, want %v", got, want)
		}
	}
}

func TestRemoveDummyInterfaceIsSafeWhenInterfaceIsAbsent(t *testing.T) {
	steps, err := (&Health{}).UninstallSteps(&v1.Networking{ProxyMode: "ipvs"}, v1.StepNode{ID: "node-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 2 || len(steps[1].Commands) != 1 {
		t.Fatalf("unexpected IPVS cleanup plan: %#v", steps)
	}
	command := steps[1].Commands[0]
	if command.Type != v1.CommandShell || len(command.ShellCommand) != 3 {
		t.Fatalf("unexpected dummy interface cleanup command: %#v", command)
	}
	if !strings.Contains(command.ShellCommand[2], "ip link show kube-ipvs0") {
		t.Fatalf("dummy interface cleanup does not guard absent interface: %q", command.ShellCommand[2])
	}
}

func Test_kubectlTerminal_renderTo(t *testing.T) {
	for registry, image := range map[string]string{
		"":                    "ghcr.io/kubeclipper/kubectl:v1.37.4",
		"registry.example/kc": "registry.example/kc/kubectl:v1.37.4",
		"registry.cn-hangzhou.aliyuncs.com/kubeclipper-release": "registry.cn-hangzhou.aliyuncs.com/kubeclipper-release/kubectl:v1.37.4",
	} {
		c := &KubectlTerminal{ImageRegistryAddr: registry}
		w := &bytes.Buffer{}
		if err := c.renderTo(w); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(w.String(), "image: "+image+"\n") {
			t.Errorf("expected terminal image %q in %s", image, w.String())
		}
	}
}

func TestKubeadmConfig_renderTo(t *testing.T) {
	type fields struct {
		ClusterConfigAPIVersion string
		ContainerRuntime        string
		Etcd                    v1.Etcd
		Networking              v1.Networking
		KubeProxy               v1.KubeProxy
		Kubelet                 v1.Kubelet
		ClusterName             string
		KubernetesVersion       string
		ControlPlaneEndpoint    string
		CertSANs                []string
		ImageRegistry           string
		FeatureGates            map[string]bool
		IgnorePreflightErrors   string
	}
	tests := []struct {
		name   string
		fields fields
		wantW  string
	}{
		{
			name: "base",
			fields: fields{
				ClusterConfigAPIVersion: "v1beta3",
				ContainerRuntime:        "containerd",
				Etcd:                    v1.Etcd{DataDir: "/var/lib/etcd"},
				Networking: v1.Networking{
					IPFamily:      v1.IPFamilyIPv4,
					Services:      v1.NetworkRanges{CIDRBlocks: []string{constatns.ClusterServiceSubnet}},
					Pods:          v1.NetworkRanges{CIDRBlocks: []string{constatns.ClusterPodSubnet}},
					DNSDomain:     "cluster.local",
					ProxyMode:     "ipvs",
					WorkerNodeVip: "8.8.8.8",
				},
				KubeProxy:             v1.KubeProxy{},
				Kubelet:               v1.Kubelet{RootDir: "/var/lib/kubelet"},
				ClusterName:           "test-cluster",
				KubernetesVersion:     "v1.23.6",
				ControlPlaneEndpoint:  "apiserver.cluster.local:6443",
				CertSANs:              []string{"127.0.0.1"},
				ImageRegistry:         "127.0.0.1:5000",
				IgnorePreflightErrors: "",
			},
		},
		{
			name: "node-ip as node-name",
			fields: fields{
				ClusterConfigAPIVersion: "v1beta3",
				ContainerRuntime:        "containerd",
				Etcd:                    v1.Etcd{DataDir: "/var/lib/etcd"},
				Networking: v1.Networking{
					IPFamily:      v1.IPFamilyIPv4,
					Services:      v1.NetworkRanges{CIDRBlocks: []string{constatns.ClusterServiceSubnet}},
					Pods:          v1.NetworkRanges{CIDRBlocks: []string{constatns.ClusterPodSubnet}},
					DNSDomain:     "cluster.local",
					ProxyMode:     "ipvs",
					WorkerNodeVip: "8.8.8.8",
				},
				KubeProxy:             v1.KubeProxy{},
				Kubelet:               v1.Kubelet{RootDir: "/var/lib/kubelet", NodeIP: "127.0.0.1", IPAsName: true},
				ClusterName:           "test-cluster",
				KubernetesVersion:     "v1.23.6",
				ControlPlaneEndpoint:  "apiserver.cluster.local:6443",
				CertSANs:              []string{"127.0.0.1"},
				ImageRegistry:         "127.0.0.1:5000",
				IgnorePreflightErrors: "NumCPU",
			},
		},
		{
			name: "add featureGates",
			fields: fields{
				ClusterConfigAPIVersion: "v1beta3",
				ContainerRuntime:        "containerd",
				Etcd:                    v1.Etcd{DataDir: "/var/lib/etcd"},
				Networking: v1.Networking{
					IPFamily:      v1.IPFamilyIPv4,
					Services:      v1.NetworkRanges{CIDRBlocks: []string{constatns.ClusterServiceSubnet}},
					Pods:          v1.NetworkRanges{CIDRBlocks: []string{constatns.ClusterPodSubnet}},
					DNSDomain:     "cluster.local",
					ProxyMode:     "ipvs",
					WorkerNodeVip: "8.8.8.8",
				},
				KubeProxy:            v1.KubeProxy{},
				Kubelet:              v1.Kubelet{RootDir: "/var/lib/kubelet", NodeIP: "127.0.0.1", IPAsName: true},
				ClusterName:          "test-cluster",
				KubernetesVersion:    "v1.23.6",
				ControlPlaneEndpoint: "apiserver.cluster.local:6443",
				CertSANs:             []string{"127.0.0.1"},
				ImageRegistry:        "127.0.0.1:5000",
				FeatureGates: map[string]bool{
					"AdmissionWebhookMatchConditions": true,
					"AggregatedDiscoveryEndpoint":     true,
				},
				IgnorePreflightErrors: "NumCPU,Swap",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stepper := &KubeadmConfig{
				ClusterConfigAPIVersion: tt.fields.ClusterConfigAPIVersion,
				ContainerRuntime:        tt.fields.ContainerRuntime,
				Etcd:                    tt.fields.Etcd,
				Networking:              tt.fields.Networking,
				KubeProxy:               tt.fields.KubeProxy,
				Kubelet:                 tt.fields.Kubelet,
				ClusterName:             tt.fields.ClusterName,
				KubernetesVersion:       tt.fields.KubernetesVersion,
				ControlPlaneEndpoint:    tt.fields.ControlPlaneEndpoint,
				CertSANs:                tt.fields.CertSANs,
				ImageRegistry:           tt.fields.ImageRegistry,
				FeatureGates:            tt.fields.FeatureGates,
				IgnorePreflightErrors:   parseIgnorePreflightErrors(tt.fields.IgnorePreflightErrors),
			}
			t.Logf("IgnorePreflightErrors %v,len %v", stepper.IgnorePreflightErrors, len(stepper.IgnorePreflightErrors))
			w := &bytes.Buffer{}
			err := stepper.renderTo(w)
			if err != nil {
				t.Errorf("renderTo() error = %v", err)
				return
			}
			t.Log(w.String())
		})
	}
}

func TestKubeadmConfigRendersNativeImageRepository(t *testing.T) {
	stepper := &KubeadmConfig{
		ClusterConfigAPIVersion: "v1beta4",
		ImageRegistry:           "127.0.0.1:5000/qualified/team",
	}
	output := &bytes.Buffer{}
	if err := stepper.renderTo(output); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "imageRepository: 127.0.0.1:5000/qualified/team") {
		t.Fatalf("kubeadm image repository was not rendered:\n%s", output.String())
	}
	if strings.Contains(output.String(), "imageRegistry:") {
		t.Fatalf("kubeadm does not support imageRegistry:\n%s", output.String())
	}
}

func TestClusterNode_renderIPVSCarePod(t *testing.T) {
	type fields struct {
		NodeRole            string
		WorkerNodeVIP       string
		Masters             map[string]string
		ImageRegistry       string
		APIServerDomainName string
		JoinMasterIP        string
		EtcdDataPath        string
	}
	tests := []struct {
		name    string
		fields  fields
		wantW   string
		wantErr bool
	}{
		{
			name: "base",
			fields: fields{
				NodeRole:      NodeRoleWorker,
				WorkerNodeVIP: "10.0.0.2",
				Masters: map[string]string{
					"id": "dee4ee99-d102-48f6-8382-72a61160c353",
				},
				ImageRegistry:       "127.0.0.1:5000",
				APIServerDomainName: "domain",
				JoinMasterIP:        "10.0.0.1",
				EtcdDataPath:        "/var/etcd/lib",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stepper := &ClusterNode{
				NodeRole:            tt.fields.NodeRole,
				WorkerNodeVIP:       tt.fields.WorkerNodeVIP,
				Masters:             tt.fields.Masters,
				ImageRegistry:       tt.fields.ImageRegistry,
				APIServerDomainName: tt.fields.APIServerDomainName,
				JoinMasterIP:        tt.fields.JoinMasterIP,
				EtcdDataPath:        tt.fields.EtcdDataPath,
			}
			w := &bytes.Buffer{}
			err := stepper.renderIPVSCarePod(w)
			if err != nil {
				t.Errorf("renderIPVSCarePod() error = %v", err)
				return
			}
			t.Log(w.String())
		})
	}
}

func TestKubeadmConfig_renderJoin(t *testing.T) {
	type fields struct {
		ClusterConfigAPIVersion string
		ContainerRuntime        string
		Etcd                    v1.Etcd
		Networking              v1.Networking
		KubeProxy               v1.KubeProxy
		Kubelet                 v1.Kubelet
		ClusterName             string
		KubernetesVersion       string
		ControlPlaneEndpoint    string
		CertSANs                []string
		ImageRegistry           string
		IsControlPlane          bool
		CACertHashes            string
		BootstrapToken          string
		CertificateKey          string
	}
	tests := []struct {
		name    string
		fields  fields
		wantW   string
		wantErr bool
	}{
		{
			name: "base",
			fields: fields{
				ClusterConfigAPIVersion: "v1beta3",
				ContainerRuntime:        "containerd",
				Etcd:                    v1.Etcd{DataDir: "/var/lib/etcd"},
				Networking: v1.Networking{
					IPFamily:      v1.IPFamilyIPv4,
					Services:      v1.NetworkRanges{CIDRBlocks: []string{constatns.ClusterServiceSubnet}},
					Pods:          v1.NetworkRanges{CIDRBlocks: []string{constatns.ClusterPodSubnet}},
					DNSDomain:     "cluster.local",
					ProxyMode:     "ipvs",
					WorkerNodeVip: "8.8.8.8",
				},
				KubeProxy:            v1.KubeProxy{},
				Kubelet:              v1.Kubelet{RootDir: "/var/lib/kubelet"},
				ClusterName:          "test-cluster",
				KubernetesVersion:    "v1.23.6",
				ControlPlaneEndpoint: "apiserver.cluster.local:6443",
				CertSANs:             []string{"127.0.0.1"},
				ImageRegistry:        "127.0.0.1:5000",
				IsControlPlane:       true,
				CACertHashes:         "hash1",
				BootstrapToken:       "BootstrapToken",
				CertificateKey:       "CertificateKey",
			},
		},
		{
			name: "node-ip as node-name",
			fields: fields{
				ClusterConfigAPIVersion: "v1beta3",
				ContainerRuntime:        "containerd",
				Etcd:                    v1.Etcd{DataDir: "/var/lib/etcd"},
				Networking: v1.Networking{
					IPFamily:      v1.IPFamilyIPv4,
					Services:      v1.NetworkRanges{CIDRBlocks: []string{constatns.ClusterServiceSubnet}},
					Pods:          v1.NetworkRanges{CIDRBlocks: []string{constatns.ClusterPodSubnet}},
					DNSDomain:     "cluster.local",
					ProxyMode:     "ipvs",
					WorkerNodeVip: "8.8.8.8",
				},
				KubeProxy:            v1.KubeProxy{},
				Kubelet:              v1.Kubelet{RootDir: "/var/lib/kubelet", NodeIP: "127.0.0.1", IPAsName: true},
				ClusterName:          "test-cluster",
				KubernetesVersion:    "v1.23.6",
				ControlPlaneEndpoint: "apiserver.cluster.local:6443",
				CertSANs:             []string{"127.0.0.1"},
				ImageRegistry:        "127.0.0.1:5000",
				IsControlPlane:       true,
				CACertHashes:         "hash1",
				BootstrapToken:       "BootstrapToken",
				CertificateKey:       "CertificateKey",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stepper := &KubeadmConfig{
				ClusterConfigAPIVersion: tt.fields.ClusterConfigAPIVersion,
				ContainerRuntime:        tt.fields.ContainerRuntime,
				Etcd:                    tt.fields.Etcd,
				Networking:              tt.fields.Networking,
				KubeProxy:               tt.fields.KubeProxy,
				Kubelet:                 tt.fields.Kubelet,
				ClusterName:             tt.fields.ClusterName,
				KubernetesVersion:       tt.fields.KubernetesVersion,
				ControlPlaneEndpoint:    tt.fields.ControlPlaneEndpoint,
				CertSANs:                tt.fields.CertSANs,
				ImageRegistry:           tt.fields.ImageRegistry,
				IsControlPlane:          tt.fields.IsControlPlane,
				CACertHashes:            tt.fields.CACertHashes,
				BootstrapToken:          tt.fields.BootstrapToken,
				CertificateKey:          tt.fields.CertificateKey,
			}
			w := &bytes.Buffer{}
			err := stepper.renderJoin(w)
			if err != nil {
				t.Errorf("renderJoin() error = %v", err)
				return
			}
			t.Log(w.String())
		})
	}
}

func TestKubeadmConfigRendersOnlySelectedPreflightException(t *testing.T) {
	cluster := &v1.Cluster{KubernetesVersion: "v1.37.0"}
	cluster.Annotations = map[string]string{common.AnnotationOnlyIgnorePreflightErrors: "NumCPU"}
	cluster.ContainerRuntime.Type = v1.CRIContainerd
	stepper := (&KubeadmConfig{}).InitStepper(cluster, &component.ExtraMetadata{
		ClusterName: "preflight-test",
		Masters:     component.NodeList{{NodeIPv4: "192.0.2.10"}},
	})
	stepper.ClusterConfigAPIVersion = "v1beta4"
	var rendered bytes.Buffer
	if err := stepper.renderTo(&rendered); err != nil {
		t.Fatal(err)
	}
	decoder := yaml.NewYAMLOrJSONDecoder(&rendered, 4096)
	for {
		var document struct {
			Kind             string `json:"kind"`
			NodeRegistration struct {
				IgnorePreflightErrors []string `json:"ignorePreflightErrors"`
			} `json:"nodeRegistration"`
		}
		if err := decoder.Decode(&document); err != nil {
			if err == io.EOF {
				t.Fatal("rendered kubeadm config is missing InitConfiguration")
			}
			t.Fatal(err)
		}
		if document.Kind == "InitConfiguration" {
			if got := document.NodeRegistration.IgnorePreflightErrors; !slices.Equal(got, []string{"NumCPU"}) {
				t.Fatalf("rendered ignorePreflightErrors = %v, want only NumCPU", got)
			}
			return
		}
	}
}

// kubeadm v1beta4 rejects ClusterConfiguration.featureGates with "not a
// valid feature name" for every gate (observed live on v1.37.0: gate names
// its own kubelet accepts were refused), so the gates must travel as
// component extraArgs plus KubeletConfiguration.featureGates (R24).
func TestKubeadmConfigRendersFeatureGatesAsComponentArgs(t *testing.T) {
	stepper := &KubeadmConfig{
		ClusterConfigAPIVersion: "v1beta4",
		KubernetesVersion:       "v1.37.0",
		FeatureGates: map[string]bool{
			"APIServingWithRoutine": true,
			"CSIVolumeHealth":       false,
		},
	}
	output := &bytes.Buffer{}
	if err := stepper.renderTo(output); err != nil {
		t.Fatal(err)
	}
	rendered := output.String()

	clusterConfig := rendered[:strings.Index(rendered, "\n---\n")]
	if strings.Contains(clusterConfig, "featureGates:") {
		t.Fatalf("ClusterConfiguration still carries a featureGates map; kubeadm v1beta4 rejects it:\n%s", clusterConfig)
	}
	// sorted, deterministic arg
	const arg = `value: "APIServingWithRoutine=true,CSIVolumeHealth=false"`
	if got := strings.Count(rendered, arg); got != 3 {
		t.Fatalf("feature-gates extraArg appears %d times, want 3 (apiServer/controllerManager/scheduler)", got)
	}
	for _, component := range []string{"apiServer", "controllerManager", "scheduler"} {
		section := componentSection(rendered, component)
		if !strings.Contains(section, "name: feature-gates") || !strings.Contains(section, arg) {
			t.Fatalf("%s section lacks the feature-gates extraArg:\n%s", component, section)
		}
	}
	kubeletIdx := strings.Index(rendered, "kind: KubeletConfiguration")
	if kubeletIdx < 0 {
		t.Fatal("rendered config has no KubeletConfiguration document")
	}
	kubelet := rendered[kubeletIdx:]
	if sep := strings.Index(kubelet, "\n---"); sep >= 0 {
		kubelet = kubelet[:sep]
	}
	if !strings.Contains(kubelet, "featureGates:") ||
		!strings.Contains(kubelet, "APIServingWithRoutine: true") ||
		!strings.Contains(kubelet, "CSIVolumeHealth: false") {
		t.Fatalf("KubeletConfiguration lacks featureGates:\n%s", kubelet)
	}
}

// componentSection returns the block of a rendered kubeadm document starting
// at the given key until the next top-level key or document separator.
func componentSection(rendered, key string) string {
	idx := strings.Index(rendered, "\n"+key+":")
	if idx < 0 {
		return ""
	}
	rest := rendered[idx+1:]
	lines := strings.Split(rest, "\n")
	end := len(lines)
	for i, ln := range lines[1:] {
		if ln == "---" || (ln != "" && !strings.HasPrefix(ln, " ") && !strings.HasPrefix(ln, "\t") && strings.Contains(ln, ":") && !strings.HasPrefix(ln, "-")) {
			end = i + 1
			break
		}
	}
	return strings.Join(lines[:end], "\n")
}

func TestUpgradePreservesRepositoryPrefix(t *testing.T) {
	repo := "registry.example.com:5251/qualified/team"
	c := &v1.Cluster{ResolvedImageRegistry: repo}
	stepper := &Upgrade{}
	stepper.InitStepper(&component.ExtraMetadata{ImageRegistry: repo}, c)
	if stepper.Kubeadm.ImageRegistry != repo {
		t.Fatal("upgrade image prefix lost")
	}
}

func TestExternalCAWritesExactBytesAndProtectsExistingKey(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "pki")
	cert := []byte("fixture certificate\n")
	key := []byte("fixture private key\n")
	controlPlane := ControlPlane{}
	controlPlane.ExternalCaCert = base64.StdEncoding.EncodeToString(cert)
	controlPlane.ExternalCaKey = base64.StdEncoding.EncodeToString(key)

	if err := controlPlane.externalCa(directory, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(directory); !os.IsNotExist(err) {
		t.Fatalf("external CA dry run created the PKI directory: %v", err)
	}
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(directory, "ca.key")
	if err := os.WriteFile(keyPath, []byte("old key with bytes that must be truncated"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := controlPlane.externalCa(directory, false); err != nil {
		t.Fatal(err)
	}
	for _, file := range []struct {
		name string
		want []byte
	}{{"ca.crt", cert}, {"ca.key", key}} {
		actual, err := os.ReadFile(filepath.Join(directory, file.name))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(actual, file.want) {
			t.Errorf("%s does not contain the exact supplied bytes", file.name)
		}
	}
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Errorf("CA key mode is %o, want 0600", info.Mode().Perm())
	}
}

// Set KUBEADM_TEST_DIR to a directory containing binaries named by version
// (e.g. v1.38.0) to also run kubeadm's strict decoder against the templates.
func TestSupportedKubeadmConfigs(t *testing.T) {
	for _, v := range []string{"v1.36.8", "v1.37.4", "v1.38.0"} {
		t.Run(v, func(t *testing.T) {
			c := KubeadmConfig{KubernetesVersion: v, ContainerRuntime: "containerd", ControlPlaneEndpoint: "192.0.2.10:6443", AdvertiseAddress: "192.0.2.11",
				Kubelet:        v1.Kubelet{NodeIP: "192.0.2.11", RootDir: "/var/lib/kubelet", ResolvConf: "/etc/resolv.conf"},
				Networking:     v1.Networking{Services: v1.NetworkRanges{CIDRBlocks: []string{"10.96.0.0/12"}}, Pods: v1.NetworkRanges{CIDRBlocks: []string{"10.244.0.0/16"}}, DNSDomain: "cluster.local"},
				BootstrapToken: "abcdef.0123456789abcdef", CACertHashes: "sha256:" + strings.Repeat("a", 64), CertificateKey: strings.Repeat("b", 64)}
			api, err := c.matchClusterConfigAPIVersion()
			if err != nil || api != "v1beta4" {
				t.Fatalf("api = %s, err = %v", api, err)
			}
			c.ClusterConfigAPIVersion = api
			for _, kind := range []string{"init", "worker", "control-plane"} {
				var out bytes.Buffer
				if kind == "init" {
					err = c.renderTo(&out)
				} else {
					c.IsControlPlane = kind == "control-plane"
					err = c.renderJoin(&out)
					if !strings.Contains(out.String(), "\ntimeouts:\n  discovery: 5m0s\n") || strings.Contains(out.String(), "\n  timeout:") {
						t.Fatal(out.String())
					}
				}
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(out.String(), "criSocket: unix:///run/containerd/containerd.sock") {
					t.Fatal(out.String())
				}
				if dir := os.Getenv("KUBEADM_TEST_DIR"); dir != "" {
					file := filepath.Join(t.TempDir(), kind+".yaml")
					if err := os.WriteFile(file, out.Bytes(), 0600); err != nil {
						t.Fatal(err)
					}
					if msg, err := exec.CommandContext(t.Context(), filepath.Join(dir, v), "config", "validate", "--config", file).CombinedOutput(); err != nil { // #nosec G204 G702 -- The integration test uses a local tool and fixture supplied by the test runner.
						t.Fatalf("%s: %v: %s", kind, err, msg)
					}
				}
			}
		})
	}
}

func TestSnapshotRestoreCommand(t *testing.T) {
	for modern, want := range map[bool]string{false: "etcdctl", true: "etcdutl"} {
		tool, args := snapshotRestoreCommand(modern, "m1", "m1=https://192.0.2.1:2380", "192.0.2.1", "/tmp/backup file", "/var/lib/etcd", "etcd-cluster")
		if tool != want || args[0] != "snapshot" || args[1] != "restore" || args[2] != "/tmp/backup file" || args[len(args)-1] != "/var/lib/etcd" {
			t.Fatalf("%s %v", tool, args)
		}
	}
}
