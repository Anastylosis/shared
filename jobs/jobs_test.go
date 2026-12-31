package jobs

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

var ctx = context.Background()

// work that ends when hold is closed, whatever its context says.
func work(hold <-chan struct{}, result any, err error) Work {
	return func(context.Context, *Job) (any, error) { <-hold; return result, err }
}

// obedient work ends when it is told to.
func obedient(ctx context.Context, _ *Job) (any, error) { <-ctx.Done(); return nil, ctx.Err() }

func start(t *testing.T, r *Registry, s Spec, w Work) *Job {
	t.Helper()
	j, err := r.Start(ctx, "test", s, w)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func is(t *testing.T, j *Job, want State) View {
	t.Helper()
	synctest.Wait()
	v := j.View()
	if v.State != want {
		t.Errorf("job %s is %s (%v), want %s", v.ID, v.State, v.Err, want)
	}
	return v
}

func TestOneAtATimeInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(Options{Waiting: 2})
		hold := make(chan struct{})
		a := start(t, r, Spec{Detail: "d"}, work(hold, 1, nil))
		b := start(t, r, Spec{}, obedient)
		c := start(t, r, Spec{}, obedient)
		time.Sleep(3 * time.Second)
		if v := is(t, a, Running); v.Elapsed != 3*time.Second || v.Detail != "d" || v.Kind != "test" {
			t.Errorf("%+v", v)
		}
		is(t, b, Waiting)
		var full *FullError
		if _, err := r.Start(ctx, "test", Spec{}, obedient); !errors.As(err, &full) || len(full.Jobs) != 3 || full.Jobs[0].ID != a.View().ID {
			t.Errorf("a full line: %v", err)
		}
		r.Stop(b)
		if v := is(t, b, Stopped); !v.Started.IsZero() || v.Elapsed != 0 || !errors.Is(v.Err, ErrStopped) {
			t.Errorf("stopped in line: %+v", v)
		}
		r.Stop(a)
		is(t, a, Stopping)
		is(t, c, Waiting)
		close(hold)
		// It was told to stop, but did all it had to.
		if v := is(t, a, Done); v.Result != 1 {
			t.Errorf("%+v", v)
		}
		is(t, c, Running)
		r.Stop(c)
		is(t, c, Stopped)
		r.Stop(a)
		is(t, a, Done)
		list := r.List()
		if len(list) != 3 || list[0].ID != c.View().ID {
			t.Errorf("%+v", list)
		}
	})
}

func TestNoLineMeansBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(Options{})
		j := start(t, r, Spec{}, obedient)
		back := 0
		_, err := r.Start(ctx, "test", Spec{NeverBegan: func() { back++ }}, obedient)
		var full *FullError
		if !errors.As(err, &full) || full.Jobs[0].Kind != "test" || back != 1 {
			t.Errorf("%v, given back %d times", err, back)
		}
		r.Stop(j)
		synctest.Wait()
		is(t, start(t, r, Spec{}, work(closed, nil, nil)), Done)
	})
}

var closed = func() chan struct{} { c := make(chan struct{}); close(c); return c }()

func TestSeveralAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(Options{Parallel: 3, Waiting: 1})
		var all []*Job
		for range 4 {
			all = append(all, start(t, r, Spec{}, obedient))
		}
		for _, j := range all[:3] {
			is(t, j, Running)
		}
		is(t, all[3], Waiting)
		r.Stop(all[1])
		is(t, all[3], Running)
		<-r.Close()
	})
}

