package runlock

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// unshared opens path so that every other open is refused, as during a delete.
func unshared(t *testing.T, path string) windows.Handle {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.CREATE_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestARefusedOpenIsWaitedOut(t *testing.T) {
	p := filepath.Join(t.TempDir(), "lock")
	for name, take := range map[string]func() (*Lock, error){
		"Try":  func() (*Lock, error) { return Try(p) },
		"Wait": func() (*Lock, error) { return Wait(context.Background(), p, Options{}) },
	} {
		h := unshared(t, p)
		time.AfterFunc(100*time.Millisecond, func() { _ = windows.CloseHandle(h) })
		l, err := take()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		_ = l.Close()
	}
	h := unshared(t, p)
	defer func() { _ = windows.CloseHandle(h) }()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := Wait(ctx, p, Options{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("%v", err)
	}
}
