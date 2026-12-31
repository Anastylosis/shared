// Package mcpserve runs an MCP server over stdin and stdout for as long as the
// app at the other end wants it, and ends it without cutting work off.
package mcpserve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ErrStillWorking means that work had not ended when the wait was over.
var ErrStillWorking = errors.New("work was still going on")

// Options are how a server is run.
type Options struct {
	In  io.ReadCloser // os.Stdin if nil
	Out io.Writer     // os.Stdout if nil; it is not closed
	// Close, if set, is called once when the server ends. It tells the app's
	// jobs to stop, and its channel is closed when they have.
	Close func() <-chan struct{}
	// Wait is how long ending may take, 30s if zero.
	Wait time.Duration
	// Calls is how long of that the calls have which still run when the jobs
	// have ended, all of it if zero. A call can hang where no job is at stake.
	Calls time.Duration
}

// Run serves until the app closes In, which is how an app leaves, or ctx ends.
// Then the calls that still run are cancelled, jobs are told to stop, and Run
// waits for both.
//
// It returns nil when the app left, the error of ctx when that ended,
// ErrStillWorking when the wait was over first, and otherwise what went wrong
// between app and server. s can be run once.
func Run(ctx context.Context, s *mcp.Server, o Options) error {
	if o.In == nil {
		o.In = os.Stdin
	}
	if o.Out == nil {
		o.Out = os.Stdout
	}
	if o.Wait <= 0 {
		o.Wait = 30 * time.Second
	}
	// The SDK ends the calls itself when the app leaves, but not on a signal.
	calls, endCalls := context.WithCancel(context.Background())
	defer endCalls()
	s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			defer context.AfterFunc(calls, cancel)()
			return next(ctx, method, req)
		}
	})
	in := &reader{ReadCloser: o.In, ended: make(chan struct{})}
	served, stop := context.WithCancel(ctx)
	defer stop()
	ran := make(chan error, 1)
	go func() { ran <- s.Run(served, &mcp.IOTransport{Reader: in, Writer: writer{o.Out}}) }()

	var err error
	select {
	case err = <-ran:
		ran = nil
	case <-in.ended:
	case <-ctx.Done():
	}
	why := ctx.Err()

	timeout := time.NewTimer(o.Wait)
	defer timeout.Stop()
	endCalls()
	var closed <-chan struct{}
	if o.Close != nil {
		// Apart, since what it runs of the app may hang as well.
		done := make(chan struct{})
		go func() {
			if idle := o.Close(); idle != nil {
				<-idle
			}
			close(done)
		}()
		closed = done
	}
	var late <-chan time.Time
	if closed == nil {
		late = o.callsOver()
	}
	for ran != nil || closed != nil {
		select {
		case err = <-ran:
			ran = nil
		case <-closed:
			closed, late = nil, o.callsOver()
			stop()
		case <-late:
			return fmt.Errorf("%w: a call, %s after the jobs", ErrStillWorking, o.Calls)
		case <-timeout.C:
			return fmt.Errorf("%w after %s", ErrStillWorking, o.Wait)
		}
	}
	if why != nil {
		return why
	}
	return in.explain(err)
}

func (o Options) callsOver() <-chan time.Time {
	if o.Calls <= 0 {
		return nil
	}
	return time.After(o.Calls)
}

// reader says when reading ended, which the SDK tells only once every call
// has returned.
type reader struct {
	io.ReadCloser
	once  sync.Once
	ended chan struct{}
	err   error // once ended is closed
}

func (r *reader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if err != nil {
		r.once.Do(func() {
			r.err = err
			close(r.ended)
		})
	}
	return n, err
}

// explain is what went wrong, given what the SDK says: nothing, if the app
// left or the server was told to end.
func (r *reader) explain(err error) error {
	select {
	case <-r.ended:
		if errors.Is(r.err, io.EOF) {
			return nil
		}
		if !shut(r.err) { // or the SDK closed it, for a reason of its own
			return fmt.Errorf("read from the app: %w", r.err)
		}
	default:
	}
	if shut(err) || errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func shut(err error) bool { return errors.Is(err, os.ErrClosed) || errors.Is(err, io.ErrClosedPipe) }

// writer stays open when the SDK is done with it.
type writer struct{ io.Writer }

func (writer) Close() error { return nil }

// Signals is a context that ends when the process is told to: by Ctrl+C, by
// whoever ends it, or by a terminal that closes. What the process was started
// to ignore, as nohup does, it still ignores. Signals also has a write to an
// app that is gone fail instead of ending the process in the middle of its work.
func Signals(ctx context.Context) (context.Context, context.CancelFunc) {
	// Not signal.Ignore: programs that the server starts would inherit that.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	heard := []os.Signal{syscall.SIGTERM}
	for _, s := range []os.Signal{os.Interrupt, syscall.SIGHUP} {
		if !signal.Ignored(s) {
			heard = append(heard, s)
		}
	}
	return signal.NotifyContext(ctx, heard...)
}

// Progress is a function that tells the app how a call is going, or nil if the
// app does not want to know. ctx and req are those of the call. A total of 0
// means that nobody knows how much there is.
func Progress(ctx context.Context, req *mcp.CallToolRequest) func(message string, done, total int) {
	if req == nil || req.Session == nil || req.Params == nil || req.Params.GetProgressToken() == nil {
		return nil
	}
	token, gone := req.Params.GetProgressToken(), false
	var c counter
	var mu sync.Mutex
	return func(message string, done, total int) {
		mu.Lock()
		defer mu.Unlock()
		if gone {
			return
		}
		p := &mcp.ProgressNotificationParams{ProgressToken: token, Message: message}
		p.Progress, p.Total = c.next(done, total)
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		gone = req.Session.NotifyProgress(ctx, p) != nil
	}
}

// counter makes one count that always grows, as the protocol wants it, of
// counts that start over at each step of the work.
type counter struct {
	last float64 // sent
	base float64 // what the steps before came to
	done int     // in this step
}

func (c *counter) next(done, total int) (progress, of float64) {
	if total <= 0 {
		c.last = math.Floor(c.last) + 1
		c.base, c.done = c.last, 0
		return c.last, 0
	}
	if done < c.done {
		c.base = math.Floor(c.last)
	}
	c.done = done
	// The same again, with another message, is the least bit more.
	c.last = max(c.base+float64(done), math.Nextafter(c.last, math.Inf(1)))
	return c.last, c.base + float64(total)
}
