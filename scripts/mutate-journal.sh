#!/usr/bin/env bash
# Mutation harness for the change-subscription controls. Same contract as mutate.sh: every control
# names a mutation, every mutation is RUN, and a survivor is reported rather than hidden.
set -u
cd "$(dirname "$0")/.." || exit 1
mkdir -p /tmp/1d5b379e

FILES="store.go journal.go patch_json.go"
for f in $FILES; do cp "$f" "/tmp/1d5b379e/j.$f"; done
restore() { for f in $FILES; do cp "/tmp/1d5b379e/j.$f" "$f"; done; }
trap restore EXIT

mutate() {
  python - "$1" "$2" "$3" <<'PY'
import sys
path, old, new = sys.argv[1], sys.argv[2], sys.argv[3]
src = open(path, encoding='utf-8').read()
if src.count(old) != 1:
    print("MUTATION DID NOT APPLY: %d matches in %s" % (src.count(old), path)); sys.exit(9)
open(path, 'w', encoding='utf-8').write(src.replace(old, new))
PY
}

# A MUTATION THAT DOES NOT COMPILE MEASURES NOTHING, and the naive harness reports it as "red" --
# a control looking like it held when the test never ran. That is a false pass wearing a failure's
# colours, and it is exactly the class of defect this whole harness exists to catch.
run() {
  if ! go build ./... >/tmp/1d5b379e/jbuild.log 2>&1; then
    echo "  BROKEN <-- MUTATION DID NOT COMPILE, NOTHING WAS MEASURED  [$1]"
    return
  fi
  if go test -run "$2" -count=1 . >/tmp/1d5b379e/jmut.log 2>&1; then
    echo "  GREEN  <-- MUTATION SURVIVED  [$1]"
  else
    echo "  red    (control held)  [$1]"
  fi
}

echo "== J1: journal From: result.version (a record that starts where it ends)"
mutate store.go 'Wire: Wire, Epoch: epoch, From: current.version, To: result.version, Patch: patch,' \
                'Wire: Wire, Epoch: epoch, From: result.version, To: result.version, Patch: patch,' \
  && run "FoldsToExactlyTheStore" 'TestAFollowerFoldsToExactlyTheStore'
restore

echo "== J2: a no-op commit publishes a change"
mutate store.go '		if treesEqual(current.tree, next) {
			result = current
			return nil
		}' '		if false {
			result = current
			return nil
		}' \
  && run "NoOpPublishesNothing" 'TestANoOpCommitPublishesNothing'
restore

echo "== J3: Next stops checking the epoch"
mutate journal.go '	if change.Epoch != f.pos.Epoch {' '	if false {' \
  && run "EpochCheck (isolated)" 'TestAForeignEpochIsRefusedEvenWhenTheRevisionLinesUp|TestARebuiltStoreIsNotAnAdvancedOne'
restore

echo "== J4: Next stops checking From (a lost record is folded anyway)"
mutate journal.go '	if change.From != f.pos.Revision {' '	if false {' \
  && run "MissingRecordDetected" 'TestAMissingRecordIsDetectedByTheFollower'
restore

echo "== J5: a foreign wire version is reported as a gap"
mutate journal.go '		return Change{}, fmt.Errorf("%w: record speaks wire %d, this build speaks %d", ErrWire, probe.Wire, Wire)' \
                  '		return Change{}, fmt.Errorf("%w: record speaks wire %d, this build speaks %d", ErrGap, probe.Wire, Wire)' \
  && run "WireNotGap" 'TestAnUninterpretableRecordIsWireNotGap'
restore

echo "== J6: fill folds a partial trailing record"
mutate journal.go '		end := bytes.IndexByte(data, '"'"'\n'"'"')
		if end < 0 {
			return nil
		}' '		end := bytes.IndexByte(data, '"'"'\n'"'"')
		if end < 0 {
			if len(data) == 0 {
				return nil
			}
			end = len(data) - 1
		}' \
  && run "PartialTrailingRecord" 'TestAPartialTrailingRecordIsNotFolded'
