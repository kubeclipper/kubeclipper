// Copyright 2026 KubeClipper Authors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"debug/buildinfo"
	"debug/elf"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/packageimage"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
)

const (
	modulePath  = "github.com/kubeclipper/kubeclipper"
	maxCLI      = 256 << 20
	cliFileMode = 0700
)

var architectures = [...]string{"amd64", "arm64"}

func (p *proof) extractApprovedCLI(m *releasemanifest.Manifest, output string, opts []remote.Option) error {
	if err := p.checkBuildEnvironment(); err != nil {
		return err
	}
	if err := p.checkTags(m, p.Registry, true, opts); err != nil {
		return err
	}
	return p.extractCLI(m, output, opts)
}

func (p *proof) extractCLI(m *releasemanifest.Manifest, output string, opts []remote.Option) error {
	if output == "" {
		return fmt.Errorf("CLI output directory is required")
	}
	if _, err := os.Lstat(output); !os.IsNotExist(err) {
		return fmt.Errorf("CLI output path must not exist")
	}
	dir, err := os.MkdirTemp(filepath.Dir(output), ".qualified-cli-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	got, err := p.coreCLI(m, dir, opts)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(got, p.CLI) {
		return fmt.Errorf("extracted CLI bytes differ from qualification")
	}
	return os.Rename(dir, output)
}

func (p *proof) coreCLI(m *releasemanifest.Manifest, output string, opts []remote.Option) (map[string]string, error) {
	core := m.BootstrapArtifact(coreName)
	entry := p.Artifacts[core.Target]
	repo, err := name.NewRepository(p.Registry+"/package-kubeclipper", name.StrictValidation)
	if err != nil {
		return nil, err
	}
	root, err := remote.Get(repo.Digest(entry.Root), opts...)
	if err != nil {
		return nil, err
	}
	if checkErr := checkCoreIndex(root); checkErr != nil {
		return nil, checkErr
	}
	if output == "" {
		output, err = os.MkdirTemp("", "kc-qualification-cli-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(output)
	}
	hashes := make(map[string]string, len(architectures))
	for _, arch := range architectures {
		platform := "linux/" + arch
		img, digest, err := platformImage(root, repo, platform, opts)
		if err != nil {
			return nil, err
		}
		if digest != entry.Platforms[platform].Digest {
			return nil, fmt.Errorf("unexpected core child digest for %s", arch)
		}
		path := filepath.Join(output, "kcctl-linux-"+arch)
		hashes[arch], err = p.extractChild(img, arch, path)
		if err != nil {
			return nil, fmt.Errorf("extract CLI for %s: %w", arch, err)
		}
	}
	return hashes, nil
}

func checkCoreIndex(root *remote.Descriptor) error {
	var index v1.IndexManifest
	if err := json.Unmarshal(root.Manifest, &index); err != nil {
		return err
	}
	if root.MediaType != types.OCIImageIndex || index.MediaType != types.OCIImageIndex ||
		index.SchemaVersion != 2 || len(index.Manifests) != len(architectures) {
		return fmt.Errorf("expected a two-platform OCI core index")
	}
	for i := range index.Manifests {
		desc := &index.Manifests[i]
		if desc.Platform == nil || desc.Platform.Variant != "" || desc.MediaType != types.OCIManifestSchema1 {
			return fmt.Errorf("unexpected core child descriptor")
		}
	}
	return nil
}

func (p *proof) corePayload(img v1.Image, arch string) (packageimage.Layer, string, error) {
	pkg, err := packageimage.Read(img)
	if err != nil {
		return packageimage.Layer{}, "", err
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		return packageimage.Layer{}, "", err
	}
	if !p.matchesCore(&pkg, arch, cfg.Config.Labels["org.opencontainers.image.source"]) {
		return packageimage.Layer{}, "", fmt.Errorf("unexpected core package identity or provenance")
	}
	if len(pkg.Contents) != 3 || len(pkg.Layers) != 3 {
		return packageimage.Layer{}, "", fmt.Errorf("expected three local core binaries")
	}
	var cliDigest string
	for i := range pkg.Contents {
		f := &pkg.Contents[i]
		if f.Name != f.File || (f.Name != "kcctl" && f.Name != "kubeclipper-server" && f.Name != "kubeclipper-agent") {
			return packageimage.Layer{}, "", fmt.Errorf("unexpected core package content %q", f.Name)
		}
		if f.Name == "kcctl" {
			cliDigest = f.Digest
		}
	}
	return pkg.Layers["kcctl"], cliDigest, nil
}

func (p *proof) matchesCore(pkg *packageimage.Package, arch, source string) bool {
	return pkg.Kind == bootstrapKind && pkg.Name == coreName && pkg.Version == p.Version &&
		pkg.Platform.Arch == arch && pkg.SourceRevision == p.Revision && pkg.ContentProfile == apis.ContentProfileBinary &&
		source == p.SourceURL
}

func (p *proof) extractChild(img v1.Image, arch, path string) (string, error) {
	layer, cliDigest, err := p.corePayload(img, arch)
	if err != nil {
		return "", err
	}
	blob, err := img.LayerByDigest(layer.Digest)
	if err != nil {
		return "", err
	}
	input, err := blob.Compressed()
	if err != nil {
		return "", err
	}
	defer input.Close()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, cliFileMode)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	extractErr := layer.Extract(input, "kcctl", io.MultiWriter(file, hash), maxCLI)
	closeErr := file.Close()
	if extractErr != nil {
		return "", extractErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	digest := fmt.Sprintf("%x", hash.Sum(nil))
	if "sha256:"+digest != cliDigest {
		return "", fmt.Errorf("CLI payload digest does not match package contents")
	}
	return digest, p.verifyBinary(path, arch)
}

func (p *proof) verifyBinary(path, arch string) error {
	file, err := elf.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	expected := map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64}
	if file.Machine != expected[arch] || file.Class != elf.ELFCLASS64 || file.Data != elf.ELFDATA2LSB {
		return fmt.Errorf("unexpected kcctl ELF architecture")
	}
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		return err
	}
	if info.Path != modulePath+"/cmd/kcctl" || info.Main.Path != modulePath {
		return fmt.Errorf("unexpected kcctl Go main package")
	}
	settings := make(map[string]string, len(info.Settings))
	for _, setting := range info.Settings {
		if _, duplicate := settings[setting.Key]; duplicate {
			return fmt.Errorf("duplicate build setting %s", setting.Key)
		}
		settings[setting.Key] = setting.Value
	}
	return p.verifyBuildSettings(settings, arch)
}

