// Copyright 2015 Tim Heckman. All rights reserved.
// Copyright 2018-2026 The Gofrs. All rights reserved.
// Use of this source code is governed by the BSD 3-Clause
// license that can be found in the LICENSE file.

//go:build aix || (solaris && !illumos) || (linux && flock_fcntl)

package flock

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestInodeKeyIncludesDevice(t *testing.T) {
	first := inodeKey{device: 1, inode: 42}
	second := inodeKey{device: 2, inode: 42}

	if first == second {
		t.Fatal("equal inode values on different devices shared a lock identity")
	}
	if first != (inodeKey{device: 1, inode: 42}) {
		t.Fatal("identical device/inode pairs did not share a lock identity")
	}
}

func TestInodeKeyFromFileInfoUsesDeviceAndInode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	got, err := inodeKeyFromFileInfo(info)
	if err != nil {
		t.Fatal(err)
	}

	stat := info.Sys().(*syscall.Stat_t)
	want := inodeKey{device: uint64(stat.Dev), inode: uint64(stat.Ino)}
	if got != want {
		t.Fatalf("inode key = %+v, want device+inode %+v", got, want)
	}
}

func TestInodeKeyStableForSameFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	firstInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	secondInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	first, err := inodeKeyFromFileInfo(firstInfo)
	if err != nil {
		t.Fatal(err)
	}
	second, err := inodeKeyFromFileInfo(secondInfo)
	if err != nil {
		t.Fatal(err)
	}

	if first != second {
		t.Fatalf("same file produced different identities: %+v != %+v", first, second)
	}
}

func TestInodeKeyFromFileInfoRejectsMissingStat(t *testing.T) {
	if _, err := inodeKeyFromFileInfo(fakeFileInfo{}); err == nil {
		t.Fatal("file info without syscall.Stat_t unexpectedly produced an identity")
	}
}

func TestExclusiveCreatePreservesOpenError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	probe := New(path, SetFlag(os.O_CREATE|os.O_EXCL|os.O_RDWR))

	if locked, err := probe.TryLock(); locked || !errors.Is(err, fs.ErrExist) {
		t.Fatalf("TryLock without local owner = locked %t, err %v; want fs.ErrExist", locked, err)
	}

	owner := New(path, fileOpts()...)
	if err := owner.Lock(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Unlock() }()

	if locked, err := probe.TryLock(); locked || !errors.Is(err, fs.ErrExist) {
		t.Fatalf("TryLock with local owner = locked %t, err %v; want fs.ErrExist", locked, err)
	}
	if err := probe.Lock(); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("Lock with local owner = %v; want fs.ErrExist", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if locked, err := probe.TryLockContext(ctx, time.Millisecond); locked || !errors.Is(err, fs.ErrExist) {
		t.Fatalf("TryLockContext with local owner = locked %t, err %v; want fs.ErrExist", locked, err)
	}
}

func TestFailedOwnerVerificationKeepsDescriptor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	owner := New(path, fileOpts()...)
	if err := owner.RLock(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Unlock() }()

	mu.Lock()
	identity := inodes[owner]
	descriptor := owner.fh
	discardOrDeferFhLocked(owner, identity)
	l := locks[identity]
	kept := owner.fh == descriptor
	deferred := len(l.deferredClose)
	mu.Unlock()

	if !kept {
		t.Fatal("failed verification detached the owner's descriptor")
	}
	if deferred != 0 {
		t.Fatalf("owner descriptor was deferred %d time(s); want 0", deferred)
	}

	if err := owner.Unlock(); err != nil {
		t.Fatal(err)
	}
	if _, err := descriptor.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("owner descriptor after Unlock: %v; want os.ErrClosed", err)
	}
}

type fakeFileInfo struct{}

