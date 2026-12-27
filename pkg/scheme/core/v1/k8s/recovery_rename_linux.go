package k8s

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/moby/sys/mountinfo"
	"golang.org/x/sys/unix"
)

func recoveryFDPath(fd uintptr) string {
	return "/proc/self/fd/" + strconv.FormatUint(uint64(fd), 10)
}

func makeRecoveryWorkDir(parent, prefix string) (string, error) {
	fd, err := openRecoveryDirectory(parent)
	if err != nil {
		return "", err
	}
	defer unix.Close(fd)
	path, err := os.MkdirTemp(recoveryFDPath(uintptr(fd)), prefix)
	if err != nil {
		return "", err
	}
	work := filepath.Join(parent, filepath.Base(path))
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if err := checkDirectoryIdentity(work, info); err != nil {
		return "", err
	}
	return work, nil
}

// Open every component without following links. The returned descriptor
// fixes the directory used for publishing the cache even if its name changes.
func openRecoveryCache(path recoveryPath, create bool) (*os.File, error) {
	parts := strings.Split(strings.TrimPrefix(path.path, "/"), "/")
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	const directoryMode = 0700
	parent, err := os.Open("/")
	if err != nil {
		return nil, err
	}
	for i, part := range parts {
		fd, openErr := unix.Openat(int(parent.Fd()), part, flags, 0)
		if openErr == unix.ENOENT && create && i >= len(path.ancestors) && path.info == nil {
			if mkdirErr := unix.Mkdirat(int(parent.Fd()), part, directoryMode); mkdirErr != nil && mkdirErr != unix.EEXIST {
				parent.Close()
				return nil, mkdirErr
			}
			fd, openErr = unix.Openat(int(parent.Fd()), part, flags, 0)
		}
		parent.Close()
		if openErr != nil {
			return nil, fmt.Errorf("open recovery cache %s: %w", path.path, openErr)
		}
		parent = os.NewFile(uintptr(fd), path.path)
		if err := checkRecoveryCacheComponent(parent, path, i); err != nil {
			parent.Close()
			return nil, err
		}
	}
	return parent, nil
}

func checkRecoveryCacheComponent(file *os.File, path recoveryPath, index int) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if index < len(path.ancestors) {
		if !os.SameFile(info, path.ancestors[index]) {
			return fmt.Errorf("recovery cache ancestor changed for %s", path.path)
		}
		return nil
	}
	if path.info != nil && !os.SameFile(info, path.info) {
		return fmt.Errorf("recovery cache directory changed for %s", path.path)
	}
	if err := checkRecoveryCachePermissions(int(file.Fd())); err != nil {
		return fmt.Errorf("unsafe recovery cache directory %s: %w", path.path, err)
	}
	return nil
}

func checkRecoveryCachePermissions(fd int) error {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return err
	}
	if int64(stat.Uid) != int64(os.Geteuid()) || stat.Mode&0022 != 0 {
		return fmt.Errorf("directory must be owned by the agent and not group or world writable")
	}
	return nil
}

func openRecoveryFile(parent *os.File, basename string) (*os.File, error) {
	fd, err := unix.Openat(int(parent.Fd()), basename, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), basename)
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		return nil, fmt.Errorf("recovery snapshot is not a readable regular file: %s", basename)
	}
	return file, nil
}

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

func recoveryIdentity(info fs.FileInfo) (recoveryDiskID, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return recoveryDiskID{}, fmt.Errorf("recovery file identity unavailable")
	}
	return recoveryDiskID{Device: stat.Dev, Inode: stat.Ino}, nil
}

func syncRecoveryDirectory(path string) error {
	fd, err := openRecoveryDirectory(path)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	dir, err := unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(dir)
	return unix.Fsync(dir)
}

func openRecoverySource(source recoveryPath) (*os.File, error) {
	parentPath := filepath.Dir(source.path)
	fd, err := openRecoveryDirectory(parentPath)
	if err != nil {
		return nil, err
	}
	parent := os.NewFile(uintptr(fd), parentPath)
	defer parent.Close()
	file, err := openRecoveryFile(parent, filepath.Base(source.path))
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !os.SameFile(source.info, info) {
		file.Close()
		return nil, fmt.Errorf("backup source identity changed")
	}
	return file, nil
}
