/*
 * Copyright KubeClipper Authors.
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

package v1

import "time"

const (
	AgentClusterPreflightPath    = "/v1/cluster-preflight"
	AcceptPreflightWarningsParam = "acceptPreflightWarnings"
	ClusterPreflightTimeout      = 60 * time.Second
)

type PreflightStatus string

const (
	PreflightPassed     PreflightStatus = "passed"
	PreflightWarning    PreflightStatus = "warning"
	PreflightFailed     PreflightStatus = "failed"
	PreflightUnverified PreflightStatus = "unverified"
	PreflightSkipped    PreflightStatus = "skipped"
)

type NodePreflightRequest struct {
	ControlPlane      bool     `json:"controlPlane"`
	DataPaths         []string `json:"dataPaths"`
	ContainerdVersion *string  `json:"containerdVersion,omitempty"`
	Offline           bool     `json:"offline"`
}

type PreflightCheck struct {
	Name     string          `json:"name"`
	Path     string          `json:"path,omitempty"`
	Status   PreflightStatus `json:"status"`
	Actual   string          `json:"actual,omitempty"`
	Expected string          `json:"expected,omitempty"`
	Reason   string          `json:"reason,omitempty"`
}

type NodePreflightResult struct {
	ID     string           `json:"id"`
	IP     string           `json:"ip"`
	Role   string           `json:"role"`
	Status PreflightStatus  `json:"status"`
	Checks []PreflightCheck `json:"checks"`
}

type ClusterPreflightReport struct {
	Status PreflightStatus       `json:"status"`
	Nodes  []NodePreflightResult `json:"nodes"`
}

func (r ClusterPreflightReport) AllowsCreate(acceptWarnings bool) bool {
	return r.Status == PreflightPassed || (r.Status == PreflightWarning && acceptWarnings)
}

func (s PreflightStatus) Combine(other PreflightStatus) PreflightStatus {
	switch {
	case s == PreflightFailed || other == PreflightFailed:
		return PreflightFailed
	case s == PreflightUnverified || other == PreflightUnverified:
		return PreflightUnverified
	case s == PreflightWarning || other == PreflightWarning:
		return PreflightWarning
	default:
		return PreflightPassed
	}
}
