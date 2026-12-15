// Copyright 2015 Tim Heckman. All rights reserved.
// Copyright 2018-2026 The Gofrs. All rights reserved.
// Use of this source code is governed by the BSD 3-Clause
// license that can be found in the LICENSE file.

//go:build linux && flock_fcntl

package flock

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const (
	fcntlBlockingOpenTestEnv = "GOFRS_FLOCK_TEST_BLOCKING_OPEN"
	fcntlBlockingOpenTestRun = "^TestBlockingOpenDoesNotBlockUnrelatedUnlock$"
)

// TestBlockingOpenDoesNotBlockUnrelatedUnlock ensures a potentially blocking
// open (here a read-only open of a named FIFO) does not hold the process-wide
// fcntl mutex. The regression path blocks an unrelated Unlock indefinitely, so
// the scenario runs in a subprocess with a deadline enforced by the parent.
func TestBlockingOpenDoesNotBlockUnrelatedUnlock(t *testing.T) {
	if os.Getenv(fcntlBlockingOpenTestEnv) == "" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run="+fcntlBlockingOpenTestRun)
		cmd.Env = append(os.Environ(), fcntlBlockingOpenTestEnv+"=1")

		output, err := cmd.CombinedOutput()
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Fatalf("blocking-open subprocess timed out: %v\n%s", err, output)
			}

			t.Fatalf("blocking-open subprocess: %v\n%s", err, output)
		}

		return
	}

	dir := t.TempDir()

	regularPath := filepath.Join(dir, "regular")
	if err := os.WriteFile(regularPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	owner := New(regularPath, fileOpts()...)
	if err := owner.Lock(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Unlock() }()

	fifoPath := filepath.Join(dir, "fifo")
	if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}

	// The default Linux flags open the FIFO read-only, which blocks until a
	// writer appears. fileOpts would use O_RDWR and would not block.
	fifo := New(fifoPath)

	openEntered := make(chan struct{})
	continueOpen := make(chan struct{})
	originalOpen := openFcntlFile
	var openOnce sync.Once
	openFcntlFile = func(path string, flag int, perm fs.FileMode) (*os.File, error) {
		if path == fifoPath {
			openOnce.Do(func() {
				close(openEntered)
				<-continueOpen
			})
		}
		return originalOpen(path, flag, perm)
	}
	defer func() {
		openFcntlFile = originalOpen
		select {
		case <-continueOpen:
		default:
			close(continueOpen)
		}
	}()

	fifoDone := make(chan error, 1)
	go func() {
		fifoDone <- fifo.RLock()
	}()
	select {
	case <-openEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("FIFO worker did not reach the open boundary")
	}

	unlocked := make(chan error, 1)
	go func() { unlocked <- owner.Unlock() }()

	select {
	case err := <-unlocked:
		if err != nil {
			t.Fatalf("unrelated unlock: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("unrelated unlock blocked behind a named-FIFO open")
	}
	close(continueOpen)

	writer, err := os.OpenFile(fifoPath, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open FIFO writer: %v", err)
	}
	defer func() { _ = writer.Close() }()

	select {
	case err := <-fifoDone:
		if err != nil {
			t.Fatalf("FIFO RLock: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("FIFO RLock did not complete after a writer opened the FIFO")
	}

	if err := fifo.Unlock(); err != nil {
		t.Fatal(err)
	}
}

func TestTruncatingNonRegularFile(t *testing.T) {
	if _, err := os.Stat(os.DevNull); err != nil {
		t.Skipf("%s unavailable: %v", os.DevNull, err)
	}

	lock := New(os.DevNull, SetFlag(os.O_RDWR|os.O_TRUNC))
	if err := lock.RLock(); err != nil {
		t.Fatalf("truncating read lock on %s: %v", os.DevNull, err)
	}
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
}

func TestTruncatingSymlinkReplacementDoesNotModifyReplacement(t *testing.T) {
	if _, err := os.Stat(os.DevNull); err != nil {
		t.Skipf("%s unavailable: %v", os.DevNull, err)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "lock")
	replacementPath := filepath.Join(dir, "replacement")
	if err := os.Symlink(os.DevNull, path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(replacementPath, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	originalOpen := openFcntlFile
	swapped := false
	var swapErr error
	openFcntlFile = func(name string, flag int, perm fs.FileMode) (*os.File, error) {
		if name == path && !swapped {
			swapped = true
			swapErr = os.Rename(replacementPath, path)
		}
		return originalOpen(name, flag, perm)
	}
	probe := New(path, SetFlag(os.O_RDWR|os.O_TRUNC))
	lockErr := probe.Lock()
	openFcntlFile = originalOpen
	if swapErr != nil {
		t.Fatal(swapErr)
	}
	if lockErr == nil {
		_ = probe.Unlock()
		t.Fatal("lock unexpectedly accepted a replacement inode")
	}

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "keep" {
		t.Fatalf("replacement contents = %q, want untouched replacement", content)
	}
}

func TestReadOnlyTruncatingRLockTruncates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	if err := os.WriteFile(path, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}

	lock := New(path, SetFlag(os.O_RDONLY|os.O_TRUNC))
	if err := lock.RLock(); err != nil {
		t.Fatalf("read-only truncating read lock: %v", err)
	}
	defer func() { _ = lock.Unlock() }()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 0 {
		t.Fatalf("lock file size = %d after read-only truncating open; want 0", info.Size())
	}
	if !lock.RLocked() {
		t.Fatal("read-only truncating lock did not report RLocked")
	}
}
