package engine

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/config"
	"github.com/Xiuyixx/Phoenix/internal/host"
	"github.com/Xiuyixx/Phoenix/internal/notify"
	"github.com/Xiuyixx/Phoenix/internal/providers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// timetableConfig switches e to timetable mode with only Claude igniting.
func timetableConfig(e *Engine) config.Config {
	cfg := e.config()
	cfg.Ignition.Mode = config.IgnitionModeTimetable
	cfg.Providers["codex"] = config.Provider{Monitor: true}
	e.Configure(cfg, nil)
	return cfg
}

func TestTimetableIgnitesAtSlotWhileWindowRunsAndNotAgainAfterRestart(t *testing.T) {
	dir := t.TempDir()
	c := &clock{t: time.Date(2026, 10, 4, 11, 59, 0, 0, shanghai)}
	h := standardHost(c)
	// The Claude window is running (reset 3 hours ahead in standardHost);
	// the ignition response reports the window it lands in.
	h.execute = func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		return pluginapi.HostModelExecutionResponse{StatusCode: 200, Headers: http.Header{
			"Anthropic-Ratelimit-Unified-5h-Utilization": {"0.31"},
			"Anthropic-Ratelimit-Unified-5h-Reset":       {strconv.FormatInt(c.t.Add(3*time.Hour).Unix(), 10)},
		}}, nil
	}
	e, _ := newTestEngineIn(t, h, c, dir)
	cfg := timetableConfig(e)
	ctx := context.Background()
	e.poll(ctx, cfg, c.t, "", false)
	e.performDue(ctx, cfg)
	if len(h.executed) != 0 {
		t.Fatalf("ignited before the slot: %+v", h.executed)
	}
	c.add(time.Minute + 3*time.Second) // 12:00:03
	e.performDue(ctx, cfg)
	if len(h.executed) != 1 {
		t.Fatalf("want one ignition at the slot although the window runs, got %d", len(h.executed))
	}
	e.performDue(ctx, cfg)
	if len(h.executed) != 1 {
		t.Fatalf("the slot ignited twice: %+v", h.executed)
	}
	e.refreshTargets(cfg)
	for _, target := range e.Status().Targets {
		if target.Key == "claude:3:claude:main" && !target.NextDue.After(time.Date(2026, 10, 4, 17, 0, 0, 0, shanghai)) {
			t.Fatalf("next due %v, want the 17:00 slot", target.NextDue.In(shanghai))
		}
	}
	// Restart on the same data directory: the success is in state.json,
	// so the slot does not ignite again.
	e.saveState()
	e2, _ := newTestEngineIn(t, h, c, dir)
	cfg2 := timetableConfig(e2)
	e2.poll(ctx, cfg2, c.t, "", false)
	e2.performDue(ctx, cfg2)
	if len(h.executed) != 1 {
		t.Fatalf("the slot ignited again after a restart: %+v", h.executed)
	}
}

func TestTimetableMissedSlotWaitsForNext(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 11, 0, 0, shanghai)}
	h := standardHost(c)
	h.execute = func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		return pluginapi.HostModelExecutionResponse{StatusCode: 200}, nil
	}
	e, _ := newTestEngine(t, h, c)
	cfg := timetableConfig(e)
	ctx := context.Background()
	e.poll(ctx, cfg, c.t, "", false)
	e.performDue(ctx, cfg)
	if len(h.executed) != 0 {
		t.Fatalf("a slot missed by 11 minutes must not be made up: %+v", h.executed)
	}
	e.refreshTargets(cfg)
	want := time.Date(2026, 10, 4, 17, 0, 3, 0, shanghai)
	for _, target := range e.Status().Targets {
		if target.Key == "claude:3:claude:main" && !target.NextDue.Equal(want) {
			t.Fatalf("next due %v, want %v", target.NextDue.In(shanghai), want)
		}
	}
}

