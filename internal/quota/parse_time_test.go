package quota

import (
	"math"
	"testing"
	"time"
)

// ParseTime rejects non-finite and out-of-range times.
func TestParseTimeRange(t *testing.T) {
	for _, value := range []any{
		math.NaN(), math.Inf(1), math.Inf(-1),
		"NaN", "+Inf", "1e30", "-100", "0",
		"1969-12-31T23:59:59Z",
		"9999-12-31T23:59:60Z",
		float64(253402300800000), // after year 9999, in milliseconds
		"253402300800000",
	} {
		if got := ParseTime(value); !got.IsZero() {
			t.Errorf("ParseTime(%v) = %v, want zero", value, got)
		}
	}
	want := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	if got := ParseTime(float64(want.Unix())); !got.Equal(want) {
		t.Errorf("ParseTime(unix) = %v", got)
	}
	if got := ParseTime("2026-12-16T10:00:00Z"); !got.Equal(want) {
		t.Errorf("ParseTime(rfc3339) = %v", got)
	}
}
