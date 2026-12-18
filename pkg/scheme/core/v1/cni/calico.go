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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kubeclipper/kubeclipper/pkg/component"
	"github.com/kubeclipper/kubeclipper/pkg/component/common"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/utils/fileutil"
	"github.com/kubeclipper/kubeclipper/pkg/utils/strutil"
	tmplutil "github.com/kubeclipper/kubeclipper/pkg/utils/template"
)

const (
	// CalicoNetworkIPIPAll IPIP-All mode
	CalicoNetworkIPIPAll = "Overlay-IPIP-All"
	// CalicoNetworkIPIPSubnet IPIP-Cross-Subnet mode
	CalicoNetworkIPIPSubnet = "Overlay-IPIP-Cross-Subnet"
	// CalicoNetworkVXLANAll Vxlan-All mode
	CalicoNetworkVXLANAll = "Overlay-Vxlan-All"
	// CalicoNetworkVXLANSubnet Vxlan-Cross-Subnet mode
	CalicoNetworkVXLANSubnet = "Overlay-Vxlan-Cross-Subnet"
	// CalicoNetworkBGP BGP mode
	CalicoNetworkBGP = "BGP"
)

func init() {
	Register(&CalicoRunnable{})
	if err := component.RegisterTemplate(fmt.Sprintf(component.RegisterTemplateKeyFormat,
		cniInfo+"-calico", version, component.TypeTemplate), &CalicoRunnable{}); err != nil {
		panic(err)
	}
	if err := component.RegisterAgentStep(fmt.Sprintf(component.RegisterStepKeyFormat,
		cniInfo+"-calico", version, component.TypeStep), &CalicoRunnable{}); err != nil {
		panic(err)
	}
}

type NodeAddressDetection struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

type CalicoRunnable struct {
	BaseCni
	NodeAddressDetectionV4 NodeAddressDetection
	NodeAddressDetectionV6 NodeAddressDetection
	KubeletDataDir         string
}

func (runnable *CalicoRunnable) Type() string {
	return "calico"
}

func (runnable *CalicoRunnable) Create() Stepper {
	return &CalicoRunnable{}
}

func (runnable *CalicoRunnable) NewInstance() component.ObjectMeta {
	return &CalicoRunnable{}
}

func (runnable *CalicoRunnable) InitStep(metadata *component.ExtraMetadata, cni *v1.CNI, networking *v1.Networking) Stepper {
	stepper := &CalicoRunnable{}
	ipv6 := ""
	if networking.IPFamily == v1.IPFamilyDualStack {
		ipv6 = networking.Pods.CIDRBlocks[1]
	}
	stepper.CNI = *cni
	stepper.CNI.Calico = defaultCalico(cni.Calico)
	stepper.KubeletDataDir = metadata.KubeletDataDir
	stepper.ResolvedImageRegistry = metadata.ImageRegistry
	stepper.BaseCni.Type = "calico"
	stepper.Version = cni.Version
	stepper.CriType = metadata.CRI
	stepper.Namespace = cni.Namespace
	stepper.DualStack = networking.IPFamily == v1.IPFamilyDualStack
	stepper.PodIPv4CIDR = networking.Pods.CIDRBlocks[0]
	stepper.PodIPv6CIDR = ipv6
	stepper.NodeAddressDetectionV4 = ParseNodeAddressDetection(stepper.CNI.Calico.IPv4AutoDetection)
	stepper.NodeAddressDetectionV6 = ParseNodeAddressDetection(stepper.CNI.Calico.IPv6AutoDetection)

	return stepper
}

// defaultCalico returns a Calico block that is safe to render: the manifest
// templates dereference CNI.Calico directly, so an API request that omits the
// optional calico block (or leaves fields empty) must not keep a nil or
// zero-valued pointer. Defaults mirror the kcctl create flags. The input is
// copied so the caller's cluster object is left untouched.
func defaultCalico(calico *v1.Calico) *v1.Calico {
	if calico == nil {
		return &v1.Calico{
			IPv4AutoDetection: "first-found",
			IPv6AutoDetection: "first-found",
			Mode:              "Overlay-Vxlan-All",
			IPManger:          true,
			MTU:               1440,
		}
	}
	filled := *calico
	if filled.IPv4AutoDetection == "" {
		filled.IPv4AutoDetection = "first-found"
	}
	if filled.IPv6AutoDetection == "" {
		filled.IPv6AutoDetection = "first-found"
	}
	if filled.Mode == "" {
		filled.Mode = "Overlay-Vxlan-All"
	}
	if filled.MTU == 0 {
		filled.MTU = 1440
	}
	return &filled
}

func (runnable *CalicoRunnable) InstallSteps(nodes []v1.StepNode, kubernetesVersion string) ([]v1.Step, error) {
	return runnable.InstallStepsWithContext(context.TODO(), nodes, kubernetesVersion)
}

