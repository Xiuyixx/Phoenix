package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/quota"
	"github.com/Xiuyixx/Phoenix/internal/store"
)

// A window with no sample in the range has a series on the page when its
// last sample is within historyLead before the range: that sample alone.
// An older sample gives none, and neither do the samples of a group the
// engine does not know. The MCP history has only windows with a sample in
// the range.
func TestPageHistoryReturnsTheLastSampleBeforeTheRange(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	e, _ := newTestEngine(t, standardHost(c), c)
	knowGroups(e, "g", "old")
	at := c.t.Add(-70 * time.Minute).Unix()
	from := c.t.Add(-time.Hour)
	reset := c.t.Add(time.Hour).Unix()
	if err := e.history.Append(
		store.Record{Kind: "s", Time: at - 600, Group: "g", Window: quota.WindowFiveHour, Remaining: 90, Reset: reset, Source: "active"},
		store.Record{Kind: "s", Time: at, Group: "g", Window: quota.WindowFiveHour, Remaining: 80, Reset: reset, Source: "passive"},
		store.Record{Kind: "s", Time: at, Group: "g", Window: quota.WindowSevenDay, Remaining: 70, Source: "active"},
		store.Record{Kind: "s", Time: at, Group: "unknown", Window: quota.WindowFiveHour, Remaining: 60, Source: "active"},
		store.Record{Kind: "s", Time: from.Add(-historyLead).Unix() - 1, Group: "old", Window: quota.WindowFiveHour, Remaining: 50, Reset: reset, Source: "active"},
	); err != nil {
		t.Fatal(err)
	}
	for kind, want := range map[string][]string{
		"":                 {quota.WindowFiveHour, quota.WindowSevenDay},
		quota.KindFiveHour: {quota.WindowFiveHour},
		quota.KindSevenDay: {quota.WindowSevenDay},
	} {
		resp, err := e.HistoryRange("1h", kind)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, s := range resp.Series {
			if s.Group != "g" || len(s.Points) != 1 || int64(s.Points[0][0]) != at {
				t.Fatalf("%q: series %+v", kind, s)
			}
			if s.Window == quota.WindowFiveHour && (s.Points[0] != [3]float64{float64(at), 80, 1} || !slices.Equal(s.Resets, [][2]int64{{at, reset}})) {
				t.Fatalf("%q: series %+v", kind, s)
			}
			got = append(got, s.Window)
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("%q: windows %v, want %v", kind, got, want)
		}
	}
	mcp, err := e.mcpHistoryRange(context.Background(), "1h", "", nil)
	if err != nil || len(mcp.Series) != 0 {
		t.Fatalf("MCP series %+v, %v", mcp.Series, err)
	}
}

