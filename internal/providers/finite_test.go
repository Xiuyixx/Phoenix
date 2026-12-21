package providers

import (
	"encoding/json"
	"math"
	"testing"
	"time"
)

// Readings reject NaN and the infinities, however they are written.
func TestFloatValueRejectsNonFinite(t *testing.T) {
	for _, value := range []any{
		math.NaN(), math.Inf(1), math.Inf(-1),
		"NaN", "+Inf", "-Infinity", "1e999",
		json.Number("1e999"),
	} {
		if f, ok := floatValue(value); ok {
			t.Errorf("floatValue(%v) = %v, want rejection", value, f)
		}
	}
	if f, ok := floatValue("42.5"); !ok || f != 42.5 {
		t.Errorf("floatValue(42.5) = %v %v", f, ok)
	}
	if clampPercent(math.NaN()) != 0 || clampPercent(math.Inf(1)) != 100 || clampPercent(math.Inf(-1)) != 0 {
		t.Fatal("clampPercent must stay within 0-100")
	}
}

// A provider-stated reset delay or window length beyond a year is no reset
// and no period, instead of overflowing.
func TestResetAfterAndWindowPeriodBounds(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	if got := resetAfter(now, 3600); !got.Equal(now.Add(time.Hour)) {
		t.Fatalf("resetAfter %v", got)
	}
	for _, seconds := range []float64{0, -5, math.NaN(), math.Inf(1), 1e18} {
		if got := resetAfter(now, seconds); !got.IsZero() {
			t.Errorf("resetAfter(%v) = %v, want zero", seconds, got)
		}
		if got := windowPeriod(seconds); got != 0 {
			t.Errorf("windowPeriod(%v) = %v, want 0", seconds, got)
		}
	}
	if windowPeriod(18000) != 5*time.Hour {
		t.Fatal("windowPeriod(18000)")
	}
}
