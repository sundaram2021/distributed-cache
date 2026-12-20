//go:build !linux && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly && !windows

package src

import (
	"errors"
	"os"
)

var errNoWALLocking = errors.New("WAL ownership locking is unavailable on this platform")

func acquireWALLock(string) (*os.File, error)                      { return nil, errNoWALLocking }
func syncWALDir(string) error                                      { return errNoWALLocking }
func replaceWAL(old, next *os.File, path string) (*os.File, error) { return old, errNoWALLocking }