// get_quota_history with window=5h or 7d keeps no sample of other windows
// while it scans: they do not count toward the bucket limit. The kind of
// a window that is no longer reported still follows from its ID, that of
// a current one from its length.
func TestQuotaHistoryOfOneKindSparesTheBucketLimit(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	c := &clock{t: now}
	e, _ := newTestEngine(t, standardHost(c), c)
	const known = "codex:1:codex:main"
	e.mu.Lock()
	e.groups = map[string]*GroupView{known: {
		Key: known, Provider: "codex", AuthIndex: "1", SourceLabel: "GPT", Label: "GPT",
		Windows: []WindowView{{Window: quota.Window{ID: "custom", Label: "Custom", Period: quota.FiveHours}}},
	}}
	e.mu.Unlock()
	// More buckets than the limit, of both kinds: either kind alone fits.
	var records []store.Record
	for i := range 11000 {
		group := fmt.Sprintf("codex:%d:codex:main", i)
		records = append(records,
			store.Record{Kind: "s", Time: now.Add(-time.Hour).Unix(), Group: group, Window: quota.WindowFiveHour, Remaining: 50, Source: "active"},
			store.Record{Kind: "s", Time: now.Add(-time.Hour).Unix(), Group: group, Window: quota.WindowSevenDay, Remaining: 50, Source: "active"},
		)
	}
	at := now.Add(-time.Hour).Unix()
	records = append(records,
		store.Record{Kind: "s", Time: at, Group: known, Window: "custom", Remaining: 50, Source: "active"},
		store.Record{Kind: "s", Time: at, Group: "antigravity:gone:antigravity:gemini-models", Window: "gemini-5h", Remaining: 50, Source: "active"},
		store.Record{Kind: "s", Time: at, Group: "claude:gone:claude:seven-day-opus", Window: "seven-day-opus", Remaining: 50, Source: "active"},
	)
	if err := e.history.Append(records...); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := e.mcpHistoryRange(ctx, "24h", "", nil); !errors.Is(err, store.ErrHistoryLimit) {
		t.Fatalf("all windows: err = %v, want the bucket limit", err)
	}
	for kind, want := range map[string]map[string]int{
		quota.KindFiveHour: {quota.WindowFiveHour: 11000, "custom": 1, "gemini-5h": 1},
		quota.KindSevenDay: {quota.WindowSevenDay: 11000, "seven-day-opus": 1},
	} {
		resp, err := e.mcpHistoryRange(ctx, "24h", kind, nil)
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		got := map[string]int{}
		for _, s := range resp.Series {
			if s.Kind != kind {
				t.Fatalf("%s: series of kind %q", kind, s.Kind)
			}
			got[s.Window]++
			if s.Window == "seven-day-opus" && s.WindowLabel != "7 Day Opus" {
				t.Fatalf("retired window label %q", s.WindowLabel)
			}
		}
		if len(got) != len(want) {
			t.Fatalf("%s: windows %v, want %v", kind, got, want)
		}
		for window, n := range want {
			if got[window] != n {
				t.Fatalf("%s: windows %v, want %v", kind, got, want)
			}
		}
	}
}

// A sample written after list_quotas took its status, in the same bucket
// as the one the status shows, does not replace it: the forecast keeps
// both of its samples.
func TestListQuotasIgnoresSamplesAfterItsStatus(t *testing.T) {
	// Buckets of the 8-day list history are 900 seconds.
	bucket := int64(900)
	base := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC).Unix() / bucket * bucket
	observed := time.Unix(base, 0).UTC()
	c := &clock{t: observed.Add(time.Minute)}
	e, _ := newTestEngine(t, standardHost(c), c)
	e.mu.Lock()
	e.running, e.lastPoll = true, c.t
	e.creds = map[string]*Cred{"1": {AuthIndex: "1", Provider: "codex", Name: "codex-a.json", Email: "alice.work@example.com"}}
	key := "codex:1:codex:main"
	e.groups = map[string]*GroupView{key: {
		Key: key, Provider: "codex", AuthIndex: "1", SourceLabel: "GPT", Label: "GPT",
		startKnown: true,
		Windows: []WindowView{{
			Window: quota.Window{
				ID: quota.WindowFiveHour, Label: quota.LabelFiveHour, Remaining: 78,
				Reset: observed.Add(3 * time.Hour), Period: quota.FiveHours,
			},
			Source: quota.SourceActive, ObservedAt: observed, ReadAt: observed,
		}},
	}}
	e.mu.Unlock()
	if err := e.history.Append(
		store.Record{Kind: "s", Time: base - bucket, Group: key, Window: quota.WindowFiveHour, Remaining: 80, Reset: observed.Add(3 * time.Hour).Unix(), Source: "active"},
		store.Record{Kind: "s", Time: base, Group: key, Window: quota.WindowFiveHour, Remaining: 78, Reset: observed.Add(3 * time.Hour).Unix(), Source: "active"},
		// After the status, in the same bucket as the sample it shows.
		store.Record{Kind: "s", Time: base + 60, Group: key, Window: quota.WindowFiveHour, Remaining: 10, Reset: observed.Add(3 * time.Hour).Unix(), Source: "active"},
	); err != nil {
		t.Fatal(err)
	}
	out, err := NewMCPBackend(e).CallTool(context.Background(), "list_quotas", map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	groups := out.(map[string]any)["groups"].([]*quotaGroupDTO)
	if len(groups) != 1 || len(groups[0].Accounts) != 1 || len(groups[0].Accounts[0].Windows) != 1 {
		t.Fatalf("list %+v", out)
	}
	w := groups[0].Accounts[0].Windows[0]
	if w.Rate == nil || w.Remaining != 78 {
		t.Fatalf("window %+v", w)
	}
}
