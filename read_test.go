package pstate

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// A MISSING FILE IS AN EMPTY STORE, NOT A FAULT -- and that reading survives the move off
// os.ReadFile. This control exists because the swap to readShared changed how the not-exist error is
// PRODUCED, not how it is handled: on Windows it now comes from syscall.CreateFile rather than from
// os.Open. Nothing else in the package distinguishes "never written" from "unreadable", so a break
// here would surface only as a first run that fails on a fresh store path.
//
// MUTATION THAT REDDENS IT: wrap openShared's error with fmt.Errorf("open %s: %v", path, err). A %v
// wrap discards the errno, os.IsNotExist stops matching, and Open on a fresh path fails.
//
// MUTATION THAT DID NOT REDDEN IT, recorded because a surviving mutation is a finding and not a
// footnote: returning the BARE syscall.Errno instead of the *os.PathError. Both this control and
// TestReadSharedReportsNotExist stayed GREEN, because syscall.Errno satisfies os.IsNotExist and
// errors.Is(err, fs.ErrNotExist) by itself through Errno.Is. The wrapper is therefore NOT what makes
// not-exist work here -- an earlier comment in read_windows.go said it was, and this mutation is what
// caught that. Measured 2026-08-07 with a standalone CreateFile probe.
func TestOpenTreatsAMissingFileAsAnEmptyStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "never-written.json")

	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open on a path that was never written: %v", err)
	}
	snapshot, err := store.Read()
	if err != nil {
		t.Fatalf("Read on a path that was never written: %v", err)
	}
	if snapshot.Len() != 0 || snapshot.Version() != 0 {
		t.Fatalf("empty store = len %d, version %d, want 0, 0", snapshot.Len(), snapshot.Version())
	}
}

// The two ways a read can fail must stay different things. A missing file is a fact; anything else is
// a fault and must reach the caller as one.
//
// MUTATION THAT REDDENS IT: make readSnapshot return an empty Snapshot for ANY read error rather
// than only for not-exist. A store that cannot be read then presents as an empty one -- an unreadable
// state reported as a clean state, which is the failure this court has paid for elsewhere.
func TestReadDistinguishesMissingFromUnreadable(t *testing.T) {
	dir := t.TempDir()

	// A directory where a file is expected: present, and not readable as a store.
	path := filepath.Join(dir, "state.json")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("a state path that is a directory was reported as an empty store")
	}

	// And the negative half, so this cannot pass by refusing everything.
	if _, err := Open(filepath.Join(dir, "absent.json")); err != nil {
		t.Fatalf("an absent path must be an empty store, not an error: %v", err)
	}
}

// readShared must report a missing file the way every caller in this package expects, including
// through errors.Is. Asserted directly rather than only through Open, so a future caller does not
// have to rediscover the contract.
func TestReadSharedReportsNotExist(t *testing.T) {
	_, err := readShared(filepath.Join(t.TempDir(), "absent.json"))
	if err == nil {
		t.Fatal("reading an absent file reported success")
	}
	if !os.IsNotExist(err) {
		t.Fatalf("os.IsNotExist = false for %v", err)
	}
	// The modern spelling of the same question. Both must hold: call sites use each.
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("errors.Is(err, fs.ErrNotExist) = false for %v", err)
	}
}
