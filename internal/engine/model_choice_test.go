package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/config"
	"github.com/Xiuyixx/Phoenix/internal/host"
	"github.com/Xiuyixx/Phoenix/internal/ignite"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	agyGemini     = "antigravity:4:antigravity:gemini-models"
	agyThirdParty = "antigravity:4:antigravity:claude-and-gpt-models"
)

// agyStreamHost answers the ignition stream in the OpenAI protocol
// Antigravity ignition uses.
type agyStreamHost struct{ *fakeHost }

func (agyStreamHost) ModelStreamRead(string) (pluginapi.HostModelStreamReadResponse, error) {
	return pluginapi.HostModelStreamReadResponse{
		Payload: []byte(`{"choices":[{"delta":{"content":"OK"},"finish_reason":"stop"}]}`),
		Done:    true,
	}, nil
}

// agyEngine returns an engine whose Antigravity account reports both quota
// groups, with both ignited. The model list of newTestEngine holds a Gemini
// and Claude models.
func agyEngine(t *testing.T, c *clock, change func(p *config.Provider)) (*fakeHost, *Engine, config.Config) {
	t.Helper()
	h := standardHost(c)
	base := h.http
	h.http = func(req pluginapi.HTTPRequest) pluginapi.HTTPResponse {
		if !strings.Contains(req.URL, "retrieveUserQuotaSummary") {
			return base(req)
		}
		reset := c.t.Add(3 * time.Hour).UTC().Format(time.RFC3339)
		return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"groups":[` +
			`{"displayName":"Gemini Models","buckets":[{"window":"5h","remainingFraction":0.5,"resetTime":"` + reset + `"}]},` +
			`{"displayName":"Claude and GPT Models","buckets":[{"window":"5h","remainingFraction":0.5,"resetTime":"` + reset + `"}]}]}`)}
	}
	h.execute = func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		return pluginapi.HostModelExecutionResponse{StatusCode: 200}, nil
	}
	e, _ := newTestEngine(t, h, c)
	e.host = agyStreamHost{h}
	cfg := e.config()
	p := cfg.Provider("antigravity")
	p.Ignite = true
	p.Groups = []string{"Gemini", "Claude / GPT"}
	if change != nil {
		change(&p)
	}
	cfg.Providers["antigravity"] = p
	e.Configure(cfg, nil)
	e.poll(context.Background(), cfg, c.t, "", false)
	return h, e, cfg
}

func agyTarget(t *testing.T, e *Engine, cfg config.Config, key string) target {
	t.Helper()
	for _, candidate := range e.collectTargets(cfg) {
		if candidate.group.Key == key {
			return candidate
		}
	}
	t.Fatalf("missing the target %s", key)
	return target{}
}

// A configured model is sent only for the quota group it counts against,
// whether or not the model list can be read, and only for the account's
// provider.
func TestModelOverrideStaysInItsQuotaGroup(t *testing.T) {
	perGroup := func(group, model string) func(*config.Provider) {
		return func(p *config.Provider) { p.Models = map[string]string{group: model} }
	}
	for _, tc := range []struct {
		name, key string
		change    func(*config.Provider)
		// sent is the model of the request, empty when none may go out.
		sent string
	}{
		{"Claude model for Gemini", agyGemini, perGroup("Gemini", "claude-sonnet-4-6"), ""},
		{"Gemini model for Claude / GPT", agyThirdParty, perGroup("Claude / GPT", "gemini-3.8-flash-high"), ""},
		{"Gemini model for the whole provider", agyThirdParty, func(p *config.Provider) { p.Model = "gemini-3.8-flash-high" }, ""},
		{"model of another provider", agyThirdParty, perGroup("Claude / GPT", "claude/claude-haiku-4-5-20251001"), ""},
		{"Gemini model for Gemini", agyGemini, perGroup("Gemini", "gemini-3.8-flash-high"), "gemini-3.8-flash-high"},
		{"Claude model for Claude / GPT", agyThirdParty, perGroup("Claude / GPT", "claude-sonnet-4-6"), "claude-sonnet-4-6"},
	} {
		for _, listed := range []bool{true, false} {
			name := tc.name + "/list unavailable"
			if listed {
				name = tc.name + "/listed"
			}
			t.Run(name, func(t *testing.T) {
				c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, shanghai)}
				h, e, cfg := agyEngine(t, c, tc.change)
				if !listed {
					cfg.ModelsAPIKey = ""
				}
				chosen := agyTarget(t, e, cfg, tc.key)
				model, _, _, err := e.execute(context.Background(), cfg, chosen)
				if tc.sent == "" {
					if len(h.executed) != 0 || !errors.Is(err, ignite.ErrNoModel) {
						t.Fatalf("executed %+v, error %v", h.executed, err)
					}
					return
				}
				if err != nil || model != tc.sent || len(h.executed) != 1 || h.executed[0].Model != tc.sent {
					t.Fatalf("executed %+v, model %q, error %v", h.executed, model, err)
				}
			})
		}
	}
}

// Without a model list, the last working model is used only when it counts
// against the target's quota group: state.json can hold one that a
// configured model of another group left there.
func TestModelLastWorkingStaysInItsQuotaGroup(t *testing.T) {
	for _, tc := range []struct{ key, last, sent string }{
		{agyGemini, "gemini-3.8-flash-high", "gemini-3.8-flash-high"},
		{agyGemini, "claude-sonnet-4-6", ""},
		{agyThirdParty, "claude-sonnet-4-6", "claude-sonnet-4-6"},
		{agyThirdParty, "gemini-3.8-flash-high", ""},
		{agyThirdParty, "claude/claude-haiku-4-5-20251001", ""},
	} {
		t.Run(tc.key+"/"+tc.last, func(t *testing.T) {
			c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, shanghai)}
			h, e, cfg := agyEngine(t, c, nil)
			cfg.ModelsAPIKey = ""
			chosen := agyTarget(t, e, cfg, tc.key)
			e.state.Target(tc.key).LastModel = tc.last
			_, _, _, err := e.execute(context.Background(), cfg, chosen)
			if tc.sent == "" {
				if len(h.executed) != 0 || !errors.Is(err, ignite.ErrModelList) {
					t.Fatalf("executed %+v, error %v", h.executed, err)
				}
				return
			}
			if err != nil || len(h.executed) != 1 || h.executed[0].Model != tc.sent {
				t.Fatalf("executed %+v, error %v", h.executed, err)
			}
		})
	}
}

// A model disabled in the account is left out for the next candidate and
// does not count as a suspended account; a suspension does, and asks for
// no other model.
func TestModelDisabledInAccountIsNoSuspension(t *testing.T) {
	key := "claude:3:claude:main"
	for _, tc := range []struct {
		name, body string
		suspended  bool
	}{
		{"model", `{"error":{"code":403,"message":"Model claude-haiku-4-5 is disabled in this account.","status":"PERMISSION_DENIED"}}`, false},
		{"TOS code", `{"error":{"code":403,"message":"This service has been disabled in this account.","details":[{"reason":"TOS_VIOLATION"}]}}`, true},
		{"TOS message", `{"error":{"code":403,"message":"This service has been disabled in this account for violation of Terms of Service."}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, shanghai)}
			h := claudeIgnitionHost(c, &host.Error{Code: "host_call_failed", Message: tc.body, Status: 403})
			e, _ := newTestEngine(t, h, c)
			cfg := e.config()
			cfg.Providers["codex"] = config.Provider{Monitor: false}
			e.Configure(cfg, nil)
			e.poll(context.Background(), cfg, c.t, "", false)
			e.performDue(context.Background(), cfg)
			ts := e.state.Target(key)
			if tc.suspended {
				if len(h.executed) != 1 || !e.credentialBlocked("3") {
					t.Fatalf("executed %+v, state %+v", h.executed, ts)
				}
				return
			}
			if len(h.executed) != 2 || e.credentialBlocked("3") || ts.ConsecutiveFailures != 0 || ts.LastModel != "claude-3-5-haiku-20241022" {
				t.Fatalf("executed %+v, state %+v", h.executed, ts)
			}
		})
	}
}
