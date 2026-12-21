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

package cmdutil

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
)

func TestRunCmdWithContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	ec, err := RunCmdWithContext(ctx, false, "bash", "-c", "echo hello && sleep 5")
	if err != nil {
		t.Fatal(err)
	}
	t.Log("cmd success")
	t.Log("stdout:", ec.StdOut())
	t.Log("stderr:", ec.StdErr())
}

func TestExtractConfigArchivePreservesSystemDirectories(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the agent installs component archives on Linux")
	}
	stage := t.TempDir()
	destination := t.TempDir()
	for _, root := range []string{stage, destination} {
		if err := os.Mkdir(filepath.Join(root, "usr"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(destination, "usr"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "usr", "example"), []byte("payload"), 0600); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "config archive.tar.gz")
	build := exec.CommandContext(t.Context(), "tar", "--owner=1001", "--group=1001", "-czf", archive, "-C", stage, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build fixture: %v: %s", err, output)
	}
	before, err := os.Stat(destination)
	if err != nil {
		t.Fatal(err)
	}
	if err := ExtractConfigArchive(t.Context(), false, archive, destination); err != nil {
		t.Fatal(err)
	}
	originalOwner, ok := before.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("fixture directory ownership is unavailable")
	}
	extracted := []string{destination, filepath.Join(destination, "usr"), filepath.Join(destination, "usr", "example")}
	for _, path := range extracted {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatalf("ownership of %s is unavailable", path)
		}
		if stat.Uid != originalOwner.Uid || stat.Gid != originalOwner.Gid {
			t.Errorf("unexpected owner of %s: %d:%d", path, stat.Uid, stat.Gid)
		}
		wantMode := os.FileMode(0755)
		if path == destination {
			wantMode = before.Mode().Perm()
		} else if path == extracted[2] {
			wantMode = 0600
		}
		if info.Mode().Perm() != wantMode {
			t.Errorf("%s: got mode %04o, want %04o", path, info.Mode().Perm(), wantMode)
		}
	}
}
