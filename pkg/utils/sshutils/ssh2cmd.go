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
	"os/exec"
	"strconv"
	"strings"
)

func (s *SSH) HasCredentials() bool {
	return s != nil && (s.Password != "" || s.PkFile != "" || s.PrivateKey != "")
}

// IsLocalNode only accepts loopback or a literal address assigned to this machine.
func IsLocalNode(host string) bool {
	ip := net.ParseIP(host)
	if host == "localhost" || ip.IsLoopback() {
		return true
	}
	if ip == nil {
		return false
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, addr := range addrs {
		if n, ok := addr.(*net.IPNet); ok && ip.Equal(n.IP) {
			return true
		}
	}
	return false
}

// SSHToCmd preserves the explicit (nil, "") local command convention.
// A missing credential alone must never redirect a named remote host to local execution.
func SSHToCmd(s *SSH, host string) bool {
	s = s.ForHost(host)
	return s == nil && host == "" || (s == nil || !s.Remote) && !s.HasCredentials() && IsLocalNode(host)
}

func (s *SSH) ValidateTarget(host string) error {
	s = s.ForHost(host)
	if strings.TrimSpace(host) == "" {
		return fmt.Errorf("empty target node")
	}
	if SSHToCmd(s, host) {
		return nil
	}
	if !s.HasCredentials() {
		return fmt.Errorf("node %s requires SSH credentials (use --ssh-key-file, --ssh-password or ~/.kc/ssh.yaml)", host)
	}
	_, port, err := net.SplitHostPort(s.addrReformat(host))
	n, parseErr := strconv.Atoi(port)
	if err != nil || parseErr != nil || n < 1 || n > 65535 {
		return fmt.Errorf("invalid SSH address for node %s (port %q)", host, port)
	}
	if strings.TrimSpace(s.User) == "" {
		return fmt.Errorf("node %s requires an SSH user", host)
	}
	return nil
}

func ExtraExitCode(err error) (bool, int) {
	if exiterr, ok := err.(*exec.ExitError); ok {
		// The program has exited with an exit code != 0
		return true, exiterr.ExitCode()
	}
	return false, -1
}
