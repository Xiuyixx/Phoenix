package engine

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/config"
	"github.com/Xiuyixx/Phoenix/internal/notify"
	"github.com/Xiuyixx/Phoenix/internal/quota"
	"github.com/Xiuyixx/Phoenix/internal/store"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// agyRecord is one Agy Reset record of a completed global reset announced
// at announced, in the shape the site answers with.
func agyRecord(id string, announced time.Time) notify.ResetRecord {
	return notify.ResetRecord{
		"id": id, "kind": "reset_completed", "resetType": "global",
		"announcedAt": announced.UTC().Format(time.RFC3339), "confidence": 0.99,
		"scope": map[string]any{
			"plans": []any{"unknown"}, "windows": []any{"weekly"},
			"modelScope": "gemini", "modelIds": []any{},
		},
	}
}

func TestAgySignal(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	valid := func() notify.ResetRecord { return agyRecord("1", now.Add(-10*time.Minute)) }
	if s, ok := agySignal(valid(), now); !ok || !s.before.Equal(now.Add(-10*time.Minute)) || s.scope != "gemini" {
		t.Fatalf("valid record: %+v %v", s, ok)
	}
	cases := map[string]func(notify.ResetRecord){
		"scheduled":        func(r notify.ResetRecord) { r["kind"] = "reset_scheduled" },
		"banked only":      func(r notify.ResetRecord) { r["resetType"] = "banked" },
		"low confidence":   func(r notify.ResetRecord) { r["confidence"] = 0.5 },
		"no confidence":    func(r notify.ResetRecord) { r["confidence"] = nil },
		"unknown scope":    func(r notify.ResetRecord) { r["scope"].(map[string]any)["modelScope"] = "unknown" },
		"named no models":  func(r notify.ResetRecord) { r["scope"].(map[string]any)["modelScope"] = "named" },
		"no plans":         func(r notify.ResetRecord) { r["scope"].(map[string]any)["plans"] = []any{} },
		"bad window":       func(r notify.ResetRecord) { r["scope"].(map[string]any)["windows"] = []any{"monthly"} },
		"announced future": func(r notify.ResetRecord) { r["announcedAt"] = now.Add(time.Minute).Format(time.RFC3339) },
		"announced old":    func(r notify.ResetRecord) { r["announcedAt"] = now.Add(-2 * time.Hour).Format(time.RFC3339) },
		"no time":          func(r notify.ResetRecord) { r["announcedAt"] = nil },
	}
	for name, mutate := range cases {
		r := valid()
		mutate(r)
		if _, ok := agySignal(r, now); ok {
			t.Errorf("%s: accepted", name)
		}
	}
	r := valid()
	r["resetType"] = "global_and_banked"
	if _, ok := agySignal(r, now); !ok {
		t.Error("global_and_banked refused")
	}
}

// agyResetTestHost adds the OpenAI-protocol ignition stream answer and
// the cooldown callback to the fake host.
type agyResetTestHost struct{ *resetTestHost }

func (agyResetTestHost) ModelStreamRead(string) (pluginapi.HostModelStreamReadResponse, error) {
	return pluginapi.HostModelStreamReadResponse{
		Payload: []byte(`{"choices":[{"delta":{"content":"OK"},"finish_reason":"stop"}]}`),
		Done:    true,
	}, nil
}

// agySetup is an engine with one Antigravity account whose CPA cooldown
// runs three days past now, and a fresh quota reading that shows nothing
// used up: a stale cooldown. The switch is on; forwarding is off.
type agySetup struct {
	engine *Engine
	host   *resetTestHost
	clock  *clock
	cred   *Cred
	group  *GroupView
	cfg    config.Config
}

func newAgySetup(t *testing.T) *agySetup {
	t.Helper()
	return newAgySetupIn(t, t.TempDir())
}

