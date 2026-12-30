// Package semver compares release versions, and builds made from git after one.
package semver

import (
	"cmp"
	"regexp"
	"strconv"
	"strings"
)

// Compare orders two versions as semver does, returning -1, 0 or 1. A leading
// v is optional. What `git describe` writes for a build after a tag
// (v1.2.3-4-gabc1234, -dirty) is newer than that tag, not a pre-release of it.
// ok is false when either is no version, such as "dev": nothing is known then.
func Compare(a, b string) (order int, ok bool) {
	va, oka := parse(a)
	vb, okb := parse(b)
	if !oka || !okb {
		return 0, false
	}
	for i := range va.core {
		if c := compareNumbers(va.core[i], vb.core[i]); c != 0 {
			return c, true
		}
	}
	if c := comparePre(va.pre, vb.pre); c != 0 {
		return c, true
	}
	return cmp.Or(cmp.Compare(va.commits, vb.commits), cmp.Compare(va.dirty, vb.dirty)), true
}

type version struct {
	core    [3]string
	pre     []string
	commits int // since the tag
	dirty   int // 1 when built from changed files
}

var (
	described = regexp.MustCompile(`-(\d+)-g[0-9a-f]+$`)
	preValid  = regexp.MustCompile(`^[0-9A-Za-z-]+$`)
)

func parse(s string) (v version, ok bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	s, _, _ = strings.Cut(s, "+")
	if rest, dirty := strings.CutSuffix(s, "-dirty"); dirty {
		s, v.dirty = rest, 1
	}
	if m := described.FindStringSubmatch(s); m != nil {
		n, err := strconv.Atoi(m[1])
		if err != nil {
			return v, false
		}
		s, v.commits = strings.TrimSuffix(s, m[0]), n
	}
	s, pre, has := strings.Cut(s, "-")
	if has {
		v.pre = strings.Split(pre, ".")
		for _, p := range v.pre {
			if !preValid.MatchString(p) {
				return v, false
			}
		}
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return v, false
	}
	for i, p := range parts {
		if !number(p) {
			return v, false
		}
		v.core[i] = p
	}
	return v, true
}

func number(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

// compareNumbers compares digits, of which there may be more than an int holds.
func compareNumbers(a, b string) int {
	a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
	return cmp.Or(cmp.Compare(len(a), len(b)), cmp.Compare(a, b))
}

// comparePre puts a release above its pre-releases, numbers below words, and
// a shorter list below a longer one that starts with it.
func comparePre(a, b []string) int {
	if len(a) == 0 || len(b) == 0 {
		return cmp.Compare(len(b), len(a))
	}
	for i := range min(len(a), len(b)) {
		na, nb := number(a[i]), number(b[i])
		c := 0
		switch {
		case na && nb:
			c = compareNumbers(a[i], b[i])
		case na:
			c = -1
		case nb:
			c = 1
		default:
			c = cmp.Compare(a[i], b[i])
		}
		if c != 0 {
			return c
		}
	}
	return cmp.Compare(len(a), len(b))
}
