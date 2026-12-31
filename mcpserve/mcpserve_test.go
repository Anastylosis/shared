package mcpserve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Anastylosis/shared/jobs"
)

type rig struct {
	app    *mcp.ClientSession
	leave  func() // the app is gone, whatever it still waits for
	jobs   *jobs.Registry
	served chan error
	// hold keeps a call or job that was told to stop; started hears of each.
	hold, started chan struct{}
}

type args struct {
	Kind string `json:"kind"`
}

func newServer(r *rig) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	work := func(ctx context.Context, _ *jobs.Job) (any, error) {
		r.started <- struct{}{}
		<-ctx.Done()
		<-r.hold
		return "saved", nil
	}
	mcp.AddTool(s, &mcp.Tool{Name: "work"}, func(ctx context.Context, req *mcp.CallToolRequest, in args) (*mcp.CallToolResult, any, error) {
		switch in.Kind {
		case "job":
			_, err := r.jobs.Start(ctx, "work", jobs.Spec{}, work)
			return nil, nil, err
		case "progress":
			if tell := Progress(ctx, req); tell != nil {
				tell("one", 1, 4)
				tell("two", 0, 0)
			}
			return nil, nil, nil
		}
		_, _ = work(ctx, nil)
		return nil, nil, ctx.Err()
	})
	return s
}

func serve(ctx context.Context, t *testing.T, wait time.Duration, heard func(*mcp.ProgressNotificationParams)) *rig {
	t.Helper()
	r := &rig{jobs: jobs.New(jobs.Options{Waiting: 5}), served: make(chan error, 1), hold: make(chan struct{}), started: make(chan struct{}, 9)}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go func() {
		err := Run(ctx, newServer(r), Options{In: inR, Out: outW, Close: r.jobs.Close, Wait: wait})
		_ = outW.Close() // as the end of the process does
		r.served <- err
	}()
	r.leave = func() { _ = inW.Close() }
	c := mcp.NewClient(&mcp.Implementation{Name: "app", Version: "0"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) { heard(req.Params) },
	})
	var err error
	if r.app, err = c.Connect(context.Background(), &mcp.IOTransport{Reader: outR, Writer: inW}, nil); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *rig) call(kind string) error {
	p := &mcp.CallToolParams{Name: "work", Arguments: args{kind}}
	if kind == "progress" {
		p.Meta = mcp.Meta{}
		p.SetProgressToken("t")
	}
	res, err := r.app.CallTool(context.Background(), p)
	if err == nil && res.IsError {
		err = fmt.Errorf("%+v", res.Content)
	}
	return err
}

// The app leaves, or the process is told to end, with a call or a job at work.
// Either is told to stop and waited for.
func TestNothingIsCutOff(t *testing.T) {
	for _, kind := range []string{"job", "call"} {
		for _, leaves := range []bool{true, false} {
			t.Run(fmt.Sprint(kind, leaves), func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				r := serve(ctx, t, time.Hour, nil)
				if kind == "job" {
					if err := r.call(kind); err != nil {
						t.Fatal(err)
					}
				} else {
					go func() { _ = r.call(kind) }()
				}
				<-r.started
				if leaves {
					r.leave()
				} else {
					cancel()
				}
				select {
				case err := <-r.served:
					t.Errorf("it did not wait: %v", err)
				case <-time.After(50 * time.Millisecond):
				}
				close(r.hold)
				err := <-r.served
				if leaves && err != nil || !leaves && !errors.Is(err, context.Canceled) {
					t.Errorf("%v", err)
				}
				if kind == "job" {
					if v := r.jobs.List()[0]; v.Result != "saved" {
						t.Errorf("%+v", v)
					}
				}
				if _, err := r.jobs.Start(context.Background(), "x", jobs.Spec{}, nil); !errors.Is(err, jobs.ErrClosed) {
					t.Errorf("a job after the end: %v", err)
				}
			})
		}
	}
}

