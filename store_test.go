package pstate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestStoreRoundTripDeterminismAndRevision(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "state.json")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot, err := store.Read(); err != nil || snapshot.Len() != 0 || snapshot.Version() != 0 {
		t.Fatalf("initial=%v/%d/%d", err, snapshot.Len(), snapshot.Version())
	}
	if _, err := store.Set("z", MustValue(`{"b":2,"a":1}`)); err != nil {
		t.Fatal(err)
	}
	result, err := store.Set("a", MustValue(`[true]`))
	if err != nil {
		t.Fatal(err)
	}
	if result.Version() != 2 {
		t.Fatalf("revision=%d", result.Version())
	}
	result, err = store.Set("a", MustValue(`[true]`))
	if err != nil {
		t.Fatal(err)
	}
	if result.Version() != 2 {
		t.Fatal("no-op advanced revision")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var disk struct {
		Entries []Entry `json:"entries"`
	}
	if err := json.Unmarshal(data, &disk); err != nil {
		t.Fatal(err)
	}
	if len(disk.Entries) != 2 || disk.Entries[0].Key != "a" || disk.Entries[1].Key != "z" {
		t.Fatalf("entries=%v", disk.Entries)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := reopened.Read()
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := snap.Get("z"); got.String() != `{"a":1,"b":2}` {
		t.Fatalf("z=%s", got.String())
	}
}

func TestStoreConcurrentTransactionsDoNotLoseUpdates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	const workers = 12
	const each = 30
	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		worker := worker
		wg.Add(1)
		go func() {
			defer wg.Done()
			store, err := Open(path)
			if err != nil {
				errs <- err
				return
			}
			<-start
			for i := 0; i < each; i++ {
				if _, err := store.Set(key(worker, i), MustValue(`true`)); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := store.Read()
	if err != nil {
		t.Fatal(err)
	}
	if snap.Len() != workers*each || snap.Version() != workers*each {
		t.Fatalf("len/rev=%d/%d want %d", snap.Len(), snap.Version(), workers*each)
	}
}
func key(a, b int) string { return string(rune('a'+a)) + "/" + string(rune('A'+b)) }

func TestStoreRejectsCorruptAndUnknownSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(`{"schema":9,"revision":0,"entries":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("accepted unknown schema")
	}
}
