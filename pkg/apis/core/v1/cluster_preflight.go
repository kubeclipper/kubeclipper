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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/emicklei/go-restful"

	"k8s.io/apimachinery/pkg/runtime"

	"github.com/kubeclipper/kubeclipper/pkg/component"
	componentcommon "github.com/kubeclipper/kubeclipper/pkg/component/common"
	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	kcerr "github.com/kubeclipper/kubeclipper/pkg/errors"
	"github.com/kubeclipper/kubeclipper/pkg/logger"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/k8s"
	agentclient "github.com/kubeclipper/kubeclipper/pkg/simple/client/agent"
)

const (
	clusterPreflightParallelism = 12
	maxPreflightResponse        = 64 << 10
)

func (h *handler) runClusterPreflight(
	ctx context.Context, c *corev1.Cluster, meta *component.ExtraMetadata,
) (corev1.ClusterPreflightReport, error) {
	plan, err := deliveryapis.DecodeResolvedArtifactPlan(c.Status.PackagePlan)
	if err != nil {
		return corev1.ClusterPreflightReport{}, fmt.Errorf("decode the resolved artifact plan: %w", err)
	}
	containerd, err := componentcommon.RequireResolvedComponent(plan, "cri", c.ContainerRuntime.Type, c.ContainerRuntime.Version)
	if err != nil {
		return corev1.ClusterPreflightReport{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, corev1.ClusterPreflightTimeout)
	defer cancel()

	var nodes []corev1.NodePreflightResult
	seen := make(map[string]string)
	for _, group := range []struct {
		role  string
		nodes []component.Node
	}{
		{"control-plane", meta.Masters},
		{"worker", meta.Workers},
	} {
		for _, node := range group.nodes {
			if _, ok := seen[node.ID]; ok {
				continue
			}
			seen[node.ID] = node.UID
			nodes = append(nodes, corev1.NodePreflightResult{ID: node.ID, IP: node.IPv4, Role: group.role})
		}
	}

	var probes sync.WaitGroup
	slots := make(chan struct{}, clusterPreflightParallelism)
	for i := range nodes {
		slots <- struct{}{}
		probes.Add(1)
		go func() {
			defer probes.Done()
			defer func() { <-slots }()
			node := &nodes[i]
			controlPlane := node.Role == "control-plane"
			nodeInput := agentclient.NodePreflightRequest{
				ControlPlane: controlPlane,
				DataPaths:    k8s.NodeReadinessPaths(c, controlPlane),
				Containerd:   &containerd,
			}
			checks, err := h.probeNode(ctx, node.ID, seen[node.ID], nodeInput)
			if err != nil {
				checks = []corev1.PreflightCheck{{
					Name: "agent", Status: corev1.PreflightUnverified, Reason: err.Error(),
				}}
			}
			node.Checks = checks
			node.Status = corev1.PreflightPassed
			for _, check := range checks {
				node.Status = node.Status.Combine(check.Status)
			}
		}()
	}
	probes.Wait()

	report := corev1.ClusterPreflightReport{Status: corev1.PreflightPassed, Nodes: nodes}
	for _, node := range nodes {
		report.Status = report.Status.Combine(node.Status)
	}
	return report, nil
}

func (h *handler) probeNode(ctx context.Context, id, uid string, input agentclient.NodePreflightRequest) ([]corev1.PreflightCheck, error) {
	if h.preflightClient == nil {
		return nil, fmt.Errorf("agent preflight client is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("agent probe timed out")
	}
	node, err := h.clusterOperator.GetNodeEx(ctx, id, "0")
	if err != nil {
		return nil, fmt.Errorf("read node for agent probe: %w", err)
	}
	if uid == "" || string(node.UID) != uid {
		return nil, fmt.Errorf("node identity changed or missing during preflight")
	}
	endpoint, err := agentclient.Endpoint(node)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+corev1.AgentClusterPreflightPath, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	client := agentclient.ClientForNode(h.preflightClient, node.Name)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(request)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("agent probe timed out")
		}
		return nil, fmt.Errorf("agent probe failed: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("agent does not support cluster preflight")
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("agent probe returned %s", response.Status)
	}
	return readNodePreflightChecks(response.Body, input.DataPaths)
}

func readNodePreflightChecks(body io.Reader, paths []string) ([]corev1.PreflightCheck, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxPreflightResponse+1))
	if err != nil || len(data) > maxPreflightResponse {
		return nil, fmt.Errorf("could not read agent probe response")
	}
	type metric struct{ name, path string }
	expected := map[metric]bool{
		{name: "cpu"}:    true,
		{name: "memory"}: true,
		{name: "ports"}:  true,
		{name: "glibc"}:  true,
	}
	for _, path := range paths {
		expected[metric{name: "disk", path: path}] = true
	}
	var checks []corev1.PreflightCheck
	if err := json.Unmarshal(data, &checks); err != nil || len(checks) != len(expected) {
		return nil, fmt.Errorf("invalid or incomplete agent probe response")
	}
	for _, check := range checks {
		key := metric{check.Name, check.Path}
		if !expected[key] {
			return nil, fmt.Errorf("unexpected or duplicate check in agent probe response")
		}
		delete(expected, key)
		switch check.Status {
		case corev1.PreflightPassed, corev1.PreflightWarning, corev1.PreflightFailed, corev1.PreflightUnverified:
		case corev1.PreflightSkipped:
			if check.Name != "glibc" {
				return nil, fmt.Errorf("required check was skipped in agent probe response")
			}
		default:
			return nil, fmt.Errorf("invalid check status in agent probe response")
		}
	}
	return checks, nil
}

type clusterPreflightRejection struct {
	kcerr.HTTPError
	Preflight    *corev1.ClusterPreflightReport `json:"preflight"`
	PackagePlan  *runtime.RawExtension          `json:"packagePlan"`
	Confirmation *corev1.PreflightConfirmation  `json:"confirmation"`
}

func rejectClusterPreflight(response *restful.Response, preview corev1.ClusterCreatePreview, code int) {
	report := preview.Preflight
	var reasons []string
	for _, node := range report.Nodes {
		for _, check := range node.Checks {
			if check.Reason != "" {
				reasons = append(reasons, fmt.Sprintf("%s (%s) %s: %s", node.ID, node.IP, check.Name, check.Reason))
			}
		}
	}
	message := "Cluster preflight did not pass"
	if report.Status == corev1.PreflightWarning || report.Status == corev1.PreflightPassed {
		message = "Cluster preflight warnings require confirmation"
	}
	reason := strings.Join(reasons, "\n")
	if code == http.StatusConflict {
		message = "Cluster preflight changed; review the new preview and confirm again"
		reason = "PreflightChanged"
	}
	rejection := clusterPreflightRejection{
		HTTPError: kcerr.HTTPError{Code: code, Message: message, Reason: reason},
		Preflight: report, PackagePlan: preview.Status.PackagePlan, Confirmation: preview.Confirmation,
	}
	if err := response.WriteHeaderAndEntity(code, rejection); err != nil {
		logger.Errorf("write cluster preflight rejection: %v", err)
	}
}
