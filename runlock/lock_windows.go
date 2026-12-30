//go:build windows

package runlock

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// The whole range is locked, as the go command does. That keeps others from
// reading the file, but nobody does.
const all = ^uint32(0)

func tryLock(f *os.File) error {
	err := windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, all, all, new(windows.Overlapped))
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_IO_PENDING) {
		return ErrLocked
	}
	return err
}

// unlock is needed: after a close alone, Windows lets go when it gets round to it.
func unlock(f *os.File) error {
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, all, all, new(windows.Overlapped))
}

// beingDeleted says that an open may have failed because another process is
// deleting the file at that moment.
func beingDeleted(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED)
}

// releaseRemoving lets go first: Windows deletes no file that is open. The
// same rule makes it safe, since the delete fails while another process has
// the file open to wait for it, and that one deletes it later.
func releaseRemoving(f *os.File, path string) error {
	err := errors.Join(unlock(f), f.Close())
	_ = os.Remove(path)
	return err
}
