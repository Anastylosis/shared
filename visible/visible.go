// Package visible spells out the characters that change what a person sees
// without being seen themselves, so that a name cannot read as another one,
// or carry a text that only a program notices.
package visible

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Text is s with every such character written as [U+202E], except those in
// keep: '\n' and '\t', say, where a text may have lines. Bytes that are no
// UTF-8 become U+FFFD.
//
// A joiner (U+200C, U+200D) or a variation selector (U+FE00 to U+FE0F) stays
// where it does its work, which is after a character that can be seen: many
// scripts and emoji need them. The flags of England, Scotland and Wales, which
// are written with tags, stay whole.
func Text(s string, keep ...rune) string {
	if !utf8.ValidString(s) {
		s = string([]rune(s))
	}
	if strings.IndexFunc(s, special) < 0 {
		return s
	}
	var b strings.Builder
	var c context
	for i := 0; i < len(s); {
		if f := flag(s[i:]); f != "" {
			b.WriteString(f)
			i, c = i+len(f), seen
			continue
		}
		r, n := utf8.DecodeRuneInString(s[i:])
		if c.takes(r) || slices.Contains(keep, r) {
			b.WriteString(s[i : i+n])
		} else {
			b.WriteString(Spell(r))
		}
		i += n
	}
	return b.String()
}

// Hidden says whether r is never seen, wherever it stands. For joiners and
// variation selectors that depends on where, and Hidden is false.
func Hidden(r rune) bool { return special(r) && !joiner(r) && !selector(r) }

// Spell is how Text writes a hidden character.
func Spell(r rune) string { return fmt.Sprintf("[U+%04X]", r) }

// context is what stands before a character.
type context int

const (
	nothing  context = iota // or something hidden
	seen                    // a character that can be seen
	selected                // that and a variation selector
)

// takes says whether r may stay after what came before, and goes on to it.
func (c *context) takes(r rune) bool {
	was := *c
	switch {
	case joiner(r):
		*c = nothing
		return was != nothing
	case selector(r):
		if was != seen {
			*c = nothing
			return false
		}
		*c = selected
		return true
	case special(r):
		*c = nothing
		return false
	}
	*c = seen
	if unicode.IsSpace(r) {
		*c = nothing
	}
	return true
}

func joiner(r rune) bool   { return r == 0x200C || r == 0x200D }
func selector(r rune) bool { return r >= 0xFE00 && r <= 0xFE0F }

func special(r rune) bool {
	switch r {
	case 0x034F, 0x115F, 0x1160, 0x17B4, 0x17B5, 0x2028, 0x2029, 0x2065, 0x2800, 0x3164, 0xFFA0:
		// Separators, and letters that show as nothing.
		return true
	}
	return unicode.IsControl(r) ||
		// The marks before Arabic numbers are format characters, but seen.
		unicode.Is(unicode.Cf, r) && !unicode.Is(unicode.Prepended_Concatenation_Mark, r) ||
		unicode.Is(unicode.Variation_Selector, r) ||
		r >= 0xE0000 && r <= 0xE0FFF
}

// flags are the only ones in use that are written with tags. Any other text
// in tags after a black flag would be hidden just as well.
var flags = []string{tagged("gbeng"), tagged("gbsct"), tagged("gbwls")}

func tagged(region string) string {
	b := []rune{0x1F3F4}
	for _, r := range region {
		b = append(b, 0xE0000+r)
	}
	return string(append(b, 0xE007F))
}

func flag(s string) string {
	for _, f := range flags {
		if strings.HasPrefix(s, f) {
			return f
		}
	}
	return ""
}

// jsonString is a string in a JSON text.
var jsonString = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

// JSON is Text for every string in a JSON text, however it is written there:
// \u202e hides as much as the character does. All the rest stays as it is.
// What is not JSON is treated as Text.
func JSON(raw string, keep ...rune) string {
	if !json.Valid([]byte(raw)) {
		return Text(raw, keep...)
	}
	return jsonString.ReplaceAllStringFunc(raw, func(quoted string) string {
		var s string
		if json.Unmarshal([]byte(quoted), &s) != nil {
			return quoted
		}
		shown := Text(s, keep...)
		if shown == s {
			return quoted
		}
		var b strings.Builder
		e := json.NewEncoder(&b)
		e.SetEscapeHTML(false)
		if e.Encode(shown) != nil {
			return quoted
		}
		return strings.TrimSuffix(b.String(), "\n")
	})
}
