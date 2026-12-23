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
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"path"
	"strings"
	"time"
)

func (ss *SSH) IsFileExistV2(host, remoteFilePath string) (bool, error) {
	ret, err := SSHCmdWithSudo(ss, host, "if test -e "+ShellArg(remoteFilePath)+"; then printf yes; fi")
	return ret.Stdout == "yes", err
}

// InstallConfig sends configuration on stdin so credentials never appear in
// command arguments or SSH command logs.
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
	return ss.installStream(host, dest, mode, strings.NewReader(content), int64(len(content)), "", true)
}

// A single privileged process creates a private sibling of the destination,
// checks the received bytes, then publishes it with a same-filesystem rename.
// No user-writable transit directory or remote SFTP subsystem is needed.
const installScript = `set -eu
umask 022
dest=$1
dir=$2
mode=$3
size=$4
expected=$5
mkdir -p -- "$dir"
umask 077
tmp=$(mktemp -- "$dir/.kc-install.XXXXXXXXXX")
trap 'rm -f -- "$tmp"' EXIT
cat > "$tmp"
[ "$(wc -c < "$tmp")" -eq "$size" ] || { echo 'incomplete file transfer' >&2; exit 1; }
if [ -n "$expected" ]; then
    actual=$(md5sum < "$tmp")
    [ "${actual%% *}" = "$expected" ] || { echo 'checksum mismatch' >&2; exit 1; }
fi
chmod "$mode" "$tmp"
mv -fT -- "$tmp" "$dest"`

const transferTimeout = 30 * time.Minute

func (s *SSH) installStream(host, dest, mode string, src io.Reader, size int64, sum string, privileged bool) error {
	if !path.IsAbs(dest) || dest == "/" || path.Clean(dest) != dest || strings.ContainsAny(dest, "\x00\r\n") {
		return fmt.Errorf("invalid installation path %q", dest)
	}
	args := []string{dest, path.Dir(dest), mode, fmt.Sprint(size), sum}
	for i, arg := range args {
		args[i] = ShellArg(arg)
	}
	cmd := "sh -c " + ShellArg(installScript) + " sh " + strings.Join(args, " ")
	if err := s.stream(host, cmd, src, io.Discard, privileged); err != nil {
		return fmt.Errorf("install %s on %s: %w", dest, host, err)
	}
	return nil
}

func (s *SSH) stream(host, cmd string, input io.Reader, output io.Writer, privileged bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), transferTimeout)
	defer cancel()
	s = s.ForHost(host)
	if SSHToCmd(s, host) {
		var stderr bytes.Buffer
		c := exec.CommandContext(ctx, "/bin/sh", "-c", cmd)
		c.Stdin, c.Stdout, c.Stderr = input, output, &stderr
		if err := c.Run(); err != nil {
			return fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
		}
		return nil
	}
	if err := s.ValidateTarget(host); err != nil {
		return err
	}
	msg, code, err := runRemote(ctx, s, host, cmd, privileged, input, output)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("exit %d: %s", code, strings.TrimSpace(msg))
	}
	return nil
}
