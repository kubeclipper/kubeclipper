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
	"context"
	"fmt"
	"os/exec"
	"path"
	"strings"
)

func (ss *SSH) IsFileExistV2(host, remoteFilePath string) (bool, error) {
	// if remote file is
	// ls -l | grep aa | wc -l
	remoteFileName := path.Base(remoteFilePath) // aa
	remoteFileDirName := path.Dir(remoteFilePath)
	// it's bug: if file is aa.bak, `ls -l | grep aa | wc -l` is 1 ,should use `ll aa 2>/dev/null |wc -l`
	// remoteFileCommand := fmt.Sprintf("ls -l %s| grep %s | grep -v grep |wc -l", remoteFileDirName, remoteFileName)
	remoteFileCommand := fmt.Sprintf("ls -l %s/%s 2>/dev/null |wc -l", remoteFileDirName, remoteFileName)
	ret, err := SSHCmdWithSudo(ss, host, remoteFileCommand)
	if err != nil {
		return false, err
	}
	if err = ret.Error(); err != nil {
		return false, err
	}
	data := ret.StdoutToString(" ")
	return strings.TrimSpace(data) != "0", nil
}

// InstallConfig sends configuration on stdin so credentials never appear in
// command arguments or SSH command logs. Only fixed system paths are allowed.
func InstallConfig(ss *SSH, host, dest, content string) error {
	return installText(ss, host, dest, content, "0600")
}

// InstallUnit writes public systemd unit files without interpolating their content in a shell.
func InstallUnit(ss *SSH, host, unit, content string) error {
	if path.Base(unit) != unit || !strings.HasPrefix(unit, "kc-") {
		return fmt.Errorf("invalid unit name %q", unit)
	}
	return installText(ss, host, "/usr/lib/systemd/system/"+unit+".service", content+"\n", "0644")
}

func installText(ss *SSH, host, dest, content, mode string) error {
	if !path.IsAbs(dest) || path.Clean(dest) != dest || strings.ContainsAny(dest, "'\r\n") {
		return fmt.Errorf("invalid configuration path %q", dest)
	}
	local := SSHToCmd(ss, host)
	input := content
	prefix := ""
	install := "install"
	const rootUser = "root"
	if !local && ss.User != rootUser {
		install = "sudo -n install"
		if ss.Password != "" {
			// Read the password separately so cached sudo credentials cannot leak
			// an unconsumed password into the installed file.
			input = ss.Password + "\n" + content
			prefix = "IFS= read -r password || exit 1\n"
			install = `printf '%s\n' "$password" | sudo -S -p '' install`
		}
	}
	script := prefix + `set -eu
umask 077
tmp=$(mktemp)
trap 'rm -f "$tmp"' EXIT
cat > "$tmp"
` + install + ` -D -m ` + mode + ` "$tmp" '` + dest + `'`
	if local {
		cmd := exec.CommandContext(context.Background(), "/bin/sh", "-c", script)
		cmd.Stdin = strings.NewReader(input)
		if msg, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("install %s: %w: %s", dest, err, msg)
		}
		return nil
	}
	client, err := ss.NewClient(host)
	if err != nil {
		return err
	}
	defer client.Close()
	session, err := client.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()
	session.Stdin = strings.NewReader(input)
	if msg, err := session.CombinedOutput(script); err != nil {
		return fmt.Errorf("install %s on %s: %w: %s", dest, host, err, msg)
	}
	return nil
}
