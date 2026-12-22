/*
 *
 *  * Copyright 2024 KubeClipper Authors.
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

package cni

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/kubeclipper/kubeclipper/pkg/component"
	"github.com/kubeclipper/kubeclipper/pkg/constatns"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
)

func TestCNI_renderCalicoTo(t *testing.T) {
	tests := []struct {
		name    string
		stepper CalicoRunnable
		wantW   string
		wantErr bool
	}{
		{
			name: "base",
			stepper: CalicoRunnable{
				KubeletDataDir: "/var/lib/kubelet",
				BaseCni: BaseCni{
					DualStack:   true,
					PodIPv4CIDR: constatns.ClusterPodSubnet,
					PodIPv6CIDR: "aaa:bbb",
					CNI: v1.CNI{
						ImageRegistry: "172.0.0.1:5000",
						Type:          "calico",
						Version:       "v3.26.1",
						Calico: &v1.Calico{
							IPv4AutoDetection: "first-found",
							IPv6AutoDetection: "first-found",
							Mode:              "Overlay-Vxlan-All",
							IPManger:          true,
							MTU:               1440,
						},
					},
				},
			},
		},
		{
			name: "v3.26.1-with-kubeletDataDir",
			stepper: CalicoRunnable{
				KubeletDataDir: "/custom/kubelet",
				BaseCni: BaseCni{
					DualStack:   false,
					PodIPv4CIDR: "10.244.0.0/16",
					CNI: v1.CNI{
						ImageRegistry: "",
						Type:          "calico",
						Version:       "v3.26.1",
						Calico: &v1.Calico{
							IPv4AutoDetection: "first-found",
							Mode:              "Overlay-IPIP-All",
							IPManger:          true,
							MTU:               1440,
						},
					},
				},
			},
		},
		{
			name: "v3.26.1-without-kubeletDataDir",
			stepper: CalicoRunnable{
				KubeletDataDir: "",
				BaseCni: BaseCni{
					DualStack:   false,
					PodIPv4CIDR: "10.244.0.0/16",
					CNI: v1.CNI{
						ImageRegistry: "",
						Type:          "calico",
						Version:       "v3.26.1",
						Calico: &v1.Calico{
							IPv4AutoDetection: "first-found",
							Mode:              "Overlay-IPIP-All",
							IPManger:          true,
							MTU:               1440,
						},
					},
				},
			},
		},
		{
			name: "v3.29.6",
			stepper: CalicoRunnable{
				KubeletDataDir: "/var/lib/kubelet",
				BaseCni: BaseCni{
					ResolvedImageRegistry: "172.0.0.1:5000",
					DualStack:             true,
					PodIPv4CIDR:           constatns.ClusterPodSubnet,
					PodIPv6CIDR:           "fd00::/64",
					CNI: v1.CNI{
						ImageRegistry: "172.0.0.1:5000",
						Type:          "calico",
						Version:       "v3.29.6",
						Calico: &v1.Calico{
							IPv4AutoDetection: "interface=eth0",
							IPv6AutoDetection: "interface=eth0",
							Mode:              "Overlay-Vxlan-All",
							IPManger:          true,
							MTU:               1440,
						},
					},
				},
			},
		},
		{
			name: "v3.31.5",
			stepper: CalicoRunnable{
				KubeletDataDir: "/var/lib/kubelet",
				BaseCni: BaseCni{
					ResolvedImageRegistry: "172.0.0.1:5000",
					DualStack:             true,
					PodIPv4CIDR:           constatns.ClusterPodSubnet,
					PodIPv6CIDR:           "fd00::/64",
					CNI: v1.CNI{
						ImageRegistry: "172.0.0.1:5000",
						Type:          "calico",
						Version:       "v3.31.5",
						Calico: &v1.Calico{
							IPv4AutoDetection: "interface=eth0",
							IPv6AutoDetection: "interface=eth0",
							Mode:              "Overlay-Vxlan-All",
							IPManger:          true,
							MTU:               1440,
						},
					},
				},
			},
		},
	}
	for _, tt := range tests {
		tt.stepper.NodeAddressDetectionV4 = ParseNodeAddressDetection(tt.stepper.Calico.IPv4AutoDetection)
		tt.stepper.NodeAddressDetectionV6 = ParseNodeAddressDetection(tt.stepper.Calico.IPv6AutoDetection)
		t.Run(tt.name, func(t *testing.T) {
			w := &bytes.Buffer{}
			err := tt.stepper.renderCalicoTo(w)
			if (err != nil) != tt.wantErr {
				t.Errorf("renderCalicoTo() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			output := w.String()
			if tt.name == "v3.26.1-with-kubeletDataDir" {
				if !strings.Contains(output, "/custom/kubelet") {
					t.Errorf("rendered template should contain custom kubeletDataDir: /custom/kubelet, got: %s", output)
				}
			}
			if tt.name == "v3.26.1-without-kubeletDataDir" {
				if !strings.Contains(output, "/var/lib/kubelet") {
					t.Errorf("rendered template should contain default kubeletDataDir: /var/lib/kubelet, got: %s", output)
				}
			}
			if tt.name == "v3.29.6" {
				if !strings.Contains(output, "v1.36.14") {
					t.Errorf("rendered template should contain tigera operator version v1.36.14, got: %s", output)
				}
				if !strings.Contains(output, "v3.29.6") {
					t.Errorf("rendered template should contain calicoctl version v3.29.6, got: %s", output)
				}
			}
			if tt.name == "v3.31.5" {
				if !strings.Contains(output, "registry: 172.0.0.1:5000") {
					t.Errorf("rendered template should use the resolved Registry address, got: %s", output)
				}
				if !strings.Contains(output, "v1.40.8") {
					t.Errorf("rendered template should contain tigera operator version v1.40.8, got: %s", output)
				}
				if !strings.Contains(output, "v3.31.5") {
					t.Errorf("rendered template should contain calicoctl version v3.31.5, got: %s", output)
				}
				if !strings.Contains(output, `kubeletVolumePluginPath: "None"`) {
					t.Errorf("rendered template should contain kubeletVolumePluginPath None, got: %s", output)
				}
				if !strings.Contains(output, "goldmane") {
					t.Errorf("rendered template should contain goldmane section, got: %s", output)
				}
				if !strings.Contains(output, "whisker") {
					t.Errorf("rendered template should contain whisker section, got: %s", output)
				}
			}
			t.Log(output)
		})
	}
}

func TestCalicoRuntimeImageRegistryIsSerialized(t *testing.T) {
	runnable := CalicoRunnable{BaseCni: BaseCni{ResolvedImageRegistry: "127.0.0.1:5000"}}
	data, err := json.Marshal(runnable)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"imageRegistry":"127.0.0.1:5000"`) {
		t.Fatalf("resolved Registry address missing from runtime command: %s", data)
	}
}

// Regression: an API request with cni.type=calico but without the optional
// calico block used to panic in InitStep (nil pointer dereference) and turned
// into a 500 from the create/dryRun handlers.
func TestCalicoInitStepDefaultsWhenCalicoBlockOmitted(t *testing.T) {
	cni := &v1.CNI{Type: "calico", Version: "v3.29.6"}
	networking := &v1.Networking{
		IPFamily: v1.IPFamilyIPv4,
		Pods:     v1.NetworkRanges{CIDRBlocks: []string{"10.244.0.0/16"}},
	}
	stepper := (&CalicoRunnable{}).InitStep(&component.ExtraMetadata{KubeletDataDir: "/var/lib/kubelet"}, cni, networking)
	r, ok := stepper.(*CalicoRunnable)
	if !ok {
		t.Fatalf("unexpected stepper type %T", stepper)
	}
	if r.Calico == nil {
		t.Fatal("InitStep must fill the missing calico block instead of keeping a nil pointer")
	}
	if r.Calico.IPv4AutoDetection != "first-found" || r.Calico.IPv6AutoDetection != "first-found" {
		t.Errorf("auto detection defaults not applied: %+v", r.Calico)
	}
	if r.Calico.Mode != "Overlay-Vxlan-All" || r.Calico.MTU != 1440 || !r.Calico.IPManger {
		t.Errorf("calico defaults do not match kcctl create flags: %+v", r.Calico)
	}
	if cni.Calico != nil {
		t.Error("InitStep must not mutate the caller's CNI object")
	}
	if r.NodeAddressDetectionV4.Type != "first-found" || r.NodeAddressDetectionV6.Type != "first-found" {
		t.Errorf("node address detection not derived from defaults: %+v %+v", r.NodeAddressDetectionV4, r.NodeAddressDetectionV6)
	}
	w := &bytes.Buffer{}
	if err := r.renderCalicoTo(w); err != nil {
		t.Fatalf("renderCalicoTo with defaulted calico block: %v", err)
	}
}

func TestCalicoInitStepPartialCalicoBlock(t *testing.T) {
	cni := &v1.CNI{
		Type:    "calico",
		Version: "v3.29.6",
		Calico:  &v1.Calico{Mode: "BGP", MTU: 1500},
	}
	networking := &v1.Networking{
		IPFamily: v1.IPFamilyDualStack,
		Pods:     v1.NetworkRanges{CIDRBlocks: []string{"10.244.0.0/16", "fd00::/64"}},
	}
	stepper := (&CalicoRunnable{}).InitStep(&component.ExtraMetadata{KubeletDataDir: "/var/lib/kubelet"}, cni, networking)
	r := stepper.(*CalicoRunnable)
	if r.Calico.Mode != "BGP" || r.Calico.MTU != 1500 {
		t.Errorf("explicit fields must be preserved, got: %+v", r.Calico)
	}
	if r.Calico.IPv4AutoDetection != "first-found" || r.Calico.IPv6AutoDetection != "first-found" {
		t.Errorf("empty fields must be defaulted, got: %+v", r.Calico)
	}
	if cni.Calico.IPv4AutoDetection != "" || cni.Calico.Mode != "BGP" {
		t.Errorf("InitStep must not mutate the caller's calico block, got: %+v", cni.Calico)
	}
}

func TestCalicoRoutingModesRequireBGP(t *testing.T) {
	for _, version := range []string{"v3.26.1", "v3.29.6", "v3.31.5"} {
		for _, mode := range []string{CalicoNetworkBGP, CalicoNetworkIPIPAll, CalicoNetworkIPIPSubnet, CalicoNetworkVXLANAll, CalicoNetworkVXLANSubnet} {
			t.Run(version+"/"+mode, func(t *testing.T) {
				runnable := CalicoRunnable{BaseCni: BaseCni{PodIPv4CIDR: "172.25.0.0/16", CNI: v1.CNI{Type: "calico", Version: version, Calico: &v1.Calico{Mode: mode, MTU: 1440}}}}
				var rendered bytes.Buffer
				if err := runnable.renderCalicoTo(&rendered); err != nil {
					t.Fatal(err)
				}
				want := "bgp: Disabled"
				if mode == CalicoNetworkBGP || mode == CalicoNetworkIPIPAll || mode == CalicoNetworkIPIPSubnet {
					want = "bgp: Enabled"
				}
				if !strings.Contains(rendered.String(), want) {
					t.Fatalf("%s requires %s", mode, want)
				}
			})
		}
	}
}

func TestCalicoPreservesRepositoryPrefix(t *testing.T) {
	repo := "registry.example.com:5251/qualified/team"
	r := CalicoRunnable{BaseCni: BaseCni{ResolvedImageRegistry: repo, CNI: v1.CNI{ImageRegistry: repo, Version: "v3.31.5", Calico: &v1.Calico{Mode: "Overlay-Vxlan-All"}}}}
	var out bytes.Buffer
	if err := r.renderCalicoTo(&out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "registry: "+repo) {
		t.Fatal("Calico registry prefix lost")
	}
}

func TestCalicoScopedMirrorUsesFlatRepositories(t *testing.T) {
	for _, version := range []string{"v3.29.6", "v3.31.5", "v3.33.1"} {
		t.Run(version, func(t *testing.T) {
			repo := "registry.cn-hangzhou.aliyuncs.com/kubeclipper-release"
			r := CalicoRunnable{BaseCni: BaseCni{ResolvedImageRegistry: repo, CNI: v1.CNI{
				ImageRegistry: repo, Version: version, Calico: defaultCalico(nil),
			}}}
			var out bytes.Buffer
			if err := r.renderCalicoTo(&out); err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"registry: registry.cn-hangzhou.aliyuncs.com/", "imagePath: kubeclipper-release", "imagePrefix: calico-", "image: tigera-operator"} {
				if !strings.Contains(out.String(), field) {
					t.Fatalf("missing %q in Calico values", field)
				}
			}
			if strings.Contains(out.String(), "image: tigera/operator") {
				t.Fatal("operator still uses a nested repository")
			}
		})
	}
}

func TestCalicoUninstallSchedulesCleanupOnEveryNode(t *testing.T) {
	runnable := &CalicoRunnable{BaseCni: BaseCni{CNI: v1.CNI{Type: "calico", Version: "v3.31.5", Calico: defaultCalico(nil)}}}
	nodes := []v1.StepNode{{ID: "master"}, {ID: "worker"}}
	steps, err := runnable.UninstallSteps(nodes)
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 1 || len(steps[0].Nodes) != 2 || steps[0].ErrIgnore || steps[0].Action != v1.ActionUninstall {
		t.Fatalf("cleanup not required on all nodes: %+v", steps)
	}
	if len(steps[0].Commands) != 1 || steps[0].Commands[0].Type != v1.CommandCustom {
		t.Fatal("cleanup is not an agent step")
	}
	var decoded CalicoRunnable
	if err := json.Unmarshal(steps[0].Commands[0].CustomCommand, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Calico == nil || decoded.Calico.Mode != CalicoNetworkVXLANAll {
		t.Fatal("cleanup lost network mode")
	}
}

func TestCalico3331FreshInstall(t *testing.T) {
	for _, registry := range []string{"", "registry.example:5000", "registry.example:5000/team/kc"} {
		t.Run("registry="+registry, func(t *testing.T) {
			r := CalicoRunnable{BaseCni: BaseCni{
				ResolvedImageRegistry: registry, PodIPv4CIDR: "10.244.0.0/16", PodIPv6CIDR: "fd00::/64", DualStack: true,
				CNI: v1.CNI{Version: "v3.33.1", Type: "calico", Calico: &v1.Calico{Mode: "Overlay-Vxlan-All", MTU: 1440}},
			}}
			r.NodeAddressDetectionV4 = ParseNodeAddressDetection("interface=eth0")
			r.NodeAddressDetectionV6 = ParseNodeAddressDetection("interface=eth0")
			var out bytes.Buffer
			if err := r.renderCalicoTo(&out); err != nil {
				t.Fatal(err)
			}
			host := registry
			if host == "" {
				host = "quay.io"
			}
			operator, cli := "/tigera/operator", "/calico/calico"
			if registry != "" {
				operator, cli = "/tigera-operator", "/calico-calico"
				path := "/"
				if _, prefix, ok := strings.Cut(registry, "/"); ok {
					path = prefix
				}
				for _, want := range []string{"imagePath: " + path, "imagePrefix: calico-"} {
					if !strings.Contains(out.String(), want) {
						t.Errorf("missing %q in values", want)
					}
				}
			}
			for _, want := range []string{"version: v1.44.1", "registry: " + host, "image: " + host + cli, "tag: v3.33.1", "encapsulation: VXLAN", "cidr: fd00::/64", "goldmane:\n  enabled: false", "whisker:\n  enabled: false"} {
				if !strings.Contains(out.String(), want) {
					t.Errorf("missing %q in values:\n%s", want, out.String())
				}
			}
			if registry != "" && !strings.Contains(out.String(), "  registry: "+strings.Split(registry, "/")[0]+"/\n") {
				t.Fatal("Installation registry must end with a slash")
			}
			// Exercise the packaged chart when it is available in the release build.
			if chart := os.Getenv("CALICO_TEST_CHART"); chart != "" {
				cmd := exec.CommandContext(t.Context(), "helm", "template", "calico", chart, "--namespace", "tigera-operator", "--include-crds", "-f", "-") // #nosec G204 G702 -- The integration test uses a local tool and fixture supplied by the test runner.
				cmd.Stdin = &out
				rendered, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("helm: %v: %s", err, rendered)
				}
				for _, want := range []string{"name: installations.operator.tigera.io", "name: apiservers.operator.tigera.io", "kind: Installation\n", "kind: APIServer\n", "image: " + host + operator + ":v1.44.1"} {
					if !bytes.Contains(rendered, []byte(want)) {
						t.Errorf("missing %q in rendered chart", want)
					}
				}
			}
		})
	}
}
