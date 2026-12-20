//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package src

import (
	"os"
	"syscall"
)

// The lock file is intentionally never unlinked. It must name the same
// inode for every competing process, even while the WAL inode is replaced.
func acquireWALLock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func syncWALDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func replaceWAL(old, next *os.File, path string) (*os.File, error) {
	if err := os.Rename(next.Name(), path); err != nil {
		return old, err
	}
	return next, old.Close()
}
