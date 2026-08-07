//go:build windows

package pstate

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The retry is proved BY INJECTION, never by racing a real reader: a test that wins a race is a test
// that will lose one on a busier box, and this guards the primitive every commit rests on. The sleep
// is injected too, so these controls assert the retry SCHEDULE without spending it -- no control here
// takes measurable wall time, and none asserts an elapsed bound that a loaded box could break.

// captureSleeps swaps the injected delay for a recorder and returns the slice it fills.
func captureSleeps(t *testing.T) *[]time.Duration {
	t.Helper()
	var slept []time.Duration
	original := replaceSleep
	replaceSleep = func(d time.Duration) { slept = append(slept, d) }
	t.Cleanup(func() { replaceSleep = original })
	return &slept
}

func injectReplace(t *testing.T, fn func(src, dst string) error) {
	t.Helper()
	original := replaceAttempt
	replaceAttempt = fn
	t.Cleanup(func() { replaceAttempt = original })
}

func seedFile(t *testing.T) string {
	t.Helper()
	target := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(target, []byte(`{"v":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return target
}

// A transient sharing denial is a coincidence, not a verdict, so the write must LAND.
//
// MUTATION THAT REDDENS IT: delete the retry loop from replaceFile (return replaceAttempt(src, dst)
// directly). The first injected denial then propagates and AtomicReplace reports failure.
func TestReplaceRetriesATransientDenialAndLands(t *testing.T) {
	target := seedFile(t)
	slept := captureSleeps(t)

	// Two coincidences, then the real move -- the shape a reader's sub-millisecond handle produces.
	attempts := 0
	injectReplace(t, func(src, dst string) error {
		attempts++
		if attempts <= 2 {
			return syscall.ERROR_ACCESS_DENIED
		}
		return moveFileEx(src, dst)
	})

	if err := atomicReplace(target, strings.NewReader(`{"v":2}`)); err != nil {
		t.Fatalf("a transient denial was not retried: %v", err)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3 (two denials, then success)", attempts)
	}
	if want := replaceBackoff[:2]; !equalDurations(*slept, want) {
		t.Fatalf("backoff = %v, want %v", *slept, want)
	}
	// The retry must not report a success it did not achieve. This is the half that a retry loop
	// gets wrong silently: an error that stops appearing is not the same as a write that happened.
	data, err := readShared(target)
	if err != nil || string(data) != `{"v":2}` {
		t.Fatalf("content = %q (%v): the retry reported success without landing the write", data, err)
	}
}

// ERROR_SHARING_VIOLATION is the other transient face of the same coincidence.
//
// MUTATION THAT REDDENS IT: drop errorSharingViolation from isTransientSharing. The call then fails
// on the first attempt with the denial unretried.
func TestReplaceRetriesASharingViolation(t *testing.T) {
	target := seedFile(t)
	captureSleeps(t)

	attempts := 0
	injectReplace(t, func(src, dst string) error {
		attempts++
		if attempts == 1 {
			return errorSharingViolation
		}
		return moveFileEx(src, dst)
	})

	if err := atomicReplace(target, strings.NewReader(`{"v":2}`)); err != nil {
		t.Fatalf("a sharing violation was not retried: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
}

// Everything that is NOT a sharing coincidence fails on the FIRST attempt. Asserted in ATTEMPTS
// rather than wall clock, so the result does not depend on how busy the box is.
//
// MUTATION THAT REDDENS IT: make isTransientSharing return true unconditionally. An ACL fault or a
// full disk then burns the whole budget pretending to be a coincidence, and attempts becomes 5.
func TestReplaceDoesNotRetryANonTransientError(t *testing.T) {
	target := seedFile(t)
	slept := captureSleeps(t)

	attempts := 0
	injectReplace(t, func(_, _ string) error {
		attempts++
		return syscall.EINVAL
	})

	if err := atomicReplace(target, strings.NewReader(`{"v":2}`)); err == nil {
		t.Fatal("a non-transient error was swallowed")
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1: an ACL fault or a full disk must not burn the retry budget", attempts)
	}
	if len(*slept) != 0 {
		t.Fatalf("slept %v before giving up on a non-transient error", *slept)
	}
}

// The bound holds, the schedule is exactly what the comment claims, and the ORIGINAL error survives
// it: retry may delay a failure, it may never mask one. Zero wall time.
//
// MUTATION THAT REDDENS IT: wrap the final return in fmt.Errorf("persist: %v", err) -- a %v wrap
// discards the errno, so errors.Is stops seeing ERROR_ACCESS_DENIED and a caller can no longer tell
// a sharing denial from a disk fault. This is the mutation worth having: the loop would still look
// correct and the failure would still be loud, but it would have lost the one field that names it.
func TestReplaceGivesUpLoudlyWithTheRealError(t *testing.T) {
	target := seedFile(t)
	slept := captureSleeps(t)

	attempts := 0
	injectReplace(t, func(_, _ string) error {
		attempts++
		return syscall.ERROR_ACCESS_DENIED
	})

	err := atomicReplace(target, strings.NewReader(`{"v":2}`))
	if err == nil {
		t.Fatal("a permanent denial reported success")
	}
	if !errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
		t.Fatalf("the original errno did not survive the retry: %v", err)
	}
	if attempts != len(replaceBackoff)+1 {
		t.Fatalf("attempts = %d, want %d", attempts, len(replaceBackoff)+1)
	}
	if !equalDurations(*slept, replaceBackoff) {
		t.Fatalf("backoff = %v, want %v", *slept, replaceBackoff)
	}
	// ~130ms is the claim in the comment. Assert the SUM of the schedule, not the clock.
	var total time.Duration
	for _, d := range *slept {
		total += d
	}
	if total > 200*time.Millisecond {
		t.Fatalf("backoff sums to %v, which is not the ~130ms bound the comment promises", total)
	}
}

// TestAReaderBlocksTheUNRETRIEDReplace records the constraint the retry exists to handle, and it is
// deliberately an assertion of a LIMITATION rather than of a capability.
//
// Measured by prangl on 2026-08-04, the full matrix:
//
//	no reader     + MoveFileEx    SUCCEEDS
//	os.Open       + MoveFileEx    FAILS: Access is denied
//	SHARE_DELETE  + MoveFileEx    FAILS: Access is denied   <- this test
//	no reader     + ReplaceFile   SUCCEEDS
//	os.Open       + ReplaceFile   FAILS: file in use
//	SHARE_DELETE  + ReplaceFile   SUCCEEDS
//
// MoveFileExW will not replace an open destination even when every handle grants FILE_SHARE_DELETE.
// If this ever fails, MoveFileExW's behaviour changed and the retry above may be unnecessary.
//
// It asserts against moveFileEx, the UNRETRIED primitive, rather than against atomicReplace -- which
// is where this departs from prangl's version. Testing the retried path would hold a reader through
// the whole backoff window and spend it, making a control that sleeps to prove a fact about a
// syscall that does not.
func TestAReaderBlocksTheUNRETRIEDReplace(t *testing.T) {
	target := seedFile(t)
	source := filepath.Join(filepath.Dir(target), "incoming.tmp")
	if err := os.WriteFile(source, []byte(`{"v":2}`), 0o600); err != nil {
		t.Fatal(err)
	}

	shared, err := openShared(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := moveFileEx(source, target); err == nil {
		shared.Close()
		t.Fatal("a shared reader no longer blocks MoveFileExW -- re-measure the matrix above; the " +
			"retry that depends on this constraint may now be unnecessary")
	}
	shared.Close()

	// And the property that must hold regardless: once the reader lets go, the write lands.
	if err := moveFileEx(source, target); err != nil {
		t.Fatalf("replace failed with no reader holding the file: %v", err)
	}
	data, err := readShared(target)
	if err != nil || string(data) != `{"v":2}` {
		t.Fatalf("content after replace = %q, %v", data, err)
	}
}

func equalDurations(got, want []time.Duration) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