func TestTimetableFailurePausesToNextSlotAndNotifiesOnce(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 3, 0, shanghai)}
	h := standardHost(c)
	h.execute = func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		return pluginapi.HostModelExecutionResponse{}, &host.Error{Code: "host_call_failed", Message: "upstream rejected", Status: 429}
	}
	e, sender := newTestEngine(t, h, c)
	cfg := timetableConfig(e)
	ctx := context.Background()
	e.poll(ctx, cfg, c.t, "", false)
	e.performDue(ctx, cfg)
	if len(h.executed) != 1 || pauseNotices(sender) != 1 {
		t.Fatalf("executed %d, pause notices %d", len(h.executed), pauseNotices(sender))
	}
	// Still paused inside the slot, and a poll reading does not end it.
	c.add(30 * time.Minute)
	e.poll(ctx, cfg, c.t, "", false)
	e.performDue(ctx, cfg)
	if len(h.executed) != 1 {
		t.Fatalf("ignited while paused to the next slot: %+v", h.executed)
	}
	// The next slot tries again; the same failure is not notified again.
	c.t = time.Date(2026, 10, 4, 17, 0, 3, 0, shanghai)
	e.poll(ctx, cfg, c.t, "", false)
	e.performDue(ctx, cfg)
	if len(h.executed) != 2 {
		t.Fatalf("the next slot must try again: %+v", h.executed)
	}
	if pauseNotices(sender) != 1 {
		t.Fatalf("consecutive failures notified %d times, want once", pauseNotices(sender))
	}
}

func TestTimetableCredentialPauseAndRecovery(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 3, 0, shanghai)}
	h := standardHost(c)
	fail := true
	h.execute = func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		if fail {
			return pluginapi.HostModelExecutionResponse{}, &host.Error{Code: "host_call_failed", Message: "authentication_error", Status: 401}
		}
		return pluginapi.HostModelExecutionResponse{StatusCode: 200, Headers: http.Header{
			"Anthropic-Ratelimit-Unified-5h-Utilization": {"0.01"},
			"Anthropic-Ratelimit-Unified-5h-Reset":       {strconv.FormatInt(c.t.Add(5*time.Hour).Unix(), 10)},
		}}, nil
	}
	e, _ := newTestEngine(t, h, c)
	cfg := timetableConfig(e)
	ctx := context.Background()
	e.poll(ctx, cfg, c.t, "", false)
	e.performDue(ctx, cfg)
	if len(h.executed) != 1 || !e.credentialBlocked("3") {
		t.Fatalf("executed %d, blocked %v", len(h.executed), e.credentialBlocked("3"))
	}
	// The next slot does not try while the credential is rejected.
	c.t = time.Date(2026, 10, 4, 17, 0, 3, 0, shanghai)
	e.poll(ctx, cfg, c.t, "", false)
	e.performDue(ctx, cfg)
	if len(h.executed) != 1 {
		t.Fatalf("ignited with a rejected credential: %+v", h.executed)
	}
	// A changed credential resumes at the next slot.
	fail = false
	h.files["3"] = `{"access_token":"t3-new","refresh_token":"r3-new"}`
	c.t = time.Date(2026, 10, 4, 22, 0, 3, 0, shanghai)
	e.poll(ctx, cfg, c.t, "", false)
	e.performDue(ctx, cfg)
	if len(h.executed) != 2 {
		t.Fatalf("ignition did not resume after the credential changed: %+v", h.executed)
	}
}

func TestTimetableTargetsKeepProviderRules(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 3, 0, shanghai)}
	h := standardHost(c)
	e, _ := newTestEngine(t, h, c)
	cfg := e.config()
	cfg.Ignition.Mode = config.IgnitionModeTimetable
	e.Configure(cfg, nil)
	e.poll(context.Background(), cfg, c.t, "", false)
	providers := map[string]bool{}
	for _, target := range e.collectTargets(cfg) {
		providers[target.group.Provider] = true
	}
	// Codex and Claude ignite by default; Antigravity does not, and
	// Kimi/Grok have no ignition at all.
	if !providers["codex"] || !providers["claude"] || providers["antigravity"] || providers["kimi"] || providers["grok"] {
		t.Fatalf("timetable targets by provider %v", providers)
	}
}

