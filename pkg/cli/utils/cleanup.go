package utils

import (
	"fmt"
	"path"
	"strings"
)

func ValidAbsolutePath(dir string) bool {
	return path.IsAbs(dir) && !strings.ContainsAny(dir, "\x00\n\r") && !strings.Contains("/"+dir+"/", "/../")
}

func ValidateRemoveDir(field, dir string) error {
	unsafe := fmt.Errorf("unsafe %s cleanup directory %q", field, dir)
	if !ValidAbsolutePath(dir) {
		return unsafe
	}
	dir = path.Clean(dir)
	switch dir {
	case "/", "/etc", "/home", "/opt", "/root", "/run", "/srv", "/tmp", "/usr", "/usr/local",
		"/var", "/var/lib", "/var/log", "/var/tmp":
		return unsafe
	}
	for _, systemDir := range []string{"/bin", "/boot", "/dev", "/lib", "/lib64", "/proc", "/sbin", "/sys",
		"/usr/bin", "/usr/lib", "/usr/lib64", "/usr/local/bin", "/usr/local/lib", "/usr/local/sbin", "/usr/sbin", "/etc/systemd"} {
		if dir == systemDir || strings.HasPrefix(dir, systemDir+"/") {
			return unsafe
		}
	}
	return nil
}

// StopAndDisableUnit takes a unit name and unit path as shell arguments.
const StopAndDisableUnit = `load=$(systemctl show --no-pager --property=LoadState --value "$1") || exit $?
active=$(systemctl show --no-pager --property=ActiveState --value "$1") || exit $?
if [ "$load" != not-found ] || [ "$active" != inactive ]; then
	systemctl stop "$1" || exit $?
fi
if [ -e "$2" ]; then
	systemctl disable --no-reload "$1" || exit $?
	printf 'installed\n'
fi`
