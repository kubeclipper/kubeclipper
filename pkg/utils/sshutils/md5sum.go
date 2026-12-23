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
	"strings"
)

func MD5FromLocal(localPath string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), transferTimeout)
	defer cancel()
	output, err := exec.CommandContext(ctx, "md5sum", "--", localPath).Output()
	if err != nil {
		return "", fmt.Errorf("checksum %s: %w", localPath, err)
	}
	return checksum(string(output))
}

func (ss *SSH) MD5FromRemote(host, remoteFilePath string) (string, error) {
	result, err := SSHCmdWithSudo(ss, host, "md5sum -- "+ShellArg(remoteFilePath))
	if err != nil {
		return "", err
	}
	return checksum(result.Stdout)
}

func checksum(output string) (string, error) {
	fields := strings.Fields(output)
	if len(fields) == 0 {
		return "", fmt.Errorf("empty md5sum output")
	}
	return strings.TrimPrefix(fields[0], "\\"), nil
}

func (ss *SSH) ValidateMd5sumLocalWithRemote(host, localFile, remoteFile string) (bool, error) {
	localMD5, err := MD5FromLocal(localFile)
	if err != nil {
		return false, err
	}
	remoteMD5, err := ss.MD5FromRemote(host, remoteFile)
	if err != nil {
		return false, err
	}
	return localMD5 == remoteMD5, nil
}