func newAgySetupIn(t *testing.T, dir string) *agySetup {
	t.Helper()
	c := &clock{t: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)}
	fake := &fakeHost{
		auths: []pluginapi.HostAuthFileEntry{
			{ID: "ag.json", AuthIndex: "4", Name: "ag.json", Provider: "antigravity"},
		},
		files: map[string]string{"4": `{"access_token":"t4","project_id":"p4"}`},
		http: func(pluginapi.HTTPRequest) pluginapi.HTTPResponse {
			return pluginapi.HTTPResponse{StatusCode: 404}
		},
		execute: func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
			return pluginapi.HostModelExecutionResponse{StatusCode: 200}, nil
		},
	}
	host := &resetTestHost{fakeHost: fake}
	e, _ := newTestEngineIn(t, fake, c, dir)
	e.host = agyResetTestHost{host}
	cfg := e.config()
	cfg.Ignition.AgyReset = true
	// Antigravity ignition is off by default; the switch needs it and a
	// selected group.
	cfg.Providers["antigravity"] = config.Provider{Monitor: true, Ignite: true, Groups: []string{"Gemini"}}
	e.Configure(cfg, nil)
	s := &agySetup{engine: e, host: host, clock: c, cfg: cfg}
	s.refresh()
	return s
}

// refresh puts the account and its fresh, available quota reading in
// place at the clock's time, with the cooldown three days out.
func (s *agySetup) refresh() {
	now := s.clock.t
	s.cred = &Cred{ID: "ag.json", AuthIndex: "4", Name: "ag.json", Provider: "antigravity",
		Unavailable: true, CooldownUntil: now.Add(72 * time.Hour)}
	s.group = &GroupView{
		Key: "antigravity:4:antigravity:gemini", Provider: "antigravity", AuthIndex: "4",
		SourceLabel: "Gemini", Label: "Antigravity · Gemini",
		Windows: []WindowView{
			{Window: quota.Window{ID: quota.WindowFiveHour, Label: quota.LabelFiveHour, Remaining: 50, Reset: now.Add(3 * time.Hour)}, Source: quota.SourceActive, ObservedAt: now},
			{Window: quota.Window{ID: "seven-day", Label: quota.LabelSevenDay, Remaining: 80, Reset: now.Add(72 * time.Hour)}, Source: quota.SourceActive, ObservedAt: now},
		},
	}
	s.engine.mu.Lock()
	s.engine.creds["4"] = s.cred
	s.engine.groups[s.group.Key] = s.group
	s.engine.mu.Unlock()
}

func (s *agySetup) executed() int {
	s.host.fakeHost.mu.Lock()
	defer s.host.fakeHost.mu.Unlock()
	return len(s.host.executed)
}

// claimAndIgnite runs one round of the feature over records.
func (s *agySetup) claimAndIgnite(records ...notify.ResetRecord) []agyResetSignal {
	signals := s.engine.newAgyResets(records, s.clock.t)
	s.engine.igniteAgyResets(context.Background(), s.cfg, signals)
	return signals
}

func TestAgyResetClearsAndIgnitesOnce(t *testing.T) {
	s := newAgySetup(t)
	// The first successful read only records the baseline: the
	// announcement already on the page is not acted on.
	if signals := s.claimAndIgnite(agyRecord("1", s.clock.t.Add(-10*time.Minute))); len(signals) != 0 {
		t.Fatalf("first read claimed %v", signals)
	}
	if calls := s.host.recordedCooldownCalls(); len(calls) != 0 || s.executed() != 0 {
		t.Fatalf("first read acted: cooldown %v, executed %d", calls, s.executed())
	}
	// A new announcement after the baseline clears the stale cooldown
	// and ignites once, with forwarding off throughout.
	s.clock.add(2 * time.Minute)
	s.refresh()
	record := agyRecord("2", s.clock.t.Add(-time.Minute))
	if signals := s.claimAndIgnite(record); len(signals) != 1 {
		t.Fatalf("new announcement claimed %v", signals)
	}
	if calls := s.host.recordedCooldownCalls(); len(calls) != 1 || calls[0] != "4" {
		t.Fatalf("cooldown calls %v", calls)
	}
	if s.executed() != 1 {
		t.Fatalf("executed %d, want 1", s.executed())
	}
	if !s.cred.CooldownUntil.IsZero() {
		t.Fatalf("local cooldown still %v", s.cred.CooldownUntil)
	}
	var ignited *Event
	for i := range s.engine.events {
		if s.engine.events[i].Kind == "ignite" {
			ignited = &s.engine.events[i]
		}
	}
	if ignited == nil || ignited.Params["agy_reset"] != "1" {
		t.Fatalf("ignite event %+v, events %+v", ignited, s.engine.events)
	}
	if s.engine.state.AgyReset != nil {
		t.Fatalf("forwarding state touched: %+v", s.engine.state.AgyReset)
	}
	// The same announcement again, with the cooldown back in place,
	// does not clear or ignite a second time.
	s.refresh()
	if signals := s.claimAndIgnite(record); len(signals) != 0 {
		t.Fatalf("repeat claimed %v", signals)
	}
	if calls := s.host.recordedCooldownCalls(); len(calls) != 1 || s.executed() != 1 {
		t.Fatalf("repeat acted: cooldown %v, executed %d", calls, s.executed())
	}
}

