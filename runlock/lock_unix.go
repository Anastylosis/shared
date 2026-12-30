//go:build !windows

package runlock

import (
	"errors"
	"os"
	"syscall"
)

func tryLock(f *os.File) error {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case errors.Is(err, syscall.EINTR):
		case errors.Is(err, syscall.EWOULDBLOCK):
			return ErrLocked
		default:
			return err
		}
	}
}

func unlock(f *os.File) error { return syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }

// beingDeleted is for Windows: here a file being deleted never refuses an open.
func beingDeleted(error) bool { return false }

// releaseRemoving deletes the file while the lock is still held, so that no
// other process can have taken it in between. One that opened the file before
// that finds out in stillAt.
func releaseRemoving(f *os.File, path string) error {
	if same, err := stillAt(f, path); err == nil && same {
		_ = os.Remove(path)
	}
	return f.Close()
}
