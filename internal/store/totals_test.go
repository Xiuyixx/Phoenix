package store

import (
	"os"
	"path/filepath"
	"testing"
)

// A state.json from before totals and delivery progress loads with its
// baselines intact and no totals, so nothing is resent after the upgrade.
func TestOldStateLoadsWithoutTotals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	old := `{"version":1,"groups":{"codex:1:codex:main":{"active_windows":["5h"],"label":"GPT","last_seen":100,"windows":{"5h":{"severity":"critical","notified_severity":"critical","remaining":3,"reset":"2026-12-01T10:00:00Z","pending_recovery":{"at":90,"previous":0,"exhausted":true}}}}},"scheduler":{},"codex_reset_updates":{"initialized":true,"seen_keys":["a"]}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &StateFile{Path: path}
	st, fresh, err := f.Load()
	if err != nil || fresh {
		t.Fatalf("Load = fresh %v, err %v", fresh, err)
	}
	ws := st.Groups["codex:1:codex:main"].Windows["5h"]
	if ws.NotifiedSeverity != "critical" || ws.PendingRecovery == nil || !ws.PendingRecovery.Exhausted {
		t.Fatalf("baseline lost: %+v", ws)
	}
	if st.Totals != nil || ws.Undelivered != nil || st.CodexReset.Undelivered != nil {
		t.Fatalf("new fields must start empty: %+v", st.Totals)
	}
	// Saving and reloading keeps the new progress fields.
	st.Totals = map[string]*TotalState{"codex|GPT|5h": {
		Members:         map[string]*TotalMember{"codex:1:codex:main": {Weight: 1, Remaining: 3}},
		Undelivered:     TotalAlerts{Pushed: &TotalAlert{Remaining: 3}},
		Exhausted:       true,
		RetryAt:         123,
		PendingRecovery: &TotalRecovery{At: 100, Previous: 0, Rose: true, Exhausted: true, Delivery: Delivery{Queued: true}},
	}}
	ws.Undelivered = map[string]Delivery{"critical": {Pushed: true}}
	ws.PendingRecovery.Delivery = Delivery{Queued: true}
	if err := f.Save(st); err != nil {
		t.Fatal(err)
	}
	again, _, err := f.Load()
	if err != nil {
		t.Fatal(err)
	}
	ts := again.Totals["codex|GPT|5h"]
	if ts == nil || ts.Undelivered.Pushed == nil || !ts.Exhausted || ts.PendingRecovery == nil || !ts.PendingRecovery.Delivery.Queued {
		t.Fatalf("totals round trip: %+v", ts)
	}
	ws = again.Groups["codex:1:codex:main"].Windows["5h"]
	if !ws.Undelivered["critical"].Pushed || !ws.PendingRecovery.Delivery.Queued {
		t.Fatalf("delivery round trip: %+v", ws)
	}
	if clone := ts.Clone(); clone == ts || clone.Members["codex:1:codex:main"] == ts.Members["codex:1:codex:main"] {
		t.Fatal("Clone must share nothing")
	}
}
