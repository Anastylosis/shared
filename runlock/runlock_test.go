package runlock

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func try(t *testing.T, path string) *Lock {
	t.Helper()
	l, err := Try(path)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestTry(t *testing.T) {
	p := filepath.Join(t.TempDir(), "lock")
	first := try(t, p)
	other := try(t, p+"2")
	defer func() { _ = other.Close() }()
	if _, err := Try(p); !errors.Is(err, ErrLocked) {
		t.Fatalf("a second lock: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second := try(t, p)
	// A stale Close must not let go of the lock of a newer holder.
	if err := first.Close(); err != nil {
		t.Error(err)
	}
	if _, err := Try(p); !errors.Is(err, ErrLocked) {
		t.Errorf("a second Close let go of a newer lock: %v", err)
	}
	_ = second.Close()
	if _, err := Try(filepath.Join(p+"-none", "lock")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("no such folder: %v", err)
	}
}

func TestWait(t *testing.T) {
	p := filepath.Join(t.TempDir(), "lock")
	held := try(t, p)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := Wait(ctx, p, Options{Poll: time.Millisecond}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a lock that stays held: %v", err)
	}
	notices := 0
	l, err := Wait(context.Background(), p, Options{Poll: time.Millisecond, Notice: func() {
		notices++
		time.AfterFunc(20*time.Millisecond, func() { _ = held.Close() })
	}})
	if err != nil || notices != 1 {
		t.Fatalf("%v, %d notices", err, notices)
	}
	_ = l.Close()
	ended, end := context.WithCancel(context.Background())
	end()
	if _, err := Wait(ended, p, Options{}); !errors.Is(err, context.Canceled) {
		t.Errorf("a free lock for a caller that is gone: %v", err)
	}
	quick := func() { t.Error("a notice for a free lock") }
	if l, err = Wait(context.Background(), p, Options{Notice: quick}); err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
}

// Holders that delete the file and holders that keep it never overlap.
func TestRemoveNeverLetsTwoIn(t *testing.T) {
	p := filepath.Join(t.TempDir(), "lock")
	var inside, rounds atomic.Int32
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for range 40 {
				l, err := Wait(context.Background(), p, Options{Poll: 100 * time.Microsecond, Remove: i%2 == 0})
				if err != nil {
					t.Error(err)
					return
				}
				if n := inside.Add(1); n != 1 {
					t.Errorf("%d hold the lock", n)
				}
				rounds.Add(1)
				inside.Add(-1)
				if err := l.Close(); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if rounds.Load() != 320 {
		t.Errorf("%d rounds", rounds.Load())
	}
	l, err := Wait(context.Background(), p, Options{Remove: true})
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file stays: %v", err)
	}
}

const childEnv = "RUNLOCK_CHILD"

func TestMain(m *testing.M) {
	if p := os.Getenv(childEnv); p != "" {
		l, err := Try(p)
		if err != nil {
			os.Exit(3)
		}
		_, _ = os.Stdout.WriteString("held\n")
		time.Sleep(time.Minute)
		_ = l.Close()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestTheLockDiesWithItsProcess(t *testing.T) {
	p := filepath.Join(t.TempDir(), "lock")
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), childEnv+"="+p)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil {
		t.Fatalf("%q %v", line, err)
	}
	if _, err := Try(p); !errors.Is(err, ErrLocked) {
		t.Errorf("held by another process: %v", err)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	l, err := Wait(ctx, p, Options{})
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
}
