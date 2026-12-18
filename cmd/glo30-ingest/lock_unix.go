//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly || illumos

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

const fullLockFile = ".glo30-full.lock"

// Keep the lock inode in the dedicated repository. The operating system
// releases the advisory lock when the process dies, so a killed global
// executor can resume without deleting a possibly active writer's lock.
func lockFullRun(root string) (func() error, error) {
	path := filepath.Join(root, fullLockFile)
	if st, err := os.Lstat(path); err == nil {
		if !st.Mode().IsRegular() {
			return nil, fmt.Errorf("full ingest lock is not a regular file")
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another full ingest executor holds the repository: %w", err)
	}
	return func() error { return errors.Join(syscall.Flock(int(f.Fd()), syscall.LOCK_UN), f.Close()) }, nil
}
