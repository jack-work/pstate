package pstate_test

import (
	"path/filepath"
	"testing"

	"github.com/jack-work/pstate"
)

func TestStoreExample(t *testing.T) {
	store, err := pstate.Open(filepath.Join(t.TempDir(), "job.json"))
	if err != nil {
		t.Fatal(err)
	}
	value, err := pstate.EncodeValue(map[string]any{"state": "ready", "attempts": 1})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.Apply(pstate.Patch{}.Set("jobs/a", value).Delete("jobs/old"))
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Version() != 1 || snapshot.Len() != 1 {
		t.Fatalf("snapshot = revision %d, len %d", snapshot.Version(), snapshot.Len())
	}
	query, err := pstate.ParseQuery(`key ^= "jobs/" && .state == "ready"`)
	if err != nil {
		t.Fatal(err)
	}
	matched, err := query.Match("jobs/a", value)
	if err != nil || !matched {
		t.Fatalf("match = %v, %v", matched, err)
	}
}
