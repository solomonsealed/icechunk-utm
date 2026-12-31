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
	release, err := flock(path, syscall.LOCK_NB)
	if err != nil {
		return nil, fmt.Errorf("another full ingest executor holds the repository: %w", err)
	}
	return release, nil
}

// lockWriters waits for the lock that icechunk-go's local storage holds
// during a conditional write.
func lockWriters(root string) (func() error, error) {
	return flock(filepath.Join(root, ".icechunk-go.lock"), 0)
}

func flock(path string, how int) (func() error, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|how); err != nil {
		f.Close()
		return nil, err
	}
	return func() error { return errors.Join(syscall.Flock(int(f.Fd()), syscall.LOCK_UN), f.Close()) }, nil
}

// syncDir writes the names in a directory to the disk, where that is
// possible: the directory may not be readable, and some shared folders
// don't offer it.
func syncDir(path string) error {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrPermission) {
		return nil
	} else if err != nil {
		return err
	}
	err = syncFile(f)
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, errors.ErrUnsupported) {
		err = nil
	}
	return errors.Join(err, f.Close())
}

// syncSystem writes everything the system has in memory to its disks.
func syncSystem() { syscall.Sync() }
