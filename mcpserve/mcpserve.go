// Package mcpserve runs an MCP server over stdin and stdout for as long as the
// app at the other end wants it, and ends it without cutting work off.
package mcpserve

import (
	"context"
	"errors"
	"fmt"
	"io"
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
}

// Run serves until the app closes In, which is how an app leaves, or ctx ends.
// Then the calls that still run are cancelled, jobs are told to stop, and Run
// waits for both.
//
// It returns nil when the app left, the error of ctx when that ended, and
// ErrStillWorking when the wait was over first. s can be run once.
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
	select {
	case <-in.ended: // whatever the SDK makes of that
		err = nil
	default:
	}

	timeout := time.NewTimer(o.Wait)
	defer timeout.Stop()
	endCalls()
	var idle <-chan struct{}
	if o.Close != nil {
		idle = o.Close()
	}
	for ran != nil || idle != nil {
		select {
		case late := <-ran:
			_ = late // it was told to end
			ran = nil
		case <-idle:
			idle = nil
			stop()
		case <-timeout.C:
			return fmt.Errorf("%w after %s", ErrStillWorking, o.Wait)
		}
	}
	if why != nil {
		return why
	}
	return err
}

// reader says when reading ended, which the SDK tells only once every call
// has returned.
type reader struct {
	io.ReadCloser
	once  sync.Once
	ended chan struct{}
}

func (r *reader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if err != nil {
		r.once.Do(func() { close(r.ended) })
	}
	return n, err
}

// writer stays open when the SDK is done with it.
type writer struct{ io.Writer }

func (writer) Close() error { return nil }

// Signals is a context that ends when the process is told to: by Ctrl+C, by
// whoever ends it, or by a terminal that closes. It also has a write to an app
// that is gone fail instead of ending the process in the middle of its work.
func Signals(ctx context.Context) (context.Context, context.CancelFunc) {
	signal.Ignore(syscall.SIGPIPE)
	return signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
}

// Progress is a function that tells the app how a call is going, or nil if the
// app does not want to know. ctx and req are those of the call.
func Progress(ctx context.Context, req *mcp.CallToolRequest) func(message string) {
	if req == nil || req.Session == nil || req.Params == nil || req.Params.GetProgressToken() == nil {
		return nil
	}
	token, n, gone := req.Params.GetProgressToken(), 0.0, false
	var mu sync.Mutex
	return func(message string) {
		mu.Lock()
		defer mu.Unlock()
		if gone {
			return
		}
		// The protocol wants a number that grows, and counts start over at
		// each step of the work. So the counts go into the message.
		n++
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		gone = req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{ProgressToken: token, Progress: n, Message: message}) != nil
	}
}
