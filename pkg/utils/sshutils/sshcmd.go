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

package sshutils

import (
	"fmt"
	"net"
	"strings"
)

func IsFloatIP(sshConfig *SSH, ip string) (bool, error) {
	// Missing ifconfig must not turn every address into a floating IP.
	result, err := SSHCmd(sshConfig, ip, `if command -v ip >/dev/null; then ip -o addr show; else ifconfig; fi`)
	if err != nil {
		return false, err
	}
	if err := result.Error(); err != nil {
		return false, err
	}
	return isFloatingAddress(result.Stdout, ip)
}

func isFloatingAddress(output, ip string) (bool, error) {
	found := false
	fields := strings.Fields(output)
	for i, field := range fields {
		if (field != "inet" && field != "inet6") || i+1 >= len(fields) {
			continue
		}
		addr, _, _ := strings.Cut(strings.TrimPrefix(fields[i+1], "addr:"), "/")
		if parsed := net.ParseIP(addr); parsed != nil {
			found = true
			if parsed.Equal(net.ParseIP(ip)) {
				return false, nil
			}
		}
	}
	if !found {
		return false, fmt.Errorf("no interface addresses found on %s", ip)
	}
	return true, nil
}

func GetRemoteHostName(sshConfig *SSH, hostIP string) (string, error) {
	result, err := SSHCmd(sshConfig, hostIP, "hostname")
	if err != nil {
		return "", err
	}
	return strings.ToLower(result.StdoutToString("")), nil
}