func (runnable *CalicoRunnable) InstallStepsWithContext(ctx context.Context, nodes []v1.StepNode, kubernetesVersion string) ([]v1.Step, error) {
	applyResolvedCNI(ctx, &runnable.BaseCni, "calico")
	var steps []v1.Step
	bytes, err := json.Marshal(runnable)
	if err != nil {
		return nil, err
	}

	// Calico v3.26 and above use tigera-operator (Helm deployment)
	// Versions below v3.26 use direct YAML deployment
	if UseCalicoOperator(runnable.Version) {
		chart := &common.Chart{
			PkgName: "calico",
			Version: runnable.Version,
		}
		if resolved, ok := common.FindResolvedComponent(component.GetResolvedArtifactPlan(ctx), "cni", "calico", runnable.Version); ok {
			if err := common.ApplyResolvedComponent(chart, resolved); err != nil {
				return nil, err
			}
		}
		namespace := "calico-system"
		if IsHighCalicoVersion(runnable.Version) {
			namespace = "tigera-operator"
		}
		chart.Release = &common.ChartRelease{Name: "calico", Namespace: namespace, ValuesFile: filepath.Join(manifestDir, "calico.yaml")}
		steps = append(steps, RenderYaml("calico", bytes, nodes))
		cLoadSteps, err := chart.InstallStepsV2(nodes)
		if err != nil {
			return nil, err
		}
		steps = append(steps, cLoadSteps...)

	} else {
		steps = append(steps, RenderYaml("calico", bytes, nodes))
		steps = append(steps, ApplyYaml(filepath.Join(manifestDir, "calico.yaml"), nodes))
	}

	return steps, nil
}

func (runnable *CalicoRunnable) Uninstall(ctx context.Context, opts component.Options) ([]byte, error) {
	if opts.DryRun {
		return nil, nil
	}
	if _, err := runnable.BaseCni.Uninstall(ctx, opts); err != nil {
		return nil, err
	}
	return nil, clearCalicoNetwork(ctx, runnable.Calico)
}

func (runnable *CalicoRunnable) UninstallSteps(nodes []v1.StepNode) ([]v1.Step, error) {
	data, err := json.Marshal(runnable)
	if err != nil {
		return nil, err
	}
	return []v1.Step{{
		ID: strutil.GetUUID(), Name: "cleanCalicoNetwork", Nodes: nodes,
		Timeout: metav1.Duration{Duration: time.Minute}, RetryTimes: 1,
		Action: v1.ActionUninstall,
		Commands: []v1.Command{{Type: v1.CommandCustom,
			Identity:      fmt.Sprintf(component.RegisterStepKeyFormat, cniInfo+"-calico", version, component.TypeStep),
			CustomCommand: data,
		}},
	}}, nil
}

// CmdList cni kubectl cmd list
func (runnable *CalicoRunnable) CmdList(namespace string) map[string]string {
	cmdList := make(map[string]string)
	cmdList["get"] = fmt.Sprintf("kubectl get po -n %s | grep calico", namespace)
	cmdList["restart"] = fmt.Sprintf("kubectl rollout restart ds calico-node -n %s", namespace)

	return cmdList
}

func (runnable *CalicoRunnable) Render(ctx context.Context, opts component.Options) error {
	if err := os.MkdirAll(manifestDir, 0755); err != nil {
		return err
	}
	manifestFile := filepath.Join(manifestDir, "calico.yaml")
	return fileutil.WriteFileWithContext(ctx, manifestFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644,
		runnable.renderCalicoTo, opts.DryRun)
}

func (runnable *CalicoRunnable) renderCalicoTo(w io.Writer) error {
	runnable.ImageRegistry = runnable.ResolvedImageRegistry
	at := tmplutil.New()
	calicoTemp, err := runnable.CalicoTemplate()
	if err != nil {
		return err
	}
	if _, err := at.RenderTo(w, calicoTemp, runnable); err != nil {
		return err
	}
	return nil
}

func (runnable *CalicoRunnable) CalicoTemplate() (string, error) {
	switch runnable.Version {
	case "v3.11.2":
		return calicoV3112, nil
	case "v3.16.10":
		return calicoV31610, nil
	case "v3.21.2":
		return calicoV3212, nil
	case "v3.22.4":
		return calicoV3224, nil
	case "v3.24.5":
		return calicoV3245, nil
	case "v3.26.1":
		return calicoV3261, nil
	case "v3.29.6":
		return calicoV3296, nil
	case "v3.31.5":
		return calicoV3315, nil
	case "v3.33.1":
		return calicoV3331, nil
	}
	return "", fmt.Errorf("calico does not support version: %s", runnable.Version)
}
