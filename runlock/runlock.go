// Package runlock is an exclusive lock on a file, held by one process at a
// time. The system lets go of it when the process dies.
package runlock

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"time"
)

// ErrLocked means that somebody else holds the lock.
var ErrLocked = errors.New("the lock is held by another process")

// busyLimit bounds the retries of an open that is refused while another
// process deletes the file, so that a folder nobody may write to is reported.
var busyLimit = 3 * time.Second

// Options change how Wait goes about it. The zero value is fine.
type Options struct {
	// Poll is the time between attempts, 100ms if zero.
	Poll time.Duration
	// Notice is called once when somebody still holds the lock after
	// NoticeAfter.
	Notice      func()
	NoticeAfter time.Duration
	// Remove deletes the file when the lock is let go. Locks on one path may
	// do so or not in any mix.
	Remove bool
}

// Lock is a lock that is held, until Close or the end of the process. Keep it
// for as long as that: Go closes the file of one that nothing refers to.
type Lock struct {
	f      *os.File
	path   string
	remove bool
	once   sync.Once
	err    error
}

// Close lets the lock go. Calling it again does nothing.
func (l *Lock) Close() error {
	l.once.Do(func() {
		if l.remove {
			l.err = releaseRemoving(l.f, l.path)
			return
		}
		l.err = errors.Join(unlock(l.f), l.f.Close())
	})
	return l.err
}

// Try takes the lock on the file at path, or fails with ErrLocked. The file is
// made if it is not there; its folder is not.
func Try(path string) (*Lock, error) {
	var since time.Time
	for {
		l, err := attempt(path, false)
		var m *moment
		if !errors.As(err, &m) {
			return l, err
		}
		if since.IsZero() {
			since = time.Now()
		}
		if time.Since(since) >= busyLimit {
			return nil, m.err
		}
		time.Sleep(momentPoll)
	}
}

// Wait takes the lock on the file at path as soon as it is free, or fails when
// ctx ends. It never blocks in the system: such a wait knows no context.
func Wait(ctx context.Context, path string, o Options) (*Lock, error) {
	if o.Poll <= 0 {
		o.Poll = 100 * time.Millisecond
	}
	start, told := time.Now(), false
	var since time.Time
	for {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("waiting for lock %s: %w", path, err)
		}
		l, err := attempt(path, o.Remove)
		pause := o.Poll
		var m *moment
		switch {
		case errors.Is(err, ErrLocked):
			since = time.Time{}
			if !told && o.Notice != nil && time.Since(start) >= o.NoticeAfter {
				told = true
				o.Notice()
			}
		case errors.As(err, &m):
			pause = min(pause, momentPoll)
			if since.IsZero() {
				since = time.Now()
			}
			if time.Since(since) >= busyLimit {
				return nil, m.err
			}
		default:
			return l, err
		}
		t := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			t.Stop()
		case <-t.C:
		}
	}
}

// moment is a failure that may be over in a moment. err is what to say if not.
type moment struct{ err error }

func (m *moment) Error() string { return m.err.Error() }

const momentPoll = 10 * time.Millisecond

func attempt(path string, remove bool) (*Lock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		err = fmt.Errorf("lock: %w", err)
		if beingDeleted(err) {
			return nil, &moment{err}
		}
		return nil, err
	}
	if err := tryLock(f); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	// Its last holder may have deleted the file between the open and the
	// lock, and somebody else may hold a new one at the same path by now.
	same, err := stillAt(f, path)
	if err == nil && same {
		return &Lock{f: f, path: path, remove: remove}, nil
	}
	_ = unlock(f)
	_ = f.Close()
	if err == nil {
		return nil, &moment{fmt.Errorf("lock %s: the file is deleted again and again", path)}
	}
	return nil, fmt.Errorf("lock %s: %w", path, err)
}

func stillAt(f *os.File, path string) (bool, error) {
	held, err := f.Stat()
	if err != nil {
		return false, err
	}
	cur, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return os.SameFile(held, cur), nil
}
