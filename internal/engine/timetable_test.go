package engine

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/config"
	"github.com/Xiuyixx/Phoenix/internal/host"
	"github.com/Xiuyixx/Phoenix/internal/notify"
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
	e.state.Credential("3").Changed = true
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
