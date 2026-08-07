package pstate

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// patchEdit is one edit on the wire. It is the shape cmd/pstate already accepts for `apply`, so a
// journal record and a hand-written patch are the same document and neither needed a new vocabulary.
type patchEdit struct {
	Op    string          `json:"op"`
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value,omitempty"`
}

// MarshalJSON encodes the patch as an ordered array of edits. Superseded edits are PRESERVED rather
// than collapsed: a patch is an ordered batch by definition, Tree.Apply replays it in order, and a
// reader that folds the encoded form must reach the same tree as one that folded the original. A
// "helpful" collapse here would make those two disagree only for patches that touch a key twice.
func (p Patch) MarshalJSON() ([]byte, error) {
	edits := make([]patchEdit, 0, len(p.edits))
	for _, e := range p.edits {
		if e.delete {
			edits = append(edits, patchEdit{Op: "delete", Key: e.key})
			continue
		}
		edits = append(edits, patchEdit{Op: "set", Key: e.key, Value: e.value.Raw()})
	}
	return json.Marshal(edits)
}

// UnmarshalJSON decodes an ordered array of edits.
//
// STRICT, and deliberately so: an unknown field is an error rather than a shrug. A decoder that drops
// what it cannot name turns a newer writer's record into a silently smaller one, and the fold that
// results is wrong without being detectably wrong. Version skew is the wire version's job -- it is
// checked before this is ever reached -- so an unknown field HERE means a defect and not a vintage.
func (p *Patch) UnmarshalJSON(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var edits []patchEdit
	if err := decoder.Decode(&edits); err != nil {
		return fmt.Errorf("decode patch: %w", err)
	}
	if err := ensureEOF(decoder); err != nil {
		return fmt.Errorf("decode patch: %w", err)
	}
	var next Patch
	for i, e := range edits {
		if e.Key == "" {
			return fmt.Errorf("decode patch: edit %d: key is required", i)
		}
		switch e.Op {
		case "set":
			if e.Value == nil {
				return fmt.Errorf("decode patch: edit %d: set requires value", i)
			}
			value, err := ParseValue(e.Value)
			if err != nil {
				return fmt.Errorf("decode patch: edit %d: %w", i, err)
			}
			next = next.Set(e.Key, value)
		case "delete":
			if e.Value != nil {
				return fmt.Errorf("decode patch: edit %d: delete must not carry a value", i)
			}
			next = next.Delete(e.Key)
		default:
			return fmt.Errorf("decode patch: edit %d: op must be set or delete", i)
		}
	}
	*p = next
	return nil
}
