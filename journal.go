package pstate

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

// Wire is the version of the change-stream protocol: the journal record, the Position, and their
// JSON encodings. It is NOT the store's file format (see fileSchema) and it is NOT a revision.
//
// ONE WORD, THREE QUESTIONS, AND THEY ARE KEPT APART ON PURPOSE. "Version" in this package could
// mean the shape of the bytes, the shape of the protocol, or how many times the state has changed.
// Snapshot.Version() answers the third and nothing else. A client compares THIS number to decide
// whether it can interpret a record at all, and a client that finds a record it cannot interpret
// must fall back to snapshot-only rather than skip the record -- which is the whole reason the
// number is on the wire instead of only in go.mod.
const Wire = 1

// journalSuffix is appended to the store path. The journal is a sidecar, never the store file, so a
// follower's handle is never on the path the writer atomically replaces.
const journalSuffix = ".journal"

// journalMaxBytes bounds the journal. Past it, an append rewrites the file containing only the new
// record. A follower whose offset outlives that reset detects it and re-snapshots; it cannot read
// past it into a state that never existed, because every record names the revision it comes FROM.
const journalMaxBytes = 8 << 20

var (
	// ErrGap reports that the stream cannot be proved continuous from the follower's position. It is
	// not a warning and it must not be logged and ignored: the only sound response is to take a
	// fresh snapshot and follow again from its Position.
	ErrGap = errors.New("pstate: change stream gap")

	// ErrWire reports a record this build cannot interpret. A follower that sees it should degrade
	// to snapshot-only. It is separate from ErrGap because they call for different things: a gap is
	// recoverable by re-snapshotting and continuing to follow, a wire mismatch is not.
	ErrWire = errors.New("pstate: unsupported wire version")

	// ErrJournal reports that the state was COMMITTED but the change record was not appended. It is
	// its own sentinel because the alternatives are both lies: returning a plain error tells the
	// caller its write failed when the write landed, and returning nil tells a follower nothing
	// while the stream quietly loses a record. errors.Is(err, ErrJournal) means: your data is safe,
	// the stream is not, and every follower will detect the gap.
	ErrJournal = errors.New("pstate: change not journalled")
)

// Position is where a reader stands in a store's change stream: which protocol it speaks, which
// incarnation of the store it is reading, and how far it has folded.
//
// A BARE REVISION IS NOT A POSITION, AND THIS TYPE EXISTS TO SAY SO. A revision counts net changes
// within one incarnation of one store. Delete the state file and the next write starts counting
// again from a number the client has already seen, so two different states share one label and
// nothing in the integer can tell them apart. Epoch is what makes the pair unique: it is minted when
// a store first commits and it is carried in the state file, so it survives every process that
// writes and changes exactly when the state itself was replaced rather than advanced.
type Position struct {
	Wire     int    `json:"wire"`
	Epoch    string `json:"epoch"`
	Revision uint64 `json:"revision"`
}

// Change is one committed transaction: the patch, and the two revisions it spans.
//
// From is what makes the stream provable rather than merely ordered. A follower applies a change
// only when From equals the revision it currently holds, so "the next record" is decided by the
// record itself and never by the order it happened to be read in. Anything else is a gap.
type Change struct {
	Wire  int    `json:"wire"`
	Epoch string `json:"epoch"`
	From  uint64 `json:"from"`
	To    uint64 `json:"to"`
	Patch Patch  `json:"edits"`
}

