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

package create

import (
	"fmt"

	"github.com/kubeclipper/kubeclipper/pkg/cli/printer"
	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
)

type preflightPrinter struct {
	Preflight   v1.ClusterPreflightReport          `json:"preflight" yaml:"preflight"`
	PackagePlan *deliveryapis.ResolvedArtifactPlan `json:"packagePlan" yaml:"packagePlan"`
}

func (p preflightPrinter) JSONPrint() ([]byte, error) {
	return printer.JSONPrinter(p)
}

func (p preflightPrinter) YAMLPrint() ([]byte, error) {
	return printer.YAMLPrinter(p)
}

func (p preflightPrinter) TablePrint() (columns []string, rows [][]string) {
	for _, node := range p.Preflight.Nodes {
		name := node.ID
		if node.IP != "" && node.IP != node.ID {
			name = fmt.Sprintf("%s (%s)", node.ID, node.IP)
		}
		for _, check := range node.Checks {
			item := check.Name
			if check.Path != "" {
				item += " " + check.Path
			}
			rows = append(rows, []string{name, node.Role, item, string(check.Status), check.Actual, check.Expected, check.Reason})
		}
	}
	return []string{"Node", "Role", "Check", "Status", "Actual", "Expected", "Reason"}, rows
}
