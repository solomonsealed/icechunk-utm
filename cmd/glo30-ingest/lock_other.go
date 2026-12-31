//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly || illumos)

package main

const fullLockFile = ".glo30-full.lock"

// Platforms without flock retain the existing exclusive directory lock.
func lockFullRun(root string) (func() error, error) { return lockDirectory(root) }

// Elsewhere, which is Windows above all, only the exclusive directory lock
// keeps other writers out, and a directory can't be synced.
func lockWriters(string) (func() error, error) { return func() error { return nil }, nil }
func syncDir(string) error                     { return nil }
func syncSystem()                              {}
