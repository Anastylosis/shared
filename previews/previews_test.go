package previews

import (
	"errors"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func newClock() *clock                 { return &clock{time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)} }
func (c *clock) now() time.Time        { return c.t }
func (c *clock) pass(by time.Duration) { c.t = c.t.Add(by) }

func gone(t *testing.T, s *Store, kind, id, why string) {
	t.Helper()
	if _, err := Look[string](s, kind, id); !errors.Is(err, ErrGone) {
		t.Errorf("%s: %v", why, err)
	}
}

func there(t *testing.T, s *Store, kind, id, why string) {
	t.Helper()
	if _, err := Look[string](s, kind, id); err != nil {
		t.Errorf("%s: %v", why, err)
	}
}

func take(t *testing.T, s *Store, kind, id string) *Claim {
	t.Helper()
	_, c, err := Take[string](s, kind, id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAPreviewWorksOnceForItsKindForAnHour(t *testing.T) {
	c := newClock()
	for _, total := range []int{0, 5} {
		s := New(Options{Now: c.now, Total: total})
		p := Add(s, "apply", "x")
		if p.Expires.Sub(p.Made) != time.Hour || p.Value != "x" {
			t.Errorf("%+v", p)
		}
		for range 2 {
			if got, err := Look[string](s, "apply", p.ID); err != nil || got != p {
				t.Fatalf("%+v, %v", got, err)
			}
		}
		var other *OtherKindError
		if _, _, err := Take[string](s, "undo", p.ID); !errors.As(err, &other) || other.Kind != "apply" || other.Want != "undo" {
			t.Errorf("another kind: %v", err)
		}
		if _, _, err := Take[int](s, "apply", p.ID); !errors.As(err, &other) {
			t.Errorf("another type: %v", err)
		}
		if _, _, err := Take[string](s, "apply", ""); !errors.Is(err, ErrNoID) {
			t.Errorf("no id: %v", err)
		}
		take(t, s, "apply", p.ID)
		gone(t, s, "apply", p.ID, "used")
		if _, c, err := Take[string](s, "apply", p.ID); !errors.Is(err, ErrGone) || c != nil {
			t.Errorf("used twice: %v", err)
		}

		p = Add(s, "apply", "y")
		c.pass(time.Hour - 1)
		there(t, s, "apply", p.ID, "just in time")
		c.pass(1)
		gone(t, s, "apply", p.ID, "an hour later")
	}
}

func TestTheNewestOfEachKindCounts(t *testing.T) {
	s := New(Options{})
	first, other := Add(s, "apply", "1"), Add(s, "undo", "1")
	second := Add(s, "apply", "2")
	gone(t, s, "apply", first.ID, "replaced")
	there(t, s, "undo", other.ID, "another kind")

	// Given back after a newer one: also when that is used up already.
	claim := take(t, s, "apply", second.ID)
	third := Add(s, "apply", "3")
	claim.Back()
	gone(t, s, "apply", second.ID, "given back beside a newer one")
	take(t, s, "apply", third.ID)
	claim.Back()
	gone(t, s, "apply", second.ID, "given back after a newer one was used")

	fourth := Add(s, "apply", "4")
	claim = take(t, s, "apply", fourth.ID)
	claim.Back()
	there(t, s, "apply", fourth.ID, "given back")
	take(t, s, "apply", fourth.ID)
	claim.Back()
	gone(t, s, "apply", fourth.ID, "an old claim gives back again")

	fifth := Add(s, "apply", "5")
	claim = take(t, s, "apply", fifth.ID)
	s.DropKind("apply")
	claim.Back()
	gone(t, s, "apply", fifth.ID, "a new look found nothing to do")
	there(t, s, "undo", other.ID, "another kind")
}

func TestSoManyInAll(t *testing.T) {
	c := newClock()
	s := New(Options{Now: c.now, Total: 3})
	var ids []string
	for _, v := range []string{"a", "b", "c", "d"} {
		ids = append(ids, Add(s, "k"+v[:1], v).ID)
		c.pass(time.Second)
	}
	gone(t, s, "ka", ids[0], "pushed out")
	there(t, s, "kb", ids[1], "the oldest left")
	claim := take(t, s, "kb", ids[1])
	there(t, s, "kd", Add(s, "kd", "e").ID, "a second of its kind")
	there(t, s, "kd", ids[3], "the first of its kind")
	claim.Back() // as the oldest of four, it is the one to go
	gone(t, s, "kb", ids[1], "given back to a full store")
}

func TestDrop(t *testing.T) {
	c := newClock()
	s := New(Options{Now: c.now, Total: 10})
	is := func(want string) func(string) bool { return func(v string) bool { return v == want } }
	Drop(s, is("a")) // before it was made: does not count
	a, b := Add(s, "k", "a"), Add(s, "k", "b")
	claimA, claimB := take(t, s, "k", a.ID), take(t, s, "k", b.ID)
	newer := Add(s, "k", "b")
	Drop(s, is("b"))
	Drop(s, func(int) bool { return true })
	claimA.Back()
	claimB.Back()
	there(t, s, "k", a.ID, "another one was dropped")
	gone(t, s, "k", b.ID, "dropped while it was taken")
	gone(t, s, "k", newer.ID, "dropped")
	c.pass(time.Hour)
	Add(s, "k", "c")
	if len(s.taken) != 0 {
		t.Errorf("%d drops kept for good", len(s.taken))
	}
}

func TestAClaimExpires(t *testing.T) {
	c := newClock()
	s := New(Options{Now: c.now, Life: 24 * time.Hour})
	p := Add(s, "k", "x")
	if p.Expires.Sub(p.Made) != time.Hour {
		t.Error("a preview can live longer than an hour")
	}
	claim := take(t, s, "k", p.ID)
	c.pass(time.Hour - 1)
	if err := claim.Expired(); err != nil {
		t.Error(err)
	}
	c.pass(1)
	if err := claim.Expired(); !errors.Is(err, ErrExpired) {
		t.Error(err)
	}
	claim.Back()
	gone(t, s, "k", p.ID, "given back too late")
	var none *Claim
	none.Back()
	if err := none.Expired(); err != nil {
		t.Error(err)
	}
}

// Go measures with a clock that stands still while the computer sleeps, if
// both times have it. No test can put a computer to sleep, but one can set the
// clock on the wall back, and take a time that has only that one.
func TestAPreviewAgesByEitherClock(t *testing.T) {
	made := time.Now()
	for name, tc := range map[string]struct {
		now time.Time
		old bool
	}{
		"at once":                   {made, false},
		"nearly an hour":            {made.Add(time.Hour - 1), false},
		"an hour":                   {made.Add(time.Hour), true},
		"an hour, by the wall only": {made.Round(0).Add(time.Hour), true},
		"set back":                  {made.Round(0).Add(-time.Hour), false},
	} {
		s := New(Options{Now: func() time.Time { return tc.now }})
		if s.old(made) != tc.old {
			t.Errorf("%s: old is %v", name, !tc.old)
		}
	}
}

func TestOnlyOneTakesIt(t *testing.T) {
	s := New(Options{})
	p := Add(s, "k", "x")
	var taken atomic.Int32
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if _, _, err := Take[string](s, "k", p.ID); err == nil {
				taken.Add(1)
			}
		})
	}
	wg.Wait()
	if taken.Load() != 1 {
		t.Errorf("taken %d times", taken.Load())
	}
}

