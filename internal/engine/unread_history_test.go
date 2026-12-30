package engine

import (
	"testing"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/store"
)

// knowGroups registers quota groups as known to the engine, so the page
// history returns their samples.
func knowGroups(e *Engine, keys ...string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.groups == nil {
		e.groups = map[string]*GroupView{}
	}
	for _, key := range keys {
		e.groups[key] = &GroupView{Key: key, Provider: "codex", SourceLabel: "GPT", Label: "GPT"}
	}
}

func TestStatusUnread(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)}
	e, _ := newTestEngine(t, standardHost(c), c)
	e.mu.Lock()
	e.creds = map[string]*Cred{
		"a": {AuthIndex: "a", Provider: "codex", Name: "a.json"},
		"b": {AuthIndex: "b", Provider: "claude", Name: "b.json"},
		"c": {AuthIndex: "c", Provider: "codex", Name: "c.json"},
	}
	e.pollErrs = map[string]string{"a": "HTTP 500"}
	e.credProblems = map[string]credentialSnapshot{"b": {reason: "auth", blocked: true}}
	e.groups = map[string]*GroupView{
		"codex:a": {Key: "codex:a", Provider: "codex", AuthIndex: "a", SourceLabel: "GPT", Label: "GPT"},
	}
	e.mu.Unlock()
	unread := map[string]string{}
	groupUnread := false
	for _, account := range e.Status().Accounts {
		unread[account.AuthIndex] = account.Unread
		for _, group := range account.Groups {
			groupUnread = groupUnread || group.Unread
		}
	}
	if unread["a"] != "unreadable" || unread["b"] != "sign_in" || unread["c"] != "" {
		t.Fatalf("unread = %v", unread)
	}
	if !groupUnread {
		t.Fatal("the unreadable account's group must be marked unread")
	}
	for _, p := range e.Status().Providers {
		if p.ID == "kimi" && (len(p.QuotaGroups) != 1 || p.QuotaGroups[0] != "Kimi") {
			t.Fatalf("kimi quota_groups = %v", p.QuotaGroups)
		}
	}
}

func TestPageHistoryDropsUnknownGroups(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)}
	e, _ := newTestEngine(t, standardHost(c), c)
	e.mu.Lock()
	e.groups = map[string]*GroupView{
		"codex:a": {Key: "codex:a", Provider: "codex", AuthIndex: "a", SourceLabel: "GPT", Label: "GPT"},
	}
	e.mu.Unlock()
	at := c.t.Add(-time.Hour).Unix()
	if err := e.history.Append(
		store.Record{Kind: "s", Time: at, Group: "codex:a", Window: "five-hour", Remaining: 50},
		store.Record{Kind: "s", Time: at, Group: "codex:gone", Window: "five-hour", Remaining: 40},
		store.Record{Kind: "e", Time: at, Group: "codex:gone", Event: "ignite", Message: "x"},
	); err != nil {
		t.Fatal(err)
	}
	result, err := e.History(24*time.Hour, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Series) != 1 || result.Series[0].Group != "codex:a" {
		t.Fatalf("series = %+v", result.Series)
	}
	if len(result.Events) != 1 {
		t.Fatalf("events of unknown groups stay: %+v", result.Events)
	}
}
