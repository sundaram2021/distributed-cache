package src

import (
	"os"
	"syscall"
)

// Zero sharing flags keep the lock exclusive until handle close or exit.
func acquireWALLock(path string) (*os.File, error) {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(name, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

func syncWALDir(string) error { return nil }

func replaceWAL(old, next *os.File, path string) (*os.File, error) {
	if err := next.Close(); err != nil {
		return old, err
	}
	if err := old.Close(); err != nil {
		return old, err
	}
	renameErr := os.Rename(next.Name(), path)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND, 0600)
	if err != nil {
		return old, err
	}
	return f, renameErr
}
