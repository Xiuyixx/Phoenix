package config

import (
	"math"
	"testing"
)

// Ignition retry and hold waits are capped at a day, and a NaN time zone
// offset is dropped instead of reaching time.FixedZone.
func TestNormalizeIgnitionWaitCapsAndNaNOffset(t *testing.T) {
	cfg, err := Parse([]byte(`
timezone_offset_hours: .nan
ignition:
  failure_retry_seconds: 1000000000
  post_success_hold_seconds: 1000000000
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TimezoneOffsetHours != nil {
		t.Fatalf("NaN offset kept: %v", *cfg.TimezoneOffsetHours)
	}
	if cfg.Ignition.FailureRetrySeconds != MaxIgnitionWaitSeconds ||
		cfg.Ignition.PostSuccessHoldSeconds != MaxIgnitionWaitSeconds {
		t.Fatalf("waits not capped: %+v", cfg.Ignition)
	}
}

// Thresholds and weights reject NaN and the infinities.
func TestNormalizeThresholdsAndWeightsFinite(t *testing.T) {
	cfg := Default()
	cfg.NoticeThreshold = math.NaN()
	cfg.LowThreshold = math.Inf(1)
	cfg.CriticalThreshold = math.Inf(-1)
	cfg.AccountWeights = map[string]float64{"a": math.NaN(), "b": math.Inf(1), "c": 2}
	cfg.normalize()
	for _, threshold := range []float64{cfg.NoticeThreshold, cfg.LowThreshold, cfg.CriticalThreshold} {
		if math.IsNaN(threshold) || math.IsInf(threshold, 0) || threshold < 0 || threshold > 100 {
			t.Fatalf("threshold %v", threshold)
		}
	}
	if len(cfg.AccountWeights) != 1 || cfg.AccountWeights["c"] != 2 {
		t.Fatalf("weights %v", cfg.AccountWeights)
	}
}
