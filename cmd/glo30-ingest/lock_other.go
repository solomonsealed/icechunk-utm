//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly || illumos)

package main

const fullLockFile = ".glo30-full.lock"

// Platforms without flock retain the existing exclusive directory lock.
func lockFullRun(root string) (func() error, error) { return lockDirectory(root) }