func TestItDoesNotWaitForever(t *testing.T) {
	for _, kind := range []string{"job", "call"} {
		r := serve(context.Background(), t, 20*time.Millisecond, nil)
		go func() { _ = r.call(kind) }()
		<-r.started
		r.leave()
		if err := <-r.served; !errors.Is(err, ErrStillWorking) {
			t.Errorf("%s: %v", kind, err)
		}
		close(r.hold)
	}
}

func TestAnAppThatLeavesAtOnce(t *testing.T) {
	s := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	in, app := io.Pipe()
	_ = app.Close()
	if err := Run(context.Background(), s, Options{In: in, Out: io.Discard, Wait: time.Minute}); err != nil {
		t.Error(err)
	}
}

func TestProgress(t *testing.T) {
	var mu sync.Mutex
	var got []string
	done := make(chan struct{})
	r := serve(context.Background(), t, time.Minute, func(p *mcp.ProgressNotificationParams) {
		mu.Lock()
		defer mu.Unlock()
		if got = append(got, fmt.Sprint(p.ProgressToken, p.Progress, p.Total, p.Message)); len(got) == 2 {
			close(done)
		}
	})
	if err := r.call("progress"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
	}
	mu.Lock()
	defer mu.Unlock()
	slices.Sort(got)
	if !slices.Equal(got, []string{"t1 4one", "t2 0two"}) {
		t.Errorf("%q", got)
	}
	r.leave()
	if err := <-r.served; err != nil {
		t.Error(err)
	}
	if Progress(context.Background(), nil) != nil || Progress(context.Background(), &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{}}) != nil {
		t.Error("progress for an app that did not ask")
	}
}

// The count grows whatever the work does, and is exact in the first step.
func TestCounter(t *testing.T) {
	var c counter
	last := 0.0
	for i, x := range []struct {
		done, total int
		want, of    float64
	}{{0, 0, 1, 0}, {0, 3, 1, 4}, {2, 3, 3, 4}, {2, 3, 3, 4}, {0, 5, 3, 8}, {5, 5, 8, 8}, {0, 0, 9, 0}, {1, 2, 10, 11}} {
		got, of := c.next(x.done, x.total)
		if got <= last || got-x.want > 1e-9 || got < x.want || of != x.of {
			t.Errorf("%d: %v of %v after %v, want %v of %v", i, got, of, last, x.want, x.of)
		}
		last = got
	}
	c = counter{}
	if got, of := c.next(3, 7); got != 3 || of != 7 {
		t.Errorf("%v of %v", got, of)
	}
}

func empty() *mcp.Server {
	return mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil)
}

func TestACloseThatHangs(t *testing.T) {
	in, app := io.Pipe()
	_ = app.Close()
	hang := make(chan struct{})
	defer close(hang)
	err := Run(context.Background(), empty(), Options{In: in, Out: io.Discard, Wait: 20 * time.Millisecond, Close: func() <-chan struct{} { <-hang; return nil }})
	if !errors.Is(err, ErrStillWorking) {
		t.Errorf("%v", err)
	}
}

