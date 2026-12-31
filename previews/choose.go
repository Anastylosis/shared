package previews

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

var (
	// ErrNothingPicked means that the choice is there, but empty, or that the
	// preview is.
	ErrNothingPicked = errors.New("nothing is chosen")
	// ErrNotInPreview means that the choice names what the preview has not.
	ErrNotInPreview = errors.New("the preview has no such entry")
	// ErrPickedTwice means that the choice names an entry again.
	ErrPickedTwice = errors.New("the entry is named twice")
)

// PickError is a choice that cannot be followed. Err is one of the errors above.
type PickError struct {
	Entry any // the one that is wrong
	Err   error
}

func (e *PickError) Error() string { return fmt.Sprintf("%q: %v", fmt.Sprint(e.Entry), e.Err) }
func (e *PickError) Unwrap() error { return e.Err }

// Pick is the part of a preview's entries that only names, in the preview's
// order. A nil only means all of them. A choice can narrow a preview, never
// widen it, and one mistake in it makes it invalid as a whole.
func Pick[T comparable](only, known []T) ([]T, error) {
	if len(known) > 0 && only == nil {
		return slices.Clone(known), nil
	}
	if len(only) == 0 {
		return nil, ErrNothingPicked
	}
	left := make(map[T]bool, len(known))
	for _, id := range known {
		left[id] = true
	}
	for _, id := range only {
		fresh, there := left[id]
		if !there {
			return nil, &PickError{id, ErrNotInPreview}
		}
		if !fresh {
			return nil, &PickError{id, ErrPickedTwice}
		}
		left[id] = false
	}
	var out []T
	for _, id := range known {
		if fresh, there := left[id]; there && !fresh {
			out = append(out, id)
		}
	}
	return out, nil
}

// Part is the entries from offset on that fit into one answer: at most most of
// them, and as many as room has bytes for, written as JSON. next is where the
// rest starts, or 0. room is lessened by what they take; nil has no limit, and
// neither has a most of 0. There is always one entry if any is left, however
// big, so that going on from next comes to an end.
func Part[E any](all []E, offset, most int, room *int) (part []E, next int) {
	part = []E{}
	for i := min(max(offset, 0), len(all)); i < len(all); i++ {
		size := 0
		if room != nil {
			b, _ := json.Marshal(all[i])
			size = len(b) + 1 // and a comma
		}
		if len(part) > 0 && (most > 0 && len(part) >= most || room != nil && size > *room) {
			return part, i
		}
		if room != nil {
			*room -= size
		}
		part = append(part, all[i])
	}
	return part, 0
}
