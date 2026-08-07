//go:build windows

package pstate

import (
	"errors"
	"os"
	"syscall"
	"time"
	"unsafe"
)

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procMoveFileExW  = kernel32.NewProc("MoveFileExW")
	procLockFileEx   = kernel32.NewProc("LockFileEx")
	procUnlockFileEx = kernel32.NewProc("UnlockFileEx")
)

const (
	movefileReplaceExisting = 0x1
	movefileWriteThrough    = 0x8
	errorSharingViolation   = syscall.Errno(32)
)

// replaceAttempt is the single unretried replace, and the seam a control injects through. A test
// must never race a real reader: a test that wins a race will lose one on a busier box.
var replaceAttempt = moveFileEx

// replaceBackoff bounds the retry at roughly 130ms across five attempts.
var replaceBackoff = []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond, 60 * time.Millisecond}

// replaceSleep is the delay between attempts, injected so a control can prove the SCHEDULE without
// spending it. This is the one place this file departs from the original it was ported from: prangl
// calls time.Sleep directly, so its give-up test really sleeps ~130ms and then asserts an elapsed
// bound, which is a wall-clock assertion on a shared box. Injecting it lets the control assert the
// exact delay sequence in zero time and removes the flake instead of widening its margin.
var replaceSleep = time.Sleep

// replaceFile atomically replaces dst with src, retrying a TRANSIENT sharing denial.
//
// PORTED FROM github.com/jack-work/prangl, platform/persist_windows.go, which measured this and
// carries the control. Credit and measurements are theirs; only the injected sleep is new.
//
// A process merely READING dst blocks MoveFileExW -- prangl measured the full matrix on 2026-08-04:
// no reader, replace succeeds; reader holding the file, replace FAILS with "Access is denied";
// reader closed, replace succeeds again. It holds even when the reader grants FILE_SHARE_DELETE:
// only ReplaceFileW tolerates that, and only then. Under continuous contention 97% of replaces fail;
// at a real dashboard duty cycle about 0.014%, which is one failed persist per fifteen days.
// Measured at 100x that duty cycle: 32.4 failures per 1000 without this retry, ZERO with it.
//
// pstate needs this even though Store serializes its own readers behind the sidecar lock, because
// the lock only binds processes that go through Store. Anything else that opens the state file --
// an operator running `type state.json`, a backup agent, a dashboard, and above all a long-lived
// tailer -- is an unsynchronized reader that can fail somebody else's write. That is why this lands
// BEFORE any subscription exists rather than after: ship the tailer first and the first symptom is
// a write failing in a process that never asked for a tailer.
//
// Retry rather than a different API, deliberately: ReplaceFileW tolerates open readers, but it would
// replace the call that establishes the property every caller rests on -- after this returns, the
// new content is on disk and the old is gone -- and trade MoveFileExW's atomicity for
// partial-failure codes. A loud once-in-fifteen-days failure is the better bargain.
func replaceFile(src, dst string) error {
	var err error
	for attempt := 0; attempt < len(replaceBackoff)+1; attempt++ {
		if err = replaceAttempt(src, dst); err == nil {
			return nil
		}
		// Every other error fails on the FIRST attempt. An ACL fault or a full disk must not burn
		// the budget pretending to be a coincidence.
		if !isTransientSharing(err) {
			return err
		}
		if attempt < len(replaceBackoff) {
			replaceSleep(replaceBackoff[attempt])
		}
	}
	// The ORIGINAL error, loud. Retry may delay a failure; it may never mask one.
	return err
}

func isTransientSharing(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	return errno == syscall.ERROR_ACCESS_DENIED || errno == errorSharingViolation
}

func moveFileEx(src, dst string) error {
	s, err := syscall.UTF16PtrFromString(src)
	if err != nil {
		return err
	}
	d, err := syscall.UTF16PtrFromString(dst)
	if err != nil {
		return err
	}
	r, _, callErr := procMoveFileExW.Call(uintptr(unsafe.Pointer(s)), uintptr(unsafe.Pointer(d)),
		uintptr(movefileReplaceExisting|movefileWriteThrough))
	if r == 0 {
		if callErr != nil && callErr != syscall.Errno(0) {
			return callErr
		}
		return syscall.EINVAL
	}
	return nil
}

func syncDir(string) error { return nil }

func lockFile(file *os.File) error {
	var overlapped syscall.Overlapped
	r, _, err := procLockFileEx.Call(file.Fd(), 0x2, 0, 1, 0, uintptr(unsafe.Pointer(&overlapped)))
	if r == 0 {
		if err != nil && err != syscall.Errno(0) {
			return err
		}
		return syscall.EINVAL
	}
	return nil
}

func unlockFile(file *os.File) error {
	var overlapped syscall.Overlapped
	r, _, err := procUnlockFileEx.Call(file.Fd(), 0, 1, 0, uintptr(unsafe.Pointer(&overlapped)))
	if r == 0 {
		if err != nil && err != syscall.Errno(0) {
			return err
		}
		return syscall.EINVAL
	}
	return nil
}
