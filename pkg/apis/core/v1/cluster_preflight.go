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
	"slices"
	"strings"
	"sync"

	"github.com/emicklei/go-restful"

	"github.com/kubeclipper/kubeclipper/pkg/component"
	kcerr "github.com/kubeclipper/kubeclipper/pkg/errors"
	"github.com/kubeclipper/kubeclipper/pkg/logger"
	"github.com/kubeclipper/kubeclipper/pkg/query"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/cri"
	"github.com/kubeclipper/kubeclipper/pkg/server/restplus"
	agentclient "github.com/kubeclipper/kubeclipper/pkg/simple/client/agent"
	"github.com/kubeclipper/kubeclipper/pkg/utils/strutil"
)

const (
	clusterPreflightParallelism = 12
	maxPreflightResponse        = 64 << 10
)

func (h *handler) PreflightClusters(request *restful.Request, response *restful.Response) {
	h.createClusters(request, response, true)
}

func (h *handler) clusterPreflightAllowsCreate(
	request *restful.Request, response *restful.Response, c *corev1.Cluster, meta *component.ExtraMetadata, preview, dryRun bool,
) bool {
	if dryRun && !preview {
		return true
	}
	if !corev1.AllowedCRIType.Has(c.ContainerRuntime.Type) {
		restplus.HandleBadRequest(response, request, fmt.Errorf("%s type CRI is not supported", c.ContainerRuntime.Type))
		return false
	}
	report := h.runClusterPreflight(request.Request.Context(), c, meta)
	if preview {
		if err := response.WriteHeaderAndEntity(http.StatusOK, report); err != nil {
			logger.Errorf("write cluster preflight report: %v", err)
		}
		return false
	}
	acceptWarnings := query.GetBoolValueWithDefault(request, corev1.AcceptPreflightWarningsParam, false)
	if !report.AllowsCreate(acceptWarnings) {
		rejectClusterPreflight(response, report)
		return false
	}
	return true
}

func (h *handler) runClusterPreflight(ctx context.Context, c *corev1.Cluster, meta *component.ExtraMetadata) corev1.ClusterPreflightReport {
	ctx, cancel := context.WithTimeout(ctx, corev1.ClusterPreflightTimeout)
	defer cancel()

	var nodes []corev1.NodePreflightResult
	seen := make(map[string]bool)
	for _, group := range []struct {
		role  string
		nodes []component.Node
	}{
		{"control-plane", meta.Masters},
		{"worker", meta.Workers},
	} {
		for _, node := range group.nodes {
			if seen[node.ID] {
				continue
			}
			seen[node.ID] = true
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
			input := nodePreflightInput(c, node.Role == "control-plane")
			checks, err := h.probeNode(ctx, node.ID, input)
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
	return report
}

func nodePreflightInput(c *corev1.Cluster, controlPlane bool) corev1.NodePreflightRequest {
	input := corev1.NodePreflightRequest{
		ControlPlane: controlPlane,
		DataPaths:    []string{c.Kubelet.RootDir},
		Offline:      c.Offline(),
	}
	var runtimeDir string
	switch c.ContainerRuntime.Type {
	case corev1.CRIContainerd:
		runtimeDir = cri.ContainerdDataRootDir(c.ContainerRuntime.DataRootDir)
		input.ContainerdVersion = &c.ContainerRuntime.Version
	case corev1.CRIDocker:
		runtimeDir = strutil.StringDefaultIfEmpty(cri.DefaultDockerDataDir, c.ContainerRuntime.DataRootDir)
	}
	if runtimeDir != "" && !slices.Contains(input.DataPaths, runtimeDir) {
		input.DataPaths = append(input.DataPaths, runtimeDir)
	}
	if controlPlane && !slices.Contains(input.DataPaths, c.Etcd.DataDir) {
		input.DataPaths = append(input.DataPaths, c.Etcd.DataDir)
	}
	return input
}

func (h *handler) probeNode(ctx context.Context, id string, input corev1.NodePreflightRequest) ([]corev1.PreflightCheck, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("agent probe timed out")
	}
	node, err := h.clusterOperator.GetNodeEx(ctx, id, "0")
	if err != nil {
		return nil, fmt.Errorf("read node for agent probe: %w", err)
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

func rejectClusterPreflight(response *restful.Response, report corev1.ClusterPreflightReport) {
	var reasons []string
	for _, node := range report.Nodes {
		for _, check := range node.Checks {
			if check.Reason != "" {
				reasons = append(reasons, fmt.Sprintf("%s (%s) %s: %s", node.ID, node.IP, check.Name, check.Reason))
			}
		}
	}
	message := "Cluster preflight did not pass"
	if report.Status == corev1.PreflightWarning {
		message = "Cluster preflight warnings require confirmation"
	}
	rejection := struct {
		kcerr.HTTPError
		Preflight corev1.ClusterPreflightReport `json:"preflight"`
	}{
		HTTPError: kcerr.HTTPError{Code: http.StatusUnprocessableEntity, Message: message, Reason: strings.Join(reasons, "\n")},
		Preflight: report,
	}
	if err := response.WriteHeaderAndEntity(http.StatusUnprocessableEntity, rejection); err != nil {
		logger.Errorf("write cluster preflight rejection: %v", err)
	}
}
