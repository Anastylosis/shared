package visible

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestText(t *testing.T) {
	for in, want := range map[string]string{
		"":                                 "",
		"plain, Zürich, 日本語　名前":            "plain, Zürich, 日本語　名前",
		"a\u202eb":                         "a[U+202E]b",
		"a\u200bb\u2060c\ufeff":            "a[U+200B]b[U+2060]c[U+FEFF]",
		"a\u200e\u200f\u061c":              "a[U+200E][U+200F][U+061C]",
		"\u115f\u1160\uffa0\u3164":         "[U+115F][U+1160][U+FFA0][U+3164]",
		"\u2800\u034f\u17b4\u00ad":         "[U+2800][U+034F][U+17B4][U+00AD]",
		"\u2028\u2029\u2065":               "[U+2028][U+2029][U+2065]",
		"\ufff9\U0001d173\U000e0041":       "[U+FFF9][U+1D173][U+E0041]",
		"a\nb\tc\r\x1b[2J\x7f\u009b":       "a[U+000A]b[U+0009]c[U+000D][U+001B][2J[U+007F][U+009B]",
		"bad\x9bbyte":                      "bad\uFFFDbyte",
		"\u0600\u06dd":                     "\u0600\u06dd", // Arabic number marks can be seen
		"x\U000e0100":                      "x[U+E0100]",
		"\u200dx":                          "[U+200D]x",
		"❤\u200d\u200d🔥":                   "❤[U+200D][U+200D]🔥",
		"❤\ufe0f\ufe0f":                    "❤\ufe0f[U+FE0F]",
		"❤\ufe00\ufe05":                    "❤[U+FE00][U+FE05]",
		"❤\u200d":                          "❤[U+200D]",
		"❤\u200da":                         "❤[U+200D]a",
		"pay\u200dpal":                     "pay[U+200D]pal",
		"name\u200c":                       "name[U+200C]",
		"е\u200cж ή\u200cα e\u0301\u200cx": "е[U+200C]ж ή[U+200C]α e\u0301[U+200C]x",
		"a\ufe00b\ufe0fc":                  "a[U+FE00]b[U+FE0F]c",
		"1\ufe0f2\ufe0e":                   "1[U+FE0F]2[U+FE0E]",
		"می\u200c":                         "می[U+200C]",
		"名\u200d前":                         "名[U+200D]前",
		"\ufff0\ufff8":                     "[U+FFF0][U+FFF8]",
		"\ufe00x":                          "[U+FE00]x",
		" \u200dx":                         " [U+200D]x",
		"\u202e\u200d":                     "[U+202E][U+200D]",
		"\U0001f3f4\U000e0068\U000e0069":   "\U0001f3f4[U+E0068][U+E0069]",
	} {
		if got := Text(in); got != want {
			t.Errorf("%+q: %q, want %q", in, got, want)
		}
	}
	if got := Text("a\nb\tc\r", '\n', '\t'); got != "a\nb\tc[U+000D]" {
		t.Errorf("%q", got)
	}
}

// Text that people really write stays as it is.
func TestTextLeavesWritingAlone(t *testing.T) {
	for name, s := range map[string]string{
		"heart":           "❤\ufe0f",
		"heart on fire":   "❤\ufe0f\u200d🔥",
		"family":          "👩\u200d👩\u200d👧\u200d👦",
		"rainbow flag":    "🏳\ufe0f\u200d🌈",
		"skin tone":       "👩🏽\u200d🚀",
		"keycap":          "1\ufe0f\u20e3",
		"text style":      "☎\ufe0e",
		"England":         "🏴\U000e0067\U000e0062\U000e0065\U000e006e\U000e0067\U000e007f!",
		"Persian":         "می\u200cخواهم",
		"Sinhala":         "ශ්\u200dරී",
		"Hindi":           "क्\u200dष",
		"head shaking":    "🙂\u200d↔\ufe0f",
		"number, Persian": "20\u200cساله ۲۰\u200cساله",
		"trademark":       "Name™\ufe0f ©\ufe0e",
		"Chinese variant": "㐂\ufe00",
		"accents apart":   "e\u0301",
	} {
		if got := Text(s); got != s {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func TestJSON(t *testing.T) {
	for in, want := range map[string]string{
		`{"a":"x"}`:                   `{"a":"x"}`,
		"{\n\t\"a\": \"x\u202ey\"\n}": "{\n\t\"a\": \"x[U+202E]y\"\n}",
		`{"a":"x\u202ey"}`:            `{"a":"x[U+202E]y"}`,
		`{"a\u200b":1}`:               `{"a[U+200B]":1}`,
		`["\\u202e"]`:                 `["\\u202e"]`,
		`["\\\u202e\""]`:              `["\\[U+202E]\""]`,
		`["\udb40\udc41"]`:            `["[U+E0041]"]`, // a tag, as a pair of escapes
		`["a\nb"]`:                    `["a\nb"]`,
		`["a\rb"]`:                    `["a[U+000D]b"]`,
		`["<b>\u003c"]`:               `["<b>\u003c"]`,
		`["<b>\u200b"]`:               `["<b>[U+200B]"]`,
		`[1.50,12345678901234567890]`: `[1.50,12345678901234567890]`,
		"[\"x\x9b31m\"]":              "[\"x\uFFFD31m\"]", // a terminal takes that byte for a command
		"not json \u202e":             "not json [U+202E]",
	} {
		if got := JSON(in, '\n', '\t'); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}

func FuzzText(f *testing.F) {
	for _, s := range []string{"a\u202eb", "❤\ufe0f\u200d🔥", "\xff\u200d", "🏴\U000e0067\U000e0062"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		got := Text(s)
		if !utf8.ValidString(got) {
			t.Fatalf("%q is no UTF-8", got)
		}
		bare := got
		for _, fl := range flags {
			bare = strings.ReplaceAll(bare, fl, "")
		}
		if strings.ContainsFunc(bare, Hidden) {
			t.Errorf("%q still hides something: %q", s, got)
		}
		if again := Text(got); again != got {
			t.Errorf("%q, then %q", got, again)
		}
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		var back string
		if err := json.Unmarshal([]byte(JSON(string(b))), &back); err != nil || back != got {
			t.Errorf("as JSON %q (%v), as text %q", back, err, got)
		}
	})
}
