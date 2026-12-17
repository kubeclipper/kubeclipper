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
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/kubeclipper/kubeclipper/pkg/constatns"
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
	c := &KubectlTerminal{
		// ImageRegistryAddr: "192.168.234.130:5000",
		ImageRegistryAddr: "",
	}
	w := &bytes.Buffer{}
	err := c.renderTo(w)
	if err != nil {
		t.Fatal(err)
	}
	t.Log(w.String())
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
		ImageRegistry:           "127.0.0.1:5000",
	}
	output := &bytes.Buffer{}
	if err := stepper.renderTo(output); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "imageRepository: 127.0.0.1:5000") {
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
		Offline                 bool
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
				Offline:              true,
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
				Offline:              true,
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
				Offline:                 tt.fields.Offline,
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
		tool, args := snapshotRestoreCommand(modern, "m1", "m1=https://192.0.2.1:2380", "192.0.2.1", "/tmp/backup file", "/var/lib/etcd")
		if tool != want || args[0] != "snapshot" || args[1] != "restore" || args[2] != "/tmp/backup file" || args[len(args)-1] != "/var/lib/etcd" {
			t.Fatalf("%s %v", tool, args)
		}
	}
}
