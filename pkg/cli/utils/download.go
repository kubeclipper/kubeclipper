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
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/vbauerster/mpb/v8"
	"github.com/vbauerster/mpb/v8/decor"

	"github.com/kubeclipper/kubeclipper/pkg/utils/httputil"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

const defaultTempDir = "/tmp"

const (
	progressWidth  = 60
	stagingDirPerm = 0700
	stagedFilePerm = 0600
)

// SendPackageV2 transfers a package without terminal progress bars.
func SendPackageV2(ssh *sshutils.SSH, location string, hosts []string, dstDir string, before, after *string) error {
	return SendPackageV2WithTempDir(ssh, location, hosts, dstDir, before, after, defaultTempDir)
}

func SendPackageV2WithTempDir(ssh *sshutils.SSH, location string, hosts []string, dstDir string, before, after *string,
	tempDir string) error {
	return sendPackage(ssh, location, hosts, dstDir, before, after, tempDir, nil)
}

func SendPackage(ssh *sshutils.SSH, location string, hosts []string, dstDir string, before, after *string) error {
	return SendPackageWithTempDir(ssh, location, hosts, dstDir, before, after, defaultTempDir)
}

func SendPackageWithTempDir(ssh *sshutils.SSH, location string, hosts []string, dstDir string, before, after *string,
	tempDir string) error {
	progress := mpb.New(mpb.WithWidth(progressWidth))
	defer progress.Wait()
	return sendPackage(ssh, location, hosts, dstDir, before, after, tempDir, progress)
}

func sendPackage(ssh *sshutils.SSH, location string, hosts []string, dstDir string, before, after *string,
	tempDir string, progress *mpb.Progress) error {
	for _, host := range hosts {
		if err := ssh.ValidateTarget(host); err != nil {
			return err
		}
	}
	source, sum, err := downloadFile(location, tempDir)
	if err != nil {
		return fmt.Errorf("prepare package: %w", err)
	}
	staged, cleanup, err := stagePackage(source, tempDir)
	if err != nil {
		return fmt.Errorf("stage package: %w", err)
	}
	defer cleanup()
	dest := path.Join(dstDir, path.Base(staged))
	return sshutils.RunOnHosts("send "+dest, hosts, func(host string) error {
		if before != nil {
			if _, err := sshutils.SSHCmdWithSudo(ssh, host, "mkdir -p -- "+sshutils.ShellArg(dstDir)); err != nil {
				return err
			}
			if _, err := sshutils.SSHCmdWithSudo(ssh, host, *before); err != nil {
				return fmt.Errorf("before copy: %w", err)
			}
		}
		if err := copyVerified(ssh, host, staged, dest, sum, progress); err != nil {
			return err
		}
		if after != nil {
			if _, err := sshutils.SSHCmdWithSudo(ssh, host, *after); err != nil {
				return fmt.Errorf("after copy: %w", err)
			}
		}
		return nil
	})
}

// Verify a sibling file before replacing the existing package. A failed
// transfer must leave the previous file available to other commands.
func copyVerified(ssh *sshutils.SSH, host, src, dest, sum string, progress *mpb.Progress) error {
	// One SSH round trip covers both the existence and checksum checks.
	file := sshutils.ShellArg(dest)
	result, err := sshutils.SSHCmdWithSudo(ssh, host, "if test ! -L "+file+" && test -f "+file+"; then md5sum < "+file+"; fi")
	if err != nil {
		return err
	}
	if fields := strings.Fields(result.Stdout); len(fields) > 0 && fields[0] == sum {
		return nil
	}
	var bar *mpb.Bar
	if progress != nil {
		bar = progress.AddBar(0, mpb.PrependDecorators(decor.Name(host+" "), decor.Percentage()))
		defer func() {
			if bar.IsRunning() {
				bar.Abort(true)
			}
		}()
	}
	if err := ssh.CopyVerified(bar, host, src, dest, sum); err != nil {
		return err
	}
	if bar != nil && bar.IsRunning() {
		bar.SetTotal(-1, true)
	}
	return nil
}

func downloadFile(location, tempDir string) (filePATH, md5 string, err error) {
	if _, ok := httputil.IsURL(location); ok {
		sourceDir := filepath.Join(tempDir, "kc-source")
		absPATH := filepath.Join(sourceDir, path.Base(location))
		exist, err := sshutils.IsFileExist(absPATH)
		if err != nil {
			return "", "", err
		}
		if !exist {
			// generator download cmd
			dwnCmd := downloadCmd(location)
			// os exec download command
			dirArg := sshutils.ShellArg(sourceDir)
			if downloadErr := sshutils.Cmd("/bin/sh", "-c", "mkdir -p -- "+dirArg+" && cd "+dirArg+" && "+dwnCmd); downloadErr != nil {
				return "", "", downloadErr
			}
		}
		location = absPATH
	}
	// file md5
	md5, err = sshutils.MD5FromLocal(location)
	return location, md5, err
}

// downloadCmd build cmd from url.
func downloadCmd(url string) string {
	// only http
	u, isHTTP := httputil.IsURL(url)
	var c = ""
	if isHTTP {
		param := ""
		if u.Scheme == "https" {
			param = "--no-check-certificate"
		}
		c = fmt.Sprintf(" wget -c %s %s", param, sshutils.ShellArg(url))
	}
	return c
}

// Keep staging isolated from the remote extraction directory.
func stagePackage(location, tempDir string) (stagedPath string, cleanup func(), err error) {
	sourceDir := filepath.Join(tempDir, "kc-source")
	if mkdirErr := os.MkdirAll(sourceDir, stagingDirPerm); mkdirErr != nil {
		return "", func() {}, mkdirErr
	}
	dir, err := os.MkdirTemp(sourceDir, "stage-")
	if err != nil {
		return "", func() {}, err
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	staged := filepath.Join(dir, path.Base(location))

	if linkErr := os.Link(location, staged); linkErr == nil {
		return staged, cleanup, nil
	}

	src, err := os.Open(location)
	if err != nil {
		cleanup()
		return "", func() {}, err
	}
	defer src.Close()
	dst, err := os.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, stagedFilePerm)
	if err != nil {
		cleanup()
		return "", func() {}, err
	}
	if _, err = io.Copy(dst, src); err != nil {
		_ = dst.Close()
		cleanup()
		return "", func() {}, err
	}
	if err = dst.Close(); err != nil {
		cleanup()
		return "", func() {}, err
	}
	return staged, cleanup, nil
}

func SendPackageLocal(location string, dstDir string, after *string) error {
	return SendPackageLocalWithTempDir(location, dstDir, after, defaultTempDir)
}

// SendPackageLocalWithTempDir copies a package locally using tempDir for local staging.
func SendPackageLocalWithTempDir(location, dstDir string, after *string, tempDir string) error {
	return SendPackageV2WithTempDir(sshutils.NewSSH(), location, []string{"localhost"}, dstDir, nil, after, tempDir)
}
