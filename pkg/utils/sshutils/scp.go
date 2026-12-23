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
	"io"
	"os"
	"path/filepath"

	"github.com/vbauerster/mpb/v8"
)

// Compatibility wrappers for the original transfer API. The target directory
// now owns the staging file, including when a legacy tempDir is supplied.
func (s *SSH) CopyForMD5V2(host, src, dest, sum string) (bool, error) {
	if sum == "" {
		var err error
		sum, err = MD5FromLocal(src)
		if err != nil {
			return false, err
		}
	}
	err := s.CopyVerified(nil, host, src, dest, sum)
	return err == nil, err
}
func (s *SSH) CopyForMD5V2WithTempDir(host, src, dest, sum, _ string) (bool, error) {
	return s.CopyForMD5V2(host, src, dest, sum)
}
func (s *SSH) CopySudo(host, src, dest string) error { return s.CopyVerified(nil, host, src, dest, "") }
func (s *SSH) CopySudoWithTempDir(host, src, dest, _ string) error {
	return s.CopySudo(host, src, dest)
}
func (s *SSH) CopySudoWithBar(bar *mpb.Bar, host, src, dest string) error {
	return s.CopyVerified(bar, host, src, dest, "")
}
func (s *SSH) CopySudoWithBarWithTempDir(bar *mpb.Bar, host, src, dest, _ string) error {
	return s.CopyVerified(bar, host, src, dest, "")
}
func (s *SSH) Copy(host, src, dest string) error { return s.CopyWithBar(nil, host, src, dest) }
func (s *SSH) CopyWithBar(bar *mpb.Bar, host, src, dest string) error {
	return s.copyFile(bar, host, src, dest, "", false)
}

// CopyVerified checks the optional transfer checksum before replacing dest.
func (s *SSH) CopyVerified(bar *mpb.Bar, host, src, dest, sum string) error {
	return s.copyFile(bar, host, src, dest, sum, true)
}

func (s *SSH) copyFile(bar *mpb.Bar, host, src, dest, sum string, privileged bool) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("source is not a regular file: %s", src)
	}
	var reader io.Reader = f
	if bar != nil {
		bar.SetTotal(info.Size(), false)
		reader = bar.ProxyReader(struct{ io.Reader }{f})
	}
	return s.installStream(host, dest, "0600", reader, info.Size(), sum, privileged)
}

// DownloadSudo streams protected files out of the remote process without
// moving a local path on the remote machine or logging file contents.
func (s *SSH) DownloadSudo(host, dest, src string) error {
	const privateDirMode = 0700
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, privateDirMode); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".kc-download-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = s.stream(host, "cat -- "+ShellArg(src), nil, f, true)
	closeErr := f.Close()
	if err != nil {
		return fmt.Errorf("download %s from %s: %w", src, host, err)
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), dest)
}
