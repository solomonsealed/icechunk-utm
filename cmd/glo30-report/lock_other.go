//go:build !linux && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly && !illumos

package main

import (
	"fmt"
	"os"
	"path/filepath"
)

func lockCompletedRun(root string) (func(), error) {
	// The full runner uses an active directory marker on these platforms.
	// An existing Unix executor lock could be held on a shared volume.
	if _, err := os.Lstat(filepath.Join(root, fullLock)); !os.IsNotExist(err) {
		return nil, fmt.Errorf("cannot acquire shared executor lock on this platform")
	}
	return func() {}, nil
}
