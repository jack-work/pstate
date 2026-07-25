//go:build !windows

package pstate

import (
	"os"
	"syscall"
)

func replaceFile(src, dst string) error { return os.Rename(src, dst) }
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
func lockFile(file *os.File) error   { return syscall.Flock(int(file.Fd()), syscall.LOCK_EX) }
func unlockFile(file *os.File) error { return syscall.Flock(int(file.Fd()), syscall.LOCK_UN) }