// pauseNotices counts the circuit and rate-limit notifications sent.
func pauseNotices(sender *fakeSender) int {
	n := 0
	for _, msg := range sender.sent {
		if msg.Kind == notify.KindCircuit || msg.Kind == notify.KindRateLimited {
			n++
		}
	}
	return n
}

// claudeQuota is the 5-hour reading claudeQuotaHost reports for Claude;
// the test changes it between polls.
type claudeQuota struct {
	utilization float64
	reset       time.Time
}

// claudeQuotaHost is standardHost with Claude's 5-hour reading taken from
// q and an ignition response that reports the window it lands in.
func claudeQuotaHost(c *clock, q *claudeQuota) *fakeHost {
	h := standardHost(c)
	base := h.http
	h.http = func(req pluginapi.HTTPRequest) pluginapi.HTTPResponse {
		if req.URL != providers.ClaudeUsageURL {
			return base(req)
		}
		resets := ""
		if !q.reset.IsZero() {
			resets = q.reset.UTC().Format(time.RFC3339)
		}
		body := `{"five_hour":{"utilization":` + strconv.FormatFloat(q.utilization, 'f', -1, 64) +
			`,"resets_at":"` + resets + `"},"seven_day":{"utilization":20,"resets_at":"` +
			c.t.Add(48*time.Hour).UTC().Format(time.RFC3339) + `"}}`
		return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(body)}
	}
	h.execute = func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		return pluginapi.HostModelExecutionResponse{StatusCode: 200, Headers: http.Header{
			"Anthropic-Ratelimit-Unified-5h-Utilization": {"0.01"},
			"Anthropic-Ratelimit-Unified-5h-Reset":       {strconv.FormatInt(c.t.Add(5*time.Hour).Unix(), 10)},
		}}, nil
	}
	return h
}

func claudeTargetView(t *testing.T, e *Engine, cfg config.Config) TargetView {
	t.Helper()
	e.refreshTargets(cfg)
	for _, view := range e.Status().Targets {
		if view.Key == "claude:3:claude:main" {
			return view
		}
	}
	t.Fatal("no Claude target")
	return TargetView{}
}

// A slot sends nothing to a target whose 5-hour window is used up and
// resets after the slot: no request, failure or notification. The target
// table names the window and the next slot, and the slot after the reset
// ignites.
func TestTimetableUsedUpFiveHourWindowSkipsTheSlot(t *testing.T) {
	ctx := context.Background()
	at := func(hour, minute, second int) time.Time {
		return time.Date(2026, 10, 4, hour, minute, second, 0, shanghai)
	}
	c := &clock{t: at(11, 55, 0)}
	q := &claudeQuota{utilization: 100, reset: at(13, 30, 0)}
	h := claudeQuotaHost(c, q)
	e, sender := newTestEngine(t, h, c)
	cfg := timetableConfig(e)
	e.poll(ctx, cfg, c.t, "", false)
	sender.sent = nil
	for _, now := range []time.Time{at(11, 55, 0), at(12, 0, 0), at(12, 5, 0), at(12, 10, 0)} {
		c.t = now
		e.performDue(ctx, cfg)
		if view := claudeTargetView(t, e, cfg); !view.NextDue.Equal(at(17, 0, 3)) {
			t.Fatalf("%v: next due %v", now.In(shanghai), view.NextDue.In(shanghai))
		}
		if wake := e.nextDue(cfg); !wake.Equal(at(17, 0, 3)) {
			t.Fatalf("%v: wake %v", now.In(shanghai), wake.In(shanghai))
		}
	}
	if len(h.executed) != 0 || len(sender.sent) != 0 {
		t.Fatalf("sent %+v, notified %+v", h.executed, sender.sent)
	}
	if ts := e.state.Target("claude:3:claude:main"); ts.ConsecutiveFailures != 0 || ts.RetryAtEpoch != 0 || ts.LastAttemptEpoch != 0 {
		t.Fatalf("a skipped slot is no attempt: %+v", ts)
	}
	c.t = at(12, 5, 0)
	if view := claudeTargetView(t, e, cfg); view.BlockedWindow != "5h" || !view.BlockedUntil.Equal(at(13, 30, 0)) {
		t.Fatalf("target %+v", view)
	}

	// After the reset nothing holds the next slot back.
	c.t = at(13, 31, 0)
	q.utilization, q.reset = 0, at(18, 31, 0)
	e.poll(ctx, cfg, c.t, "", false)
	if view := claudeTargetView(t, e, cfg); view.BlockedWindow != "" || !view.NextDue.Equal(at(17, 0, 3)) {
		t.Fatalf("target after the reset %+v", view)
	}
	c.t = at(17, 0, 3)
	e.performDue(ctx, cfg)
	if len(h.executed) != 1 {
		t.Fatalf("at 17:00: %+v", h.executed)
	}
}

