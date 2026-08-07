package pstate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const fileSchema = 1

// Entry is one key/value result. JSON field order is stable.
type Entry struct {
	Key   string `json:"key"`
	Value Value  `json:"value"`
}

// diskState is the store file. Epoch is omitempty so a file written before change-streams existed
// still decodes, and so a store that has never committed carries no identity it did not earn: the
// epoch is minted by the first write, not by reading.
type diskState struct {
	Schema   int     `json:"schema"`
	Revision uint64  `json:"revision"`
	Epoch    string  `json:"epoch,omitempty"`
	Entries  []Entry `json:"entries"`
}

// Store is a process-safe file-backed state store. Each mutation takes an
// exclusive sidecar lock, reloads the latest snapshot, and durably replaces the
// file, preventing lost updates between independent heartbeat invocations.
type Store struct{ path string }

// Open validates path and its current contents. A missing file is an empty store.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("pstate: store path is empty")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("pstate: resolve store path: %w", err)
	}
	s := &Store{path: absolute}
	if _, err := s.Read(); err != nil {
		return nil, err
	}
	return s, nil
}

// Path returns the absolute backing file path.
func (s *Store) Path() string { return s.path }

// Read returns a consistent immutable snapshot.
func (s *Store) Read() (Snapshot, error) {
	snapshot, _, err := s.ReadAt()
	return snapshot, err
}

// ReadAt returns a consistent immutable snapshot AND the point in the change stream it was taken at.
//
// A SNAPSHOT WITHOUT ITS POSITION CANNOT BE THE BASELINE OF A PATCH STREAM. A reader that loads
// state and then applies changes to it is asserting that the first change it applies is the one that
// immediately followed the state it loaded, and nothing in a bare Snapshot can support that claim.
//
// THE READ PATH TAKES NO LOCK, AND THAT IS A CORRECTNESS ARGUMENT RATHER THAN A SHORTCUT.
// It used to take the same LockFileEx the writers take -- flag 0x2, EXCLUSIVE, with no
// LOCKFILE_FAIL_IMMEDIATELY and no deadline. King g3 measured what that costs: 11.06 seconds of
// contended wait inside Open(), success 99ms after the holder released, negative control 0.00s. A
// reader therefore serialised against every writer AND every other reader, unbounded, with no error
// for a caller to handle, and it did so at CONSTRUCTION -- before any caller could hold anything.
//
// The lock bought nothing on this path. writeSnapshot ends in an atomic replace, so the file a
// reader opens is always a whole revision: it sees the state before that replace or the state after
// it, never a mixture, because the bytes of a revision are assembled in a temporary file and swapped
// in as one operation. That is the same property the lock was being asked to provide, and the file
// already had it. What the lock added was the ability for a reader to make a writer wait, which is
// the exact inversion a follower exists to avoid.
//
// So the pair below is consistent for the same reason a single read is: it reads one file once.
// Store.Apply still takes the lock, because a read-modify-write genuinely needs one.
//
// A reader can still momentarily fail a writer's MoveFileExW by holding the destination open -- that
// is measured and unavoidable -- which is why readShared grants FILE_SHARE_DELETE and why
// replaceFile retries. Those two make a reader HARMLESS to a writer. Taking the writers' lock made
// it the opposite.
func (s *Store) ReadAt() (Snapshot, Position, error) {
	snapshot, epoch, err := readSnapshot(s.path)
	if err != nil {
		return Snapshot{}, Position{}, err
	}
	return snapshot, Position{Wire: Wire, Epoch: epoch, Revision: snapshot.version}, nil
}

// Get reads key from a consistent snapshot.
func (s *Store) Get(key string) (Value, bool, error) {
	snapshot, err := s.Read()
	if err != nil {
		return Value{}, false, err
	}
	value, ok := snapshot.Get(key)
	return value, ok, nil
}

// Set atomically writes key. Setting an equal value is a no-op.
func (s *Store) Set(key string, value Value) (Snapshot, error) {
	return s.Apply(Patch{}.Set(key, value))
}

// Delete atomically deletes key. Deleting an absent key is a no-op.
func (s *Store) Delete(key string) (Snapshot, error) { return s.Apply(Patch{}.Delete(key)) }

