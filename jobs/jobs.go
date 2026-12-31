// Package jobs runs work that may outlast the call that asked for it. A call
// waits a little, answers with the job's id if that was not enough, and others
// look at the job, wait for it or stop it.
//
// Jobs live in memory and end with the process.
package jobs

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	// ErrClosed means that the registry is closed. It is also the cause in
	// the context of a job that is stopped by that, and by nothing before.
	ErrClosed = errors.New("no jobs are taken any more")
	// ErrStopped is the cause in the context of a job somebody stopped.
	ErrStopped = errors.New("the job was stopped")
	// ErrNotFound means that no job has the id, or it is forgotten.
	ErrNotFound = errors.New("there is no such job")
)

// FullError means that no more work can wait in line. Jobs are those that run
// or wait, oldest first; there may be none when a Join has the turn.
type FullError struct{ Jobs []View }

func (e *FullError) Error() string {
	if len(e.Jobs) == 0 {
		return "other work is going on"
	}
	return fmt.Sprintf("%d jobs are running or waiting already", len(e.Jobs))
}

// PanicError is the error of a job whose work panicked.
type PanicError struct {
	Value any
	Stack []byte
}

func (e *PanicError) Error() string { return fmt.Sprintf("panic: %v", e.Value) }

// Unwrap is the value the work panicked with, if that is an error.
func (e *PanicError) Unwrap() error {
	err, _ := e.Value.(error)
	return err
}

// Options are the rules of a Registry.
type Options struct {
	Parallel int // jobs that run at once, 1 if zero
	Waiting  int // jobs that may wait in line; with none, Start fails instead
	Keep     int // ended jobs that are remembered, 20 if zero
	// Forget leaves out a job that Run saw end, since its call has the answer.
	Forget bool
	// Panicked, if set, hears of a job's panic at once, to log it.
	Panicked func(View, *PanicError)
}

// State is where a job is.
type State string

// The last three are final.
const (
	Waiting  State = "waiting"
	Running  State = "running"
	Stopping State = "stopping" // told to stop, but still at it
	Done     State = "done"
	Failed   State = "failed"
	Stopped  State = "stopped"
)

// Final says whether the job has ended.
func (s State) Final() bool { return s == Done || s == Failed || s == Stopped }

// View is a job at one moment.
type View struct {
	ID, Kind string
	State    State
	Detail   any // from the Spec

	Doing       string // what it is at, and how far
	Done, Total int
	Began       bool // Begin was called, so it may have changed something

	Created, Started, Ended time.Time // zero until then
	Elapsed                 time.Duration

	// Told is why the job was told to stop: ErrStopped, ErrClosed or nil. Work
	// that then returns no error is Done all the same, perhaps with a part.
	Told error

	// Result is what the work returned. It may come with an Err: what was
	// done until then.
	Result any
	Err    error
}

// Spec is what a Registry has to know about a job.
type Spec struct {
	// Detail is anything the app wants to find again with the job. It is the
	// app's to guard, since the work goes on while others look.
	Detail any
	// NeverBegan is called once if the work never ran, also when Start itself
	// fails. It gives back what the job was going to use up. Whoever sees
	// that the job has ended sees that done.
	NeverBegan func()
	// Begins promises that the work calls Begin before it changes anything.
	// NeverBegan is then also called for work that failed or was stopped
	// before that, and Begin fails from then on.
	Begins bool
	// KeepOnCancel lets the job go on when the call that waits for it in Run
	// is cancelled, which apps also do when they lose patience.
	KeepOnCancel bool
}

// Work is what a job does. It should end soon once ctx does. ctx has the values
// of the call's context, but does not end with it.
type Work func(ctx context.Context, j *Job) (any, error)

// Job is one piece of work.
type Job struct {
	r      *Registry
	spec   Spec
	work   Work
	ctx    context.Context
	cancel context.CancelCauseFunc
	over   chan struct{} // closed when v is final

	// These are guarded by r.mu. The State in v is never Stopping. settled is
	// set once the outcome is known, a little before v is final. held is a job
	// of a Run that may forget it, which does not count for Keep until then.
	v             View
	settled, held bool
}

