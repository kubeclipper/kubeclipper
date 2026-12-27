package k8s

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/moby/sys/mountinfo"
	"golang.org/x/sys/unix"
)

func checkRecoveryMounts(path string) error {
	mounts, err := mountinfo.GetMounts(mountinfo.PrefixFilter(path))
	if err != nil {
		return fmt.Errorf("inspect mounts under %s: %w", path, err)
	}
	if len(mounts) != 0 {
		return fmt.Errorf("recovery cannot atomically move %s: mount at %s", path, mounts[0].Mountpoint)
	}
	return nil
}

// Rename relative to pinned, non-symlink parents. RENAME_NOREPLACE also
// rejects a path that appeared since preflight, including an empty directory.
func renameRecoveryDirectory(source, target string) error {
	from, err := openRecoveryDirectory(filepath.Dir(source))
	if err != nil {
		return err
	}
	defer unix.Close(from)
	to, err := openRecoveryDirectory(filepath.Dir(target))
	if err != nil {
		return err
	}
	defer unix.Close(to)
	if err := unix.Renameat2(from, filepath.Base(source), to, filepath.Base(target), unix.RENAME_NOREPLACE); err != nil {
		return &os.LinkError{Op: "atomic recovery rename", Old: source, New: target, Err: err}
	}
	return nil
}

func openRecoveryDirectory(path string) (int, error) {
	const flags = unix.O_PATH | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Open("/", flags, 0)
	if err != nil || path == "/" {
		return fd, err
	}
	for component := range strings.SplitSeq(strings.TrimPrefix(path, "/"), "/") {
		next, err := unix.Openat(fd, component, flags, 0)
		_ = unix.Close(fd)
		if err != nil {
			return -1, &os.PathError{Op: "open recovery parent", Path: path, Err: err}
		}
		fd = next
	}
	return fd, nil
}