// A claimed announcement survives a restart: the new engine on the same
// data directory does not act on it again.
func TestAgyResetClaimSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	s := newAgySetupIn(t, dir)
	s.engine.state.AgyIgnition = &store.AgyIgnitionState{After: s.clock.t.Add(-time.Hour)}
	record := agyRecord("2", s.clock.t.Add(-time.Minute))
	s.claimAndIgnite(record)
	if s.executed() != 1 {
		t.Fatalf("executed %d, want 1", s.executed())
	}
	restarted := newAgySetupIn(t, dir)
	restarted.clock.t = s.clock.t
	restarted.refresh()
	if signals := restarted.claimAndIgnite(record); len(signals) != 0 {
		t.Fatalf("after restart claimed %v", signals)
	}
	if calls := restarted.host.recordedCooldownCalls(); len(calls) != 0 || restarted.executed() != 0 {
		t.Fatalf("after restart acted: cooldown %v, executed %d", calls, restarted.executed())
	}
}

// A state.json from before the switch existed loads with its other state
// kept, and the first read starts from a baseline instead of replaying
// the announcement already on the page.
func TestAgyResetOldStateFile(t *testing.T) {
	dir := t.TempDir()
	old := `{"version":1,"groups":{},"scheduler":{},` +
		`"cooldown_notices":{"4":123},` +
		`"agy_reset_updates":{"initialized":true,"seen_keys":["id:x"]}}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newAgySetupIn(t, dir)
	if s.engine.state.CooldownNotices["4"] != 123 ||
		s.engine.state.AgyReset == nil || len(s.engine.state.AgyReset.SeenKeys) != 1 {
		t.Fatalf("old state not kept: %+v", s.engine.state)
	}
	if signals := s.claimAndIgnite(agyRecord("1", s.clock.t.Add(-5*time.Minute))); len(signals) != 0 {
		t.Fatalf("old announcement replayed: %v", signals)
	}
	if calls := s.host.recordedCooldownCalls(); len(calls) != 0 || s.executed() != 0 {
		t.Fatalf("acted on old state: cooldown %v, executed %d", calls, s.executed())
	}
	s.clock.add(2 * time.Minute)
	s.refresh()
	s.claimAndIgnite(agyRecord("2", s.clock.t.Add(-time.Minute)))
	if calls := s.host.recordedCooldownCalls(); len(calls) != 1 || s.executed() != 1 {
		t.Fatalf("new announcement not acted on: cooldown %v, executed %d", calls, s.executed())
	}
}

// Without fresh proof that nothing is used up, nothing is cleared: the
// announcement alone never suffices.
func TestAgyResetNeedsStaleProof(t *testing.T) {
	cases := map[string]func(s *agySetup, r notify.ResetRecord){
		"weekly used up": func(s *agySetup, r notify.ResetRecord) {
			s.group.Windows[1].Remaining = 0
		},
		"five hour used up": func(s *agySetup, r notify.ResetRecord) {
			s.group.Windows[0].Remaining = 0
		},
		"reading too old": func(s *agySetup, r notify.ResetRecord) {
			for i := range s.group.Windows {
				s.group.Windows[i].ObservedAt = s.clock.t.Add(-time.Hour)
			}
		},
		"cooldown nearly over": func(s *agySetup, r notify.ResetRecord) {
			s.cred.CooldownUntil = s.clock.t.Add(5 * time.Minute)
		},
		"other pool announced": func(s *agySetup, r notify.ResetRecord) {
			r["scope"].(map[string]any)["modelScope"] = "third_party"
		},
		"plan not covered": func(s *agySetup, r notify.ResetRecord) {
			r["scope"].(map[string]any)["plans"] = []any{"pro"}
			s.engine.mu.Lock()
			s.engine.plans["4"] = "free-tier"
			s.engine.mu.Unlock()
		},
		"plan unknown": func(s *agySetup, r notify.ResetRecord) {
			r["scope"].(map[string]any)["plans"] = []any{"pro"}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			s := newAgySetup(t)
			s.engine.state.AgyIgnition = &store.AgyIgnitionState{After: s.clock.t.Add(-time.Hour)}
			record := agyRecord("2", s.clock.t.Add(-time.Minute))
			mutate(s, record)
			if signals := s.claimAndIgnite(record); len(signals) != 1 {
				t.Fatalf("claimed %v", signals)
			}
			if calls := s.host.recordedCooldownCalls(); len(calls) != 0 || s.executed() != 0 {
				t.Fatalf("acted without proof: cooldown %v, executed %d", calls, s.executed())
			}
			if s.cred.CooldownUntil.IsZero() {
				t.Fatal("local cooldown cleared")
			}
		})
	}
	// A covered plan with the same proof is acted on.
	s := newAgySetup(t)
	s.engine.state.AgyIgnition = &store.AgyIgnitionState{After: s.clock.t.Add(-time.Hour)}
	s.engine.mu.Lock()
	s.engine.plans["4"] = "g1-pro-tier"
	s.engine.mu.Unlock()
	record := agyRecord("2", s.clock.t.Add(-time.Minute))
	record["scope"].(map[string]any)["plans"] = []any{"pro"}
	s.claimAndIgnite(record)
	if calls := s.host.recordedCooldownCalls(); len(calls) != 1 || s.executed() != 1 {
		t.Fatalf("covered plan not acted on: cooldown %v, executed %d", calls, s.executed())
	}
}

// Clearing failing spends the announcement without igniting, and it is
// not retried when the same announcement is read again.
func TestAgyResetClearFailure(t *testing.T) {
	s := newAgySetup(t)
	s.engine.state.AgyIgnition = &store.AgyIgnitionState{After: s.clock.t.Add(-time.Hour)}
	s.host.cooldownErr = errors.New("host refused")
	record := agyRecord("2", s.clock.t.Add(-time.Minute))
	s.claimAndIgnite(record)
	if s.executed() != 0 {
		t.Fatalf("ignited after a failed clear: %d", s.executed())
	}
	var failed *Event
	for i := range s.engine.events {
		if s.engine.events[i].Kind == "ignite_failed" {
			failed = &s.engine.events[i]
		}
	}
	if failed == nil || failed.Params["agy_reset"] != "1" || failed.Params["retry_seconds"] != "" {
		t.Fatalf("failure event %+v", failed)
	}
	s.host.cooldownErr = nil
	s.refresh()
	s.claimAndIgnite(record)
	if calls := s.host.recordedCooldownCalls(); len(calls) != 1 || s.executed() != 0 {
		t.Fatalf("retried: cooldown %v, executed %d", calls, s.executed())
	}
}

// An ignition failure after the clear is one attempt: no retry is
// scheduled and the schedule's failure counts stay untouched.
func TestAgyResetIgnitionFailure(t *testing.T) {
	s := newAgySetup(t)
	s.engine.state.AgyIgnition = &store.AgyIgnitionState{After: s.clock.t.Add(-time.Hour)}
	s.host.fakeHost.execute = func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		return pluginapi.HostModelExecutionResponse{}, errors.New("upstream unavailable")
	}
	ts := s.engine.state.Target(s.group.Key)
	ts.ConsecutiveFailures = 2
	s.claimAndIgnite(agyRecord("2", s.clock.t.Add(-time.Minute)))
	if calls := s.host.recordedCooldownCalls(); len(calls) != 1 || s.executed() != 1 {
		t.Fatalf("cooldown %v, executed %d", calls, s.executed())
	}
	if ts.ConsecutiveFailures != 2 || ts.RetryAtEpoch != 0 || ts.CircuitOpenUntilEpoch != 0 {
		t.Fatalf("schedule state touched: %+v", ts)
	}
	var failed *Event
	for i := range s.engine.events {
		if s.engine.events[i].Kind == "ignite_failed" {
			failed = &s.engine.events[i]
		}
	}
	if failed == nil || failed.Params["agy_reset"] != "1" || failed.Params["retry_seconds"] != "" {
		t.Fatalf("failure event %+v", failed)
	}
}

// With the switch off the site is not read for it at all; with it on and
// forwarding off, the site is read, nothing is forwarded, and a claimed
// announcement is returned for the loop. A redirect is not followed
// while the switch is on.
func TestAgyResetFeedSwitches(t *testing.T) {
	s := newAgySetup(t)
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		io.WriteString(w, `{"ok":true,"data":{"items":[{"id":"2","kind":"reset_completed","resetType":"global","announcedAt":"`+
			s.clock.t.Add(-time.Minute).UTC().Format(time.RFC3339)+
			`","confidence":0.99,"scope":{"plans":["unknown"],"windows":["weekly"],"modelScope":"gemini","modelIds":[]}}]}}`)
	}))
	defer server.Close()
	feeds := resetFeeds(s.clock.t)
	for _, feed := range feeds {
		feed.source.RecordsURL = server.URL
	}
	// Off by default, forwarding off: no read, no wake-up.
	cfg := config.Default()
	if got := nextFeed(cfg, feeds); !got.IsZero() {
		t.Fatalf("nextFeed with both off: %v", got)
	}
	if signals := s.engine.pollResetFeeds(context.Background(), cfg, feeds, s.clock.t); len(signals) != 0 || hits != 0 {
		t.Fatalf("read while off: signals %v, hits %d", signals, hits)
	}
	// On, forwarding off: read once, claim, forward nothing.
	s.engine.state.AgyIgnition = &store.AgyIgnitionState{After: s.clock.t.Add(-time.Hour)}
	cfg = s.cfg
	if got := nextFeed(cfg, feeds); !got.Equal(s.clock.t) {
		t.Fatalf("nextFeed with the switch on: %v", got)
	}
	signals := s.engine.pollResetFeeds(context.Background(), cfg, feeds, s.clock.t)
	if len(signals) != 1 || hits != 1 {
		t.Fatalf("signals %v, hits %d", signals, hits)
	}
	if s.engine.state.AgyReset != nil {
		t.Fatalf("forwarding state touched: %+v", s.engine.state.AgyReset)
	}
	s.engine.igniteAgyResets(context.Background(), cfg, signals)
	if calls := s.host.recordedCooldownCalls(); len(calls) != 1 || s.executed() != 1 {
		t.Fatalf("cooldown %v, executed %d", calls, s.executed())
	}
	// Turning the switch off drops the claim state, so turning it on
	// again starts from a fresh baseline.
	cfg.Ignition.AgyReset = false
	s.engine.pollResetFeeds(context.Background(), cfg, feeds, s.clock.t)
	if s.engine.state.AgyIgnition != nil {
		t.Fatalf("claim state kept while off: %+v", s.engine.state.AgyIgnition)
	}
}

// While the switch is on, a redirect from Agy Reset fails the read: it
// neither triggers nor forwards.
func TestAgyResetRedirectNotFollowed(t *testing.T) {
	s := newAgySetup(t)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"ok":true,"data":{"items":[]}}`)
	}))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer server.Close()
	feeds := resetFeeds(s.clock.t)
	feeds[1].source.RecordsURL = server.URL
	cfg := s.cfg
	cfg.AgyResetUpdates.Enabled = true
	s.engine.state.AgyIgnition = &store.AgyIgnitionState{After: s.clock.t.Add(-time.Hour)}
	if signals := s.engine.pollResetFeeds(context.Background(), cfg, feeds, s.clock.t); len(signals) != 0 {
		t.Fatalf("redirect claimed %v", signals)
	}
	if s.engine.state.AgyReset != nil {
		t.Fatalf("redirect forwarded: %+v", s.engine.state.AgyReset)
	}
}