// Apply atomically commits a patch against the latest on-disk snapshot. A patch
// with no net change does not rewrite the file or advance its revision.
//
// A COMMIT THAT CHANGES NOTHING PUBLISHES NOTHING, and that is what makes the revision a usable
// stream position rather than a write counter: the sequence a follower folds is exactly the sequence
// of states the store has been in. Break this and every "provably next" claim in journal.go weakens
// to "next by arrival order".
//
// On success the change is appended to the journal. If the state commits but the journal does not,
// the returned error wraps ErrJournal and the returned snapshot is the committed one: the caller's
// data is safe, and every follower will take ErrGap and re-snapshot rather than miss the change.
func (s *Store) Apply(patch Patch) (Snapshot, error) {
	var result Snapshot
	var journalErr error
	err := s.withLock(func() error {
		current, epoch, err := readSnapshot(s.path)
		if err != nil {
			return err
		}
		next := current.tree.Apply(patch)
		if treesEqual(current.tree, next) {
			result = current
			return nil
		}
		if epoch == "" {
			// Minted by the first write this store ever commits, and carried in the state file from
			// then on. A store whose file is deleted and rebuilt gets a NEW epoch, which is the only
			// thing that lets a follower tell a rebuilt store from an advanced one -- the revision
			// alone would restart at a number it has already seen and folded.
			if epoch, err = newEpoch(); err != nil {
				return err
			}
		}
		result = Snapshot{tree: next, version: current.version + 1}
		if err := writeSnapshot(s.path, result, epoch); err != nil {
			return err
		}
		// AFTER the state has landed. See appendChange: the other order can announce a transaction
		// that no state contains, and nothing downstream could detect it.
		if err := appendChange(s.path, Change{
			Wire: Wire, Epoch: epoch, From: current.version, To: result.version, Patch: patch,
		}); err != nil {
			journalErr = fmt.Errorf("%w: %v", ErrJournal, err)
		}
		return nil
	})
	if err != nil {
		return result, err
	}
	return result, journalErr
}

func (s *Store) withLock(action func() error) error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("pstate: create store directory: %w", err)
	}
	lock, err := os.OpenFile(s.path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("pstate: open lock: %w", err)
	}
	defer lock.Close()
	if err := lockFile(lock); err != nil {
		return fmt.Errorf("pstate: acquire lock: %w", err)
	}
	defer unlockFile(lock)
	return action()
}

func readSnapshot(path string) (Snapshot, string, error) {
	// readShared, never os.ReadFile: on Windows a reader that does not grant FILE_SHARE_DELETE can
	// fail a concurrent atomic replace. See read_windows.go.
	data, err := readShared(path)
	if err != nil {
		if os.IsNotExist(err) {
			return Snapshot{}, "", nil
		}
		return Snapshot{}, "", fmt.Errorf("pstate: read store: %w", err)
	}
	var state diskState
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&state); err != nil {
		return Snapshot{}, "", fmt.Errorf("pstate: decode store: %w", err)
	}
	if err := ensureEOF(decoder); err != nil {
		return Snapshot{}, "", fmt.Errorf("pstate: decode store: %w", err)
	}
	if state.Schema != fileSchema {
		return Snapshot{}, "", fmt.Errorf("pstate: unsupported store schema %d", state.Schema)
	}
	var tree Tree
	for _, entry := range state.Entries {
		if _, exists := tree.Get(entry.Key); exists {
			return Snapshot{}, "", fmt.Errorf("pstate: duplicate key %q", entry.Key)
		}
		tree = tree.Set(entry.Key, entry.Value)
	}
	return Snapshot{tree: tree, version: state.Revision}, state.Epoch, nil
}

func writeSnapshot(path string, snapshot Snapshot, epoch string) error {
	state := diskState{Schema: fileSchema, Revision: snapshot.version, Epoch: epoch,
		Entries: make([]Entry, 0, snapshot.Len())}
	snapshot.Range(func(key string, value Value) bool {
		state.Entries = append(state.Entries, Entry{Key: key, Value: value})
		return true
	})
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(state); err != nil {
		return fmt.Errorf("pstate: encode store: %w", err)
	}
	if err := atomicReplace(path, bytes.NewReader(buffer.Bytes())); err != nil {
		return fmt.Errorf("pstate: persist store: %w", err)
	}
	return nil
}
