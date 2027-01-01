package bytesize

import (
	"math"
	"testing"
)

func TestFormat(t *testing.T) {
	for n, want := range map[int64]string{
		0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 1536: "1.5 KiB", 1 << 20: "1.0 MiB", 1<<20 - 1: "1.0 MiB",
		1<<20 - 1024: "1023.0 KiB", 5 << 30: "5.0 GiB", 1<<40 - 1: "1.0 TiB", math.MaxInt64: "8.0 EiB",
		-1: "-1 B", -1536: "-1.5 KiB", math.MinInt64: "-8.0 EiB",
	} {
		if got := Format(n); got != want {
			t.Errorf("%d: %q, want %q", n, got, want)
		}
	}
	if got := Format(uint64(math.MaxUint64)); got != "16.0 EiB" {
		t.Error(got)
	}
	if got := Decimals(1289748, 2); got != "1.23 MiB" {
		t.Error(got)
	}
	if got := Decimals(1<<20-1, 0); got != "1 MiB" {
		t.Error(got)
	}
}

func TestUnits(t *testing.T) {
	for n, want := range map[int64]string{
		0: "0 B", 1023: "1023 B", 1536: "1.50 KB", 1<<20 - 1: "1.00 MB", 3 << 29: "1.50 GB", 1 << 40: "1.00 TB", -1536: "-1.50 KB",
	} {
		if got := Decimals(n, 2, Short); got != want {
			t.Errorf("%d: %q, want %q", n, got, want)
		}
	}
	if got := Format(1536, Short); got != "1.5 KB" {
		t.Error(got)
	}
	if got := Format(1536, IEC); got != Format(1536) {
		t.Error(got)
	}
}
