//go:build !windows

package pstate

import "os"

// openShared and readShared exist because Windows readers can block writers. A POSIX rename does not
// care about open handles, so the plain calls already have the property this pair promises.
func openShared(path string) (*os.File, error) { return os.Open(path) }

func readShared(path string) ([]byte, error) { return os.ReadFile(path) }