// Registry holds jobs and lets them run in the order they came.
type Registry struct {
	o       Options
	prefix  string
	closing chan struct{}
	idle    chan struct{} // closed when the registry is, and nothing goes on

	mu     sync.Mutex
	closed bool
	last   int
	taken  int     // turns
	ending int     // jobs out of the line whose NeverBegan may still run
	line   []*turn // those that wait for one
	jobs   []*Job  // oldest first
	ended  []*Job  // in the order they ended
}

// turn is a place in line, for a job or for a Join.
type turn struct {
	j     *Job
	ready chan struct{}
}

// New is a Registry without jobs.
func New(o Options) *Registry {
	o.Parallel = max(o.Parallel, 1)
	if o.Keep <= 0 {
		o.Keep = 20
	}
	return &Registry{
		o: o, closing: make(chan struct{}), idle: make(chan struct{}),
		// An id from an earlier process must not name a job of this one.
		prefix: strings.ToLower(rand.Text()[:6]),
	}
}

// Start puts work in line and does not wait for it. It fails with ErrClosed, a
// *FullError or the error of ctx.
func (r *Registry) Start(ctx context.Context, kind string, s Spec, work Work) (*Job, error) {
	return r.start(ctx, kind, s, work, false)
}

func (r *Registry) start(ctx context.Context, kind string, s Spec, work Work, held bool) (*Job, error) {
	j, err := r.enter(ctx, kind, s, work, held)
	if err != nil && s.NeverBegan != nil {
		s.NeverBegan()
	}
	return j, err
}

func (r *Registry) enter(ctx context.Context, kind string, s Spec, work Work, held bool) (*Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.taken >= r.o.Parallel {
		waits, busy := 0, []View{}
		for _, j := range r.jobs {
			if j.v.State == Waiting {
				waits++
			}
			if !j.v.State.Final() {
				busy = append(busy, j.viewLocked())
			}
		}
		if waits >= r.o.Waiting {
			return nil, &FullError{Jobs: busy}
		}
	}
	r.last++
	j := &Job{r: r, spec: s, work: work, held: held, over: make(chan struct{}), v: View{
		ID: fmt.Sprintf("%s-%d", r.prefix, r.last), Kind: kind, State: Waiting, Detail: s.Detail, Created: time.Now(),
	}}
	j.ctx, j.cancel = context.WithCancelCause(context.WithoutCancel(ctx))
	r.jobs = append(r.jobs, j)
	r.line = append(r.line, &turn{j: j})
	r.nextLocked()
	return j, nil
}

// nextLocked hands out the turns that are free, or says that all is quiet.
func (r *Registry) nextLocked() {
	for !r.closed && r.taken < r.o.Parallel && len(r.line) > 0 {
		t := r.line[0]
		r.line = slices.Delete(r.line, 0, 1)
		r.taken++
		if t.j == nil {
			close(t.ready)
			continue
		}
		t.j.v.State, t.j.v.Started = Running, time.Now()
		go r.run(t.j)
	}
	if r.closed && r.taken+r.ending == 0 {
		select {
		case <-r.idle:
		default:
			close(r.idle)
		}
	}
}

func (r *Registry) leave() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.taken--
	r.nextLocked()
}

func (r *Registry) run(j *Job) {
	var result any
	err := errors.New("the work ended its goroutine")
	// In defers, since work may also panic or call runtime.Goexit, and so may
	// Panicked.
	defer func() {
		defer func() { r.end(j, result, err) }()
		if v := recover(); v != nil {
			p := &PanicError{v, debug.Stack()}
			result, err = nil, p
			if r.o.Panicked != nil {
				r.o.Panicked(j.View(), p)
			}
		}
	}()
	result, err = j.work(j.ctx, j)
}

// end makes j final and frees its place. Only one caller gets here: the one
// that ran it, or the one that took it out of the line.
func (r *Registry) end(j *Job, result any, err error) {
	r.mu.Lock()
	ran := j.v.State != Waiting
	told := context.Cause(j.ctx)
	state := Done
	var p *PanicError
	switch {
	case !ran:
		state = Stopped
	case err != nil && told != nil && !errors.As(err, &p):
		state = Stopped
	case err != nil:
		state = Failed
	}
	unused := !ran || j.spec.Begins && !j.v.Began && state != Done
	j.settled = true
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		j.v.State, j.v.Result, j.v.Err, j.v.Told, j.v.Ended = state, result, err, told, time.Now()
		j.cancel(nil)
		if !j.held {
			r.keepLocked(j)
		}
		// Whoever sees the job end finds its place free.
		if ran {
			r.taken--
		} else {
			r.ending--
		}
		close(j.over)
		r.nextLocked()
	}()
	if unused && j.spec.NeverBegan != nil {
		j.spec.NeverBegan()
	}
}

