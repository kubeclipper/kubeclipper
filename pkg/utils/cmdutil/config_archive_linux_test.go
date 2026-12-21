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
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExtractConfigArchivePreservesSystemDirectories(t *testing.T) {
	stage, destination := t.TempDir(), t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(stage, "usr"), 0700))
	hostDir := filepath.Join(destination, "usr")
	require.NoError(t, os.Mkdir(hostDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(stage, "usr", "example"), []byte("payload"), 0600))

	archive := filepath.Join(t.TempDir(), "config archive.tar.gz")
	build := exec.CommandContext(t.Context(), "tar", "--owner=1001", "--group=1001", "-czf", archive, "-C", stage, ".")
	output, err := build.CombinedOutput()
	require.NoError(t, err, "%s", output)

	before, err := os.Stat(destination)
	require.NoError(t, err)
	owner, ok := before.Sys().(*syscall.Stat_t)
	require.True(t, ok, "fixture directory ownership is unavailable")
	require.NoError(t, ExtractConfigArchive(t.Context(), false, archive, destination))

	for path, mode := range map[string]os.FileMode{
		destination:                       before.Mode().Perm(),
		hostDir:                           0755,
		filepath.Join(hostDir, "example"): 0600,
	} {
		info, err := os.Stat(path)
		require.NoError(t, err)
		stat, ok := info.Sys().(*syscall.Stat_t)
		require.True(t, ok, "ownership of %s is unavailable", path)
		require.Equal(t, owner.Uid, stat.Uid, "%s", path)
		require.Equal(t, owner.Gid, stat.Gid, "%s", path)
		require.Equal(t, mode, info.Mode().Perm(), "%s", path)
	}
}
