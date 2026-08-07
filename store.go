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

type diskState struct {
	Schema   int     `json:"schema"`
	Revision uint64  `json:"revision"`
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
	var snapshot Snapshot
	err := s.withLock(func() error {
		var err error
		snapshot, err = readSnapshot(s.path)
		return err
	})
	return snapshot, err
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
func (s *Store) Apply(patch Patch) (Snapshot, error) {
	var result Snapshot
	err := s.withLock(func() error {
		current, err := readSnapshot(s.path)
		if err != nil {
			return err
		}
		next := current.tree.Apply(patch)
		if treesEqual(current.tree, next) {
			result = current
			return nil
		}
		result = Snapshot{tree: next, version: current.version + 1}
		return writeSnapshot(s.path, result)
	})
	return result, err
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

func readSnapshot(path string) (Snapshot, error) {
	// readShared, never os.ReadFile: on Windows a reader that does not grant FILE_SHARE_DELETE can
	// fail a concurrent atomic replace. See read_windows.go.
	data, err := readShared(path)
	if err != nil {
		if os.IsNotExist(err) {
			return Snapshot{}, nil
		}
		return Snapshot{}, fmt.Errorf("pstate: read store: %w", err)
	}
	var state diskState
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&state); err != nil {
		return Snapshot{}, fmt.Errorf("pstate: decode store: %w", err)
	}
	if err := ensureEOF(decoder); err != nil {
		return Snapshot{}, fmt.Errorf("pstate: decode store: %w", err)
	}
	if state.Schema != fileSchema {
		return Snapshot{}, fmt.Errorf("pstate: unsupported store schema %d", state.Schema)
	}
	var tree Tree
	for _, entry := range state.Entries {
		if _, exists := tree.Get(entry.Key); exists {
			return Snapshot{}, fmt.Errorf("pstate: duplicate key %q", entry.Key)
		}
		tree = tree.Set(entry.Key, entry.Value)
	}
	return Snapshot{tree: tree, version: state.Revision}, nil
}

func writeSnapshot(path string, snapshot Snapshot) error {
	state := diskState{Schema: fileSchema, Revision: snapshot.version, Entries: make([]Entry, 0, snapshot.Len())}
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