// keepLocked remembers a job that has ended, in place of the oldest.
func (r *Registry) keepLocked(j *Job) {
	r.ended = append(r.ended, j)
	if len(r.ended) > r.o.Keep {
		r.forgetLocked(r.ended[0])
	}
}

func (r *Registry) forgetLocked(j *Job) {
	is := func(k *Job) bool { return k == j }
	r.ended = slices.DeleteFunc(r.ended, is)
	r.jobs = slices.DeleteFunc(r.jobs, is)
}

// Stop tells a job to end. One that still waits in line never runs, and one that
// runs ends when its work does; Over says when. A job that has ended stays as
// it is.
func (r *Registry) Stop(j *Job) {
	r.mu.Lock()
	j.cancel(ErrStopped)
	i := slices.IndexFunc(r.line, func(t *turn) bool { return t.j == j })
	if i >= 0 {
		r.line = slices.Delete(r.line, i, i+1)
		r.ending++
	}
	r.mu.Unlock()
	if i >= 0 {
		r.end(j, nil, ErrStopped)
	}
}

// Close stops every job and takes no more; none of those in line begins. The
// channel is closed once nothing runs any more.
func (r *Registry) Close() <-chan struct{} {
	r.mu.Lock()
	var out []*Job
	if !r.closed {
		r.closed = true
		close(r.closing)
		for _, t := range r.line {
			if t.j != nil {
				out = append(out, t.j)
			}
		}
		r.line = slices.DeleteFunc(r.line, func(t *turn) bool { return t.j != nil })
		r.ending += len(out)
		for _, j := range r.jobs {
			j.cancel(ErrClosed)
		}
		r.nextLocked()
	}
	r.mu.Unlock()
	for _, j := range out {
		r.end(j, nil, ErrClosed)
	}
	return r.idle
}

// Join waits for a turn in the same line without being a job, for an ordinary
// call that must not run beside one. leave ends the turn; calling it again does
// nothing. A job must not Join its own Registry.
func (r *Registry) Join(ctx context.Context) (leave func(), err error) {
	t := &turn{ready: make(chan struct{})}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, ErrClosed
	}
	r.line = append(r.line, t)
	r.nextLocked()
	r.mu.Unlock()

	select {
	case <-t.ready:
	case <-ctx.Done():
	case <-r.closing:
	}
	if err = ctx.Err(); err == nil {
		select {
		case <-r.closing:
			err = ErrClosed
		default:
			return sync.OnceFunc(r.leave), nil
		}
	}
	r.mu.Lock()
	i := slices.Index(r.line, t)
	if i >= 0 {
		r.line = slices.Delete(r.line, i, i+1)
	}
	r.mu.Unlock()
	if i < 0 { // its turn came just now
		r.leave()
	}
	return nil, err
}

// Patience is how long a call waits for a job, and what it hears meanwhile.
type Patience struct {
	// Most is the longest wait. Many apps give up on a call after a minute.
	Most time.Duration
	// Tell, if set, is called with the job every so often, 2s if Every is zero.
	Tell  func(View)
	Every time.Duration
}

// Wait returns nil when the job has ended or the patience has, and the error
// of ctx when that came first. It leaves the job alone in any case.
func (r *Registry) Wait(ctx context.Context, j *Job, p Patience) error {
	timer := time.NewTimer(p.Most)
	defer timer.Stop()
	var tick <-chan time.Time
	if p.Tell != nil {
		if p.Every <= 0 {
			p.Every = 2 * time.Second
		}
		t := time.NewTicker(p.Every)
		defer t.Stop()
		tick = t.C
	}
	for {
		select {
		case <-j.over:
			return nil
		case <-timer.C:
			return j.unlessOver(ctx)
		case <-ctx.Done():
			return j.unlessOver(ctx)
		case <-tick:
			p.Tell(j.View())
		}
	}
}

