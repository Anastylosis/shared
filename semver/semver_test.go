package semver

import "testing"

func TestCompareOrders(t *testing.T) {
	// The first eight are the example in the specification.
	line := []string{
		"1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-beta", "1.0.0-beta.2", "1.0.0-beta.11", "1.0.0-rc.1", "v1.0.0",
		"1.0.0-dirty", "1.0.0-2-gabc1234", "v1.0.0-2-gabc1234-dirty", "1.0.0-10-gdef5678",
		"1.0.1-rc1", "1.0.1-rc1-3-gabc1234", "1.0.1-rc1.99999999999999999999998", "1.0.1-rc1.99999999999999999999999", "1.0.1",
		"1.2.0", "1.10.0", "2.0.0", "99999999999999999999999.0.0",
	}
	for i, a := range line {
		for j, b := range line {
			want := 0
			if i < j {
				want = -1
			} else if i > j {
				want = 1
			}
			if got, ok := Compare(a, b); !ok || got != want {
				t.Errorf("%s and %s: %d %v, want %d", a, b, got, ok, want)
			}
		}
	}
}

func TestCompareEqual(t *testing.T) {
	for _, p := range [][2]string{{"v1.2.3", "1.2.3"}, {"1.2.3+linux", "1.2.3+mac"}, {" 1.2.3\n", "1.2.3"}, {"1.2.3-1-gaaaaaaa", "1.2.3-1-gbbbbbbb"}} {
		if got, ok := Compare(p[0], p[1]); !ok || got != 0 {
			t.Errorf("%q: %d %v", p, got, ok)
		}
	}
}

func TestCompareUnknown(t *testing.T) {
	for _, bad := range []string{"", "dev", "1.2", "1.2.3.4", "1.x.3", "1.-2.3", "1.2.3-", "1.2.3-a..b", "1.2.3-a b", "(devel)", "abc1234", "1.2.3-99999999999999999999-gabc"} {
		if got, ok := Compare(bad, "1.2.3"); ok || got != 0 {
			t.Errorf("%q: %d %v", bad, got, ok)
		}
		if _, ok := Compare("1.2.3", bad); ok {
			t.Errorf("%q on the right is a version", bad)
		}
	}
}

func FuzzCompare(f *testing.F) {
	f.Add("1.2.3", "v1.2.3-rc.1")
	f.Add("1.2.3-4-gabc", "1.2.3-dirty")
	f.Fuzz(func(t *testing.T, a, b string) {
		ab, ok := Compare(a, b)
		ba, ok2 := Compare(b, a)
		if ok != ok2 || ab != -ba {
			t.Errorf("%q %q: %d %d", a, b, ab, ba)
		}
		if same, ok := Compare(a, a); ok && same != 0 {
			t.Errorf("%q is not itself", a)
		}
	})
}