restore

echo "== J7: fill stops noticing a reset journal"
mutate journal.go '	if info.Size() < f.offset {' '	if false {' \
  && run "ResetJournalDetected" 'TestAResetJournalIsDetected'
restore

echo "== J8: MarshalJSON collapses superseded edits"
mutate patch_json.go '	edits := make([]patchEdit, 0, len(p.edits))
	for _, e := range p.edits {' \
                     '	edits := make([]patchEdit, 0, len(p.edits))
	seen := map[string]bool{}
	for i := len(p.edits) - 1; i >= 0; i-- {
		e := p.edits[i]
		if seen[e.key] {
			continue
		}
		seen[e.key] = true
		_ = e' \
  && run "PatchSurvivesEncoding" 'TestAPatchSurvivesItsEncodingInOrder'
restore

echo "== J9: the edit decoder stops refusing unknown fields"
mutate patch_json.go '	decoder.DisallowUnknownFields()
	var edits []patchEdit' '	var edits []patchEdit' \
  && run "UnknownEditFieldRefused" 'TestAnUnknownEditFieldIsRefused'
restore

echo "== J10: Follow stops checking the wire version"
mutate journal.go '	if from.Wire != Wire {' '	if false {' \
  && run "ForeignWireRefused" 'TestFollowRefusesAForeignWireVersion'
restore

echo "== J11: ReadAt takes the writers' exclusive lock again (King g3's item 5, restored)"
mutate store.go '	snapshot, epoch, err := readSnapshot(s.path)
	if err != nil {
		return Snapshot{}, Position{}, err
	}
	return snapshot, Position{Wire: Wire, Epoch: epoch, Revision: snapshot.version}, nil' \
                '	var snapshot Snapshot
	var epoch string
	err := s.withLock(func() error {
		var e error
		snapshot, epoch, e = readSnapshot(s.path)
		return e
	})
	if err != nil {
		return Snapshot{}, Position{}, err
	}
	return snapshot, Position{Wire: Wire, Epoch: epoch, Revision: snapshot.version}, nil' \
  && run "ReaderDoesNotWait" 'TestAReaderDoesNotWaitOnAHeldLock'
restore

echo "== J12: writeSnapshot stops being atomic"
mutate store.go '	if err := atomicReplace(path, bytes.NewReader(buffer.Bytes())); err != nil {' \
                '	if err := os.WriteFile(path, buffer.Bytes(), 0600); err != nil {' \
  && run "LockFreeReadConsistency" 'TestALockFreeReadNeverObservesAStateThatDidNotExist'
restore

echo "== J13: journal BEFORE the snapshot (crash-window inversion)"
mutate store.go '		result = Snapshot{tree: next, version: current.version + 1}
		if err := writeSnapshot(s.path, result, epoch); err != nil {
			return err
		}
		// AFTER the state has landed. See appendChange: the other order can announce a transaction
		// that no state contains, and nothing downstream could detect it.
		if err := appendChange(s.path, Change{
			Wire: Wire, Epoch: epoch, From: current.version, To: result.version, Patch: patch,
		}); err != nil {
			journalErr = fmt.Errorf("%w: %v", ErrJournal, err)
		}'                 '		result = Snapshot{tree: next, version: current.version + 1}
		if err := appendChange(s.path, Change{
			Wire: Wire, Epoch: epoch, From: current.version, To: result.version, Patch: patch,
		}); err != nil {
			journalErr = fmt.Errorf("%w: %v", ErrJournal, err)
		}
		if err := writeSnapshot(s.path, result, epoch); err != nil {
			return err
		}'   && run "OrderInversion" 'TestAFollowerFoldsToExactlyTheStore|TestASeparateProcessWritesWhileThisOneReplicates|TestALockFreeRead'
restore

echo
echo "== tree restored? =="
git status --porcelain
