//go:build !linux

package k8s

import (
	"errors"
	"os"
)

func recoveryFDPath(_ uintptr) string { return "" }

func makeRecoveryWorkDir(_, _ string) (string, error) {
	return "", errors.New("recovery work directories require a Linux agent")
}

func openRecoveryCache(_ recoveryPath, _ bool) (*os.File, error) {
	return nil, errors.New("recovery cache requires a Linux agent")
}

func openRecoveryFile(_ *os.File, _ string) (*os.File, error) {
	return nil, errors.New("recovery snapshots require a Linux agent")
}

func checkRecoveryMounts(_ string) error {
	return errors.New("atomic recovery directory rename requires a Linux agent")
}

func renameRecoveryDirectory(_, _ string) error {
	return errors.New("atomic recovery directory rename requires a Linux agent")
}
