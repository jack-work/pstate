#!/usr/bin/env bash
# Mutation harness: each control must REDDEN under a named mutation. A mutation that stays GREEN is
# the most informative result available, so it is reported, never hidden.
# Restores every file it touches, and verifies a clean tree at the end.
set -u
cd "$(dirname "$0")/.." || exit 1

FILES="persist_windows.go read_windows.go store.go"
for f in $FILES; do cp "$f" "/tmp/1d5b379e/orig.$f"; done
restore() { for f in $FILES; do cp "/tmp/1d5b379e/orig.$f" "$f"; done; }
trap restore EXIT

mutate() { # file, old, new
  python - "$1" "$2" "$3" <<'PY'
import sys
path, old, new = sys.argv[1], sys.argv[2], sys.argv[3]
src = open(path, encoding='utf-8').read()
if src.count(old) != 1:
    print("MUTATION DID NOT APPLY: %d matches in %s" % (src.count(old), path)); sys.exit(9)
open(path, 'w', encoding='utf-8').write(src.replace(old, new))
PY
}

run() { # label, test-regex
  if go test -run "$2" -count=1 . >/tmp/1d5b379e/mut.log 2>&1; then
    echo "  GREEN  <-- MUTATION SURVIVED, THE CONTROL DOES NOT HOLD  [$1]"
  else
    echo "  red    (control held)  [$1]"
  fi
}

echo "== M1: delete the retry loop from replaceFile"
mutate persist_windows.go \
  '	var err error
	for attempt := 0; attempt < len(replaceBackoff)+1; attempt++ {
		if err = replaceAttempt(src, dst); err == nil {
			return nil
		}' \
  '	var err error
	if true {
		return replaceAttempt(src, dst)
	}
	for attempt := 0; attempt < len(replaceBackoff)+1; attempt++ {
		if err = replaceAttempt(src, dst); err == nil {
			return nil
		}' && run "TransientDenialAndLands" 'TestReplaceRetriesATransientDenialAndLands'
restore

echo "== M2: drop errorSharingViolation from isTransientSharing"
mutate persist_windows.go \
  'return errno == syscall.ERROR_ACCESS_DENIED || errno == errorSharingViolation' \
  'return errno == syscall.ERROR_ACCESS_DENIED' \
  && run "SharingViolation" 'TestReplaceRetriesASharingViolation'
restore

echo "== M3: isTransientSharing returns true unconditionally"
mutate persist_windows.go \
  'func isTransientSharing(err error) bool {
	var errno syscall.Errno' \
  'func isTransientSharing(err error) bool {
	if err != nil {
		return true
	}
	var errno syscall.Errno' \
  && run "NonTransient" 'TestReplaceDoesNotRetryANonTransientError'
restore

echo "== M4: %v-wrap the final error, discarding the errno"
mutate persist_windows.go \
  '	// The ORIGINAL error, loud. Retry may delay a failure; it may never mask one.
	return err' \
  '	return fmt.Errorf("persist: %v", err)' \
  && mutate persist_windows.go '"errors"' '"errors"
	"fmt"' \
  && run "GivesUpLoudly" 'TestReplaceGivesUpLoudlyWithTheRealError'
restore

echo "== M5: does the control depend on the held handle? (drop the reader)"
mutate persist_windows_test.go \
  '	shared, err := openShared(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := moveFileEx(source, target); err == nil {' \
  '	shared, err := openShared(target)
	if err != nil {
		t.Fatal(err)
	}
	shared.Close()
	if err := moveFileEx(source, target); err == nil {' \
  && run "ReaderBlocks" 'TestAReaderBlocksTheUNRETRIEDReplace'
cp /tmp/1d5b379e/orig.persist_windows_test.go persist_windows_test.go 2>/dev/null

echo "== M6: %v-wrap openShared's error, discarding the errno"
mutate read_windows.go \
  '		// the mutation read_test.go names.
		return nil, &os.PathError{Op: "open", Path: path, Err: err}' \
  '		return nil, fmt.Errorf("open %s: %v", path, err)' \
  && mutate read_windows.go '	"io"' '	"fmt"
	"io"' \
  && run "MissingIsEmptyStore" 'TestOpenTreatsAMissingFileAsAnEmptyStore' \
  && run "ReadSharedReportsNotExist" 'TestReadSharedReportsNotExist'
restore

echo "== M6b: bare errno instead of *os.PathError (EXPECTED TO SURVIVE -- recorded, not hidden)"
mutate read_windows.go \
  '		// the mutation read_test.go names.
		return nil, &os.PathError{Op: "open", Path: path, Err: err}' \
  '		return nil, err' \
  && run "MissingIsEmptyStore" 'TestOpenTreatsAMissingFileAsAnEmptyStore' \
  && run "ReadSharedReportsNotExist" 'TestReadSharedReportsNotExist'
restore

echo "== M7: readSnapshot swallows EVERY read error as an empty store"
mutate store.go \
  '	data, err := readShared(path)
	if err != nil {
		if os.IsNotExist(err) {
			return Snapshot{}, nil
		}' \
  '	data, err := readShared(path)
	if err != nil {
		if true {
			return Snapshot{}, nil
		}' \
  && run "MissingVsUnreadable" 'TestReadDistinguishesMissingFromUnreadable'
restore

echo
echo "== tree restored? =="
git status --porcelain