func newEpoch() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("pstate: mint epoch: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

func journalPath(storePath string) string { return storePath + journalSuffix }

// appendChange writes one record. It is called by Store.Apply INSIDE the store lock and AFTER the
// snapshot has landed.
//
// THE ORDER IS THE WHOLE CORRECTNESS ARGUMENT, and it is not symmetric. Snapshot first, then record:
// a crash between them leaves a committed state whose change was never announced, and every follower
// sees the next record arrive with a From it does not hold and re-snapshots. Record first would
// leave an ANNOUNCED change that no state contains -- the next writer would then commit a DIFFERENT
// transaction under the same revision, and a follower that had already folded the first would hold a
// state that never existed anywhere, with nothing to detect it by. One order is recoverable, the
// other is undetectable, so there is no tradeoff to weigh.
//
// NO CONTROL PROVES THIS ORDER, AND THAT IS RECORDED RATHER THAN QUIETLY ACCEPTED. Inverting the two
// statements leaves the whole suite GREEN -- measured, scripts/mutate-journal.sh J13. The difference
// between the orders appears only in the window between them, so catching it needs a fault injected
// exactly there, and pstate has no seam at that point. The argument above is therefore doing the work
// a test would normally do, which is a weaker guarantee than every other claim in this file and is
// labelled as such. Anyone adding a failure seam to writeSnapshot should redden this first.
func appendChange(storePath string, change Change) error {
	line, err := json.Marshal(change)
	if err != nil {
		return fmt.Errorf("pstate: encode change: %w", err)
	}
	line = append(line, '\n')

	path := journalPath(storePath)
	flags := os.O_CREATE | os.O_WRONLY | os.O_APPEND
	if info, err := os.Stat(path); err == nil && info.Size()+int64(len(line)) > journalMaxBytes {
		// Reset rather than grow without bound. A follower cannot silently read across this: the
		// surviving records are all NEWER than anything it holds, so their From never matches and
		// it takes ErrGap, which is the correct answer to "the history you wanted is gone".
		flags = os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	}
	file, err := os.OpenFile(path, flags, 0600)
	if err != nil {
		return fmt.Errorf("pstate: open journal: %w", err)
	}
	if _, err := file.Write(line); err != nil {
		file.Close()
		return fmt.Errorf("pstate: append change: %w", err)
	}
	// One Write per record, then Sync: a follower reads whole lines only, so a torn tail is
	// invisible to it rather than merely unlikely.
	if err := file.Sync(); err != nil {
		file.Close()
		return fmt.Errorf("pstate: sync journal: %w", err)
	}
	return file.Close()
}

// Follower reads a store's change stream from a Position.
//
// IT NEVER TAKES THE STORE LOCK AND IT NEVER OPENS THE STORE FILE. Both are deliberate. pstate's
// lock QUEUES -- LockFileEx with no LOCKFILE_FAIL_IMMEDIATELY, so a second writer waits rather than
// standing down -- which is the right policy for a store whose callers expect their write to land,
// and it is exactly why a reader must stay outside it: a follower that queued for the lock would add
// its own read latency to every writer on the box, and one that stalled would stall them all. The
// journal is a separate append-only sidecar opened with FILE_SHARE_DELETE, so a follower can neither
// block the writer's atomic replace nor be blocked by it.
type Follower struct {
	path    string
	pos     Position
	offset  int64
	pending []Change
	closed  bool
}

// Follow returns a follower positioned immediately after from.
//
// It scans the journal for the record that continues from, which costs one bounded read of a file
// capped at journalMaxBytes. If the stream cannot be proved to continue from that position -- the
// records are from another epoch, or the history has been discarded, or from is ahead of the journal
// -- it returns ErrGap and the caller must take a fresh snapshot rather than start reading anyway.
func (s *Store) Follow(from Position) (*Follower, error) {
	if from.Wire != Wire {
		return nil, fmt.Errorf("%w: position speaks wire %d, this build speaks %d", ErrWire, from.Wire, Wire)
	}
	f := &Follower{path: journalPath(s.path), pos: from}
	data, err := readShared(f.path)
	if err != nil {
		if os.IsNotExist(err) {
			// Never written is a fact, not a fault: nothing has been journalled yet, so the caller
			// is caught up by definition and the first append will have to match its revision.
			return f, nil
		}
		return nil, fmt.Errorf("pstate: read journal: %w", err)
	}

	offset, found, err := seek(data, from)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%w: no record continues epoch %s revision %d",
			ErrGap, from.Epoch, from.Revision)
	}
	f.offset = offset
	return f, nil
}

// seek finds the byte offset of the record that continues from, or reports that the follower is
// already at the end of a stream it can prove it belongs to.
func seek(data []byte, from Position) (int64, bool, error) {
	var offset int64
	var last *Change
	reader := bufio.NewScanner(bytes.NewReader(data))
	reader.Buffer(make([]byte, 0, 64*1024), journalMaxBytes)
	for reader.Scan() {
		line := reader.Bytes()
		consumed := int64(len(line)) + 1
		change, err := decodeChange(line)
		if err != nil {
			if errors.Is(err, ErrWire) {
				return 0, false, err
			}
			// A record this build cannot parse at the SAME wire version is a defect, not a vintage,
			// and folding across it would be folding across a hole.
			return 0, false, fmt.Errorf("%w: %v", ErrGap, err)
		}
		if change.Epoch == from.Epoch && change.From == from.Revision {
			return offset, true, nil
		}
		offset += consumed
		last = &change
	}
	if err := reader.Err(); err != nil {
		return 0, false, fmt.Errorf("pstate: scan journal: %w", err)
	}
	// Caught up: the stream ends exactly where the caller stands. Both halves are required -- To
	// alone would accept a record from a different incarnation that happens to share a number.
	if last != nil && last.Epoch == from.Epoch && last.To == from.Revision {
		return offset, true, nil
	}
	// An empty journal cannot contradict any position, so the caller is caught up and the first
	// append will be checked against it like every other record.
	if last == nil {
		return 0, true, nil
	}
	return 0, false, nil
}