// A call that hangs does not hold the process for as long as a job may.
func TestACallThatHangs(t *testing.T) {
	in, app := io.Pipe()
	out, answers := io.Pipe()
	r := &rig{started: make(chan struct{}, 1), hold: make(chan struct{})}
	defer close(r.hold)
	served := make(chan error, 1)
	go func() {
		served <- Run(context.Background(), newServer(r), Options{In: in, Out: answers, Wait: time.Hour, Calls: 20 * time.Millisecond, Close: func() <-chan struct{} { return nil }})
	}()
	go func() { _, _ = io.Copy(io.Discard, out) }()
	for _, line := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"app","version":"0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"work","arguments":{"kind":"call"}}}`,
	} {
		if _, err := io.WriteString(app, line+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	<-r.started
	_ = app.Close()
	if err := <-served; !errors.Is(err, ErrStillWorking) {
		t.Errorf("%v", err)
	}
}

type badDisk struct{}

var errDisk = errors.New("disk gone")

func (badDisk) Read([]byte) (int, error) { return 0, errDisk }
func (badDisk) Close() error             { return nil }

func TestWhatWentWrongIsSaid(t *testing.T) {
	if err := Run(context.Background(), empty(), Options{In: badDisk{}, Out: io.Discard}); !errors.Is(err, errDisk) {
		t.Errorf("%v", err)
	}
	for range 100 {
		in, app := io.Pipe()
		go func() { _, _ = io.WriteString(app, "no message\n") }()
		if err := Run(context.Background(), empty(), Options{In: in, Out: io.Discard}); err == nil {
			t.Fatal("nothing is said of a line that is no message")
		}
	}
}

const childEnv = "MCPSERVE_CHILD"

const signalsEnv = "MCPSERVE_SIGNALS"

func TestMain(m *testing.M) {
	if os.Getenv(signalsEnv) != "" {
		_, stop := Signals(context.Background())
		defer stop()
		out, err := exec.Command("sh", "-c", "grep SigIgn /proc/self/status").Output()
		fmt.Print(signal.Ignored(syscall.SIGHUP), string(out), err)
		os.Exit(0)
	}
	if out := os.Getenv(childEnv); out != "" {
		child(out)
	}
	os.Exit(m.Run())
}

// child is a server process that writes a file once its job was stopped.
func child(out string) {
	ctx, stop := Signals(context.Background())
	defer stop()
	r := jobs.New(jobs.Options{})
	_, _ = r.Start(ctx, "x", jobs.Spec{}, func(ctx context.Context, _ *jobs.Job) (any, error) {
		_, _ = os.Stderr.WriteString("working\n")
		<-ctx.Done()
		time.Sleep(100 * time.Millisecond)
		for range 3 { // nobody reads that any more
			_, _ = os.Stderr.WriteString("stopping\n")
		}
		return nil, os.WriteFile(out, []byte("saved"), 0o600)
	})
	err := Run(ctx, mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil), Options{Close: r.Close})
	if err != nil && !errors.Is(err, context.Canceled) {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestAProcessSavesItsWork(t *testing.T) {
	for _, how := range []string{"the app dies", "a signal"} {
		t.Run(how, func(t *testing.T) {
			if how == "a signal" && runtime.GOOS == "windows" {
				t.Skip("a process cannot be sent a signal here")
			}
			out := t.TempDir() + "/out"
			cmd := exec.Command(os.Args[0])
			cmd.Env = append(os.Environ(), childEnv+"="+out)
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			stderr, err := cmd.StderrPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			if _, err := io.ReadFull(stderr, make([]byte, len("working\n"))); err != nil {
				t.Fatal(err)
			}
			if how == "a signal" {
				if err := cmd.Process.Signal(os.Interrupt); err != nil {
					t.Fatal(err)
				}
			} else {
				_, _, _ = stdin.Close(), stdout.Close(), stderr.Close()
			}
			if err := cmd.Wait(); err != nil {
				t.Error(err)
			}
			if b, err := os.ReadFile(out); string(b) != "saved" {
				t.Errorf("%q %v", b, err)
			}
		})
	}
}

// nohup still works, and what the server starts is not deaf to SIGPIPE.
func TestSignalsLeaveOthersAlone(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	for trap, ignored := range map[string]bool{"": false, "trap '' HUP; ": true} {
		cmd := exec.Command("sh", "-c", trap+`exec "$0"`, os.Args[0])
		cmd.Env = append(os.Environ(), signalsEnv+"=1")
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		hup, rest, _ := strings.Cut(string(out), "SigIgn:")
		mask, err := strconv.ParseUint(strings.Fields(rest)[0], 16, 64)
		if err != nil || hup != fmt.Sprint(ignored) || mask&(1<<(syscall.SIGPIPE-1)) != 0 {
			t.Errorf("%q: %s %v", trap, out, err)
		}
	}
}
