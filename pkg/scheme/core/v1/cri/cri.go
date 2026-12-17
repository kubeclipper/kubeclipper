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

package cri

import (
	"fmt"

	"github.com/kubeclipper/kubeclipper/pkg/component"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
)

func init() {
	if err := component.RegisterAgentStep(
		fmt.Sprintf(component.RegisterStepKeyFormat, criContainerd, criVersion, component.TypeStep),
		&ContainerdRunnable{}); err != nil {
		panic(err)
	}

	if err := component.RegisterAgentStep(
		fmt.Sprintf(component.RegisterStepKeyFormat, criDocker, criVersion, component.TypeStep),
		&DockerRunnable{}); err != nil {
		panic(err)
	}

	// Legacy agents must reject managed updates instead of deleting all other hosts.
	if err := component.RegisterAgentStep(ManagedRegistryConfigureIdentity, &ContainerdRegistryConfigure{}); err != nil {
		panic(err)
	}

	if err := component.RegisterAgentStep(
		ContainerdRegistryConfigureIdentity,
		&ContainerdRegistryConfigure{}); err != nil {
		panic(err)
	}

	if err := component.RegisterAgentStep(
		DockerInsecureRegistryConfigureIdentity,
		&DockerInsecureRegistryConfigure{}); err != nil {
		panic(err)
	}
}

const (
	criDocker     = "docker"
	criContainerd = "containerd"
	criVersion    = "v1"
)

const (
	// dockerDefaultVersion    = "20.10.13"
	dockerDefaultConfigDir = "/etc/docker"
	DefaultDockerDataDir   = "/var/lib/docker"
	// dockerDefaultSystemdDir = "/etc/systemd/system"
	dockerDefaultCriDir = "/etc/containerd"

	// containerdDefaultVersion    = "1.6.4"
	containerdDefaultConfigDir         = "/etc/containerd"
	ContainerdDefaultRegistryConfigDir = "/etc/containerd/certs.d"
	// containerdDefaultSystemdDir = "/etc/systemd/system"
	containerdDefaultDataDir = "/var/lib/containerd"
)

var (
	DockerInsecureRegistryConfigureIdentity = fmt.Sprintf(
		component.RegisterStepKeyFormat, criDocker, criVersion, component.TypeRegistryConfigure)
	ManagedRegistryConfigureIdentity = fmt.Sprintf(
		component.RegisterStepKeyFormat, criContainerd, "v2", component.TypeRegistryConfigure)
	ContainerdRegistryConfigureIdentity = fmt.Sprintf(
		component.RegisterStepKeyFormat, criContainerd, criVersion, component.TypeRegistryConfigure)
)

var k8sMatchPauseVersion = map[string]string{
	"118": "3.2",
	"119": "3.2",
	"120": "3.2",
	"121": "3.4.1",
	"122": "3.5",
	"123": "3.6",
	"124": "3.7",
	"125": "3.8",
	"126": "3.9",
	"127": "3.9",
	"128": "3.9",
	"129": "3.9",
	"130": "3.9",
	"131": "3.10",
	"132": "3.10",
	"133": "3.10",
	"134": "3.10.1",
	"135": "3.10.1",
	"136": "3.10.2",
	"137": "3.10.2",
	"138": "3.10.2",
}

var _ component.StepRunnable = (*ContainerdRunnable)(nil)
var _ component.StepRunnable = (*DockerRunnable)(nil)

type Base struct {
	Version          string            `json:"version,omitempty"`
	Offline          bool              `json:"offline"`
	DataRootDir      string            `json:"rootDir"`
	Registies        []v1.RegistrySpec `json:"registry,omitempty"`
	RegistryWithAuth []v1.RegistrySpec `json:"registryWithAUth,omitempty"`
}