func TestPick(t *testing.T) {
	known := []string{"a", "b", "c", "d"}
	all, err := Pick(nil, known)
	if err != nil || !slices.Equal(all, known) {
		t.Errorf("%v %v", all, err)
	}
	all[0] = "changed"
	if known[0] != "a" {
		t.Error("the preview can be changed through what was picked")
	}
	if got, err := Pick([]string{"d", "b"}, known); err != nil || !slices.Equal(got, []string{"b", "d"}) {
		t.Errorf("%v %v", got, err)
	}
	for want, only := range map[error][]string{ErrNothingPicked: {}, ErrNotInPreview: {"a", "x"}, ErrPickedTwice: {"a", "b", "a"}} {
		if got, err := Pick(only, known); !errors.Is(err, want) || got != nil {
			t.Errorf("%v: %v %v", only, got, err)
		}
	}
	var pe *PickError
	if _, err := Pick([]int{7}, []int{1}); !errors.As(err, &pe) || pe.Entry != 7 || !strings.Contains(err.Error(), `"7"`) {
		t.Errorf("%v", err)
	}
}

func FuzzPick(f *testing.F) {
	f.Add("abc", "ca")
	f.Add("aab", "a")
	f.Fuzz(func(t *testing.T, known, only string) {
		k := strings.Split(known, "")
		got, err := Pick(strings.Split(only, ""), k)
		if err != nil {
			if got != nil {
				t.Error("an error and a choice")
			}
			return
		}
		for _, id := range got {
			if !slices.Contains(k, id) || !strings.Contains(only, id) {
				t.Errorf("%q from %q by %q", got, known, only)
			}
		}
	})
}