func (p *proof) verifyBuildSettings(settings map[string]string, arch string) error {
	required := map[string]string{"GOOS": "linux", "GOARCH": arch, "vcs": "git", "vcs.modified": "false", "vcs.revision": p.Revision}
	for key, want := range required {
		if settings[key] != want {
			return fmt.Errorf("unexpected Go build setting %s", key)
		}
	}
	assignments := make(map[string]string)
	args := strings.Fields(settings["-ldflags"])
	for i := 0; i < len(args); i++ {
		if args[i] != "-X" {
			// The core package compiler supplies only -X pairs.
			return fmt.Errorf("unexpected core linker flag %s", args[i])
		}
		i++
		if i == len(args) {
			return fmt.Errorf("missing linker assignment")
		}
		key, value, ok := strings.Cut(strings.Trim(args[i], "'"), "=")
		_, duplicate := assignments[key]
		if !ok || duplicate || strings.HasSuffix(key, ".candidateCoreRef") {
			return fmt.Errorf("invalid or duplicate linker assignment %s", key)
		}
		assignments[key] = value
	}
	expected := map[string]string{
		modulePath + "/pkg/delivery/source.GlobalPackageRegistry": p.Registry,
		modulePath + "/pkg/delivery/source.GlobalReleaseBaseURL":  p.GlobalURL,
		modulePath + "/pkg/delivery/source.CNReleaseBaseURL":      p.CNURL,
	}
	for _, versionPackage := range []string{"k8s.io/component-base/version", "k8s.io/client-go/pkg/version"} {
		expected[versionPackage+".gitCommit"] = p.Revision
		expected[versionPackage+".gitTreeState"] = "clean"
		expected[versionPackage+".gitVersion"] = p.Version
	}
	for key, want := range expected {
		if assignments[key] != want {
			return fmt.Errorf("unexpected linker assignment %s", key)
		}
	}
	return nil
}

func (p *proof) verifyFiles(dir string) error {
	for _, arch := range architectures {
		path := filepath.Join(dir, "kcctl-linux-"+arch)
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		hasher := sha256.New()
		size, err := io.Copy(hasher, io.LimitReader(file, maxCLI+1))
		closeErr := file.Close()
		if err != nil || closeErr != nil || size > maxCLI || fmt.Sprintf("%x", hasher.Sum(nil)) != p.CLI[arch] {
			return fmt.Errorf("%s does not match qualified kcctl SHA-256", path)
		}
	}
	return nil
}

// The existing restore verifier checks the graph. Also bind the roots it tests
// to the proof, including when a tag changed and changed back during export.
func (p *proof) checkBundle(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer z.Close()
	t := tar.NewReader(z)
	for {
		h, err := t.Next()
		if err != nil {
			return fmt.Errorf("read bundle index: %w", err)
		}
		if h.Name == "index.json" {
			if h.Typeflag != tar.TypeReg || h.Size > 1<<20 {
				return fmt.Errorf("invalid bundle index entry")
			}
			var index v1.IndexManifest
			if err := json.NewDecoder(t).Decode(&index); err != nil {
				return err
			}
			return p.checkBundleIndex(index)
		}
	}
}

func (p *proof) checkBundleIndex(index v1.IndexManifest) error {
	seen := make(map[string]bool)
	for i := range index.Manifests {
		descriptor := &index.Manifests[i]
		target := descriptor.Annotations["org.opencontainers.image.ref.name"]
		entry, ok := p.Artifacts[target]
		if !ok || seen[target] || entry.Root != descriptor.Digest.String() {
			return fmt.Errorf("bundle root differs from qualification for %s", target)
		}
		seen[target] = true
	}
	if len(seen) != len(p.Artifacts) {
		return fmt.Errorf("bundle is missing qualified artifacts")
	}
	return nil
}
