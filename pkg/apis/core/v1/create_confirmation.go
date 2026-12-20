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

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kubeclipper/kubeclipper/pkg/component"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
)

func digestPreflight(value any) (string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(append([]byte("v1:"), data...))), nil
}

func sensitiveSetting(key string) bool {
	name := strings.ToLower(key)
	return strings.Contains(name, "password") || strings.Contains(name, "token") || strings.Contains(name, "secret") || strings.Contains(name, "privatekey")
}

func redactSettings(value any) {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			if sensitiveSetting(key) {
				delete(v, key)
			} else {
				redactSettings(child)
			}
		}
	case []any:
		for _, child := range v {
			redactSettings(child)
		}
	}
}

// Keep credentials out of the preview and its fingerprint. Canonicalize raw
// addon JSON without losing integer precision or changing execution order.
func previewCluster(c *v1.Cluster) (*v1.Cluster, error) {
	copy := c.DeepCopy()
	copy.ExternalCaKey = ""
	copy.KubeConfig = nil
	copy.PendingOperations = nil
	copy.ObjectMeta = metav1.ObjectMeta{Name: copy.Name, Labels: copy.Labels, Annotations: copy.Annotations}
	for _, fields := range []map[string]string{copy.Annotations, copy.Labels} {
		for key := range fields {
			if sensitiveSetting(key) {
				delete(fields, key)
			}
		}
	}
	for i := range copy.Status.Registries {
		copy.Status.Registries[i].RegistryAuth = nil
	}
	for i := range copy.Addons {
		raw := &copy.Addons[i].Config
		if len(raw.Raw) == 0 {
			continue
		}
		var value any
		decoder := json.NewDecoder(bytes.NewReader(raw.Raw))
		decoder.UseNumber()
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		redactSettings(value)
		data, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		raw.Raw = data
	}
	return copy, nil
}

func createConfirmation(c *v1.Cluster, meta *component.ExtraMetadata, report v1.ClusterPreflightReport, timeout string) (*v1.PreflightConfirmation, error) {
	input := *c
	input.CertSANs = slices.Clone(c.CertSANs)
	slices.Sort(input.CertSANs)
	input.CertSANs = slices.Compact(input.CertSANs)
	// CRI resolves references by host, independently of request order.
	refs := slices.Clone(c.ContainerRuntime.Registries)
	slices.SortFunc(refs, func(a, b v1.CRIRegistry) int {
		return strings.Compare(*a.RegistryRef, *b.RegistryRef)
	})
	input.ContainerRuntime.Registries = refs
	uids := map[string]string{}
	for _, node := range meta.GetAllNodes() {
		uids[node.ID] = node.UID
	}
	// Master/worker membership and order are part of the completed Cluster.
	plan, err := digestPreflight(struct {
		Cluster           v1.Cluster
		Registry, Timeout string
		UIDs              map[string]string
		Masters, Workers  component.NodeList
	}{input, c.ResolvedImageRegistry, timeout, uids, meta.Masters, meta.Workers})
	if err != nil {
		return nil, err
	}
	type warning struct {
		UID, Name, Path, Code string
		Threshold             int64
		Severity              v1.PreflightStatus
	}
	var warnings []warning
	for _, node := range report.Nodes {
		for _, check := range node.Checks {
			if check.Status == v1.PreflightWarning {
				warnings = append(warnings, warning{uids[node.ID], check.Name, check.Path, check.ReasonCode, check.ThresholdBytes, check.Status})
			}
		}
	}
	slices.SortFunc(warnings, func(a, b warning) int {
		if a.UID != b.UID {
			return strings.Compare(a.UID, b.UID)
		}
		if a.Name != b.Name {
			return strings.Compare(a.Name, b.Name)
		}
		return strings.Compare(a.Path, b.Path)
	})
	wd, err := digestPreflight(warnings)
	if err != nil {
		return nil, err
	}
	return &v1.PreflightConfirmation{SchemaVersion: "v1", PlanDigest: plan, WarningDigest: wd}, nil
}
