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
	"context"
	"crypto/md5" // #nosec G501 -- Legacy transfer protocol only, package integrity uses SHA-256.
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kubeclipper/kubeclipper/pkg/cli/config"
	"github.com/kubeclipper/kubeclipper/pkg/utils/httputil"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

var packageClient = &http.Client{Timeout: 2 * time.Hour}

func PackageName(location string) string {
	if u, ok := httputil.IsURL(location); ok {
		return path.Base(u.Path)
	}
	return filepath.Base(location)
}

func readChecksum(r io.Reader) (string, error) {
	const checksumLimit = 4096
	b, err := io.ReadAll(io.LimitReader(r, checksumLimit+1))
	if err != nil {
		return "", err
	}
	parts := strings.Fields(string(b))
	if len(b) > checksumLimit || len(parts) == 0 || len(parts[0]) != sha256.Size*2 {
		return "", fmt.Errorf("invalid SHA256 file")
	}
	if _, err := hex.DecodeString(parts[0]); err != nil {
		return "", err
	}
	return strings.ToLower(parts[0]), nil
}

func getPackageURL(location string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, location, http.NoBody)
	if err != nil {
		return nil, err
	}
	return packageClient.Do(req)
}

func packageChecksum(location string) (string, error) {
	if u, ok := httputil.IsURL(location); ok {
		u.Path += ".sha256"
		resp, err := getPackageURL(u.String())
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return "", nil
		}
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("fetch SHA256: %s", resp.Status)
		}
		return readChecksum(resp.Body)
	}
	f, err := os.Open(location + ".sha256")
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	return readChecksum(f)
}

func verifyDigest(file, expected string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != expected {
		return fmt.Errorf("SHA256 mismatch for %s", filepath.Base(file))
	}
	return nil
}

// A URL may change in place (master). Reuse only content whose published
// digest still matches. Incomplete downloads never become cache entries.
func fetchPackage(location, dir, name, expected string) (string, error) {
	key := sha256.Sum256([]byte(location + "\n" + expected))
	dir = filepath.Join(dir, "kc-source", fmt.Sprintf("%x", key))
	const cacheDirMode = 0700
	if err := os.MkdirAll(dir, cacheDirMode); err != nil {
		return "", err
	}
	target := filepath.Join(dir, name)
	if expected != "" && verifyDigest(target, expected) == nil {
		return target, nil
	}
	resp, err := getPackageURL(location)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download %s: %s", name, resp.Status)
	}
	tmp, err := os.CreateTemp(dir, ".part-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), resp.Body)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "", fmt.Errorf("empty download for %s", name)
	}
	if expected != "" && hex.EncodeToString(h.Sum(nil)) != expected {
		return "", fmt.Errorf("SHA256 mismatch for %s", name)
	}
	return target, os.Rename(tmp.Name(), target)
}

func downloadLegacyPackageFile(location, tempDir string) (localPath, transferDigest string, downloadErr error) {
	name := PackageName(location)
	if !SafePackagePath(name) || name == "/" {
		return "", "", fmt.Errorf("invalid package filename %q", name)
	}
	var expected string
	var err error
	_, remote := httputil.IsURL(location)
	if strings.HasSuffix(name, ".tar.gz") && (!remote || strings.HasPrefix(name, "kc-")) {
		expected, err = packageChecksum(location)
		if err != nil {
			return "", "", err
		}
	}
	if remote {
		location, err = fetchPackage(location, tempDir, name, expected)
	} else if expected != "" {
		err = verifyDigest(location, expected)
	}
	if err != nil {
		return "", "", err
	}
	// MD5 is retained solely for the existing remote transfer protocol.
	f, err := os.Open(location)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	h := md5.New() // #nosec G401 -- Match the remote transfer protocol, never authenticate a package.
	if _, err := io.Copy(h, f); err != nil {
		return "", "", err
	}
	return location, hex.EncodeToString(h.Sum(nil)), nil
}

// Use the same release matrix for package checks and implicit CLI defaults.
var supportedVersions = map[string][]string{
	"k8s":        {"v1.38.0", "v1.37.4", "v1.36.8"},
	"containerd": {"2.3.8"},
	"calico":     {"v3.33.1"},
}

