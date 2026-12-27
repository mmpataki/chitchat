//go:build !windows

package main

import (
	"os"
	"syscall"
)

// lockFile takes an exclusive lock so two processes never share a data directory.
func lockFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}