func (fakeFileInfo) Name() string       { return "" }
func (fakeFileInfo) Size() int64        { return 0 }
func (fakeFileInfo) Mode() fs.FileMode  { return 0 }
func (fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (fakeFileInfo) IsDir() bool        { return false }
func (fakeFileInfo) Sys() any           { return nil }

const fcntlMismatchedDescriptorProbePathEnv = "GOFRS_FLOCK_TEST_MISMATCHED_DESCRIPTOR_PATH"

func TestMismatchedDescriptorDoesNotCloseAnotherLocalOwnersLock(t *testing.T) {
	if path := os.Getenv(fcntlMismatchedDescriptorProbePathEnv); path != "" {
		probe := New(path, fileOpts()...)
		locked, err := probe.TryLock()
		if err != nil {
			t.Fatal(err)
		}
		if locked {
			_ = probe.Unlock()
			t.Fatal("subprocess acquired a lock protected by another local instance")
		}
		return
	}

	dir := t.TempDir()
	protectedPath := filepath.Join(dir, "protected")
	expectedPath := filepath.Join(dir, "expected")
	for _, path := range []string{protectedPath, expectedPath} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	owner := New(protectedPath, fileOpts()...)
	if err := owner.Lock(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Unlock() }()

	expectedInfo, err := os.Stat(expectedPath)
	if err != nil {
		t.Fatal(err)
	}
	expectedIdentity, err := inodeKeyFromFileInfo(expectedInfo)
	if err != nil {
		t.Fatal(err)
	}

	opened, err := os.OpenFile(protectedPath, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	probe := New(expectedPath, fileOpts()...)
	probe.fh = opened

	if err := probe.openAndVerify(expectedIdentity); err == nil {
		t.Fatal("mismatched descriptor unexpectedly passed identity verification")
	}
	if probe.fh != nil {
		t.Fatal("mismatched descriptor remained on the probing instance")
	}

	protectedInfo, err := os.Stat(protectedPath)
	if err != nil {
		t.Fatal(err)
	}
	protectedIdentity, err := inodeKeyFromFileInfo(protectedInfo)
	if err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	protected := locks[protectedIdentity]
	deferred := len(protected.deferredClose)
	mu.Unlock()

	if protected.owner != owner || deferred != 1 {
		t.Fatalf("mismatched descriptor cleanup: owner=%p deferred=%d, want owner=%p and one deferred close", protected.owner, deferred, owner)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMismatchedDescriptorDoesNotCloseAnotherLocalOwnersLock$")
	cmd.Env = append(os.Environ(), fcntlMismatchedDescriptorProbePathEnv+"="+protectedPath)
	if err := cmd.Run(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatalf("mismatched-descriptor lock probe timed out: %v", err)
		}
		t.Fatalf("mismatched-descriptor lock probe: %v", err)
	}

	if err := owner.Unlock(); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	_, remains := locks[protectedIdentity]
	mu.Unlock()
	if remains {
		t.Fatal("owner unlock left its deferred descriptor state registered")
	}
}

const fcntlTryLockProbePathEnv = "GOFRS_FLOCK_TEST_TRYLOCK_PATH"

func TestFailedTryLockProbeDoesNotBecomeOwnerOrReleaseProcessLock(t *testing.T) {
	if path := os.Getenv(fcntlTryLockProbePathEnv); path != "" {
		probe := New(path, fileOpts()...)
		locked, err := probe.TryLock()
		if err != nil {
			t.Fatal(err)
		}
		if locked {
			_ = probe.Unlock()
			t.Fatal("subprocess acquired a lock held by the parent")
		}
		return
	}

	path := filepath.Join(t.TempDir(), "lock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	owner := New(path, fileOpts()...)
	if err := owner.Lock(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Unlock() }()

	probe := New(path, fileOpts()...)
	if locked, err := probe.TryLock(); err != nil || locked {
		t.Fatalf("same-process probe = locked %t, err %v; want contention", locked, err)
	}

	mu.Lock()
	_, registered := inodes[probe]
	actualOwner := locks[inodes[owner]].owner
	mu.Unlock()

	if registered || actualOwner != owner || probe.fh != nil {
		t.Fatalf("failed probe state: registered=%t owner-is-original=%t descriptor-open=%t", registered, actualOwner == owner, probe.fh != nil)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFailedTryLockProbeDoesNotBecomeOwnerOrReleaseProcessLock$")
	cmd.Env = append(os.Environ(), fcntlTryLockProbePathEnv+"="+path)
	if err := cmd.Run(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatalf("external process lock probe timed out: %v", err)
		}
		t.Fatalf("external process lock probe: %v", err)
	}
}

const (
	fcntlLockHolderPathEnv    = "GOFRS_FLOCK_TEST_HOLDER_PATH"
	fcntlLockHolderReadyEnv   = "GOFRS_FLOCK_TEST_HOLDER_READY"
	fcntlLockHolderReleaseEnv = "GOFRS_FLOCK_TEST_HOLDER_RELEASE"
)

func TestFailedTryLockProbeDoesNotBecomeOwnerAfterKernelContention(t *testing.T) {
	if path := os.Getenv(fcntlLockHolderPathEnv); path != "" {
		lock := New(path, fileOpts()...)
		if err := lock.Lock(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lock.Unlock() }()

		if err := os.WriteFile(os.Getenv(fcntlLockHolderReadyEnv), nil, 0o600); err != nil {
			t.Fatal(err)
		}

		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(os.Getenv(fcntlLockHolderReleaseEnv)); err == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for parent to release the lock holder")
			}
			time.Sleep(time.Millisecond)
		}
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "lock")
	readyPath := filepath.Join(dir, "ready")
	releasePath := filepath.Join(dir, "release")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFailedTryLockProbeDoesNotBecomeOwnerAfterKernelContention$")
	cmd.Env = append(os.Environ(),
		fcntlLockHolderPathEnv+"="+path,
		fcntlLockHolderReadyEnv+"="+readyPath,
		fcntlLockHolderReleaseEnv+"="+releasePath,
	)
	childDone := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { childDone <- cmd.Wait() }()

	releaseHolder := func() { _ = os.WriteFile(releasePath, nil, 0o600) }
	var childErr error
	joined := false
	joinChild := func() error {
		if !joined {
			childErr = <-childDone
			joined = true
		}
		return childErr
	}
	defer func() {
		releaseHolder()
		if err := joinChild(); err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Errorf("external lock holder timed out: %v", err)
			} else {
				t.Errorf("external lock holder: %v", err)
			}
		}
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(readyPath); err == nil {
			break
		}
		select {
		case err := <-childDone:
			childErr, joined = err, true
			t.Fatalf("external lock holder exited before acquiring the lock: %v", childErr)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("external lock holder did not become ready before its deadline")
		}
		time.Sleep(time.Millisecond)
	}

	probe := New(path, fileOpts()...)
	if locked, err := probe.TryLock(); err != nil || locked {
		t.Fatalf("kernel-contended TryLock = locked %t, err %v", locked, err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := inodeKeyFromFileInfo(info)
	if err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	_, registered := inodes[probe]
	_, hasLockEntry := locks[identity]
	mu.Unlock()

	if registered || hasLockEntry || probe.fh != nil {
		t.Fatalf("failed kernel probe left state: registered=%t lock-entry=%t descriptor-open=%t", registered, hasLockEntry, probe.fh != nil)
	}

	releaseHolder()
	if err := joinChild(); err != nil {
		t.Fatalf("external lock holder: %v", err)
	}
}

const fcntlOpenDescriptorProbePathEnv = "GOFRS_FLOCK_TEST_OPEN_DESCRIPTOR_PATH"

func TestFailedTryLockProbeWithOpenDescriptorDoesNotReleaseOwner(t *testing.T) {
	if path := os.Getenv(fcntlOpenDescriptorProbePathEnv); path != "" {
		probe := New(path, fileOpts()...)
		locked, err := probe.TryLock()
		if err != nil {
			t.Fatal(err)
		}
		if locked {
			_ = probe.Unlock()
			t.Fatal("subprocess acquired a lock held by the parent")
		}
		return
	}

	path := filepath.Join(t.TempDir(), "lock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	owner := New(path, fileOpts()...)
	if err := owner.Lock(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Unlock() }()

	probe := New(path, fileOpts()...)
	opened, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	probe.fh = opened

	if locked, err := probe.TryLock(); err != nil || locked {
		t.Fatalf("probe with an open descriptor = locked %t, err %v; want contention", locked, err)
	}
	if probe.fh != nil {
		t.Fatal("failed probe kept its descriptor on the instance")
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := inodeKeyFromFileInfo(info)
	if err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	l := locks[identity]
	deferred := len(l.deferredClose)
	ownerUnchanged := l.owner == owner
	mu.Unlock()

	if deferred != 1 || !ownerUnchanged {
		t.Fatalf("failed probe cleanup: deferred=%d owner-is-original=%t; want one deferred close and original owner", deferred, ownerUnchanged)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFailedTryLockProbeWithOpenDescriptorDoesNotReleaseOwner$")
	cmd.Env = append(os.Environ(), fcntlOpenDescriptorProbePathEnv+"="+path)
	if err := cmd.Run(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatalf("open-descriptor lock probe timed out: %v", err)
		}
		t.Fatalf("open-descriptor lock probe: %v", err)
	}

	if err := owner.Unlock(); err != nil {
		t.Fatal(err)
	}

	if _, err := opened.Stat(); err == nil {
		t.Fatal("deferred descriptor remained open after owner unlock")
	}
}

const fcntlQueuedWaiterTestEnv = "GOFRS_FLOCK_TEST_QUEUED_WAITER"

func TestQueuedFcntlWaiterAcquiresAfterOldOwnerDescriptorCloses(t *testing.T) {
	if os.Getenv(fcntlQueuedWaiterTestEnv) == "" {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestQueuedFcntlWaiterAcquiresAfterOldOwnerDescriptorCloses$")
		cmd.Env = append(os.Environ(), fcntlQueuedWaiterTestEnv+"=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Fatalf("queued waiter subprocess timed out: %v\n%s", err, output)
			}
			t.Fatalf("queued waiter subprocess: %v\n%s", err, output)
		}
		return
	}

	path := filepath.Join(t.TempDir(), "lock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	owner, waiter := New(path, fileOpts()...), New(path, fileOpts()...)
	if err := owner.RLock(); err != nil {
		t.Fatal(err)
	}

	originalDescriptor := owner.fh
	queued := make(chan error, 1)
	ownerDescriptorClosedBeforeWaiter := make(chan bool, 1)
	original := fcntlSetLock
	var observed sync.Once
	fcntlSetLock = func(fd uintptr, cmd cmdType, lt lockType) error {
		if cmd == waitLock && lt == writeLock {
			observed.Do(func() {
				_, statErr := originalDescriptor.Stat()
				ownerDescriptorClosedBeforeWaiter <- errors.Is(statErr, os.ErrClosed)
			})
		}
		return original(fd, cmd, lt)
	}

	go func() { queued <- waiter.Lock() }()

	workerJoined := false
	defer func() {
		if owner.Locked() || owner.RLocked() {
			_ = owner.Unlock()
		}
		if workerJoined {
			if waiter.Locked() || waiter.RLocked() {
				_ = waiter.Unlock()
			}
			fcntlSetLock = original
		}
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		identity := inodes[owner]
		isQueued := len(locks[identity].queue) == 1
		mu.Unlock()
		if isQueued {
			break
		}
		if time.Now().After(deadline) {
			_ = owner.Unlock()
			select {
			case err := <-queued:
				workerJoined = true
				t.Fatalf("second lock request did not enter the local wait queue (worker returned %v)", err)
			case <-time.After(5 * time.Second):
				t.Fatal("second lock request did not enter the local wait queue")
			}
		}
		time.Sleep(time.Millisecond)
	}

	if err := owner.Unlock(); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-queued:
		workerJoined = true
		if err != nil {
			t.Fatalf("queued waiter: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("queued waiter did not acquire after owner unlock")
	}

	select {
	case closedFirst := <-ownerDescriptorClosedBeforeWaiter:
		if !closedFirst {
			t.Fatal("queued waiter attempted acquisition before old owner descriptor closed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter acquisition hook was not observed")
	}

	if err := waiter.Unlock(); err != nil {
		t.Fatal(err)
	}
}

const fcntlPersistentEDEADLKPathEnv = "GOFRS_FLOCK_TEST_PERSISTENT_EDEADLK_PATH"

func TestPersistentFcntlEDEADLKIsBounded(t *testing.T) {
	if path := os.Getenv(fcntlPersistentEDEADLKPathEnv); path != "" {
		f := New(path, fileOpts()...)

		original := fcntlSetLock
		calls := 0
		fcntlSetLock = func(uintptr, cmdType, lockType) error {
			calls++
			return unix.EDEADLK
		}
		defer func() { fcntlSetLock = original }()

		if err := f.Lock(); !errors.Is(err, unix.EDEADLK) {
			t.Fatalf("blocking lock error = %v, want persistent EDEADLK", err)
		}
		if calls != maxFcntlDeadlockRetries {
			t.Errorf("EDEADLK attempts = %d, want bounded %d", calls, maxFcntlDeadlockRetries)
		}
		if f.Locked() || f.RLocked() {
			t.Errorf("failed EDEADLK acquisition changed lock state: locked=%t rlocked=%t", f.Locked(), f.RLocked())
		}
		if f.fh != nil {
			t.Error("failed EDEADLK acquisition left an open descriptor")
		}

		fcntlSetLock = original
		if err := f.Lock(); err != nil {
			t.Fatalf("lock after bounded EDEADLK retries: %v", err)
		}
		if err := f.Unlock(); err != nil {
			t.Fatal(err)
		}
		return
	}

	path := filepath.Join(t.TempDir(), "lock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPersistentFcntlEDEADLKIsBounded$")
	cmd.Env = append(os.Environ(), fcntlPersistentEDEADLKPathEnv+"="+path)
	output, err := cmd.CombinedOutput()
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatalf("persistent EDEADLK subprocess timed out: %v\n%s", err, output)
		}
		t.Fatalf("persistent EDEADLK subprocess: %v\n%s", err, output)
	}
}

func TestQueuedTruncatingLockDoesNotTouchReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}

	owner := New(path, fileOpts()...)
	if err := owner.Lock(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if owner.Locked() || owner.RLocked() {
			_ = owner.Unlock()
		}
	}()

	waiter := New(path, SetFlag(os.O_CREATE|os.O_RDWR|os.O_TRUNC))
	done := make(chan error, 1)
	go func() { done <- waiter.Lock() }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		identity := inodes[owner]
		queued := len(locks[identity].queue) == 1
		mu.Unlock()
		if queued {
			break
		}
		if time.Now().After(deadline) {
			_ = owner.Unlock()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
			}
			t.Fatal("truncating lock request did not enter the local wait queue")
		}
		time.Sleep(time.Millisecond)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	const replacement = "replacement"
	if err := os.WriteFile(path, []byte(replacement), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := owner.Unlock(); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-done:
		if err == nil {
			if err := waiter.Unlock(); err != nil {
				t.Fatal(err)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("truncating lock request did not finish after owner unlock")
	}

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != replacement {
		t.Fatalf("replacement file content = %q, want %q", content, replacement)
	}
}

func TestDeferredCloseLimitStopsNewOpens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	owner := New(path, fileOpts()...)
	if err := owner.Lock(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Unlock() }()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := inodeKeyFromFileInfo(info)
	if err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	l := locks[identity]
	l.deferredClose = make([]*os.File, maxDeferredClosesPerInode)
	locks[identity] = l
	mu.Unlock()

	probe := New(path, fileOpts()...)
	if err := probe.openAndVerify(identity); !errors.Is(err, errDeferredCloseLimit) {
		t.Fatalf("open at deferred-close limit = %v; want %v", err, errDeferredCloseLimit)
	}
	if probe.fh != nil {
		t.Fatal("open at deferred-close limit left a descriptor on the probe")
	}

	mu.Lock()
	l = locks[identity]
	l.deferredClose = nil
	locks[identity] = l
	mu.Unlock()
}

func TestTruncatingLockWithReadOnlyFlagTruncates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	if err := os.WriteFile(path, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}

	lock := New(path, SetFlag(os.O_CREATE|os.O_RDONLY|os.O_TRUNC))
	if err := lock.RLock(); err != nil {
		t.Fatalf("truncating read lock: %v", err)
	}
	defer func() { _ = lock.Unlock() }()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 0 {
		t.Fatalf("lock file size = %d after truncating open; want 0", info.Size())
	}
}

