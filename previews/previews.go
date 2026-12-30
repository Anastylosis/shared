// Package previews keeps what a person was shown, so that exactly that can be
// carried out afterwards.
//
// A tool that changes something takes the id of a preview and nothing that
// could widen it. A preview works once, for an hour, for the tool it was made
// for, and only in the process that made it. No option changes any of that
// except the hour, which can be shorter.
package previews

import (
	"crypto/rand"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
)

// Life is how long a preview works, unless Options say less.
const Life = time.Hour

var (
	// ErrGone means that no preview has the id: it was used, is too old, was
	// replaced by a newer one or never was.
	ErrGone = errors.New("there is no such preview any more")
	// ErrNoID means that the id is empty.
	ErrNoID = errors.New("the id of a preview is missing")
	// ErrExpired means that a preview got too old after it was taken.
	ErrExpired = errors.New("the preview expired before its turn came")
)

// OtherKindError means that the preview was made for something else.
type OtherKindError struct{ Kind, Want string }

func (e *OtherKindError) Error() string {
	return "that is a preview of " + e.Kind + ", not of " + e.Want
}

// Options change what a Store keeps.
type Options struct {
	// Life is how long a preview works, at most an hour.
	Life time.Duration
	// Total, if above zero, keeps that many previews, whatever their kind,
	// and forgets the oldest when there are more. Zero keeps the newest of
	// each kind: a new one takes the place of the one before.
	Total int
	// Now replaces time.Now in tests.
	Now func() time.Time
}

// Preview is one that is kept.
type Preview[T any] struct {
	ID            string
	Value         T
	Made, Expires time.Time
}

// Store holds the previews of one process, in memory only.
type Store struct {
	life  time.Duration
	total int
	now   func() time.Time

	mu   sync.Mutex
	kept []kept // oldest first
	// drops are the calls that made previews invalid in the last hour, for
	// those that were taken at the time. dropped is how many there ever were.
	drops   []drop
	dropped int
}

type kept struct {
	id, kind string
	value    any
	made     time.Time
}

type drop struct {
	n     int
	at    time.Time
	match func(kind string, value any) bool
}

// New is an empty Store.
func New(o Options) *Store {
	if o.Life <= 0 || o.Life > Life {
		o.Life = Life
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Store{life: o.Life, total: o.Total, now: o.Now}
}

// Add keeps v as a preview of kind.
func Add[T any](s *Store, kind string, v T) Preview[T] {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.total <= 0 {
		s.dropLocked(ofKind(kind))
	}
	k := kept{id: strings.ToLower(rand.Text()), kind: kind, value: v, made: s.now()}
	s.kept = append(s.kept, k)
	s.tidyLocked()
	return preview(s, k, v)
}

// Look is the preview, which stays, to show more of it.
func Look[T any](s *Store, kind, id string) (Preview[T], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, p, err := find[T](s, kind, id)
	return p, err
}

// Take is the preview, which from now on is gone. The claim gives it back if
// the work on it never began.
func Take[T any](s *Store, kind, id string) (Preview[T], *Claim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i, p, err := find[T](s, kind, id)
	if err != nil {
		return p, nil, err
	}
	c := &Claim{s: s, k: s.kept[i], dropped: s.dropped}
	s.kept = slices.Delete(s.kept, i, i+1)
	return p, c, nil
}

// Drop makes the previews that hold a T and match invalid, also one that is
// taken right now: it does not come back.
func Drop[T any](s *Store, match func(T) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropLocked(func(_ string, value any) bool {
		v, ok := value.(T)
		return ok && match(v)
	})
}

// DropKind is Drop for every preview of a kind. It is for a new look that
// found nothing to carry out: what was shown before no longer counts then.
func (s *Store) DropKind(kind string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropLocked(ofKind(kind))
}

func ofKind(kind string) func(string, any) bool {
	return func(k string, _ any) bool { return k == kind }
}

func (s *Store) dropLocked(match func(string, any) bool) {
	s.kept = slices.DeleteFunc(s.kept, func(k kept) bool { return match(k.kind, k.value) })
	s.dropped++
	s.drops = append(s.drops, drop{s.dropped, s.now(), match})
	s.tidyLocked()
}

// tidyLocked forgets what is too old or too much.
func (s *Store) tidyLocked() {
	s.kept = slices.DeleteFunc(s.kept, func(k kept) bool { return s.old(k.made) })
	if s.total > 0 && len(s.kept) > s.total {
		s.kept = slices.Delete(s.kept, 0, len(s.kept)-s.total)
	}
	// What was taken before such a drop is too old by now anyway.
	s.drops = slices.DeleteFunc(s.drops, func(d drop) bool { return s.old(d.at) })
}

// old asks both clocks Go keeps: one may stand still while the computer
// sleeps, and the other may be set back.
func (s *Store) old(made time.Time) bool {
	now := s.now()
	return max(now.Sub(made), now.Round(0).Sub(made.Round(0))) >= s.life
}

func preview[T any](s *Store, k kept, v T) Preview[T] {
	return Preview[T]{ID: k.id, Value: v, Made: k.made, Expires: k.made.Add(s.life)}
}

func find[T any](s *Store, kind, id string) (int, Preview[T], error) {
	var none Preview[T]
	if id == "" {
		return 0, none, ErrNoID
	}
	s.tidyLocked()
	i := slices.IndexFunc(s.kept, func(k kept) bool { return k.id == id })
	if i < 0 {
		return 0, none, ErrGone
	}
	k := s.kept[i]
	v, ok := k.value.(T)
	if !ok || k.kind != kind {
		return 0, none, &OtherKindError{Kind: k.kind, Want: kind}
	}
	return i, preview(s, k, v), nil
}

// Claim is a preview that was taken. A nil Claim is that of work without a
// preview, and does nothing.
type Claim struct {
	s       *Store
	k       kept
	dropped int
	settled bool
}

// Back keeps the preview again, as old as it is, for work that ended before
// it changed anything. It stays gone if it was dropped or replaced meanwhile.
// Calling Back again does nothing.
func (c *Claim) Back() {
	if c == nil {
		return
	}
	s := c.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.settled || s.old(c.k.made) {
		return
	}
	c.settled = true
	for _, d := range s.drops {
		if d.n > c.dropped && d.match(c.k.kind, c.k.value) {
			return
		}
	}
	i := slices.IndexFunc(s.kept, func(k kept) bool { return k.made.After(c.k.made) })
	if i < 0 {
		i = len(s.kept)
	}
	s.kept = slices.Insert(s.kept, i, c.k)
	s.tidyLocked()
}

// Expired is ErrExpired once the preview is too old. Work that had to wait
// for its turn asks this before it begins.
func (c *Claim) Expired() error {
	if c == nil || !c.s.old(c.k.made) {
		return nil
	}
	return ErrExpired
}
