// Package bytesize writes numbers of bytes for people.
package bytesize

import "strconv"

// Units is how the units are written. They count in 1024s either way.
type Units int

const (
	// IEC is KiB, MiB, GiB, used when none is given.
	IEC Units = iota
	// Short is KB, MB, GB.
	Short
)

// Format is n with one decimal: 1.2 GiB, or 1.2 GB with Short.
func Format[T ~int | ~int64 | ~uint64](n T, units ...Units) string { return Decimals(n, 1, units...) }

// Decimals is Format with that many decimals. Bytes have none.
func Decimals[T ~int | ~int64 | ~uint64](n T, decimals int, units ...Units) string {
	sign, u := "", uint64(n)
	if n < 0 {
		sign, u = "-", -u
	}
	if u < 1024 {
		return sign + strconv.FormatUint(u, 10) + " B"
	}
	const prefixes = "KMGTPE"
	v, i := float64(u)/1024, 0
	for v >= 1024 && i < len(prefixes)-1 {
		v, i = v/1024, i+1
	}
	s := strconv.FormatFloat(v, 'f', decimals, 64)
	// Just below the next unit it rounds up to 1024.0.
	if r, _ := strconv.ParseFloat(s, 64); r >= 1024 && i < len(prefixes)-1 {
		s, i = strconv.FormatFloat(1, 'f', decimals, 64), i+1
	}
	unit := "iB"
	if len(units) > 0 && units[0] == Short {
		unit = "B"
	}
	return sign + s + " " + prefixes[i:i+1] + unit
}
