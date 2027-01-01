//go:build unix

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Ctrl-C during an export or a read must not leave a broken output under the
// name the user gave, which the same command then refuses to replace.
func TestInterruptedOutput(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "icechunk-utm")
	if msg, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, msg)
	}
	cli(t, "init", filepath.Join(dir, "world"))
	cli(t, "layer", "add", filepath.Join(dir, "world"), "elevation", "-dtype", "float32", "-native", "25m", "-zones", "32")
	for _, c := range []struct {
		out, started string // what the command writes, and what shows that it has begun
		args         []string
	}{
		{"window.tif", "window.tif", []string{"export", "world", "elevation", "-bbox", "6.5,43,11.5,47", "-level", "25m", "-o", "window.tif"}},
		{"window.zarr", "window.zarr/32/elevation/zarr.json", []string{"read", "world", "elevation", "-bbox", "8,46,9,47", "-o", "window.zarr"}},
	} {
		if !interrupted(t, dir, bin, c.started, c.args) {
			t.Errorf("%s: finished before the signal", c.args[0])
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, c.out)); err == nil {
			t.Errorf("the interrupted %s left %s", c.args[0], c.out)
		}
		again := exec.Command(bin, c.args...)
		again.Dir = dir
		if msg, err := again.CombinedOutput(); err != nil {
			t.Errorf("the same %s again: %v, %s", c.args[0], err, msg)
		}
	}
}

// interrupted runs a command and sends it SIGINT once a file has appeared. It
// tries again if the command was faster.
func interrupted(t *testing.T, dir, bin, started string, args []string) bool {
	t.Helper()
	for range 10 {
		cmd := exec.Command(bin, args...)
		cmd.Dir = dir
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		for waiting := true; waiting; {
			select {
			case err := <-done:
				done <- err
				waiting = false
			case <-time.After(time.Millisecond):
				if st, err := os.Stat(filepath.Join(dir, started)); err == nil && st.Size() > 0 {
					waiting = false
				}
			}
		}
		_ = cmd.Process.Signal(syscall.SIGINT)
		if err := <-done; err != nil {
			return true
		}
		if err := os.RemoveAll(filepath.Join(dir, args[len(args)-1])); err != nil {
			t.Fatal(err)
		}
	}
	return false
}
