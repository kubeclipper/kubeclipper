/*
 * Copyright KubeClipper Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package operationv2

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5" //nolint:gosec // Existing package manifests specify MD5 checksums.
	"debug/elf"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	utilversion "k8s.io/apimachinery/pkg/util/version"
	"k8s.io/utils/lru"

	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/downloader"
)

const (
	maxArchiveBytes            = 512 << 20
	maxELFBytes                = 128 << 20
	maxELFInterpreterBytes     = 4096
	containerdPackageCacheSize = 16
)

type containerdELFRequirements struct {
	minimum      *utilversion.Version
	interpreters []string
}

type containerdArchiveKey struct {
	digest  string
	machine elf.Machine
}

var (
	packageVersionPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._+-]{0,127}$`)
	glibcVersionPattern   = regexp.MustCompile(`^\d+\.\d+(\.\d+)?$`)
	elfMachines           = map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64}
	// These requirements were read from the ELF binaries in the published configs.tar.gz
	// archives. The digest, rather than the release version, identifies the build.
	publishedContainerdPackages = map[containerdArchiveKey]containerdELFRequirements{
		{"38cb52121d5af8e950b1ab653ebde384", elf.EM_X86_64}:  {utilversion.MustParseGeneric("2.3.4"), []string{"/lib64/ld-linux-x86-64.so.2"}},
		{"21ee6c80320edeb5442e4b4429a1a084", elf.EM_AARCH64}: {utilversion.MustParseGeneric("2.17"), []string{"/lib/ld-linux-aarch64.so.1"}},
		{"68b605f38d44d4a3b4ad3b7fb462c171", elf.EM_X86_64}:  {utilversion.MustParseGeneric("2.34"), []string{"/lib64/ld-linux-x86-64.so.2"}},
		{"a52b73602796dfdf7d99170a90ba591b", elf.EM_AARCH64}: {utilversion.MustParseGeneric("2.34"), []string{"/lib/ld-linux-aarch64.so.1"}},
	}
	// Keep successful inspections of custom packages bounded and inspect one archive at a time per Agent.
	inspectedContainerdPackages = lru.New(containerdPackageCacheSize)
	containerdInspectionSlot    = make(chan struct{}, 1)
)

func checkContainerdGlibc(ctx context.Context, version *string, offline bool) corev1.PreflightCheck {
	check := corev1.PreflightCheck{Name: "glibc", Status: corev1.PreflightSkipped}
	if version == nil {
		return check
	}
	compatibility, err := containerdRequirements(ctx, *version, offline)
	if err != nil {
		check.Status = corev1.PreflightUnverified
		check.Reason = fmt.Sprintf("could not verify containerd %s package: %v", *version, err)
		return check
	}
	if compatibility.minimum != nil {
		check.Expected = "GLIBC_" + compatibility.minimum.String()
	}
	for _, interpreter := range compatibility.interpreters {
		info, statErr := os.Stat(interpreter)
		if os.IsNotExist(statErr) || (statErr == nil && !info.Mode().IsRegular()) {
			check.Status = corev1.PreflightFailed
			check.Reason = fmt.Sprintf("selected package requires ELF interpreter %s", interpreter)
			return check
		}
		if statErr != nil {
			check.Status = corev1.PreflightUnverified
			check.Reason = fmt.Sprintf("could not verify ELF interpreter %s: %v", interpreter, statErr)
			return check
		}
	}
	if compatibility.minimum == nil {
		return check
	}

	installed, err := nodeGlibcVersion(ctx)
	if err != nil {
		check.Status = corev1.PreflightUnverified
		check.Reason = err.Error()
		return check
	}
	check.Actual = installed.String()
	check.Status = corev1.PreflightPassed
	if !installed.AtLeast(compatibility.minimum) {
		check.Status = corev1.PreflightFailed
		check.Reason = fmt.Sprintf("selected containerd %s package requires %s", *version, check.Expected)
	}
	return check
}

func nodeGlibcVersion(ctx context.Context) (*utilversion.Version, error) {
	output, err := exec.CommandContext(ctx, "getconf", "GNU_LIBC_VERSION").Output()
	if err != nil {
		return nil, fmt.Errorf("could not read glibc version with getconf: %w", err)
	}
	parts := strings.Fields(string(output))
	if len(parts) != 2 || parts[0] != "glibc" || !glibcVersionPattern.MatchString(parts[1]) {
		return nil, fmt.Errorf("getconf did not report a glibc version")
	}
	return utilversion.ParseGeneric(parts[1])
}

func containerdRequirements(ctx context.Context, version string, offline bool) (containerdELFRequirements, error) {
	if !packageVersionPattern.MatchString(version) {
		return containerdELFRequirements{}, fmt.Errorf("invalid containerd package version")
	}
	source, err := downloader.NewInstance(ctx, corev1.CRIContainerd, version, runtime.GOARCH, !offline, true)
	if err != nil {
		return containerdELFRequirements{}, err
	}
	digest, err := source.ConfigArchiveDigest()
	if err != nil {
		return containerdELFRequirements{}, err
	}
	machine, supported := elfMachines[runtime.GOARCH]
	if !supported {
		return containerdELFRequirements{}, fmt.Errorf("unsupported ELF architecture %s", runtime.GOARCH)
	}
	key := containerdArchiveKey{digest, machine}
	if known, ok := publishedContainerdPackages[key]; ok {
		return known, nil
	}

	select {
	case containerdInspectionSlot <- struct{}{}:
		defer func() { <-containerdInspectionSlot }()
	case <-ctx.Done():
		return containerdELFRequirements{}, ctx.Err()
	}
	if cached, ok := inspectedContainerdPackages.Get(key); ok {
		return cached.(containerdELFRequirements), nil //nolint:errcheck // The cache stores only this type.
	}
	archive, err := source.OpenConfigArchive()
	if err != nil {
		return containerdELFRequirements{}, err
	}
	defer archive.Close()
	requirements, err := inspectContainerdArchive(archive, digest, machine)
	if err == nil {
		inspectedContainerdPackages.Add(key, requirements)
	}
	return requirements, err
}

func inspectContainerdArchive(archive io.Reader, digest string, machine elf.Machine) (containerdELFRequirements, error) {
	var result containerdELFRequirements
	checksum := md5.New() //nolint:gosec // Verify the checksum provided by the package manifest.
	compressed := &io.LimitedReader{R: archive, N: maxArchiveBytes + 1}
	gz, err := gzip.NewReader(io.TeeReader(compressed, checksum))
	if err != nil {
		return result, err
	}
	defer gz.Close()
	unpacked := &io.LimitedReader{R: gz, N: maxArchiveBytes + 1}
	files := tar.NewReader(unpacked)
	foundContainerd := false
	for {
		header, err := files.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return result, err
		}
		binary, readErr := readArchiveELF(files, header)
		if readErr != nil {
			return result, fmt.Errorf("read %s: %w", header.Name, readErr)
		}
		if binary == nil {
			continue
		}
		if binary.Machine != machine {
			return result, fmt.Errorf("%s has unexpected ELF architecture %s", header.Name, binary.Machine)
		}
		if err := result.addBinary(binary); err != nil {
			return result, fmt.Errorf("read %s dependencies: %w", header.Name, err)
		}
		foundContainerd = foundContainerd || path.Base(header.Name) == corev1.CRIContainerd
	}
	if _, err := io.Copy(io.Discard, unpacked); err != nil {
		return result, err
	}
	if unpacked.N == 0 || compressed.N == 0 {
		return result, fmt.Errorf("containerd package exceeds %d bytes", maxArchiveBytes)
	}
	if hex.EncodeToString(checksum.Sum(nil)) != digest {
		return result, fmt.Errorf("configs archive does not match its manifest digest")
	}
	if !foundContainerd {
		return result, fmt.Errorf("containerd executable was not found in the package")
	}
	return result, nil
}

func readArchiveELF(file io.Reader, header *tar.Header) (*elf.File, error) {
	if header.Typeflag != tar.TypeReg || header.Size < int64(len(elf.ELFMAG)) {
		return nil, nil
	}
	var magic [len(elf.ELFMAG)]byte
	if _, err := io.ReadFull(file, magic[:]); err != nil {
		return nil, err
	}
	if string(magic[:]) != elf.ELFMAG {
		return nil, nil
	}
	if header.Size > maxELFBytes {
		return nil, fmt.Errorf("file exceeds the ELF inspection limit of %d bytes", maxELFBytes)
	}
	data := make([]byte, header.Size)
	copy(data, magic[:])
	if _, err := io.ReadFull(file, data[len(magic):]); err != nil {
		return nil, err
	}
	return elf.NewFile(bytes.NewReader(data))
}

func elfInterpreter(binary *elf.File) (string, error) {
	for _, prog := range binary.Progs {
		if prog.Type != elf.PT_INTERP {
			continue
		}
		contents, err := io.ReadAll(io.LimitReader(prog.Open(), maxELFInterpreterBytes))
		if err != nil {
			return "", err
		}
		interpreter := strings.TrimRight(string(contents), "\x00")
		if !filepath.IsAbs(interpreter) || len(contents) == maxELFInterpreterBytes {
			return "", fmt.Errorf("invalid ELF interpreter")
		}
		return interpreter, nil
	}
	return "", nil
}

func (r *containerdELFRequirements) addBinary(binary *elf.File) error {
	interpreter, err := elfInterpreter(binary)
	if err != nil {
		return err
	}
	if interpreter != "" && !slices.Contains(r.interpreters, interpreter) {
		r.interpreters = append(r.interpreters, interpreter)
	}
	if binary.SectionByType(elf.SHT_GNU_VERNEED) == nil {
		return nil
	}
	dependencies, err := binary.DynamicVersionNeeds()
	if err != nil {
		return err
	}
	for _, library := range dependencies {
		for _, symbol := range library.Needs {
			version, glibc := strings.CutPrefix(symbol.Dep, "GLIBC_")
			if !glibc {
				continue
			}
			if !glibcVersionPattern.MatchString(version) {
				return fmt.Errorf("unsupported glibc requirement %s", symbol.Dep)
			}
			required, err := utilversion.ParseGeneric(version)
			if err != nil {
				return err
			}
			if r.minimum == nil || r.minimum.LessThan(required) {
				r.minimum = required
			}
		}
	}
	return nil
}