func TestUnknownDescriptorIsDeferredUntilNoLocalLock(t *testing.T) {
	defer func() {
		mu.Lock()
		for _, fh := range unknownDeferred {
			_ = fh.Close()
		}
		unknownDeferred = nil
		mu.Unlock()
	}()

	path := filepath.Join(t.TempDir(), "lock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	owner := New(path, fileOpts()...)
	if err := owner.Lock(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Unlock() }()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := inodeKeyFromFileInfo(info)
	if err != nil {
		t.Fatal(err)
	}

	descriptor, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	probe := New(path, fileOpts()...)
	probe.fh = descriptor

	mu.Lock()
	deferUnknownFhLocked(probe)
	unknownCount := len(unknownDeferred)
	deferred := len(locks[identity].deferredClose)
	mu.Unlock()

	if probe.fh != nil {
		t.Fatal("unknown descriptor remained attached to the probing instance")
	}
	if unknownCount != 1 {
		t.Fatalf("unknown deferred descriptors = %d; want 1", unknownCount)
	}
	if deferred != 0 {
		t.Fatal("unknown descriptor was attributed to the expected inode's deferred list")
	}

	if err := owner.Unlock(); err != nil {
		t.Fatal(err)
	}

	if _, err := descriptor.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("unknown descriptor after last local unlock: %v; want os.ErrClosed", err)
	}

	mu.Lock()
	remaining := len(unknownDeferred)
	mu.Unlock()
	if remaining != 0 {
		t.Fatalf("unknown deferred descriptors after last local unlock = %d; want 0", remaining)
	}
}
