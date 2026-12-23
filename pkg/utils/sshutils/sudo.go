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

package sshutils

import (
	"fmt"
	"os"
	"strings"
)

// ShellArg quotes a single literal argument for a POSIX shell.
func ShellArg(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func ReadPasswordFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	password := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	if password == "" || strings.ContainsAny(password, "\x00\r\n") {
		return "", fmt.Errorf("password file must contain one non-empty line")
	}
	return password, nil
}

func (s *SSH) sudoPassword() (string, error) {
	password := s.SudoPassword
	if s.SudoPasswordFile != "" {
		return ReadPasswordFile(s.SudoPasswordFile)
	} else if password == "" {
		password = s.Password
	}
	if strings.ContainsAny(password, "\x00\r\n") {
		return "", fmt.Errorf("sudo password must be a single line")
	}
	return password, nil
}

// Elevate one complete shell script. Never split shell syntax into subcommands.
func sudoCommand(cmd string, password bool) string {
	if !password {
		return "LC_ALL=C sudo -n -- /bin/sh -c " + ShellArg(cmd)
	}
	return "LC_ALL=C sudo -S -p " + ShellArg(sudoPrompt+"\n") + " -- /bin/sh -c " + ShellArg(cmd)
}

func WrapEcho(data, dest string) string {
	return "printf '%s\\n' " + ShellArg(data) + " > " + ShellArg(dest)
}

func WrapSh(cmd string) string { return "/bin/bash -c " + ShellArg(cmd) }

func Combine(cmdList []string) string {
	return strings.Join(cmdList, " && ")
}
