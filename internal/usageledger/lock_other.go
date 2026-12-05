//go:build !unix && !windows

package usageledger

import "os"

const lockSupported = false

// lockDir is a no-op where no file lock is available; run one writer per directory.
func lockDir(string) (*os.File, error) { return nil, nil }
