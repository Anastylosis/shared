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
// only where it does its work: between emoji, in scripts that join their
// letters, such as Arabic and those of India, and after the characters that have
// variants. It never stays in Latin, Greek or Cyrillic. The flags of England, Scotland and Wales, which
// are written with tags, stay whole.
func Text(s string, keep ...rune) string {
	if !utf8.ValidString(s) {
		s = string([]rune(s))
	}
	if strings.IndexFunc(s, special) < 0 {
		return s
	}
	var b strings.Builder
	var before rune // what a joiner or selector would apply to, 0 for nothing
	selected := false
	for i := 0; i < len(s); {
		if f := flag(s[i:]); f != "" {
			b.WriteString(f)
			i, before, selected = i+len(f), 0x1F3F4, false
			continue
		}
		r, n := utf8.DecodeRuneInString(s[i:])
		after, _ := utf8.DecodeRuneInString(s[i+n:])
		if i+n == len(s) {
			after = 0
		}
		var stays bool
		switch {
		case joiner(r):
			stays = joins(before, after)
			before = 0
		case selector(r):
			stays = !selected && selects(before, r, after)
			selected = true
			if !stays {
				before = 0
			}
		case special(r):
			before = 0
		default:
			stays = true
			if selected = false; unicode.IsSpace(r) {
				before = 0
			} else if !unicode.Is(unicode.Inherited, r) { // an accent belongs to its letter
				before = r
			}
		}
		if stays || slices.Contains(keep, r) {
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

// joins says whether a joiner does anything between two characters.
func joins(before, after rune) bool {
	if symbol(before) {
		return symbol(after)
	}
	return (joining(before) || unicode.IsDigit(before)) && joining(after)
}

// selects says whether there may be a variant v of the character before it.
func selects(before, v, after rune) bool {
	switch v {
	case 0xFE0E, 0xFE0F: // as text, as emoji
		if before < 0x80 {
			return after == 0x20E3 // a keycap: 1, # and the like in a box
		}
		return symbol(before) || strings.ContainsRune("‼⁉ℹ〰", before)
	case 0xFE00, 0xFE01, 0xFE02:
		return unicode.In(before, unicode.Han, unicode.Myanmar, unicode.Phags_Pa) || before >= 0x80 && unicode.Is(unicode.Sm, before)
	}
	return false
}

// symbol says whether r may be an emoji. Skin tones are Sk.
func symbol(r rune) bool {
	return r >= 0x80 && r != utf8.RuneError && unicode.In(r, unicode.So, unicode.Sm) || r >= 0x1F3FB && r <= 0x1F3FF
}

// joining says whether r is of a script where joiners may matter.
func joining(r rune) bool {
	return (unicode.IsLetter(r) || unicode.IsMark(r) || unicode.IsDigit(r)) && r >= 0x80 &&
		!unicode.In(r, unicode.Common, unicode.Inherited, unicode.Latin, unicode.Greek, unicode.Cyrillic,
			unicode.Armenian, unicode.Georgian, unicode.Hebrew, unicode.Han, unicode.Hiragana,
			unicode.Katakana, unicode.Hangul, unicode.Bopomofo, unicode.Thai, unicode.Lao)
}

func joiner(r rune) bool   { return r == 0x200C || r == 0x200D }
func selector(r rune) bool { return r >= 0xFE00 && r <= 0xFE0F }

func special(r rune) bool {
	switch r {
	case 0x2028, 0x2029, 0x2800: // separators, and Braille without a dot
		return true
	}
	return unicode.IsControl(r) ||
		// The marks before Arabic numbers are format characters, but seen.
		unicode.Is(unicode.Cf, r) && !unicode.Is(unicode.Prepended_Concatenation_Mark, r) ||
		unicode.Is(unicode.Variation_Selector, r) ||
		// Letters that show as nothing, and what is reserved for more of them.
		unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) ||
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
		if shown == s && utf8.ValidString(quoted) {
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