func TestStates(t *testing.T) {
	boom := errors.New("boom")
	synctest.Test(t, func(t *testing.T) {
		var heard []string
		r := New(Options{Panicked: func(v View, p *PanicError) {
			heard = append(heard, fmt.Sprint(v.ID != "", p.Value, strings.Contains(string(p.Stack), "jobs_test")))
		}})
		if v := is(t, start(t, r, Spec{}, work(closed, "half", boom)), Failed); v.Result != "half" || !errors.Is(v.Err, boom) {
			t.Errorf("%+v", v)
		}
		v := is(t, start(t, r, Spec{}, func(context.Context, *Job) (any, error) { panic(boom) }), Failed)
		var p *PanicError
		if !errors.As(v.Err, &p) || !errors.Is(v.Err, boom) || !slices.Equal(heard, []string{"true boom true"}) {
			t.Errorf("%+v %v", v, heard)
		}
		if v := is(t, start(t, r, Spec{}, func(context.Context, *Job) (any, error) { runtime.Goexit(); return nil, nil }), Failed); v.Err == nil {
			t.Error("work that ended its goroutine is fine")
		}
		// The next one still gets its turn.
		is(t, start(t, r, Spec{}, work(closed, nil, nil)), Done)
		// Stopped work may say how far it got, and a panic is a failure even then.
		j := start(t, r, Spec{}, func(ctx context.Context, _ *Job) (any, error) { <-ctx.Done(); return 7, boom })
		r.Stop(j)
		if v := is(t, j, Stopped); v.Result != 7 || !errors.Is(v.Err, boom) {
			t.Errorf("%+v", v)
		}
		j = start(t, r, Spec{}, func(ctx context.Context, _ *Job) (any, error) { <-ctx.Done(); panic("late") })
		r.Stop(j)
		is(t, j, Failed)
	})
}

// What a job was going to use up comes back if, and only if, it was not used.
func TestNeverBegan(t *testing.T) {
	fails := errors.New("fails")
	begins := func(end error) Work {
		return func(_ context.Context, j *Job) (any, error) {
			if err := j.Begin(); err != nil {
				return nil, err
			}
			return nil, end
		}
	}
	for name, tc := range map[string]struct {
		begins bool
		work   Work
		back   int
	}{
		"failed, and does not say when it begins": {false, work(closed, nil, fails), 0},
		"failed before it began":                  {true, work(closed, nil, fails), 1},
		"panicked before it began":                {true, func(context.Context, *Job) (any, error) { panic("x") }, 1},
		"failed after it began":                   {true, begins(fails), 0},
		"done without a change":                   {true, work(closed, nil, nil), 0},
		"done":                                    {true, begins(nil), 0},
	} {
		synctest.Test(t, func(t *testing.T) {
			back := 0
			r := New(Options{})
			j := start(t, r, Spec{Begins: tc.begins, NeverBegan: func() { back++ }}, tc.work)
			<-j.Over()
			if back != tc.back {
				t.Errorf("%s: given back %d times", name, back)
			}
		})
	}
	synctest.Test(t, func(t *testing.T) {
		r := New(Options{Waiting: 5})
		hold, back := make(chan struct{}), 0
		s := Spec{Begins: true, NeverBegan: func() { back++ }}
		late := start(t, r, s, func(_ context.Context, j *Job) (any, error) {
			<-hold
			if err := j.Begin(); !errors.Is(err, context.Canceled) {
				t.Errorf("a stopped job began: %v", err)
			}
			return nil, errors.New("stopped")
		})
		waits := start(t, r, Spec{NeverBegan: s.NeverBegan}, obedient)
		r.Stop(waits)
		if back != 1 {
			t.Errorf("stopped in line: given back %d times", back)
		}
		r.Stop(late)
		close(hold)
		<-late.Over()
		if v := late.View(); back != 2 || v.Began {
			t.Errorf("given back %d times, %+v", back, v)
		}
		gone, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := r.Start(gone, "test", s, obedient); !errors.Is(err, context.Canceled) || back != 3 {
			t.Errorf("a call that is gone: %v, %d", err, back)
		}
		<-r.Close()
		if _, err := r.Start(ctx, "test", s, obedient); !errors.Is(err, ErrClosed) || back != 4 {
			t.Errorf("closed: %v, %d", err, back)
		}
	})
}

func TestClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(Options{Waiting: 5})
		hold := make(chan struct{})
		var cause error
		a := start(t, r, Spec{KeepOnCancel: true}, func(ctx context.Context, _ *Job) (any, error) {
			<-ctx.Done()
			cause = context.Cause(ctx)
			<-hold
			return nil, ctx.Err()
		})
		b, c := start(t, r, Spec{}, obedient), start(t, r, Spec{}, obedient)
		idle := r.Close()
		for _, j := range []*Job{b, c} {
			if v := is(t, j, Stopped); !v.Started.IsZero() || !errors.Is(v.Err, ErrClosed) {
				t.Errorf("%+v", v)
			}
		}
		select {
		case <-idle:
			t.Error("idle while a job runs")
		default:
		}
		close(hold)
		<-idle
		if a.View().State != Stopped || !errors.Is(cause, ErrClosed) {
			t.Errorf("%v %v", a.View().State, cause)
		}
		<-r.Close()
		<-New(Options{}).Close()
	})
}

func TestWaitAndRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(Options{Waiting: 5})
		begun := time.Now()
		told := 0
		j, err := r.Run(ctx, "slow", Spec{}, Patience{Most: 9 * time.Second, Tell: func(v View) {
			told++
			if v.State != Running {
				t.Errorf("%+v", v)
			}
		}}, obedient)
		if err != nil || time.Since(begun) != 9*time.Second || told != 4 {
			t.Fatalf("%v after %s, told %d times", err, time.Since(begun), told)
		}
		is(t, j, Running)

		// A call that is given up takes its job with it.
		brief, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		second, err := r.Run(brief, "test", Spec{}, Patience{Most: time.Minute}, obedient)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Error(err)
		}
		is(t, second, Stopped)
		// One that changes things may ask to go on.
		brief, cancel = context.WithTimeout(ctx, time.Second)
		defer cancel()
		third, err := r.Run(brief, "test", Spec{KeepOnCancel: true}, Patience{Most: time.Minute}, obedient)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Error(err)
		}
		is(t, third, Waiting)
		// Waiting for a job never stops it.
		if err := r.Wait(brief, j, Patience{Most: time.Minute}); !errors.Is(err, context.DeadlineExceeded) {
			t.Error(err)
		}
		if err := r.Wait(ctx, j, Patience{}); err != nil {
			t.Error(err)
		}
		is(t, j, Running)
		r.Stop(j)
		<-j.Over()
		if err := r.Wait(brief, j, Patience{Most: time.Minute}); err != nil {
			t.Errorf("an ended job, for a call that is gone: %v", err)
		}
		<-r.Close()
	})
}

type key struct{}

func TestWorkHasTheValuesOfItsCall(t *testing.T) {
	call, cancel := context.WithCancel(context.WithValue(ctx, key{}, "v"))
	j, err := New(Options{}).Start(call, "test", Spec{}, func(ctx context.Context, _ *Job) (any, error) {
		cancel()
		return ctx.Value(key{}), ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	<-j.Over()
	if v := j.View(); v.Result != "v" || v.Err != nil {
		t.Errorf("%+v", v)
	}
}

func TestOnlySomeAreRemembered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(Options{Parallel: 2, Keep: 2})
		hold := make(chan struct{})
		long := start(t, r, Spec{}, work(hold, nil, nil))
		var ids []string
		for range 4 {
			j := start(t, r, Spec{}, work(closed, nil, nil))
			<-j.Over()
			synctest.Wait()
			ids = append(ids, j.View().ID)
		}
		for i, id := range ids {
			if _, err := r.Find(id); (i < 2) != errors.Is(err, ErrNotFound) {
				t.Errorf("job %d: %v", i, err)
			}
		}
		// The one that ended last stays, though it was started first.
		close(hold)
		<-long.Over()
		if j, err := r.Find(long.View().ID); err != nil || j != long || len(r.List()) != 2 {
			t.Errorf("%v, %d jobs", err, len(r.List()))
		}
		if j, err := r.Latest(); err != nil || j.View().ID != ids[3] {
			t.Error(err)
		}

		r = New(Options{Forget: true, Waiting: 1})
		if _, err := r.Latest(); !errors.Is(err, ErrNotFound) {
			t.Error(err)
		}
		j, err := r.Run(ctx, "test", Spec{}, Patience{Most: time.Second}, work(closed, 5, nil))
		if err != nil || j.View().Result != 5 || len(r.List()) != 0 {
			t.Errorf("%v %+v, %d jobs", err, j.View(), len(r.List()))
		}
		if _, err = r.Run(ctx, "test", Spec{}, Patience{Most: time.Second}, obedient); err != nil || len(r.List()) != 1 {
			t.Errorf("%v, %d jobs", err, len(r.List()))
		}
		<-r.Close()
	})
	if a, b := New(Options{}), New(Options{}); a.prefix == b.prefix {
		t.Error("two processes give the same ids")
	}
}

