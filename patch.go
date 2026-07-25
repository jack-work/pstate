package pstate

// Patch is an immutable ordered batch of edits. Its zero value is empty. If a
// key occurs more than once, the final edit wins.
type Patch struct{ edits []edit }

type edit struct {
	key    string
	value  Value
	delete bool
}

// Len returns the number of edits, including superseded edits.
func (p Patch) Len() int { return len(p.edits) }

// Set returns a patch with a set operation appended.
func (p Patch) Set(key string, value Value) Patch {
	edits := make([]edit, len(p.edits)+1)
	copy(edits, p.edits)
	edits[len(p.edits)] = edit{key: key, value: value}
	return Patch{edits: edits}
}

// Delete returns a patch with a delete operation appended.
func (p Patch) Delete(key string) Patch {
	edits := make([]edit, len(p.edits)+1)
	copy(edits, p.edits)
	edits[len(p.edits)] = edit{key: key, delete: true}
	return Patch{edits: edits}
}
