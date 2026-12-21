package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/config"
	"github.com/Xiuyixx/Phoenix/internal/host"
	"github.com/Xiuyixx/Phoenix/internal/models"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// A confirmed ignition records the time the successful request was sent,
// not the end of its stream and confirmation, so the next slot does not
// drift later by that time on every ignition. With a model fallback, the
// successful attempt's send time counts.
func TestIgnitionSuccessRecordsSendTime(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 10, 0, 0, 0, shanghai)}
	start := c.t
	h := claudeIgnitionHost(c, nil)
	calls := 0
	orig := h.execute
	h.execute = func(req pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		calls++
		if calls == 1 {
			c.add(30 * time.Second) // the refused attempt takes time
			return pluginapi.HostModelExecutionResponse{}, &host.Error{Code: "host_call_failed", Message: "auth_not_found: no auth available", Status: 503}
		}
		c.add(90 * time.Second) // stream and confirmation take time
		return orig(req)
	}
	e, _ := newTestEngine(t, h, c)
	ctx := context.Background()
	cfg := e.config()
	cfg.Providers["codex"] = config.Provider{Monitor: true}
	e.Configure(cfg, nil)
	e.poll(ctx, cfg, c.t, "", false)
	e.performDue(ctx, cfg)
	if calls != 2 {
		t.Fatalf("calls %d", calls)
	}
	ts := e.state.Target("claude:3:claude:main")
	want := start.Add(30 * time.Second)
	if got := epochTime(ts.LastSuccessEpoch); !got.Equal(want) {
		t.Fatalf("last success %v, want send time of the successful request %v", got, want)
	}
}

// A model list that cannot be read is no credential problem and no rate
// limit of the account, whatever CPA answered for it: ignition retries with
// backoff and the credential state stays clear.
func TestIgnitionModelListFailureIsNoCredentialProblem(t *testing.T) {
	for _, status := range []int{401, 429} {
		c := &clock{t: time.Date(2026, 10, 4, 10, 0, 0, 0, shanghai)}
		h := claudeIgnitionHost(c, nil)
		e, sender := newTestEngine(t, h, c)
		ctx := context.Background()
		cfg := e.config()
		cfg.Providers["codex"] = config.Provider{Monitor: true}
		e.Configure(cfg, nil)
		e.poll(ctx, cfg, c.t, "", false)

		bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
		}))
		defer bad.Close()
		cfg.CPABaseURL = bad.URL
		e.lister = &models.Lister{}
		e.performDue(ctx, cfg)

		if len(h.executed) != 0 {
			t.Fatalf("status %d: no ignition request may go out, got %+v", status, h.executed)
		}
		if st := e.state.Credentials["3"]; st != nil && st.Reason != "" {
			t.Fatalf("status %d: credential problem recorded: %+v", status, st)
		}
		ts := e.state.Target("claude:3:claude:main")
		if ts.CircuitOpenUntilEpoch != 0 || ts.RetryAtEpoch == 0 || ts.ConsecutiveFailures != 1 {
			t.Fatalf("status %d: want a plain retry, got %+v", status, ts)
		}
		for _, msg := range sender.sent {
			if msg.Kind == "credential" || msg.Kind == "suspended" || msg.Kind == "rate_limited" {
				t.Fatalf("status %d: credential notice sent: %+v", status, msg)
			}
		}
	}
}
