//go:build !unix

package usageledger

import "os"

// lockDir is a no-op where flock is unavailable; run one writer per directory.
func lockDir(string) (*os.File, error) { return nil, nil }
