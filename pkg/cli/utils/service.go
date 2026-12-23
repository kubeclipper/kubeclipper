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

package utils

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

func PrepareService(ss *sshutils.SSH, host, unit, content string, start bool) error {
	if err := sshutils.InstallUnit(ss, host, unit, content); err != nil {
		return err
	}
	cmd := "systemctl daemon-reload && systemctl enable " + unit
	if start {
		cmd += " --now"
	}
	return sshutils.DefaultWalk(sshutils.SSHCmdWithSudo(ss, host, cmd))
}

// Listeners reads the target's local TCP sockets without requiring incoming
// connections to the node from the machine running kcctl.
func Listeners(ctx context.Context, ss *sshutils.SSH, host string) (string, error) {
	ret, err := sshutils.SSHCmdContext(ctx, ss, host, "ss -tln || netstat -tln")
	if err != nil {
		return "", fmt.Errorf("read TCP listeners with ss or netstat: %w", err)
	}
	return ret.Stdout, nil
}

func ParseListeners(output string) map[int]bool {
	listening := map[int]bool{}
	for line := range strings.SplitSeq(output, "\n") {
		fields := strings.Fields(line)
		const minListenerFields = 4
		if len(fields) < minListenerFields {
			continue
		}
		local := fields[3]
		if i := strings.LastIndexByte(local, ':'); i >= 0 {
			if port, err := strconv.Atoi(local[i+1:]); err == nil {
				listening[port] = true
			}
		}
	}
	return listening
}

func WaitAgent(ss *sshutils.SSH, host string, port int, timeout time.Duration) error {
	// Older saved deploy configurations may omit this field.
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for {
		output, err := Listeners(ctx, ss, host)
		if err != nil {
			return err
		}
		if ParseListeners(output)[port] {
			return sshutils.DefaultWalk(sshutils.SSHCmdWithSudoContext(ctx, ss, host, "systemctl is-active --quiet kc-agent"))
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("kc-agent on %s did not listen on %d: %w", host, port, ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// ConsoleReady checks both static content and the reverse proxy without curl.
func ConsoleReady(ctx context.Context, ss *sshutils.SSH, host string, port int) error {
	for _, path := range []string{"/index.html", "/apis/version"} {
		cmd := fmt.Sprintf(`/bin/bash -ec 'exec 3<>/dev/tcp/127.0.0.1/%d
printf "GET %s HTTP/1.0\r\nHost: localhost\r\n\r\n" >&3
head -c 4096 <&3'`, port, path)
		ret, err := sshutils.SSHCmdContext(ctx, ss, host, cmd)
		if err != nil {
			return err
		}
		response, err := http.ReadResponse(bufio.NewReader(strings.NewReader(ret.Stdout)), nil)
		if err != nil {
			return fmt.Errorf("console %s: %w", path, err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK {
			return fmt.Errorf("console %s returned %s", path, response.Status)
		}
		if path == "/apis/version" && !strings.HasPrefix(response.Header.Get("Content-Type"), "application/json") {
			return fmt.Errorf("console %s did not return JSON", path)
		}
	}
	return nil
}

var packagePath = regexp.MustCompile(`^[-a-zA-Z0-9_./+@]+$`)

func SafePackagePath(name string) bool {
	return name != "." && name != ".." && packagePath.MatchString(name)
}
