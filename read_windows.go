//go:build windows

package pstate

import (
	"io"
	"os"
	"syscall"
)

// openShared opens a file for reading WITHOUT blocking a concurrent atomic replace.
//
// PORTED FROM github.com/jack-work/prangl, platform/read_windows.go. Credit and measurement theirs.
//
// Go's os.Open asks for FILE_SHARE_READ|FILE_SHARE_WRITE and NOT FILE_SHARE_DELETE
// (syscall_windows.go:374), so a process merely READING a state file can fail another process's
// replace with "Access is denied". Store's sidecar lock keeps pstate's own readers and writers off
// each other, but it binds only the processes that go through Store; nothing stops a foreign writer,
// and the reader half of that pair is this function's business regardless of who the writer is.
//
// This does NOT by itself make a reader invisible to MoveFileExW -- prangl measured that a
// SHARE_DELETE reader still blocks it, and that is why replaceFile retries. It is kept because it is
// free and correct on its own side: it makes a reader harmless to a RETRYING writer rather than
// merely survivable by one. Both halves, or neither is worth much.
func openShared(path string) (*os.File, error) {
	pointer, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	handle, err := syscall.CreateFile(
		pointer,
		syscall.GENERIC_READ,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil,
		syscall.OPEN_EXISTING,
		syscall.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		// A *os.PathError wrapping the errno, exactly as os.Open would return.
		//
		// MEASURED 2026-08-07, because the first version of this comment claimed the wrapper was
		// what made os.IsNotExist work here, and a mutation that removed it stayed GREEN: a bare
		// syscall.Errno ALREADY satisfies both os.IsNotExist and errors.Is(err, fs.ErrNotExist),
		// via Errno's own Is method. The wrapper is kept for the two things it does do -- it names
		// the operation and the path in the message, and it gives callers the same error TYPE
		// os.Open would have handed them, so a type switch does not depend on which reader we used.
		// What actually destroys the not-exist reading is any %v or %s wrap in this path, which is
		// the mutation read_test.go names.
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(handle), path), nil
}

// readShared is openShared plus a full read. Prefer it to os.ReadFile anywhere the file belongs to a
// writer that may still be running.
func readShared(path string) ([]byte, error) {
	file, err := openShared(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(file)
}
