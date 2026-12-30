package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/config"
	"github.com/Xiuyixx/Phoenix/internal/failure"
	"github.com/Xiuyixx/Phoenix/internal/quota"
	"github.com/Xiuyixx/Phoenix/internal/store"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// The next ignition shown follows the windows of the same status, also
// during a poll, before refreshTargets runs at the end of the round.
func TestNextIgnitionReflectsWindowsDuringPoll(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, shanghai)}
	h := standardHost(c)
	e, _ := newTestEngine(t, h, c)
	cfg := e.config()
	e.poll(context.Background(), cfg, c.t, "", false)
	e.refreshTargets(cfg)
	key := claudeTarget(t, e).group.Key
	cred := e.creds["3"]
	for _, remaining := range []float64{50, 0, 40} {
		c.add(time.Minute)
		// A reading applied during the round, as a passive update or a
		// query of this poll applies it.
		e.applyGroups(context.Background(), cfg, cred, []quota.RawGroup{{
			Key: "claude:main", SourceLabel: "Claude",
			Windows: []quota.Window{
				{ID: quota.WindowFiveHour, Label: quota.LabelFiveHour, Remaining: 70, Reset: c.t.Add(3 * time.Hour), Period: quota.FiveHours},
				{ID: quota.WindowSevenDay, Label: quota.LabelSevenDay, Remaining: remaining, Reset: c.t.Add(48 * time.Hour), Period: quota.SevenDays},
			},
		}}, quota.SourceActive, c.t, c.t, true)
		found := false
		for _, view := range e.Status().Targets {
			if view.Key == key {
				found = true
				if view.NextDue.IsZero() != (remaining == 0) || (view.BlockedWindow != "") != (remaining == 0) {
					t.Fatalf("weekly=%v, target=%+v", remaining, view)
				}
			}
		}
		if !found {
			t.Fatal("missing Claude target")
		}
	}
}

// State of an account is retired only after it has been absent from the
// CPA credential list for absentRetention. A disabled credential and an
// unmonitored provider are still listed and keep their state.
func TestRetireStateOnlyWhileAbsentFromCPA(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, shanghai)}
	dir := t.TempDir()
	h := standardHost(c)
	e, _ := newTestEngineIn(t, h, c, dir)
	load := func() {
		t.Helper()
		if _, err := e.loadCreds(e.config()); err != nil {
			t.Fatal(err)
		}
	}
	const authIndex = "old:1"
	const group = "codex:" + authIndex + ":codex:main"
	for _, id := range []string{authIndex, "5", "3"} {
		e.state.PlanFor(id).Plan = "old"
		e.state.Credential(id).Reason = "suspended"
		e.state.CooldownNotice(id, 1)
		e.state.StaleNotice(id, 1)
	}
	e.state.Group(group).Label = "old"
	e.state.Target(group).LastModel = "old"
	e.dirty = true
	cfg := e.config()
	cfg.Providers["claude"] = config.Provider{Monitor: false}
	e.Configure(cfg, nil)
	load()
	c.add(39 * 24 * time.Hour)
	h.auths = append(h.auths, pluginapi.HostAuthFileEntry{ID: "old.json", AuthIndex: authIndex, Provider: "codex", Disabled: true})
	load()
	c.add(2 * 24 * time.Hour)
	h.auths = h.auths[:len(h.auths)-1]
	load()
	e.saveState()
	e, _ = newTestEngineIn(t, h, c, dir)
	e.Configure(cfg, nil)
	c.add(39 * 24 * time.Hour)
	load()
	if e.state.Groups[group] == nil || e.state.Plans[authIndex] == nil {
		t.Fatal("removed state after a temporary absence")
	}
	c.add(2 * 24 * time.Hour)
	load()
	if e.state.Groups[group] != nil || e.state.Scheduler[group] != nil || e.state.Plans[authIndex] != nil ||
		e.state.Credentials[authIndex] != nil || e.state.CooldownNotices[authIndex] != 0 ||
		e.state.StaleNotices[authIndex] != 0 || e.state.AbsentSince[authIndex] != 0 || !e.dirty {
		t.Fatalf("state not retired: %+v", e.state)
	}
	for _, id := range []string{"5", "3"} {
		if e.state.Plans[id] == nil || e.state.Credentials[id] == nil {
			t.Errorf("removed disabled or unmonitored account %s", id)
		}
	}
}

// A poll that changes no state does not mark it for rewriting.
func TestPollWithoutChangesDoesNotRewriteState(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, shanghai)}
	h := standardHost(c)
	h.auths = nil
	e, _ := newTestEngine(t, h, c)
	e.saveState()
	e.poll(context.Background(), e.config(), c.t, "", false)
	if e.dirty {
		t.Fatal("a poll without accounts marked the state dirty")
	}
}