func TestJoin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(Options{})
		leave, err := r.Join(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// A turn is as good as a job to those behind it.
		if _, err := r.Start(ctx, "test", Spec{}, obedient); err == nil {
			t.Error("a job runs beside an ordinary call")
		}
		leave()
		j := start(t, r, Spec{}, obedient)
		leave()
		is(t, j, Running)

		brief, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if _, err := r.Join(brief); !errors.Is(err, context.DeadlineExceeded) {
			t.Error(err)
		}
		if len(r.line) != 0 {
			t.Error("a call that is gone stays in line")
		}
		joined := make(chan error)
		go func() {
			leave, err := r.Join(ctx)
			if err == nil {
				defer leave()
			}
			joined <- err
		}()
		r.Stop(j)
		if err := <-joined; err != nil {
			t.Error(err)
		}
		synctest.Wait()
		hold := make(chan struct{})
		start(t, r, Spec{}, work(hold, nil, nil))
		go func() { _, err := r.Join(ctx); joined <- err }()
		synctest.Wait()
		idle := r.Close()
		if err := <-joined; !errors.Is(err, ErrClosed) {
			t.Error(err)
		}
		if _, err := r.Join(ctx); !errors.Is(err, ErrClosed) {
			t.Error(err)
		}
		close(hold)
		<-idle
	})
}

func TestProgress(t *testing.T) {
	r := New(Options{})
	j := start(t, r, Spec{}, obedient)
	at := func(doing string, done, total int) {
		t.Helper()
		if v := j.View(); v.Doing != doing || v.Done != done || v.Total != total {
			t.Errorf("%q %d of %d, want %q %d of %d", v.Doing, v.Done, v.Total, doing, done, total)
		}
	}
	j.Progress("copy", 3, 9)
	j.Progress("copy", 2, 9)
	at("copy", 3, 9)
	j.Step("copy")
	at("copy", 4, 9)
	j.Phase("copy", 1)
	j.Step("copy")
	j.Step("copy")
	at("copy", 2, 2)
	j.Step("scan")
	j.Step("scan")
	at("scan", 2, 0)
	<-r.Close()
}

