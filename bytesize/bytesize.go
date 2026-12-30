// Package bytesize writes numbers of bytes for people.
package bytesize

import "strconv"

// Format is n in binary units with one decimal: 1.2 GiB.
func Format[T ~int | ~int64 | ~uint64](n T) string { return Decimals(n, 1) }

// Decimals is Format with that many decimals. Bytes have none.
func Decimals[T ~int | ~int64 | ~uint64](n T, decimals int) string {
	sign, u := "", uint64(n)
	if n < 0 {
		sign, u = "-", -u
	}
	if u < 1024 {
		return sign + strconv.FormatUint(u, 10) + " B"
	}
	const units = "KMGTPE"
	v, i := float64(u)/1024, 0
	for v >= 1024 && i < len(units)-1 {
		v, i = v/1024, i+1
	}
	s := strconv.FormatFloat(v, 'f', decimals, 64)
	// Just below the next unit it rounds up to 1024.0.
	if r, _ := strconv.ParseFloat(s, 64); r >= 1024 && i < len(units)-1 {
		s, i = strconv.FormatFloat(1, 'f', decimals, 64), i+1
	}
	return sign + s + " " + units[i:i+1] + "iB"
}