func (j *Job) unlessOver(ctx context.Context) error {
	select {
	case <-j.over:
		return nil
	default:
		return ctx.Err()
	}
}

// Run is Start and Wait. A call that is cancelled while it waits takes its job
// with it, unless the Spec keeps it; the error is then that of ctx. How the
// job itself went is in its View.
func (r *Registry) Run(ctx context.Context, kind string, s Spec, p Patience, work Work) (*Job, error) {
	j, err := r.start(ctx, kind, s, work, r.o.Forget)
	if err != nil {
		return nil, err
	}
	if r.o.Forget {
		defer func() { r.release(j, err == nil) }()
	}
	if err = r.Wait(ctx, j, p); err != nil && !s.KeepOnCancel {
		r.Stop(j)
	}
	return j, err
}

// release ends the hold that a Run has on its job. If the call has the answer,
// nobody else needs it.
func (r *Registry) release(j *Job, answered bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j.held = false
	switch {
	case !j.v.State.Final(): // end keeps it
	case answered:
		r.forgetLocked(j)
	default:
		r.keepLocked(j)
	}
}

// Find is the job with that id, or ErrNotFound.
func (r *Registry) Find(id string) (*Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, j := range r.jobs {
		if j.v.ID == id {
			return j, nil
		}
	}
	return nil, ErrNotFound
}

// Latest is the job that was started last, or ErrNotFound.
func (r *Registry) Latest() (*Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.jobs) == 0 {
		return nil, ErrNotFound
	}
	return r.jobs[len(r.jobs)-1], nil
}

// List is every job that is remembered, newest first.
func (r *Registry) List() []View {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]View, 0, len(r.jobs))
	for _, j := range slices.Backward(r.jobs) {
		out = append(out, j.viewLocked())
	}
	return out
}

// View is the job as it is now.
func (j *Job) View() View {
	j.r.mu.Lock()
	defer j.r.mu.Unlock()
	return j.viewLocked()
}

func (j *Job) viewLocked() View {
	v := j.v
	if !v.State.Final() && j.ctx.Err() != nil {
		v.Told = context.Cause(j.ctx)
		if v.State == Running {
			v.State = Stopping
		}
	}
	switch {
	case v.Started.IsZero():
	case v.Ended.IsZero():
		v.Elapsed = time.Since(v.Started)
	default:
		v.Elapsed = v.Ended.Sub(v.Started)
	}
	return v
}

// Over is closed when the job has ended.
func (j *Job) Over() <-chan struct{} { return j.over }

var errOver = errors.New("the job has ended")

// Begin says that from here on the work may have changed something. It fails
// if the job was stopped or has ended by now, and then the work must not go on.
func (j *Job) Begin() error {
	j.r.mu.Lock()
	defer j.r.mu.Unlock()
	if err := j.ctx.Err(); err != nil {
		return err
	}
	if j.settled {
		return errOver
	}
	j.v.Began = true
	return nil
}

// Progress says what the job is at and how far. While doing stays the same,
// done only grows, though goroutines may report out of order. Like Phase and
// Step, it does nothing once the job has ended.
func (j *Job) Progress(doing string, done, total int) {
	j.r.mu.Lock()
	defer j.r.mu.Unlock()
	if j.settled {
		return
	}
	if doing == j.v.Doing {
		done = max(done, j.v.Done)
	}
	j.v.Doing, j.v.Done, j.v.Total = doing, done, total
}

// Phase starts something new, with nothing done of it, even if it has the name
// of what was before.
func (j *Job) Phase(doing string, total int) {
	j.r.mu.Lock()
	defer j.r.mu.Unlock()
	if j.settled {
		return
	}
	j.v.Doing, j.v.Done, j.v.Total = doing, 0, total
}

// Step counts one more done. Another doing than before starts over at one.
func (j *Job) Step(doing string) {
	j.r.mu.Lock()
	defer j.r.mu.Unlock()
	if j.settled {
		return
	}
	if doing != j.v.Doing {
		j.v.Doing, j.v.Done, j.v.Total = doing, 0, 0
	}
	j.v.Done++
	if j.v.Total > 0 {
		j.v.Total = max(j.v.Total, j.v.Done)
	}
}