// DefaultVersion selects the first supported version present in the node's metadata.
func DefaultVersion(component string, available []string) string {
	if component == "docker" && len(available) > 0 {
		return available[0]
	}
	for _, v := range supportedVersions[component] {
		if slices.Contains(available, v) {
			return v
		}
	}
	return ""
}

// ValidateRelease compares the package with the supported fresh-install matrix.
// The architecture is that of the target host, which can differ from kcctl.
func ValidateRelease(data, machine string) error {
	var release map[string]string
	if err := json.Unmarshal([]byte(data), &release); err != nil {
		return fmt.Errorf("invalid KC release.json: %w", err)
	}
	switch machine {
	case "x86_64":
		machine = "amd64"
	case "aarch64":
		machine = "arm64"
	}
	if machine != "amd64" && machine != "arm64" || release["arch"] != machine {
		return fmt.Errorf("package architecture %q does not match target %q", release["arch"], machine)
	}
	switch release["kc"] {
	case "v1.8.0", "master":
	default:
		return fmt.Errorf("unsupported KC release %q", release["kc"])
	}
	if !slices.Contains(supportedVersions["k8s"], release["kubernetes"]) {
		return fmt.Errorf("unsupported Kubernetes release %q", release["kubernetes"])
	}
	for name, want := range map[string]string{
		"containerd": supportedVersions["containerd"][0], "calico": supportedVersions["calico"][0],
		"etcd": "3.6.18", "caddy": "2.11.9", "registry": "3.1.4",
	} {
		if release[name] != want {
			return fmt.Errorf("package %s version %q, expected %s", name, release[name], want)
		}
	}
	return nil
}

// VerifyPackageEntry checks a selected file when only part of the archive was extracted.
func VerifyPackageEntry(dir, sums, name string) error {
	for line := range strings.SplitSeq(sums, "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[1] == name {
			return verifyDigest(filepath.Join(dir, name), f[0])
		}
	}
	return fmt.Errorf("missing SHA256 for %s", name)
}

// VerifyNodePackage checks all extracted files and requires a checksum for
// every file used by this node. Join extracts only the agent and manifests.
func VerifyNodePackage(ss *sshutils.SSH, host, dir string, server, partial bool) error {
	root := filepath.Join(dir, "kc")
	machine, err := sshutils.SSHCmd(ss, host, "uname -m")
	if err != nil {
		return err
	}
	release, err := sshutils.SSHCmdWithSudo(ss, host, "cat "+root+"/release.json")
	if err != nil {
		return fmt.Errorf("missing KC release.json, use a v1.8 total package: %w", err)
	}
	if err := ValidateRelease(release.Stdout, strings.TrimSpace(machine.Stdout)); err != nil {
		return err
	}
	required := []string{"release.json"}
	for _, binary := range config.NodeBinaries(server) {
		required = append(required, "bin/"+binary)
	}
	if server {
		required = append(required, "kc-console/index.html", "resource/metadata.json")
	}
	check := "sha256sum --strict -c --quiet "
	if partial {
		check += "--ignore-missing "
	}
	// fillCmd splits on && even inside quotes. Run one fail-fast shell under sudo.
	cmds := []string{"set -e", "cd " + root, check + "SHA256SUMS"}
	for _, file := range required {
		cmds = append(cmds, "test -s "+file, "cut -c67- SHA256SUMS | grep -Fxq -- "+file)
	}
	return sshutils.DefaultWalk(sshutils.SSHCmdWithSudo(ss, host, sshutils.WrapSh(strings.Join(cmds, "\n"))))
}

func InstallNodeBinaries(ss *sshutils.SSH, host, dir string, server bool) error {
	files := config.NodeBinaries(server)
	for i, name := range files {
		files[i] = filepath.Join(dir, "kc", "bin", name)
	}
	cmd := "mkdir -p /usr/lib/systemd/system /usr/local/bin && install -m 0755 -t /usr/local/bin/ " + strings.Join(files, " ")
	return sshutils.DefaultWalk(sshutils.SSHCmdWithSudo(ss, host, cmd))
}