func decodeChange(line []byte) (Change, error) {
	// The wire version is read FIRST, with a decoder that ignores everything else, because deciding
	// whether we can interpret a record must not depend on interpreting it.
	var probe struct {
		Wire int `json:"wire"`
	}
	if err := json.Unmarshal(line, &probe); err != nil {
		return Change{}, fmt.Errorf("decode change: %w", err)
	}
	if probe.Wire != Wire {
		return Change{}, fmt.Errorf("%w: record speaks wire %d, this build speaks %d", ErrWire, probe.Wire, Wire)
	}
	decoder := json.NewDecoder(bytes.NewReader(line))
	decoder.DisallowUnknownFields()
	var change Change
	if err := decoder.Decode(&change); err != nil {
		return Change{}, fmt.Errorf("decode change: %w", err)
	}
	if err := ensureEOF(decoder); err != nil {
		return Change{}, fmt.Errorf("decode change: %w", err)
	}
	if change.To <= change.From {
		return Change{}, fmt.Errorf("decode change: revision %d does not follow %d", change.To, change.From)
	}
	if change.Epoch == "" {
		return Change{}, errors.New("decode change: epoch is required")
	}
	return change, nil
}

// Next returns the next change, or false when the follower has read everything committed so far.
//
// It advances the follower's Position only on a change it could prove was next. ErrGap leaves the
// position untouched, so a caller that re-snapshots does not have to reason about how far it got.
func (f *Follower) Next() (Change, bool, error) {
	if f.closed {
		return Change{}, false, ErrClosed
	}
	if len(f.pending) == 0 {
		if err := f.fill(); err != nil {
			return Change{}, false, err
		}
	}
	if len(f.pending) == 0 {
		return Change{}, false, nil
	}
	change := f.pending[0]
	if change.Epoch != f.pos.Epoch {
		return Change{}, false, fmt.Errorf("%w: epoch %s became %s, the store was replaced rather than advanced",
			ErrGap, f.pos.Epoch, change.Epoch)
	}
	if change.From != f.pos.Revision {
		return Change{}, false, fmt.Errorf("%w: holding revision %d, next record starts at %d",
			ErrGap, f.pos.Revision, change.From)
	}
	f.pending = f.pending[1:]
	f.pos.Revision = change.To
	return change, true, nil
}

// fill reads whatever has been appended since the last read and parses the COMPLETE lines in it. A
// partial trailing line is left unread rather than guessed at, so a follower can never fold half a
// record that a writer was still appending.
func (f *Follower) fill() error {
	info, err := os.Stat(f.path)
	if err != nil {
		if os.IsNotExist(err) {
			if f.offset == 0 {
				return nil
			}
			return fmt.Errorf("%w: the journal was removed", ErrGap)
		}
		return fmt.Errorf("pstate: stat journal: %w", err)
	}
	if info.Size() < f.offset {
		return fmt.Errorf("%w: the journal was reset beneath a follower at offset %d", ErrGap, f.offset)
	}
	if info.Size() == f.offset {
		return nil
	}

	file, err := openShared(f.path)
	if err != nil {
		return fmt.Errorf("pstate: open journal: %w", err)
	}
	defer file.Close()
	if _, err := file.Seek(f.offset, io.SeekStart); err != nil {
		return fmt.Errorf("pstate: seek journal: %w", err)
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return fmt.Errorf("pstate: read journal: %w", err)
	}

	for {
		end := bytes.IndexByte(data, '\n')
		if end < 0 {
			return nil
		}
		line := data[:end]
		data = data[end+1:]
		f.offset += int64(end) + 1
		change, err := decodeChange(line)
		if err != nil {
			if errors.Is(err, ErrWire) {
				return err
			}
			return fmt.Errorf("%w: %v", ErrGap, err)
		}
		f.pending = append(f.pending, change)
	}
}

// Position returns how far the follower has folded. It is the argument to Follow after a restart.
func (f *Follower) Position() Position { return f.pos }

// Close releases the follower. It holds no handle between calls, so this only bars further reads.
func (f *Follower) Close() error {
	f.closed = true
	f.pending = nil
	return nil
}
