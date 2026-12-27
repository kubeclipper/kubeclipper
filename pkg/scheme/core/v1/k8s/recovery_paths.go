package k8s

import (
	"crypto/md5" //nolint:gosec // Existing metadata defines the checksum length in this format.
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	cliutils "github.com/kubeclipper/kubeclipper/pkg/cli/utils"
)

type recoveryPath struct {
	path      string
	info      fs.FileInfo
	ancestors []fs.FileInfo
}

type recoveryLayout struct {
	manifests, etcd, restore, savedManifests, savedEtcd, snapshot recoveryPath
}

func (r *Recovery) recoveryLayout() (*recoveryLayout, error) {
	layout := &recoveryLayout{}
	if strings.ContainsAny(r.BackupFileName, "\x00\n\r") {
		return nil, fmt.Errorf("invalid characters in recovery backup name")
	}
	for part := range strings.SplitSeq(r.BackupFileName, "/") {
		if part == "" || part == "." || part == ".." {
			return nil, fmt.Errorf("invalid recovery backup name %q", r.BackupFileName)
		}
	}
	for _, item := range []struct {
		raw      string
		target   *recoveryPath
		required bool
	}{
		{r.ManifestsYaml, &layout.manifests, true},
		{r.EtcdDataDir, &layout.etcd, true},
		{r.RestoreDir, &layout.restore, false},
		{r.TmpStaticYaml, &layout.savedManifests, false},
		{r.TmpEtcdDataDir, &layout.savedEtcd, false},
	} {
		if err := cliutils.ValidateRemoveDir("recovery", item.raw); err != nil {
			return nil, err
		}
		path, err := inspectRecoveryPath(item.raw, true, item.required)
		if err != nil {
			return nil, err
		}
		*item.target = path
	}
	snapshot, err := inspectRecoveryPath(filepath.Join(layout.restore.path, filepath.Base(r.BackupFileName)), false, false)
	if err != nil {
		return nil, err
	}
	layout.snapshot = snapshot
	if err := layout.checkOverlap(); err != nil {
		return nil, err
	}
	for _, live := range []recoveryPath{layout.manifests, layout.etcd} {
		if err := checkRecoveryMounts(live.path); err != nil {
			return nil, err
		}
	}
	return layout, nil
}

func (l *recoveryLayout) checkOverlap() error {
	paths := []recoveryPath{l.manifests, l.etcd, l.savedManifests, l.savedEtcd, l.snapshot}
	for i, path := range paths {
		for _, other := range paths[:i] {
			if err := rejectRecoveryOverlap(path, other); err != nil {
				return err
			}
		}
	}
	for _, live := range []recoveryPath{l.manifests, l.etcd} {
		if err := rejectRecoveryOverlap(live, l.restore); err != nil {
			return err
		}
	}
	for _, saved := range []recoveryPath{l.savedManifests, l.savedEtcd} {
		if recoveryContains(saved, l.restore) {
			return fmt.Errorf("recovery backup directory %s contains restore directory %s", saved.path, l.restore.path)
		}
	}
	return nil
}

func (l *recoveryLayout) checkSource(root, name string) error {
	sourceRoot, err := inspectRecoveryPath(root, true, true)
	if err != nil {
		return fmt.Errorf("backup source: %w", err)
	}
	source, err := inspectRecoveryPath(filepath.Join(sourceRoot.path, name), false, true)
	if err != nil {
		return fmt.Errorf("backup source: %w", err)
	}
	for _, other := range []recoveryPath{l.manifests, l.etcd, l.restore, l.savedManifests, l.savedEtcd} {
		if err := rejectRecoveryOverlap(source, other); err != nil {
			return err
		}
	}
	return rejectRecoveryOverlap(source, l.snapshot)
}

func rejectRecoveryOverlap(a, b recoveryPath) error {
	if recoveryContains(a, b) || recoveryContains(b, a) {
		return fmt.Errorf("overlapping recovery paths %s and %s", a.path, b.path)
	}
	return nil
}

func recoveryContains(parent, child recoveryPath) bool {
	if parent.path == child.path || strings.HasPrefix(child.path, parent.path+string(filepath.Separator)) {
		return true
	}
	if parent.info == nil {
		return false
	}
	if child.info != nil && os.SameFile(parent.info, child.info) {
		return true
	}
	for _, ancestor := range child.ancestors {
		if os.SameFile(parent.info, ancestor) {
			return true
		}
	}
	return false
}

// Inspect every component before normalizing a path used for recovery.
// A component that has yet to be created cannot hide an existing symlink.
func inspectRecoveryPath(raw string, directory, required bool) (recoveryPath, error) {
	var result recoveryPath
	if !filepath.IsAbs(raw) || filepath.Clean(raw) == string(filepath.Separator) {
		return result, fmt.Errorf("recovery path must be absolute and below the root: %q", raw)
	}
	parts := strings.Split(raw, string(filepath.Separator))
	if slices.Contains(parts, "..") {
		return result, fmt.Errorf("recovery path contains '..': %q", raw)
	}
	result.path = filepath.Clean(raw)
	parts = strings.Split(strings.TrimPrefix(result.path, string(filepath.Separator)), string(filepath.Separator))
	prefix := string(filepath.Separator)
	for i, part := range parts {
		prefix = filepath.Join(prefix, part)
		info, err := os.Lstat(prefix)
		if err != nil {
			if !required && errors.Is(err, fs.ErrNotExist) {
				return result, nil
			}
			return result, err
		}
		if i == len(parts)-1 && !directory {
			if !info.Mode().IsRegular() {
				return result, fmt.Errorf("recovery path is not a regular file: %s", prefix)
			}
		} else if !info.IsDir() {
			return result, fmt.Errorf("recovery path is not a physical directory: %s", prefix)
		}
		if i == len(parts)-1 {
			result.info = info
		} else {
			result.ancestors = append(result.ancestors, info)
		}
	}
	return result, nil
}

func validRecoveryChecksum(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == md5.Size
}