func TestPart(t *testing.T) {
	all := []string{"aa", "bb", strings.Repeat("c", 100), "dd"}
	room := func(n int) *int { return &n }
	for name, tc := range map[string]struct {
		offset, most int
		room         *int
		want, next   int
	}{
		"all":            {0, 0, nil, 4, 0},
		"two":            {0, 2, nil, 2, 2},
		"the last":       {3, 2, nil, 1, 0},
		"past the end":   {9, 2, nil, 0, 0},
		"before it":      {-3, 1, nil, 1, 1},
		"small room":     {0, 0, room(10), 2, 2},
		"one is too big": {2, 0, room(10), 1, 3},
		"no room":        {0, 0, room(0), 1, 1},
	} {
		got, next := Part(all, tc.offset, tc.most, tc.room)
		if len(got) != tc.want || next != tc.next || got == nil {
			t.Errorf("%s: %d, next %d", name, len(got), next)
		}
	}
	left := room(100)
	if Part(all[:2], 0, 0, left); *left != 90 {
		t.Errorf("%d bytes left", *left)
	}
}

func FuzzPart(f *testing.F) {
	f.Add("a,bbbbbbbb,cc", 2, 9)
	f.Fuzz(func(t *testing.T, list string, most, bytes int) {
		all := strings.Split(list, ",")
		var got []string
		for next, first := 0, true; first || next > 0; first = false {
			room := bytes
			part, n := Part(all, next, most, &room)
			if len(part) == 0 || n > 0 && n <= next || most > 0 && len(part) > most {
				t.Fatalf("%d entries from %d, then %d", len(part), next, n)
			}
			got, next = append(got, part...), n
		}
		if !slices.Equal(got, all) {
			t.Errorf("%q became %q", all, got)
		}
	})
}

// The clock on the wall is set back over an hour, and then right again.
func TestAReplacedPreviewStaysGoneWhateverTheClock(t *testing.T) {
	c := newClock()
	s := New(Options{Now: c.now})
	old := Add(s, "x", "old")
	claim := take(t, s, "x", old.ID)
	c.pass(-2 * time.Hour)
	Add(s, "x", "new")
	c.pass(2*time.Hour + time.Minute)
	Add(s, "y", "other")
	claim.Back()
	gone(t, s, "x", old.ID, "replaced")
}

func TestPickOfNothing(t *testing.T) {
	for _, only := range [][]string{nil, {}} {
		if got, err := Pick(only, []string{}); !errors.Is(err, ErrNothingPicked) || got != nil {
			t.Errorf("%v %v", got, err)
		}
	}
	if got, err := Pick([]float64{1}, []float64{1, math.NaN()}); err != nil || len(got) != 1 {
		t.Errorf("a number that is none was added: %v %v", got, err)
	}
}
