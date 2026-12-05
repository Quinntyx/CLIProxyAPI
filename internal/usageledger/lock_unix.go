//go:build unix

package usageledger

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

const lockSupported = true

// lockDir takes an exclusive advisory lock so two processes never append to one ledger.
func lockDir(dir string) (*os.File, error) {
	path := filepath.Join(dir, lockFileName)
	file, errOpen := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if errOpen != nil {
		return nil, fmt.Errorf("usage ledger: open %s: %w", path, errOpen)
	}
	if errLock := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); errLock != nil {
		_ = file.Close()
		return nil, fmt.Errorf("usage ledger: %s is in use by another process: %w", dir, errLock)
	}
	return file, nil
}