// A manual ignition is sent whatever the window has left.
func TestTimetableManualIgnitionIgnoresAUsedUpWindow(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, shanghai)}
	q := &claudeQuota{utilization: 100, reset: c.t.Add(90 * time.Minute)}
	h := claudeQuotaHost(c, q)
	e, _ := newTestEngine(t, h, c)
	cfg := timetableConfig(e)
	ctx := context.Background()
	e.poll(ctx, cfg, c.t, "", false)
	target, ok := e.liveTarget(cfg, "claude:3:claude:main")
	if !ok {
		t.Fatal("no Claude target")
	}
	_ = e.igniteTarget(ctx, cfg, target, true)
	if len(h.executed) != 1 {
		t.Fatalf("manual ignition: %+v", h.executed)
	}
}

// Only a used-up window with a reset that a 5-hour window can have holds
// the slot back: one with quota left, an unknown reset or one too far
// ahead is ignited, and a reset within the slot is waited for.
func TestTimetableSlotIsSkippedOnlyForAKnownReset(t *testing.T) {
	ctx := context.Background()
	at := func(hour, minute, second int) time.Time {
		return time.Date(2026, 10, 4, hour, minute, second, 0, shanghai)
	}
	for _, tc := range []struct {
		name        string
		reset       time.Time
		utilization float64
		want        time.Time
	}{
		{"quota left", at(13, 30, 0), 99, at(12, 0, 3)},
		{"reset unknown", time.Time{}, 100, at(12, 0, 3)},
		{"reset too far ahead", at(23, 0, 0), 100, at(12, 0, 3)},
		{"reset within the slot", at(12, 6, 0), 100, at(12, 6, 3)},
	} {
		c := &clock{t: at(12, 0, 3)}
		q := &claudeQuota{utilization: tc.utilization, reset: tc.reset}
		h := claudeQuotaHost(c, q)
		e, _ := newTestEngine(t, h, c)
		cfg := timetableConfig(e)
		e.poll(ctx, cfg, c.t, "", false)
		view := claudeTargetView(t, e, cfg)
		if !view.NextDue.Equal(tc.want) {
			t.Errorf("%s: next due %v", tc.name, view.NextDue.In(shanghai))
		}
		if view.BlockedWindow != "" {
			t.Errorf("%s: blocked by %s", tc.name, view.BlockedWindow)
		}
		e.performDue(ctx, cfg)
		if sent := len(h.executed) == 1; sent != tc.want.Equal(c.t) {
			t.Errorf("%s: sent %+v", tc.name, h.executed)
		}
	}
}

