//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly || illumos

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Share the executor's persistent lock without creating a file. The full
// runner needs an exclusive lock, so the retained inventory cannot race it.
func lockCompletedRun(root string) (func(), error) {
	path := filepath.Join(root, fullLock)
	st, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return func() {}, nil
	}
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("repository executor lock is not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("repository has an active executor: %w", err)
	}
	return func() { f.Close() }, nil
}
