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

package operationv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/procfs"
	"github.com/shirou/gopsutil/v3/disk"
	"github.com/shirou/gopsutil/v3/mem"

	"github.com/kubeclipper/kubeclipper/pkg/logger"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	agentclient "github.com/kubeclipper/kubeclipper/pkg/simple/client/agent"
	"github.com/kubeclipper/kubeclipper/pkg/utils/preflight"
)

const (
	minControlPlaneCPUs   = 2
	minControlPlaneMemory = 1700 << 20
	recommendedMemory     = 2 << 30
	recommendedDisk       = 15 << 30
	maxPreflightBody      = 16 << 10
	maxPreflightPaths     = 5
	kubeletTCPPort        = 10250
	tcpListenState        = 0x0A // TCP_LISTEN in /proc/net/tcp and /proc/net/tcp6.
)

// The control plane also needs ports for etcd, the API server, the controller manager, and the scheduler.
var controlPlaneTCPPorts = [...]uint64{2379, 2380, 6443, kubeletTCPPort, 10257, 10259}

func serveClusterPreflight(response http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		response.Header().Set("Allow", http.MethodPost)
		http.Error(response, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var input agentclient.NodePreflightRequest
	decoder := json.NewDecoder(http.MaxBytesReader(response, request.Body, maxPreflightBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || len(input.DataPaths) > maxPreflightPaths {
		http.Error(response, "invalid node preflight request", http.StatusBadRequest)
		return
	}
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		http.Error(response, "invalid node preflight request", http.StatusBadRequest)
		return
	}

	// Package inspection can take longer than the task-log endpoint's write timeout.
	deadline := time.Now().Add(corev1.ClusterPreflightTimeout - 2*time.Second)
	deadlineErr := http.NewResponseController(response).SetWriteDeadline(deadline.Add(time.Second))
	if deadlineErr != nil && !errors.Is(deadlineErr, http.ErrNotSupported) {
		logger.Warnf("set node preflight write deadline: %v", deadlineErr)
	}
	ctx, cancel := context.WithDeadline(request.Context(), deadline)
	defer cancel()
	checks := checkNodeEnvironment(ctx, input)
	response.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(response).Encode(checks); err != nil {
		logger.Errorf("write node preflight response: %v", err)
	}
}

func checkNodeEnvironment(ctx context.Context, input agentclient.NodePreflightRequest) []corev1.PreflightCheck {
	cpuCount := runtime.NumCPU()
	cpu := corev1.PreflightCheck{Name: "cpu", Status: corev1.PreflightPassed, Actual: fmt.Sprint(cpuCount)}
	if input.ControlPlane {
		cpu.Expected = fmt.Sprintf("at least %d logical CPUs", minControlPlaneCPUs)
		if cpuCount < minControlPlaneCPUs {
			cpu.Status = corev1.PreflightFailed
			cpu.Reason = "insufficient control-plane CPUs"
		}
	}

	memoryStat, err := mem.VirtualMemoryWithContext(ctx)
	var total uint64
	if memoryStat != nil {
		total = memoryStat.Total
	}
	checks := []corev1.PreflightCheck{cpu, checkNodeMemory(total, err, input.ControlPlane)}
	for _, dataPath := range input.DataPaths {
		checks = append(checks, checkNodeDisk(ctx, dataPath))
	}
	return append(checks,
		checkNodePorts(input.ControlPlane, procfs.DefaultMountPoint),
		checkContainerdGlibc(ctx, input.Containerd),
	)
}

func checkNodePorts(controlPlane bool, procRoot string) corev1.PreflightCheck {
	check := corev1.PreflightCheck{Name: "ports", Status: corev1.PreflightUnverified}
	fs, err := procfs.NewFS(procRoot)
	if err != nil {
		check.Reason = fmt.Sprintf("could not read local TCP listeners: %v", err)
		return check
	}
	ipv4, ipv4Err := fs.NetTCP()
	ipv6, ipv6Err := fs.NetTCP6()
	if errors.Is(ipv6Err, os.ErrNotExist) {
		// The kernel may have IPv6 disabled.
		ipv6Err = nil
	}

	listening := make(map[uint64]bool)
	for _, sockets := range []procfs.NetTCP{ipv4, ipv6} {
		for _, socket := range sockets {
			if socket.St == tcpListenState {
				listening[socket.LocalPort] = true
			}
		}
	}

	required := []uint64{kubeletTCPPort}
	if controlPlane {
		required = controlPlaneTCPPorts[:]
	}
	var checked, conflicts []string
	for _, port := range required {
		number := strconv.FormatUint(port, 10)
		checked = append(checked, number)
		if listening[port] {
			conflicts = append(conflicts, number)
		}
	}
	switch {
	case len(conflicts) > 0:
		check.Status = corev1.PreflightFailed
		check.Reason = "TCP ports already in use: " + strings.Join(conflicts, ", ")
	case ipv4Err != nil || ipv6Err != nil:
		check.Reason = fmt.Sprintf("could not read local TCP listeners: %v", errors.Join(ipv4Err, ipv6Err))
	default:
		check.Status = corev1.PreflightPassed
		check.Actual = strings.Join(checked, ", ")
	}
	return check
}

func checkNodeMemory(total uint64, err error, controlPlane bool) corev1.PreflightCheck {
	check := corev1.PreflightCheck{Name: "memory", Status: corev1.PreflightPassed, Expected: "2 GiB recommended"}
	switch {
	case err != nil || total == 0:
		check.Status = corev1.PreflightUnverified
		check.Reason = "could not read total memory"
	case controlPlane && total < minControlPlaneMemory:
		check.Status = corev1.PreflightFailed
		check.Expected = "at least 1700 MiB for the control plane"
		check.Reason = "insufficient control-plane memory"
	case total < recommendedMemory:
		check.Status = corev1.PreflightWarning
		check.ReasonCode = "BelowRecommended"
		check.ThresholdBytes = recommendedMemory
		check.Reason = "below the recommended total memory"
	}
	if total > 0 {
		check.Actual = formatGiB(total)
	}
	return check
}

func checkNodeDisk(ctx context.Context, dataPath string) corev1.PreflightCheck {
	check := corev1.PreflightCheck{Name: "disk", Path: dataPath, Status: corev1.PreflightPassed, Expected: "15 GiB recommended"}
	if !filepath.IsAbs(dataPath) {
		check.Status = corev1.PreflightFailed
		check.Reason = "data directory must be an absolute path"
		return check
	}
	directory := filepath.Clean(dataPath)
	for {
		info, err := os.Stat(directory)
		if err == nil {
			if !info.IsDir() {
				check.Status = corev1.PreflightFailed
				check.Reason = fmt.Sprintf("%s is not a directory", directory)
				return check
			}
			break
		}
		switch {
		case errors.Is(err, syscall.ENOTDIR):
			check.Status = corev1.PreflightFailed
			check.Reason = "a component of the data path is not a directory"
			return check
		case os.IsNotExist(err) && filepath.Dir(directory) != directory:
			if _, linkErr := os.Lstat(directory); linkErr == nil {
				check.Status = corev1.PreflightFailed
				check.Reason = fmt.Sprintf("%s is a broken symbolic link", directory)
				return check
			}
			directory = filepath.Dir(directory)
		default:
			check.Status = corev1.PreflightUnverified
			check.Reason = fmt.Sprintf("could not inspect %s: %v", directory, err)
			return check
		}
	}
	usage, err := disk.UsageWithContext(ctx, directory)
	if err != nil {
		check.Status = corev1.PreflightUnverified
		check.Reason = fmt.Sprintf("could not read filesystem usage for %s: %v", directory, err)
		return check
	}
	check.Actual = formatGiB(usage.Free)
	switch {
	case usage.Free < preflight.MinFreeDiskMB<<20:
		check.Status = corev1.PreflightFailed
		check.Expected = fmt.Sprintf("at least %d MiB", preflight.MinFreeDiskMB)
		check.Reason = "below the minimum free disk space for installation"
	case usage.Free < recommendedDisk:
		check.Status = corev1.PreflightWarning
		check.ReasonCode = "BelowRecommended"
		check.ThresholdBytes = recommendedDisk
		check.Reason = "below the recommended free disk space"
	}
	return check
}

func formatGiB(bytes uint64) string {
	return fmt.Sprintf("%.2f GiB", float64(bytes)/(1<<30))
}
