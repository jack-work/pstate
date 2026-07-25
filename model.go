package pstate

import (
	"errors"
	"sync/atomic"
)

// ErrClosed is returned by operations that cannot run after Close begins.
var ErrClosed = errors.New("pstate: model closed")

// Writer persists a point-in-time immutable snapshot.
type Writer interface{ WriteSnapshot(Snapshot) error }

// WriterFunc adapts a function to Writer.
type WriterFunc func(Snapshot) error

// WriteSnapshot calls f(snapshot).
func (f WriterFunc) WriteSnapshot(snapshot Snapshot) error { return f(snapshot) }

// Snapshot is an immutable point-in-time view. Version increases once per
// successfully published Model update or Store transaction.
type Snapshot struct {
	tree    Tree
	version uint64
}

// Version returns the snapshot revision.
func (s Snapshot) Version() uint64 { return s.version }

// Len returns the number of entries.
func (s Snapshot) Len() int { return s.tree.Len() }

// Get looks up key.
func (s Snapshot) Get(key string) (Value, bool) { return s.tree.Get(key) }

// Range visits entries in lexical key order.
func (s Snapshot) Range(yield func(string, Value) bool) { s.tree.Range(yield) }

// Tree returns the immutable tree.
func (s Snapshot) Tree() Tree { return s.tree }

type modelState struct {
	tree    Tree
	version uint64
	closed  bool
}
type flushRequest struct {
	target *modelState
	close  bool
	reply  chan error
}
type errorBox struct{ err error }

// Model provides lock-free snapshots and CAS updates. Its single background
// worker coalesces notifications and calls Writer serially. Use Store for
// coordination between separate processes.
type Model struct {
	state    atomic.Pointer[modelState]
	writer   Writer
	dirty    chan struct{}
	requests chan flushRequest
	done     chan struct{}
	lastErr  atomic.Pointer[errorBox]
	closeErr atomic.Pointer[errorBox]
}

// NewModel starts a model containing initial. A nil writer disables I/O while
// retaining Flush and Close semantics.
func NewModel(initial Tree, writer Writer) *Model {
	m := &Model{writer: writer, dirty: make(chan struct{}, 1), requests: make(chan flushRequest), done: make(chan struct{})}
	m.state.Store(&modelState{tree: initial})
	go m.run()
	return m
}

// Snapshot atomically captures current state without locking.
func (m *Model) Snapshot() Snapshot {
	s := m.state.Load()
	return Snapshot{tree: s.tree, version: s.version}
}

// Len returns the current entry count.
func (m *Model) Len() int { return m.Snapshot().Len() }

// Get looks up key in the current snapshot.
func (m *Model) Get(key string) (Value, bool) { return m.Snapshot().Get(key) }

// Set atomically publishes key and value. Setting an equal value is a no-op.
func (m *Model) Set(key string, value Value) (Snapshot, error) {
	return m.update(func(t Tree) (Tree, bool) {
		if old, ok := t.Get(key); ok && old.Equal(value) {
			return t, false
		}
		return t.Set(key, value), true
	})
}

// Delete atomically removes key. Deleting an absent key is a no-op.
func (m *Model) Delete(key string) (Snapshot, error) {
	return m.update(func(t Tree) (Tree, bool) {
		if _, ok := t.Get(key); !ok {
			return t, false
		}
		return t.Delete(key), true
	})
}

// Apply atomically publishes all edits as one update. A patch with no net
// change does not advance the version.
func (m *Model) Apply(patch Patch) (Snapshot, error) {
	return m.update(func(t Tree) (Tree, bool) {
		if patch.Len() == 0 {
			return t, false
		}
		next := t.Apply(patch)
		return next, !treesEqual(t, next)
	})
}

func (m *Model) update(change func(Tree) (Tree, bool)) (Snapshot, error) {
	for {
		old := m.state.Load()
		if old.closed {
			return Snapshot{tree: old.tree, version: old.version}, ErrClosed
		}
		tree, changed := change(old.tree)
		if !changed {
			return Snapshot{tree: old.tree, version: old.version}, nil
		}
		next := &modelState{tree: tree, version: old.version + 1}
		if m.state.CompareAndSwap(old, next) {
			select {
			case m.dirty <- struct{}{}:
			default:
			}
			return Snapshot{tree: tree, version: next.version}, nil
		}
	}
}

// Flush waits until a snapshot at least as recent as the one captured at call
// start has been persisted successfully.
func (m *Model) Flush() error {
	target := m.state.Load()
	if target.closed {
		return ErrClosed
	}
	return m.request(flushRequest{target: target, reply: make(chan error, 1)})
}

// LastError returns the most recent background persistence error. A successful
// write clears it.
func (m *Model) LastError() error {
	if b := m.lastErr.Load(); b != nil {
		return b.err
	}
	return nil
}

// Close rejects future updates, flushes the final snapshot, and stops the worker.
func (m *Model) Close() error {
	for {
		old := m.state.Load()
		if old.closed {
			<-m.done
			return loadError(&m.closeErr)
		}
		closed := &modelState{tree: old.tree, version: old.version, closed: true}
		if m.state.CompareAndSwap(old, closed) {
			err := m.request(flushRequest{target: closed, close: true, reply: make(chan error, 1)})
			<-m.done
			if errors.Is(err, ErrClosed) {
				return loadError(&m.closeErr)
			}
			return err
		}
	}
}

func (m *Model) request(req flushRequest) error {
	select {
	case m.requests <- req:
	case <-m.done:
		return ErrClosed
	}
	select {
	case err := <-req.reply:
		return err
	case <-m.done:
		select {
		case err := <-req.reply:
			return err
		default:
			return ErrClosed
		}
	}
}

func (m *Model) run() {
	defer close(m.done)
	var persisted uint64
	var have bool
	write := func(state *modelState) error {
		if m.writer == nil {
			have = true
			persisted = state.version
			m.lastErr.Store(nil)
			return nil
		}
		err := m.writer.WriteSnapshot(Snapshot{tree: state.tree, version: state.version})
		if err != nil {
			m.lastErr.Store(&errorBox{err: err})
			return err
		}
		have = true
		persisted = state.version
		m.lastErr.Store(nil)
		return nil
	}
	for {
		select {
		case <-m.dirty:
			state := m.state.Load()
			if !have || persisted < state.version {
				_ = write(state)
			}
		case req := <-m.requests:
			var err error
			if !have || persisted < req.target.version {
				err = write(m.state.Load())
			}
			if req.close {
				if err != nil {
					m.closeErr.Store(&errorBox{err: err})
				}
				req.reply <- err
				return
			}
			req.reply <- err
		}
	}
}

func loadError(p *atomic.Pointer[errorBox]) error {
	if b := p.Load(); b != nil {
		return b.err
	}
	return nil
}

func treesEqual(a, b Tree) bool {
	if a.Len() != b.Len() {
		return false
	}
	equal := true
	a.Range(func(key string, value Value) bool {
		other, ok := b.Get(key)
		equal = ok && value.Equal(other)
		return equal
	})
	return equal
}
