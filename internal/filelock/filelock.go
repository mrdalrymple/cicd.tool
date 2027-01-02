// Package filelock lets one process at a time do something on this machine. The
// operating system drops a lock when the process ends, however it ends, so one
// is never left behind.
package filelock

import (
	"fmt"
	"os"
	"path/filepath"
)

// Try takes the lock that a file stands for, or reports that another process
// has it. The file is made when it is not there, and stays.
func Try(path string) (unlock func(), locked bool, err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, false, fmt.Errorf("create lock folder: %w", err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, fmt.Errorf("open lock file: %w", err)
	}
	locked, err = lock(file)
	if err != nil || !locked {
		file.Close()
		if err != nil {
			err = fmt.Errorf("lock %s: %w", path, err)
		}
		return nil, false, err
	}
	// Closing the file drops its lock.
	return func() { _ = file.Close() }, true, nil
}
