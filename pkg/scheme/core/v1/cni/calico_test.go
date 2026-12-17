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

func TestCalico3331FreshInstall(t *testing.T) {
	for _, registry := range []string{"", "registry.example:5000"} {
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
			for _, want := range []string{"version: v1.44.1", "registry: " + host, "image: " + host + "/calico/calico", "tag: v3.33.1", "encapsulation: VXLAN", "cidr: fd00::/64", "goldmane:\n  enabled: false", "whisker:\n  enabled: false"} {
				if !strings.Contains(out.String(), want) {
					t.Errorf("missing %q in values:\n%s", want, out.String())
				}
			}
			if registry != "" && !strings.Contains(out.String(), "  registry: "+registry+"/\n") {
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
				for _, want := range []string{"name: installations.operator.tigera.io", "name: apiservers.operator.tigera.io", "kind: Installation\n", "kind: APIServer\n", "image: " + host + "/tigera/operator:v1.44.1"} {
					if !bytes.Contains(rendered, []byte(want)) {
						t.Errorf("missing %q in rendered chart", want)
					}
				}
			}
		})
	}
}
