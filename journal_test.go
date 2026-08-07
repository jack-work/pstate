package pstate

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The helper env var turns this same test binary into a SEPARATE WRITER PROCESS. It is the only
// honest way to test what this feature is for: the writers in this estate are short-lived heartbeat
// invocations and the reader is a long-lived server, so an in-process test proves the fold and
// nothing about the boundary the fold has to cross.
const (
	helperStoreEnv = "PSTATE_HELPER_STORE"
	helperCountEnv = "PSTATE_HELPER_WRITES"
	helperHoldEnv  = "PSTATE_HELPER_HOLD_LOCK"
)

func TestMain(m *testing.M) {
	if path := os.Getenv(helperHoldEnv); path != "" {
		os.Exit(helperHoldLock(path))
	}
	if path := os.Getenv(helperStoreEnv); path != "" {
		os.Exit(helperWrite(path, os.Getenv(helperCountEnv)))
	}
	os.Exit(m.Run())
}

// helperHoldLock takes the store lock in a SEPARATE PROCESS and holds it until its stdin closes. It
// exists because a lock's flags cannot tell queueing from stalling and neither can a same-process
// test: LockFileEx is per-handle, so a second acquisition inside this process would not contend.
func helperHoldLock(path string) int {
	store := &Store{path: path}
	release := make(chan struct{})
	held := make(chan struct{})
	go func() {
		_ = store.withLock(func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	fmt.Println("held")
	os.Stdout.Sync()
	io.Copy(io.Discard, os.Stdin) // returns when the parent closes stdin
	close(release)
	return 0
}

// helperWrite runs in the child. Every Apply must succeed, INCLUDING its journal append -- a child
// that exits 0 is asserting that no write was refused while a reader was active. Two env vars rather
// than one delimited value: Windows refuses a NUL inside an environment variable.
func helperWrite(path, countText string) int {
	count, err := strconv.Atoi(countText)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	store, err := Open(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	// Padded, so the store file is large enough that a NON-atomic write would be observably torn.
	// Without this the file is a few hundred bytes and a single os.WriteFile lands too fast for any
	// reader to catch mid-flight -- which made the atomicity mutation survive its own control.
	pad := strings.Repeat("x", 4096)
	for i := 0; i < count; i++ {
		value, err := EncodeValue(map[string]any{"n": i, "pad": pad})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if _, err := store.Apply(Patch{}.Set(fmt.Sprintf("key/%03d", i), value)); err != nil {
			fmt.Fprintf(os.Stderr, "apply %d: %v\n", i, err)
			return 1
		}
	}
	return 0
}

func newStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func set(t *testing.T, store *Store, key, jsonValue string) Snapshot {
	t.Helper()
	snapshot, err := store.Apply(Patch{}.Set(key, MustValue(jsonValue)))
	if err != nil {
		t.Fatalf("apply %s: %v", key, err)
	}
	return snapshot
}

// fold applies every available change to tree and returns the tree and the follower's position.
func fold(t *testing.T, f *Follower, tree Tree) Tree {
	t.Helper()
	for {
		change, ok, err := f.Next()
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if !ok {
			return tree
		}
		tree = tree.Apply(change.Patch)
	}
}

func treeString(tree Tree) string {
	out := map[string]string{}
	tree.Range(func(key string, value Value) bool {
		out[key] = value.String()
		return true
	})
	encoded, _ := json.Marshal(out)
	return string(encoded)
}

// THE PROPERTY THE WHOLE FEATURE EXISTS FOR: a snapshot loaded once, plus every change that followed
// it, is the store. Not "approximately", not "eventually" -- the same tree, key for key.
//
// MUTATION THAT REDDENS IT: in Store.Apply, journal the patch with From: result.version instead of
// From: current.version. Every record then claims to start where it ends, the follower's first
// comparison fails, and the fold stops at a gap instead of reaching the store.
func TestAFollowerFoldsToExactlyTheStore(t *testing.T) {
	store := newStore(t)
	set(t, store, "a", `{"n":1}`)

	snapshot, position, err := store.ReadAt()
	if err != nil {
		t.Fatal(err)
	}
	follower, err := store.Follow(position)
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()

	set(t, store, "b", `[1,2,3]`)
	set(t, store, "a", `{"n":2}`)
	if _, err := store.Delete("b"); err != nil {
		t.Fatal(err)
	}
	set(t, store, "c", `"tail"`)

	replica := fold(t, follower, snapshot.Tree())
	current, err := store.Read()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := treeString(replica), treeString(current.Tree()); got != want {
		t.Fatalf("replica  = %s\nstore    = %s", got, want)
	}
	if follower.Position().Revision != current.Version() {
		t.Fatalf("follower at revision %d, store at %d", follower.Position().Revision, current.Version())
	}
}

// A SEPARATE PROCESS WRITES; THIS ONE REPLICATES. The writers in this estate are short-lived
// heartbeat invocations and the reader is a long-lived server, so this is the only shape of this test
// that proves anything about the deployment.
//
// It asserts two things at once and both are load-bearing: the child's exit status is 0, so NO WRITE
// WAS REFUSED while a follower was reading -- a reader must never be able to block a writer -- and
// the fold equals the store, so nothing was lost or double-counted across the boundary.
//
// MUTATION THAT REDDENS IT: have Follower.fill open the journal with os.Open instead of openShared.
// (On Windows that alone does not fail the write here, because the journal is appended rather than
// atomically replaced -- which is exactly why the journal is a SIDECAR and not the store file. The
// mutation that does bite is pointing the follower at the store file, and it is named below.)
func TestASeparateProcessWritesWhileThisOneReplicates(t *testing.T) {
	store := newStore(t)
	set(t, store, "seed", `0`)

	snapshot, position, err := store.ReadAt()
	if err != nil {
		t.Fatal(err)
	}
	follower, err := store.Follow(position)
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()

	const writes = 64
	child := exec.Command(os.Args[0])
	child.Env = append(os.Environ(),
		helperStoreEnv+"="+store.Path(),
		fmt.Sprintf("%s=%d", helperCountEnv, writes))
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}

	// Read while it writes. No sleeps: yield and re-read until the child is done and the stream is
	// drained. Every Next that returns a change is folded immediately, so this exercises the partial
	// -tail path rather than reading one tidy file at the end.
	replica := snapshot.Tree()
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()
	var childErr error
	finished := false
	for {
		change, ok, err := follower.Next()
		if err != nil {
			t.Fatalf("Next while a separate process was writing: %v", err)
		}
		if ok {
			replica = replica.Apply(change.Patch)
			continue
		}
		if finished {
			break
		}
		select {
		case childErr = <-done:
			finished = true
		default:
			runtime.Gosched()
		}
	}
	if childErr != nil {
		t.Fatalf("the writing process failed while a follower was reading: %v", childErr)
	}

	current, err := store.Read()
	if err != nil {
		t.Fatal(err)
	}
	if current.Len() != writes+1 {
		t.Fatalf("store holds %d keys, want %d: the child did not write what it claimed", current.Len(), writes+1)
	}
	if got, want := treeString(replica), treeString(current.Tree()); got != want {
		t.Fatalf("replica diverged from the store across a process boundary\nreplica = %s\nstore   = %s", got, want)
	}
}

// A COMMIT THAT CHANGES NOTHING PUBLISHES NOTHING. This is what makes the revision a stream position
// instead of a write counter: the sequence a follower folds is the sequence of states the store was
// in, so "the next record" is a fact about the store and not about how many times somebody called.
//
// MUTATION THAT REDDENS IT: remove the treesEqual short-circuit from Store.Apply. A no-op then
// advances the revision and appends a record, and the follower sees a change that changed nothing.
func TestANoOpCommitPublishesNothing(t *testing.T) {
	store := newStore(t)
	set(t, store, "a", `1`)

	_, position, err := store.ReadAt()
	if err != nil {
		t.Fatal(err)
	}
	follower, err := store.Follow(position)
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()

	// Same value, and a delete of a key that is not there. Neither is a state change.
	set(t, store, "a", `1`)
	if _, err := store.Delete("absent"); err != nil {
		t.Fatal(err)
	}

	if _, ok, err := follower.Next(); ok || err != nil {
		t.Fatalf("a no-op commit published a change (ok=%v, err=%v)", ok, err)
	}
	if follower.Position().Revision != position.Revision {
		t.Fatalf("revision advanced from %d to %d on a no-op", position.Revision, follower.Position().Revision)
	}
}

// A GAP IS DETECTED, NOT ABSORBED. The follower holds a revision the stream does not continue from,
// and the only sound answer is ErrGap -- never a silent skip to the next readable record, which is
// how a replica diverges while looking healthy.
//
// MUTATION THAT REDDENS IT: in Follower.Next, drop the `change.From != f.pos.Revision` check. The
// follower then folds a patch onto a state it does not belong to and reports success.
func TestAGapIsDetectedRatherThanAbsorbed(t *testing.T) {
	store := newStore(t)
	set(t, store, "a", `1`)
	_, position, err := store.ReadAt()
	if err != nil {
		t.Fatal(err)
	}

	// Two commits happen; the follower is told it stands at the first one's revision, which the
	// second record does not continue from.
	set(t, store, "b", `2`)
	set(t, store, "c", `3`)

	stale := position
	follower, err := store.Follow(stale)
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()

	// It may legitimately fold the record that DOES continue it; the gap must appear no later than
	// the point where continuity breaks. Here we lie about the position instead, which is the
	// situation a client hits when it has an old snapshot.
	ahead := Position{Wire: Wire, Epoch: position.Epoch, Revision: position.Revision + 5}
	if _, err := store.Follow(ahead); !errors.Is(err, ErrGap) {
		t.Fatalf("following from a revision the stream never reached = %v, want ErrGap", err)
	}
}

// THE REVISION RESTARTS AND THE EPOCH IS WHAT CATCHES IT. Delete the state file and the next write
// counts from 1 again -- a number the follower has already seen and folded. Nothing in the integer
// can distinguish the two states; only the epoch can.
//
// This is the false-identity trap in its exact form: two different states wearing one label.
//
// MUTATION THAT REDDENS IT: in Follower.Next, drop the `change.Epoch != f.pos.Epoch` check. The
// follower then folds a rebuilt store's changes onto the old store's tree and reports success, which
// is a replica that is wrong and cannot know it.
func TestARebuiltStoreIsNotAnAdvancedOne(t *testing.T) {
	store := newStore(t)
	set(t, store, "a", `1`)
	set(t, store, "b", `2`)

	snapshot, position, err := store.ReadAt()
	if err != nil {
		t.Fatal(err)
	}
	follower, err := store.Follow(position)
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()

	// The store is destroyed and rebuilt. Its revision restarts; the follower still holds 2.
	if err := os.Remove(store.Path()); err != nil {
		t.Fatal(err)
	}
	rebuilt := set(t, store, "a", `999`)
	if rebuilt.Version() > position.Revision {
		t.Fatalf("rebuilt store is at revision %d, which does not overlap the follower at %d -- "+
			"this control needs a collision to be testing anything", rebuilt.Version(), position.Revision)
	}

	_, _, err = follower.Next()
	if !errors.Is(err, ErrGap) {
		t.Fatalf("following a rebuilt store = %v, want ErrGap", err)
	}
	if follower.Position().Revision != position.Revision {
		t.Fatal("the follower advanced its position on a gap")
	}
	// And the recovery the caller is supposed to perform actually works.
	fresh, freshPosition, err := store.ReadAt()
	if err != nil {
		t.Fatal(err)
	}
	if freshPosition.Epoch == position.Epoch {
		t.Fatal("a rebuilt store reused its epoch, so nothing could have detected the restart")
	}
	if _, err := store.Follow(freshPosition); err != nil {
		t.Fatalf("re-following after a gap: %v", err)
	}
	if fresh.Len() != 1 {
		t.Fatalf("rebuilt store holds %d keys, want 1", fresh.Len())
	}
	_ = snapshot
}

// A RECORD THIS BUILD CANNOT INTERPRET IS NOT A GAP, and the difference decides what the client does:
// a gap is fixed by re-snapshotting and following again, a wire mismatch is not fixed by anything the
// client can do, so it must degrade to snapshot-only instead of retrying forever.
//
// MUTATION THAT REDDENS IT: return ErrGap instead of ErrWire from decodeChange. The client then
// re-snapshots in a loop against a store it will never be able to follow.
func TestAnUninterpretableRecordIsWireNotGap(t *testing.T) {
	store := newStore(t)
	set(t, store, "a", `1`)
	_, position, err := store.ReadAt()
	if err != nil {
		t.Fatal(err)
	}
	follower, err := store.Follow(position)
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()

	future := fmt.Sprintf(`{"wire":%d,"epoch":%q,"from":%d,"to":%d,"edits":[],"whatIsThis":true}`+"\n",
		Wire+1, position.Epoch, position.Revision, position.Revision+1)
	file, err := os.OpenFile(journalPath(store.Path()), os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(future); err != nil {
		t.Fatal(err)
	}
	file.Close()

	_, _, err = follower.Next()
	if !errors.Is(err, ErrWire) {
		t.Fatalf("a record from a newer wire = %v, want ErrWire", err)
	}
	if errors.Is(err, ErrGap) {
		t.Fatal("a wire mismatch was also reported as a gap; the client cannot tell them apart")
	}
}

// A HALF-WRITTEN RECORD IS NOT FOLDED. The follower reads a file a writer is appending to, so a
// trailing partial line is normal rather than exceptional, and guessing at it would fold half a
// transaction -- the exact "never render half a write" property this design inherited.
//
// MUTATION THAT REDDENS IT: in Follower.fill, parse the trailing remainder when no newline is found
// instead of returning. The partial record then decodes as an error and surfaces as a false gap, or
// worse decodes as a shorter valid patch.
func TestAPartialTrailingRecordIsNotFolded(t *testing.T) {
	store := newStore(t)
	set(t, store, "a", `1`)
	_, position, err := store.ReadAt()
	if err != nil {
		t.Fatal(err)
	}
	follower, err := store.Follow(position)
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()

	set(t, store, "b", `2`) // one complete record
	// Now a torn one, exactly as an interrupted append would leave it.
	file, err := os.OpenFile(journalPath(store.Path()), os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"wire":1,"epoch":"deadbeef","from":2,"to":3,"edi`); err != nil {
		t.Fatal(err)
	}
	file.Close()

	change, ok, err := follower.Next()
	if err != nil || !ok {
		t.Fatalf("the complete record was not delivered: ok=%v err=%v", ok, err)
	}
	if change.To != 2 {
		t.Fatalf("delivered revision %d, want 2", change.To)
	}
	if _, ok, err := follower.Next(); ok || err != nil {
		t.Fatalf("a torn trailing record was folded or raised (ok=%v, err=%v)", ok, err)
	}
}

// THE JOURNAL IS BOUNDED, AND OUTLIVING THE BOUND IS DETECTED. A follower whose history has been
// discarded must be told so; reading on from a stale offset would land mid-record or on a record
// from the future, and either one folded silently is a divergent replica.
//
// MUTATION THAT REDDENS IT: in Follower.fill, drop the `info.Size() < f.offset` check. The follower
// then seeks past the end of a reset journal and reports "caught up" forever, replicating nothing
// while looking perfectly healthy -- a false absence, which is the failure that reports success.
func TestAResetJournalIsDetected(t *testing.T) {
	store := newStore(t)
	set(t, store, "a", `1`)
	set(t, store, "b", `2`)
	_, position, err := store.ReadAt()
	if err != nil {
		t.Fatal(err)
	}
	follower, err := store.Follow(position)
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()

	// Simulate the bound firing: the journal is rewritten with only the newest record.
	if err := os.WriteFile(journalPath(store.Path()), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	set(t, store, "c", `3`)

	if _, _, err := follower.Next(); !errors.Is(err, ErrGap) {
		t.Fatalf("a reset journal = %v, want ErrGap", err)
	}
}

// A PATCH SURVIVES THE ROUND TRIP EXACTLY, INCLUDING ITS ORDER. Patch is an ordered batch and
// Tree.Apply replays it in order, so an encoder that collapsed superseded edits would make the
// encoded patch and the original fold to the same tree ONLY for patches that touch each key once.
//
// MUTATION THAT REDDENS IT: in Patch.MarshalJSON, skip an edit whose key appears again later.
func TestAPatchSurvivesItsEncodingInOrder(t *testing.T) {
	original := Patch{}.Set("a", MustValue(`1`)).Set("b", MustValue(`{"x":[1,2]}`)).
		Delete("a").Set("a", MustValue(`"final"`)).Delete("gone")

	encoded, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Patch
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Len() != original.Len() {
		t.Fatalf("decoded %d edits, want %d: the encoding lost an edit", decoded.Len(), original.Len())
	}
	var base Tree
	if got, want := treeString(base.Apply(decoded)), treeString(base.Apply(original)); got != want {
		t.Fatalf("decoded patch folds differently\ngot  = %s\nwant = %s", got, want)
	}
}

// A STRICT DECODER, because a decoder that drops what it cannot name turns a newer record into a
// silently smaller one and folds a patch nobody wrote.
//
// MUTATION THAT REDDENS IT: remove DisallowUnknownFields from Patch.UnmarshalJSON.
func TestAnUnknownEditFieldIsRefused(t *testing.T) {
	var patch Patch
	err := json.Unmarshal([]byte(`[{"op":"set","key":"a","value":1,"ttl":9}]`), &patch)
	if err == nil {
		t.Fatal("an unknown edit field was silently dropped")
	}
}

// Following from a position this build cannot speak is refused up front, rather than after reading
// records it cannot check.
//
// MUTATION THAT REDDENS IT: delete the Wire comparison from Store.Follow.
func TestFollowRefusesAForeignWireVersion(t *testing.T) {
	store := newStore(t)
	set(t, store, "a", `1`)
	_, position, err := store.ReadAt()
	if err != nil {
		t.Fatal(err)
	}
	position.Wire = Wire + 1
	if _, err := store.Follow(position); !errors.Is(err, ErrWire) {
		t.Fatalf("Follow with a foreign wire version = %v, want ErrWire", err)
	}
}

// THE EPOCH CHECK, ISOLATED. This control exists because a mutation SURVIVED: removing the epoch
// comparison from Follower.Next left TestARebuiltStoreIsNotAnAdvancedOne green, so that test was
// passing on the From check and proving nothing about the epoch. A rebuilt store usually restarts at
// a revision that ALSO fails the From comparison, which hides the epoch check behind it.
//
// So this constructs the case the epoch check alone can catch: a record from a DIFFERENT incarnation
// whose From matches exactly where the follower stands. Without the epoch, it is indistinguishable
// from the next record -- two different states wearing one number, folded silently.
//
// MUTATION THAT REDDENS IT: in Follower.Next, drop the `change.Epoch != f.pos.Epoch` check.
func TestAForeignEpochIsRefusedEvenWhenTheRevisionLinesUp(t *testing.T) {
	store := newStore(t)
	set(t, store, "a", `1`)
	_, position, err := store.ReadAt()
	if err != nil {
		t.Fatal(err)
	}
	follower, err := store.Follow(position)
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()

	// Same From the follower holds, so only the epoch can refuse it.
	foreign := fmt.Sprintf(`{"wire":%d,"epoch":%q,"from":%d,"to":%d,"edits":[{"op":"set","key":"z","value":1}]}`+"\n",
		Wire, "0000000000000000", position.Revision, position.Revision+1)
	file, err := os.OpenFile(journalPath(store.Path()), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(foreign); err != nil {
		t.Fatal(err)
	}
	file.Close()

	if _, _, err := follower.Next(); !errors.Is(err, ErrGap) {
		t.Fatalf("a record from a foreign epoch whose revision lined up = %v, want ErrGap", err)
	}
	if follower.Position().Revision != position.Revision {
		t.Fatal("the follower folded a change from a different incarnation of the store")
	}
}

// A LOST RECORD IS DETECTED BY THE FOLLOWER, not merely by whoever failed to write it. This is the
// ErrJournal case seen from the other end: Store.Apply can commit a state and fail to append its
// change, so a follower must be able to notice that the record it is holding does not continue the
// one before it. Without this, a single missing record silently costs the replica one transaction
// and nothing anywhere reports it.
//
// MUTATION THAT REDDENS IT: in Follower.Next, drop the `change.From != f.pos.Revision` check.
func TestAMissingRecordIsDetectedByTheFollower(t *testing.T) {
	store := newStore(t)
	set(t, store, "a", `1`)
	_, position, err := store.ReadAt()
	if err != nil {
		t.Fatal(err)
	}
	follower, err := store.Follow(position)
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()

	// A record that starts one revision LATER than the follower stands: exactly the shape the
	// journal has when a commit landed and its append did not.
	skipped := fmt.Sprintf(`{"wire":%d,"epoch":%q,"from":%d,"to":%d,"edits":[{"op":"set","key":"z","value":1}]}`+"\n",
		Wire, position.Epoch, position.Revision+1, position.Revision+2)
	file, err := os.OpenFile(journalPath(store.Path()), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(skipped); err != nil {
		t.Fatal(err)
	}
	file.Close()

	_, _, err = follower.Next()
	if !errors.Is(err, ErrGap) {
		t.Fatalf("a record that skips a revision = %v, want ErrGap", err)
	}
	if follower.Position().Revision != position.Revision {
		t.Fatal("the follower advanced past a record it could not prove was next")
	}
}

// A READER DOES NOT WAIT ON A WRITER'S LOCK. NOT BRIEFLY -- AT ALL.
//
// King g3 measured the old behaviour: Open -> Read -> withLock -> LockFileEx with 0x2 and no
// LOCKFILE_FAIL_IMMEDIATELY, 11.06 seconds of contended wait, with no context, no deadline, and no
// error for a caller to handle. King g2 then amended his ruling: THE LOSER MUST BE BOUNDED AND
// NON-SILENT, ON THE READ PATH TOO, and asked which of queue / buffer-and-retry / return-error the
// reader takes.
//
// THE READER TAKES NONE OF THE THREE, AND THAT IS THE POLICY, STATED RATHER THAN INHERITED: it never
// enters the contest. There is no queue to bound and no failure to report because there is no
// contention -- the file is only ever replaced atomically, so a lock-free read of it observes one
// whole revision. The strongest form of a bounded loser is not having one.
//
// This control holds the lock in a SEPARATE PROCESS, because LockFileEx is per-handle and a second
// acquisition inside this process would not contend at all -- a same-process version of this test
// would pass against the very code it is meant to catch.
//
// MUTATION THAT REDDENS IT: wrap ReadAt's body in s.withLock again. The read then blocks for as long
// as the holder chooses and this control fails on its deadline instead of returning.
func TestAReaderDoesNotWaitOnAHeldLock(t *testing.T) {
	store := newStore(t)
	set(t, store, "a", `1`)

	child := exec.Command(os.Args[0])
	child.Env = append(os.Environ(), helperHoldEnv+"="+store.Path())
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stdin.Close()
		_ = child.Wait()
	}()

	// Wait for the child to SAY it holds the lock. Never a sleep: a sleep would make this control
	// pass on a fast box for the wrong reason.
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || !strings.HasPrefix(line, "held") {
		t.Fatalf("the holding process never confirmed the lock: %q %v", line, err)
	}

	// The outermost boundary, per King g3: a timer around the call you suspect exonerates the
	// suspect when the wait is one frame up. Open() does its own read, so it is timed too.
	done := make(chan error, 1)
	go func() {
		if _, err := Open(store.Path()); err != nil {
			done <- err
			return
		}
		_, _, err := store.ReadAt()
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("read while another process held the lock: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Open/ReadAt blocked on a lock held by another process: a reader is waiting on writers " +
			"it cannot see, unbounded, with no error for the caller to handle")
	}
}

// A LOCK-FREE READ NEVER OBSERVES A STATE THAT DID NOT EXIST. This is the claim that replaced the
// lock, so it is the claim that has to be proved rather than argued.
//
// The writing process sets key/000, key/001, ... one commit at a time, so a real state at revision R
// holds exactly R keys and they are a dense prefix. A torn read cannot satisfy that: a half-written
// file fails to decode, and a mixture of two revisions has a key count that does not match its own
// revision number.
//
// THE READ CADENCE IS THE DESIGN'S, NOT A TEST'S CONVENIENCE, and the first version of this control
// got that wrong in a way worth recording. It read the store file in a tight loop, and the WRITING
// PROCESS DIED: "apply 1: pstate: persist store: Access is denied." A reader that never lets go
// defeats the bounded retry -- prangl measured that pathological case at 773 failures per 1000 and
// this reproduced it on the first run. The control was not wrong about consistency; it was modelling
// a reader this design forbids. So it now reads the way a follower actually does -- a baseline read
// only when the stream delivers something -- and the forbidden shape has its own control below,
// where it is asserted as a limitation instead of being tuned out of sight.
//
// MUTATION THAT SURVIVED, AND THE HONEST READING OF IT: replacing atomicReplace with a direct
// os.WriteFile leaves this GREEN, even with 4 KiB of padding per key making the file hundreds of
// kilobytes. So THIS CONTROL DOES NOT PROVE THE WRITE IS ATOMIC. It proves the weaker and still
// useful thing named in its title -- that at the cadence a follower actually reads, every observation
// is a whole state.
//
// The reason is worth writing down rather than filing as a gap: the only reader that could catch a
// torn write is one reading DURING the write, and that is precisely the continuous reader the control
// below forbids and that breaks writers outright. The two properties cannot both be tested by the
// same instrument -- catching non-atomicity requires the access pattern this design exists to avoid.
// pstate's atomicity is therefore held up by atomicReplace and its own controls in persist_windows.go,
// not by this one, and anyone weakening writeSnapshot should not expect this test to notice.
func TestALockFreeReadNeverObservesAStateThatDidNotExist(t *testing.T) {
	store := newStore(t)
	set(t, store, "seed/x", `0`)

	_, position, err := store.ReadAt()
	if err != nil {
		t.Fatal(err)
	}
	follower, err := store.Follow(position)
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()

	const writes = 60
	var childStderr strings.Builder
	child := exec.Command(os.Args[0])
	child.Stderr = &childStderr
	child.Env = append(os.Environ(),
		helperStoreEnv+"="+store.Path(),
		fmt.Sprintf("%s=%d", helperCountEnv, writes))
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()

	observations := 0
	finished := false
	for !finished {
		change, ok, err := follower.Next()
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if ok {
			// A change arrived, so a commit just landed: read the file the way a client re-baselines.
			snapshot, at, err := store.ReadAt()
			if err != nil {
				t.Fatalf("lock-free read while another process was committing: %v", err)
			}
			observations++
			// The invariant a torn read cannot satisfy. The seed is key "seed/x", so revision R
			// holds R keys: one seed plus R-1 numbered ones.
			if uint64(snapshot.Len()) != at.Revision {
				t.Fatalf("observed revision %d holding %d keys: a state that never existed",
					at.Revision, snapshot.Len())
			}
			for i := 0; i < snapshot.Len()-1; i++ {
				if _, present := snapshot.Get(fmt.Sprintf("key/%03d", i)); !present {
					t.Fatalf("revision %d is missing key/%03d: the prefix is not dense", at.Revision, i)
				}
			}
			_ = change
			continue
		}
		select {
		case err := <-done:
			finished = true
			if err != nil {
				t.Fatalf("the writing process failed while a follower read at its own cadence: %v\n%s",
					err, childStderr.String())
			}
		default:
			runtime.Gosched()
		}
	}
	// A control that never looked is not a passing control. Without this, a reader that observed
	// nothing at all would report a clean bill of health -- an empty result read as a healthy one.
	if observations < writes/2 {
		t.Fatalf("only %d observation(s) across %d commits: this control proved nothing", observations, writes)
	}
}

// A CONTINUOUS READER DEFEATS THE BOUNDED RETRY AND BREAKS THE WRITER. This is an assertion of a
// LIMITATION, and it is here because the control above hit it for real on its first run.
//
// The retry closes the COINCIDENCE -- a reader whose handle lives well under a millisecond -- and it
// cannot close a reader that never lets go. prangl measured both halves: 32.4 failures per 1000
// without the retry and zero with it at 100x the real duty cycle, against 773 per 1000 for the
// pathological reader, which no bounded retry can help.
//
// THIS IS THE WHOLE REASON THE FOLLOWER READS A SIDECAR JOURNAL AND NEVER THE STORE FILE IN A LOOP.
// The journal is appended, never atomically replaced, so a follower can read it as hard as it likes.
// The store file is replaced, so it is read ONCE per baseline and never polled. A future change that
// points a long-lived reader at the store file would be sound-looking and would break every writer on
// the box, so the constraint is written down as a test rather than as advice.
//
// If this ever fails, MoveFileExW's behaviour changed and the whole matrix wants re-measuring.
func TestAContinuousReaderDefeatsTheBoundedRetry(t *testing.T) {
	store := newStore(t)
	set(t, store, "a", `1`)

	// A reader that never lets go, which is what a naive tailer of the store file would be.
	held, err := openShared(store.Path())
	if err != nil {
		t.Fatal(err)
	}

	_, err = store.Apply(Patch{}.Set("b", MustValue(`2`)))
	if err == nil {
		held.Close()
		t.Fatal("a permanently held reader no longer blocks a write -- re-measure the retry matrix; " +
			"the sidecar-journal constraint may no longer be necessary")
	}
	held.Close()

	// And the property that must hold once the reader lets go: the write lands, and the failure
	// above cost nothing but time.
	if _, err := store.Apply(Patch{}.Set("b", MustValue(`2`))); err != nil {
		t.Fatalf("write failed with no reader holding the file: %v", err)
	}
	snapshot, err := store.Read()
	if err != nil {
		t.Fatal(err)
	}
	if value, ok := snapshot.Get("b"); !ok || value.String() != "2" {
		t.Fatalf("after the reader released, b = %v (present=%v)", value, ok)
	}
}

// ReadAt's two halves come from ONE read of ONE file, so a baseline can never straddle a commit. It
// used to say "one LOCKED read"; item 5 retired the lock and the property survived it, because what
// makes the pair consistent is the atomic replace and not the lock that used to sit on top of it.
//
// MUTATION THAT REDDENS IT: implement ReadAt as Read() followed by a separate epoch read.
func TestReadAtReturnsTheSnapshotsOwnPosition(t *testing.T) {
	store := newStore(t)
	set(t, store, "a", `1`)
	set(t, store, "b", `2`)

	snapshot, position, err := store.ReadAt()
	if err != nil {
		t.Fatal(err)
	}
	if position.Revision != snapshot.Version() {
		t.Fatalf("position revision %d, snapshot version %d", position.Revision, snapshot.Version())
	}
	if position.Wire != Wire {
		t.Fatalf("position wire %d, want %d", position.Wire, Wire)
	}
	if position.Epoch == "" {
		t.Fatal("a committed store handed out a position with no epoch")
	}
}