// A reading applied after the round chose the target, as while the model
// list is read, stops the request: the window is used up by then.
func TestTimetableUsedUpWindowStopsARequestNotSentYet(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 3, 0, shanghai)}
	q := &claudeQuota{utilization: 95, reset: c.t.Add(90 * time.Minute)}
	h := claudeQuotaHost(c, q)
	e, _ := newTestEngine(t, h, c)
	cfg := timetableConfig(e)
	ctx := context.Background()
	e.poll(ctx, cfg, c.t, "", false)
	chosen, ok := e.liveTarget(cfg, "claude:3:claude:main")
	if !ok {
		t.Fatal("no Claude target")
	}
	chosen.slotGuard = true
	c.add(time.Second)
	q.utilization = 100
	e.poll(ctx, cfg, c.t, "", false)
	if err := e.igniteTarget(ctx, cfg, chosen, false); !errors.Is(err, errQuotaUsedUp) || errors.Is(err, errSlotClosed) {
		t.Fatalf("error %v", err)
	}
	if len(h.executed) != 0 {
		t.Fatalf("sent %+v", h.executed)
	}
	if ts := e.state.Target("claude:3:claude:main"); ts.ConsecutiveFailures != 0 {
		t.Fatalf("a request not sent is no failure: %+v", ts)
	}
}

// The target names the used-up window for as long as it skips the slot,
// also once the slot is closed, minutes before a reset at its end. After
// the reset the skipped slot does not reopen within its tolerance.
func TestTimetableSkippedSlotNamesTheWindowUntilTheReset(t *testing.T) {
	at := func(hour, minute, second int) time.Time {
		return time.Date(2026, 10, 4, hour, minute, second, 0, shanghai)
	}
	c := &clock{t: at(11, 55, 0)}
	q := &claudeQuota{utilization: 100, reset: at(12, 9, 30)}
	h := claudeQuotaHost(c, q)
	e, _ := newTestEngine(t, h, c)
	cfg := timetableConfig(e)
	ctx := context.Background()
	e.poll(ctx, cfg, c.t, "", false)
	for _, now := range []time.Time{at(11, 55, 0), at(12, 1, 0), at(12, 9, 20)} {
		c.t = now
		view := claudeTargetView(t, e, cfg)
		if view.BlockedWindow != "5h" || !view.BlockedUntil.Equal(at(12, 9, 30)) || !view.NextDue.Equal(at(17, 0, 3)) {
			t.Errorf("%v: target %+v", now.In(shanghai), view)
		}
	}
	if e.state.Target("claude:3:claude:main").ClosedSlotEpoch != float64(at(12, 0, 0).Unix()) {
		t.Fatal("the slot is not closed")
	}
	c.t = at(12, 9, 40)
	q.utilization, q.reset = 0, at(17, 9, 40)
	e.poll(ctx, cfg, c.t, "", false)
	if view := claudeTargetView(t, e, cfg); view.BlockedWindow != "" || !view.NextDue.Equal(at(17, 0, 3)) {
		t.Fatalf("target after the reset %+v", view)
	}
	e.performDue(ctx, cfg)
	if len(h.executed) != 0 {
		t.Fatalf("the skipped slot reopened after the reset: %+v", h.executed)
	}
}

// In reset mode a used-up 5-hour window is not named as blocking: the
// next ignition is the reset plus grace_seconds, as before.
func TestResetModeUsedUpWindowDoesNotBlock(t *testing.T) {
	at := func(hour, minute, second int) time.Time {
		return time.Date(2026, 10, 4, hour, minute, second, 0, shanghai)
	}
	c := &clock{t: at(12, 0, 0)}
	q := &claudeQuota{utilization: 100, reset: at(13, 30, 0)}
	h := claudeQuotaHost(c, q)
	e, _ := newTestEngine(t, h, c)
	cfg := e.config()
	cfg.Providers["codex"] = config.Provider{Monitor: true}
	e.Configure(cfg, nil)
	e.poll(context.Background(), cfg, c.t, "", false)
	if view := claudeTargetView(t, e, cfg); view.BlockedWindow != "" || !view.NextDue.Equal(at(13, 30, 3)) {
		t.Fatalf("target %+v", view)
	}
}
