//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly || illumos

package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestFullLockReleasedAfterKill(t *testing.T) {
	const rootEnv = "UTM_FULL_LOCK_TEST_ROOT"
	if root := os.Getenv(rootEnv); root != "" {
		release, err := lockFullRun(root)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		fmt.Println("ready")
		time.Sleep(10 * time.Minute)
		return
	}
	root := t.TempDir()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestFullLockReleasedAfterKill$")
	cmd.Env = append(os.Environ(), rootEnv+"="+root)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	var ready [6]byte
	if _, err := io.ReadFull(out, ready[:]); err != nil || string(ready[:]) != "ready\n" {
		t.Fatalf("child lock readiness: %q (%v)", ready, err)
	}
	if release, err := lockFullRun(root); err == nil {
		release()
		t.Fatal("second process acquired active advisory lock")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("expected killed child")
	}
	release, err := lockFullRun(root)
	if err != nil {
		t.Fatalf("killed process left runner locked: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
}