// Everything at once, for the race detector: no job is lost, none runs beside
// too many others, and each gives back at most once.
func TestAllAtOnce(t *testing.T) {
	const parallel, waiting = 3, 4
	r := New(Options{Parallel: parallel, Waiting: waiting, Keep: 5})
	var inside, ended, refused, back, ran atomic.Int32
	enter := func() {
		if n := inside.Add(1); n > parallel {
			t.Errorf("%d at once", n)
		}
		runtime.Gosched()
		inside.Add(-1)
	}
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			for k := range 100 {
				if (i+k)%5 == 0 {
					if leave, err := r.Join(ctx); err == nil {
						enter()
						leave()
					}
					continue
				}
				var mine atomic.Int32
				j, err := r.Start(ctx, "test", Spec{Begins: true, NeverBegan: func() { mine.Add(1); back.Add(1) }}, func(_ context.Context, j *Job) (any, error) {
					enter()
					if err := j.Begin(); err != nil {
						return nil, err
					}
					ran.Add(1)
					return nil, nil
				})
				if err != nil {
					refused.Add(1)
				} else {
					switch k % 3 {
					case 0:
						go r.Stop(j)
						r.Stop(j)
					case 1:
						r.List()
					}
					<-j.Over()
					ended.Add(1)
					if v := j.View(); !v.State.Final() || (mine.Load() == 1) != (v.State == Stopped) {
						t.Errorf("%+v, given back %d times", v, mine.Load())
					}
				}
				if mine.Load() > 1 {
					t.Error("given back twice")
				}
			}
		})
	}
	wg.Wait()
	<-r.Close()
	if ended.Load()+refused.Load() != 1280 || back.Load()+ran.Load() != 1280 {
		t.Errorf("%d ended, %d refused, %d ran, %d given back", ended.Load(), refused.Load(), ran.Load(), back.Load())
	}
}

// Closing while jobs come in leaves nothing behind.
func TestCloseMeetsStart(t *testing.T) {
	for range 200 {
		r := New(Options{Parallel: 2, Waiting: 3})
		var wg sync.WaitGroup
		var jobs [6]*Job
		for i := range jobs {
			wg.Go(func() { jobs[i], _ = r.Start(ctx, "test", Spec{}, obedient) })
		}
		<-r.Close()
		wg.Wait()
		for _, j := range jobs {
			if j != nil && j.View().State != Stopped {
				t.Fatalf("%+v", j.View())
			}
		}
	}
}

// Whoever sees a job end can start the next one, without a line.
func TestThePlaceIsFreeWhenTheJobIsOver(t *testing.T) {
	for range 20000 {
		r := New(Options{})
		hold := make(chan struct{})
		j := start(t, r, Spec{}, work(hold, 1, nil))
		go close(hold)
		<-j.Over()
		if _, err := r.Start(ctx, "next", Spec{}, work(closed, 1, nil)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBusyWithoutAJob(t *testing.T) {
	r := New(Options{})
	leave, err := r.Join(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var full *FullError
	if _, err := r.Start(ctx, "x", Spec{}, work(closed, 1, nil)); !errors.As(err, &full) || len(full.Jobs) != 0 || err.Error() != "other work is going on" {
		t.Errorf("%v", err)
	}
	leave()
}

// The job that runs ends while Close is at those in line.
func TestNoneBeginsAfterClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(Options{Waiting: 5})
		hold := make(chan struct{})
		first := start(t, r, Spec{}, work(hold, nil, nil))
		end := Spec{NeverBegan: func() {
			select {
			case <-hold:
			default:
				close(hold)
				<-first.Over()
				time.Sleep(time.Millisecond)
			}
		}}
		var waiting []*Job
		for range 3 {
			waiting = append(waiting, start(t, r, end, func(_ context.Context, j *Job) (any, error) {
				t.Error("it runs")
				return nil, j.Begin()
			}))
		}
		<-r.Close()
		for _, j := range waiting {
			if v := is(t, j, Stopped); !errors.Is(v.Told, ErrClosed) || !errors.Is(v.Err, ErrClosed) {
				t.Errorf("%+v", v)
			}
		}
	})
}

// Once a preview was given back, nothing may change any more.
func TestNoBeginAfterNeverBegan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(Options{})
		var self *Job
		var late error
		j, _ := r.Start(ctx, "x", Spec{Begins: true, NeverBegan: func() {
			late = self.Begin()
			self.Progress("late", 1, 2)
		}}, func(_ context.Context, j *Job) (any, error) {
			self = j
			return nil, errors.New("no")
		})
		<-j.Over()
		j.Phase("later", 1)
		j.Step("latest")
		if v := is(t, j, Failed); late == nil || v.Began || v.Doing != "" || j.Begin() == nil {
			t.Errorf("%v %+v", late, v)
		}
	})
}

