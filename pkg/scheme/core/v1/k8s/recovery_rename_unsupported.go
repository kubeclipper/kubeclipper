//go:build !linux

package k8s

import "errors"

func checkRecoveryMounts(_ string) error {
	return errors.New("atomic recovery directory rename requires a Linux agent")
}

func renameRecoveryDirectory(_, _ string) error {
	return errors.New("atomic recovery directory rename requires a Linux agent")
}