// Query rejections counted for one credential do not carry across to
// another login, also across a restart.
func TestQueryRejectionsDoNotCarryAcrossCredentials(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, shanghai)}
	ctx := context.Background()
	e, _ := newTestEngine(t, standardHost(c), c)
	cred := &Cred{AuthIndex: "1", Provider: "codex"}
	rejected := &quota.HTTPError{Status: 401}
	for _, blocked := range []bool{false, true} {
		e.state = store.NewState()
		if blocked {
			e.noteCredentialProblem(ctx, cred, "", failure.Diagnosis{Reason: failure.ReasonAuth}, sourceIgnite, "A")
		}
		e.noteFingerprint(cred, "B")
		e.noteQueryFailure(ctx, cred, "B", rejected)
		c.add(queryProblemAge)
		e.noteQueryFailure(ctx, cred, "B", rejected)
		raw, _ := json.Marshal(e.state)
		e.state = store.NewState()
		if err := json.Unmarshal(raw, e.state); err != nil {
			t.Fatal(err)
		}
		e.noteFingerprint(cred, "C")
		e.noteQueryFailure(ctx, cred, "C", rejected)
		if st := e.state.Credentials["1"]; st == nil || st.QueryCount != 1 || st.QuerySince != c.t.Unix() || e.credentialBlocked("1") {
			t.Errorf("previously blocked=%v: %+v", blocked, st)
		}
	}
}

// The suspension note of list_quotas follows whether ignition is held.
func TestSuspensionRecoveryHint(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, shanghai)}
	_, e, cfg := agyEngine(t, c, nil)
	e.mu.Lock()
	e.running, e.lastPoll = true, c.t
	e.mu.Unlock()
	e.noteCredentialProblem(context.Background(), e.creds["4"], agyGemini,
		failure.Diagnosis{Reason: failure.ReasonSuspended}, sourceIgnite, "fp")
	out, err := NewMCPBackend(e).list(map[string]string{"provider": "antigravity"})
	text, _ := json.Marshal(out)
	if err != nil || !strings.Contains(string(text), `"account_suspended":true`) ||
		!strings.Contains(string(text), `"suspension_note"`) || !strings.Contains(string(text), "manual ignition") ||
		!e.credentialBlocked("4") {
		t.Fatalf("suspension: %v %s", err, text)
	}
	e.noteFingerprint(e.creds["4"], "new-sign-in")
	e.refreshTargets(cfg)
	out, err = NewMCPBackend(e).list(map[string]string{"provider": "antigravity"})
	text, _ = json.Marshal(out)
	if err != nil || !strings.Contains(string(text), `"account_suspended":true`) ||
		!strings.Contains(string(text), "no longer blocks scheduled ignition") ||
		strings.Contains(string(text), "manual ignition") {
		t.Fatalf("changed sign-in: %v %s", err, text)
	}
	// The account status carries the same hold.
	for _, account := range e.Status().Accounts {
		if account.AuthIndex == "4" && (account.CredentialProblem != failure.ReasonSuspended || account.CredentialBlocked) {
			t.Fatalf("account status %+v", account)
		}
	}
}

type panicHost struct {
	*fakeHost
	entered chan struct{}
	release chan struct{}
}

func (h *panicHost) AuthList() ([]pluginapi.HostAuthFileEntry, error) {
	close(h.entered)
	<-h.release
	panic("poll failed")
}

// A panic of the background loop revokes readiness at once, before the
// restart delay, and commands waiting for the old loop are answered
// ErrNotRunning instead of running after the restart.
func TestLoopPanicDropsReadinessBeforeRestart(t *testing.T) {
	old := startupDelay
	startupDelay = 0
	t.Cleanup(func() { startupDelay = old })
	h := &panicHost{fakeHost: &fakeHost{}, entered: make(chan struct{}), release: make(chan struct{})}
	e := New(Options{Host: h, DataDir: t.TempDir()})
	e.lastPoll = time.Now()
	e.Start()
	defer e.Stop(3 * time.Second)
	select {
	case <-h.entered:
	case <-time.After(3 * time.Second):
		close(h.release)
		t.Fatal("poll did not start")
	}
	done := make(chan error, 1)
	go func() { done <- e.send("language", "en") }()
	// The command waits for the loop, which is inside the poll.
	time.Sleep(50 * time.Millisecond)
	close(h.release)
	select {
	case err := <-done:
		if !errors.Is(err, ErrNotRunning) {
			t.Fatalf("dispatch: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("dispatch did not return")
	}
	if e.Status().Running || !errors.Is(e.CheckRelease(), ErrNotRunning) || !errors.Is(e.Refresh(""), ErrNotRunning) {
		t.Fatal("loop ready during restart delay")
	}
	out, err := NewMCPBackend(e).CallTool(context.Background(), "list_quotas", nil)
	result, _ := out.(map[string]any)
	if err != nil || result["ready"] != false || result["state"] != "starting" {
		t.Fatalf("MCP not ready: %v %v", out, err)
	}
}