// Callbacks may use the Registry, and may end badly.
func TestCallbacks(t *testing.T) {
	for name, back := range map[string]func(*Registry, *Job){
		"Stop":  func(r *Registry, j *Job) { r.Stop(j) },
		"Close": func(r *Registry, _ *Job) { r.Close() },
		"List":  func(r *Registry, _ *Job) { r.List() },
	} {
		synctest.Test(t, func(t *testing.T) {
			r := New(Options{Waiting: 1})
			start(t, r, Spec{}, obedient)
			var j *Job
			j = start(t, r, Spec{NeverBegan: func() { back(r, j) }}, obedient)
			r.Stop(j)
			<-j.Over()
			<-r.Close()
			t.Log(name)
		})
	}
	synctest.Test(t, func(t *testing.T) {
		r := New(Options{Panicked: func(View, *PanicError) { runtime.Goexit() }})
		j := start(t, r, Spec{}, func(context.Context, *Job) (any, error) { panic("x") })
		<-j.Over()
		is(t, j, Failed)
		<-r.Close()
	})
}

// Close waits for a preview that is being given back.
func TestCloseWaitsForNeverBegan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(Options{Waiting: 1})
		start(t, r, Spec{}, obedient)
		back := false
		j := start(t, r, Spec{NeverBegan: func() { time.Sleep(time.Second); back = true }}, obedient)
		go r.Stop(j)
		synctest.Wait()
		<-r.Close()
		if !back {
			t.Error("idle, with a preview not given back yet")
		}
	})
}

func TestTold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(Options{})
		j := start(t, r, Spec{}, func(ctx context.Context, _ *Job) (any, error) { <-ctx.Done(); return "half", nil })
		if v := j.View(); v.Told != nil {
			t.Errorf("%+v", v)
		}
		r.Stop(j)
		<-j.Over()
		if v := is(t, j, Done); !errors.Is(v.Told, ErrStopped) || v.Result != "half" {
			t.Errorf("%+v", v)
		}
		j = start(t, r, Spec{}, work(closed, 1, nil))
		<-j.Over()
		r.Stop(j)
		if v := is(t, j, Done); v.Told != nil {
			t.Errorf("%+v", v)
		}
	})
}

// What a call answers itself takes no place from what others may ask for.
func TestForgottenJobsPushNothingOut(t *testing.T) {
	r := New(Options{Forget: true, Keep: 1, Parallel: 2})
	first := start(t, r, Spec{}, work(closed, "result", nil))
	<-first.Over()
	for range 5 {
		if _, err := r.Run(ctx, "quick", Spec{}, Patience{Most: time.Minute}, work(closed, 1, nil)); err != nil {
			t.Fatal(err)
		}
	}
	if l := r.List(); len(l) != 1 || l[0].Result != "result" {
		t.Errorf("%+v", l)
	}
	// One whose call was cancelled is remembered.
	c, cancel := context.WithCancel(ctx)
	j, err := r.Run(c, "x", Spec{}, Patience{Most: time.Minute}, func(ctx context.Context, _ *Job) (any, error) {
		cancel()
		<-ctx.Done()
		return nil, ctx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	<-j.Over()
	if _, err := r.Find(j.View().ID); err != nil {
		t.Error(err)
	}
}

// A call that is cancelled as its patience ends still takes its job with it.
func TestCancelledAtTheLastMoment(t *testing.T) {
	for range 50 {
		synctest.Test(t, func(t *testing.T) {
			r := New(Options{})
			c, cancel := context.WithCancel(ctx)
			defer cancel()
			j, err := r.Run(c, "x", Spec{}, Patience{Most: 25 * time.Second, Every: 24 * time.Second, Tell: func(View) {
				cancel()
				time.Sleep(2 * time.Second)
			}}, obedient)
			if !errors.Is(err, context.Canceled) {
				t.Errorf("%v", err)
			}
			r.Stop(j)
			<-j.Over()
		})
	}
}
