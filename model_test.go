package pstate

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type blockingWriter struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	mu      sync.Mutex
	writes  []Snapshot
}

func (w *blockingWriter) WriteSnapshot(s Snapshot) error {
	w.mu.Lock()
	first := len(w.writes) == 0
	w.writes = append(w.writes, s)
	w.mu.Unlock()
	if first {
		w.once.Do(func() { close(w.started) })
		<-w.release
	}
	return nil
}
func (w *blockingWriter) recorded() []Snapshot {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]Snapshot(nil), w.writes...)
}

func TestModelSnapshotsCoalescingAndConcurrency(t *testing.T) {
	writer := &blockingWriter{started: make(chan struct{}), release: make(chan struct{})}
	model := NewModel(Tree{}, writer)
	defer model.Close()
	before := model.Snapshot()
	if _, err := model.Set("first", MustValue(`1`)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-writer.started:
	case <-time.After(time.Second):
		t.Fatal("writer did not start")
	}
	done := make(chan error, 1)
	go func() {
		for i := 0; i < 300; i++ {
			if _, err := model.Set(fmt.Sprintf("k%03d", i), MustValue(fmt.Sprint(i))); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("updates blocked on writer")
	}
	flush := make(chan error, 1)
	go func() { flush <- model.Flush() }()
	select {
	case <-flush:
		t.Fatal("flush returned early")
	case <-time.After(20 * time.Millisecond):
	}
	close(writer.release)
	if err := <-flush; err != nil {
		t.Fatal(err)
	}
	if before.Len() != 0 || before.Version() != 0 {
		t.Fatal("old snapshot changed")
	}
	writes := writer.recorded()
	last := writes[len(writes)-1]
	current := model.Snapshot()
	if last.Version() < current.Version() || last.Len() != current.Len() {
		t.Fatalf("persisted=%d/%d current=%d/%d", last.Version(), last.Len(), current.Version(), current.Len())
	}
}

func TestModelErrorsCloseAndNoOps(t *testing.T) {
	boom := errors.New("boom")
	var calls atomic.Int32
	model := NewModel(Tree{}, WriterFunc(func(Snapshot) error {
		if calls.Add(1) == 1 {
			return boom
		}
		return nil
	}))
	if _, err := model.Set("a", MustValue(`1`)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for !errors.Is(model.LastError(), boom) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !errors.Is(model.LastError(), boom) {
		t.Fatalf("LastError=%v", model.LastError())
	}
	if err := model.Flush(); err != nil {
		t.Fatal(err)
	}
	version := model.Snapshot().Version()
	if _, err := model.Set("a", MustValue(`1`)); err != nil {
		t.Fatal(err)
	}
	if model.Snapshot().Version() != version {
		t.Fatal("equal Set advanced version")
	}
	if err := model.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := model.Delete("a"); !errors.Is(err, ErrClosed) {
		t.Fatalf("Delete after close=%v", err)
	}
	if err := model.Close(); err != nil {
		t.Fatal(err)
	}
}
