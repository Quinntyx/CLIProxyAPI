//go:build windows

package usageledger

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

const lockSupported = true

// lockDir takes an exclusive lock so two processes never append to one ledger.
func lockDir(dir string) (*os.File, error) {
	path := filepath.Join(dir, lockFileName)
	file, errOpen := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if errOpen != nil {
		return nil, fmt.Errorf("usage ledger: open %s: %w", path, errOpen)
	}
	var overlapped windows.Overlapped
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY)
	if errLock := windows.LockFileEx(windows.Handle(file.Fd()), flags, 0, 1, 0, &overlapped); errLock != nil {
		_ = file.Close()
		return nil, fmt.Errorf("usage ledger: %s is in use by another process: %w", dir, errLock)
	}
	return file, nil
}
